package isolated

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/canonical/distrobox-snap/internal/containerlock"
	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/snapenv"
)

const (
	defaultCreateTimeout = 5 * time.Minute
	pidsLimit            = 4096
)

// RunResult is the result of one helper command.
type RunResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner executes fixed-argv helper commands.
type Runner interface {
	Run(ctx context.Context, argv []string, env []string) (RunResult, error)
}

// RunnerFunc adapts a function to Runner.
type RunnerFunc func(ctx context.Context, argv []string, env []string) (RunResult, error)

func (f RunnerFunc) Run(ctx context.Context, argv []string, env []string) (RunResult, error) {
	return f(ctx, argv, env)
}

// ExecRunner executes helper commands with os/exec.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, argv []string, env []string) (RunResult, error) {
	if len(argv) == 0 || argv[0] == "" {
		return RunResult{}, errors.New("empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := RunResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		return res, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return res, ctxErr
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	return res, err
}

// User is the host desktop user mapped into the isolated container.
type User struct {
	Name      string
	UID       int
	GID       int
	Home      string // container home, /home/<name>
	ShellName string // shell basename, e.g. bash
}

var (
	userNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,63}$`)
	shellNameRe = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)
)

// ResolveUser derives the container user identity from the validated real
// home and the process uid/gid. No host passwd database is required.
func ResolveUser(e snapenv.Env, environ []string, uid, gid int) (User, error) {
	if uid < 0 || gid < 0 {
		return User{}, fmt.Errorf("invalid uid/gid %d/%d", uid, gid)
	}
	envMap := EnvMap(environ)
	name := filepath.Base(filepath.Clean(e.RealHome))
	if !userNameRe.MatchString(name) {
		name = envMap["USER"]
	}
	if !userNameRe.MatchString(name) {
		return User{}, fmt.Errorf("cannot resolve valid container user name from home %q", e.RealHome)
	}
	shell := envMap["SHELL"]
	if shell == "" {
		shell = "/bin/bash"
	}
	shellName := filepath.Base(shell)
	if !shellNameRe.MatchString(shellName) {
		shellName = "bash"
	}
	return User{
		Name:      name,
		UID:       uid,
		GID:       gid,
		Home:      "/home/" + name,
		ShellName: shellName,
	}, nil
}

// CreateSpec is the fully resolved input for one isolated podman create.
type CreateSpec struct {
	Env            snapenv.Env
	Container      string
	Image          string
	User           User
	ProfileKind    string // effective non-classic profile: default or strict
	Profile        profile.IsolatedProfile
	HostHome       string // host real home (legacy metadata; non-classic always uses isolated home)
	IsolatedHome   string // private host home (mounted at /home/<user>)
	RuntimeHostDir string
	DBusProxyDir   string // host proxy dir bound at /run/user/<uid>/toolbox-dbus (proxy mode)
	Features       Features
	Shares         []profile.ResolvedShare // active directory shares; nil resolves Profile.Home.Shares
	DistroboxInit  string                  // defaults to $SNAP_USER_COMMON/distrobox-scripts/distrobox-init
}

func validateImage(image string) error {
	if image == "" || strings.ContainsAny(image, " \t\x00\r\n") || strings.HasPrefix(image, "-") {
		return fmt.Errorf("invalid image reference %q", image)
	}
	return nil
}

func mountOption(readOnly bool) string {
	if readOnly {
		return "ro,rprivate"
	}
	return "rprivate"
}

func volumeArg(source, target string, readOnly bool) string {
	return source + ":" + target + ":" + mountOption(readOnly)
}

// BuildCreateArgs builds the deterministic podman create argv (including the
// leading "create") for an isolated container.
func BuildCreateArgs(spec CreateSpec) ([]string, error) {
	if err := protocol.ValidateContainerName(spec.Container); err != nil {
		return nil, err
	}
	if err := validateImage(spec.Image); err != nil {
		return nil, err
	}
	if spec.User.Name == "" || spec.User.Home == "" {
		return nil, errors.New("isolated create: missing container user")
	}
	if spec.RuntimeHostDir == "" || !filepath.IsAbs(spec.RuntimeHostDir) {
		return nil, fmt.Errorf("isolated create: invalid runtime directory %q", spec.RuntimeHostDir)
	}
	if spec.DistroboxInit == "" {
		spec.DistroboxInit = filepath.Join(spec.Env.ScriptsDir(), "distrobox-init")
	}
	if !filepath.IsAbs(spec.DistroboxInit) {
		return nil, fmt.Errorf("isolated create: invalid distrobox-init path %q", spec.DistroboxInit)
	}
	kind := profile.NormalizeProfileName(spec.ProfileKind)
	if kind == "" {
		kind = profile.ProfileStrict
	}
	if kind != profile.ProfileDefault && kind != profile.ProfileStrict {
		return nil, fmt.Errorf("isolated create: invalid profile %q", spec.ProfileKind)
	}
	if spec.Profile.Home.Mode != profile.HomeModeIsolated {
		if spec.Profile.Home.Mode == profile.HomeModeHost {
			return nil, errors.New("isolated create: home mode host is not allowed in non-classic profiles")
		}
		return nil, fmt.Errorf("isolated create: invalid home mode %q", spec.Profile.Home.Mode)
	}
	homeSource := spec.IsolatedHome
	if homeSource == "" || !filepath.IsAbs(homeSource) || strings.ContainsAny(homeSource, "\x00\r\n") {
		return nil, fmt.Errorf("isolated create: invalid home source %q", homeSource)
	}
	if spec.Profile.ShmSize == "" {
		spec.Profile.ShmSize = profile.DefaultShmSize
	}
	if err := profile.ValidateShmSize(spec.Profile.ShmSize); err != nil {
		return nil, fmt.Errorf("isolated create: %w", err)
	}
	if spec.Profile.SSHAgent.Enabled {
		return nil, errors.New("isolated create: ssh_agent.enabled is not implemented yet")
	}

	dbusMode := spec.Profile.DBus.Mode
	if dbusMode == "" {
		dbusMode = profile.DBusModeProxy
	}
	switch dbusMode {
	case profile.DBusModeProxy:
		if spec.DBusProxyDir == "" || !filepath.IsAbs(spec.DBusProxyDir) || strings.ContainsAny(spec.DBusProxyDir, "\x00\r\n") {
			return nil, fmt.Errorf("isolated create: invalid dbus proxy directory %q", spec.DBusProxyDir)
		}
	case profile.DBusModeNone:
	default:
		return nil, fmt.Errorf("isolated create: invalid dbus mode %q", dbusMode)
	}

	labelArgs, err := snapenv.LabelArgsForProfile(kind)
	if err != nil {
		return nil, err
	}
	args := []string{
		"create",
		"--hostname", spec.Container,
		"--name", spec.Container,
	}
	args = append(args, labelArgs...)
	args = append(args,
		"--pids-limit", strconv.Itoa(pidsLimit),
		"--user", "root:root",
		"--cap-add", "SYS_ADMIN",
		"--network", spec.Profile.Network,
		"--shm-size", spec.Profile.ShmSize,
		"--ipc", "private",
		"--pid", "private",
		"--userns", "keep-id:size=65536",
		"--runtime", "crun",
		"--annotation", "run.oci.keep_original_groups=1",
		"--env", "HOME="+spec.User.Home,
		"--env", "SHELL="+spec.User.ShellName,
		"--env", "USER="+spec.User.Name,
		"--env", "container=podman",
		"--env", "CONTAINER_ID="+spec.Container,
	)
	if dbusMode == profile.DBusModeProxy {
		args = append(args, "--env", "DBUS_SESSION_BUS_ADDRESS="+snapenv.DBusContainerBusAddress(spec.User.UID))
	}
	args = append(args,
		"--env", "DEBIAN_FRONTEND=noninteractive",
		"--env", "APT_LISTCHANGES_FRONTEND=none",
		"--env", "GSETTINGS_BACKEND=keyfile",
		"--env", "TERMINFO_DIRS=/usr/share/terminfo",
		"--volume", "/dev/null:/run/.distrobox.rootless:ro",
		"--volume", "/dev/null:/run/.distrobox.isolated:ro",
		"--volume", spec.DistroboxInit+":/usr/bin/entrypoint:ro",
		"--volume", volumeArg(homeSource, spec.User.Home, false),
		"--volume", volumeArg(spec.RuntimeHostDir, fmt.Sprintf("/run/user/%d", spec.User.UID), false),
	)
	if dbusMode == profile.DBusModeProxy {
		args = append(args, "--volume", volumeArg(spec.DBusProxyDir, snapenv.DBusContainerProxyDir(spec.User.UID), true))
	}
	for _, m := range spec.Features.Mounts {
		if m.Source == "" || m.Target == "" || !filepath.IsAbs(m.Source) || !filepath.IsAbs(m.Target) ||
			strings.ContainsAny(m.Source+m.Target, "\x00\r\n") {
			return nil, fmt.Errorf("isolated create: invalid feature mount %+v", m)
		}
		args = append(args, "--volume", volumeArg(m.Source, m.Target, m.ReadOnly))
	}
	shares := spec.Shares
	if shares == nil {
		realHome := spec.Env.RealHome
		if realHome == "" {
			realHome = spec.HostHome
		}
		resolved, err := profile.ResolveShares(realHome, spec.Profile.Home.Shares)
		if err != nil {
			return nil, fmt.Errorf("isolated create: resolve shares: %w", err)
		}
		shares = make([]profile.ResolvedShare, 0, len(resolved))
		for _, r := range resolved {
			if r.Exists {
				shares = append(shares, r)
			}
		}
	}
	shares = append([]profile.ResolvedShare(nil), shares...)
	sort.SliceStable(shares, func(i, j int) bool {
		di, dj := resolvedTargetDepth(shares[i].Target), resolvedTargetDepth(shares[j].Target)
		if di != dj {
			return di < dj
		}
		if shares[i].Target != shares[j].Target {
			return shares[i].Target < shares[j].Target
		}
		return shares[i].Source < shares[j].Source
	})
	seenShareTargets := map[string]bool{}
	seenShareSources := map[string]bool{}
	for _, s := range shares {
		if s.Legacy {
			return nil, fmt.Errorf("isolated create: legacy v1 share target %q for source %q cannot be used in a new schema v2 container", s.Target, s.Source)
		}
		if s.Source == "" || s.Target == "" || !filepath.IsAbs(s.Source) || !filepath.IsAbs(s.Target) ||
			strings.ContainsAny(s.Source+s.Target, "\x00\r\n") {
			return nil, fmt.Errorf("isolated create: invalid share %+v", s)
		}
		if s.Mode != "" && s.Mode != profile.ShareModeRO && s.Mode != profile.ShareModeRW {
			return nil, fmt.Errorf("isolated create: invalid share mode %q", s.Mode)
		}
		if seenShareTargets[s.Target] {
			return nil, fmt.Errorf("isolated create: duplicate share target %q", s.Target)
		}
		if seenShareSources[s.Source] {
			return nil, fmt.Errorf("isolated create: duplicate share source %q", s.Source)
		}
		seenShareTargets[s.Target] = true
		seenShareSources[s.Source] = true
		args = append(args, "--volume", volumeArg(s.Source, s.Target, s.ReadOnly))
	}
	for _, dev := range spec.Features.Devices {
		if !strings.HasPrefix(dev, "/dev/") || strings.ContainsAny(dev, "\x00\r\n") {
			return nil, fmt.Errorf("isolated create: invalid device %q", dev)
		}
		args = append(args, "--device", dev)
	}
	args = append(args,
		"--entrypoint", "/usr/bin/entrypoint",
		spec.Image,
		"--name", spec.User.Name,
		"--user", strconv.Itoa(spec.User.UID),
		"--group", strconv.Itoa(spec.User.GID),
		"--home", spec.User.Home,
		"--init", "0",
		"--nvidia", "0",
		"--pre-init-hooks", "",
		"--additional-packages", "",
		"--", "",
	)
	return args, nil
}

// Creator creates isolated containers directly with the snap podman wrapper.
type Creator struct {
	Env         snapenv.Env
	Podman      string
	BaseEnv     []string
	Runner      Runner
	UID         int
	GID         int
	HostRoot    string // "/" in production; fake root in tests
	RuntimeBase string // override /run/user/<uid> in tests for the D-Bus proxy dir
	Timeout     time.Duration
	Logger      func(format string, args ...any)
	// ContainerLockHeld means the caller already holds the per-container
	// operation lock (Env.ContainerLockPath(container)), for example across
	// podman rm -f and recreate during reconciliation. Standalone callers
	// leave it false so Create* acquires the lock itself.
	ContainerLockHeld bool
}

func (c *Creator) loggerf(format string, args ...any) {
	if c.Logger != nil {
		c.Logger(format, args...)
	}
}

func (c *Creator) runner() Runner {
	if c.Runner != nil {
		return c.Runner
	}
	return ExecRunner{}
}

func (c *Creator) podmanPath() string {
	if c.Podman != "" {
		return c.Podman
	}
	return c.Env.PodmanWrapperPath()
}

// CreateOptions are the per-container inputs for Create.
type CreateOptions struct {
	Container  string
	Image      string
	SessionEnv []string
	Profile    string // effective non-classic profile: default or strict
}

func resolvedTargetDepth(target string) int {
	clean := filepath.Clean(target)
	if clean == "/" || clean == "." {
		return 0
	}
	return len(strings.Split(strings.TrimPrefix(clean, "/"), "/"))
}

// ensurePrivateSubdir creates rel (component by component) under the
// container-private home without ever following a symlink. It never writes
// to the host home.
func ensurePrivateSubdir(root, rel string) error {
	if root == "" || !filepath.IsAbs(root) {
		return fmt.Errorf("invalid private home %q", root)
	}
	if err := ensurePrivateDir(root); err != nil {
		return err
	}
	if rel == "" || filepath.IsAbs(rel) {
		return fmt.Errorf("invalid private share mountpoint %q", rel)
	}
	cur := root
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid private share mountpoint %q", rel)
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			if err := os.Mkdir(cur, 0o700); err != nil {
				return err
			}
			info, err = os.Lstat(cur)
			if err != nil {
				return err
			}
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("private share mountpoint %s is not a directory", cur)
		}
	}
	return nil
}

func ensurePlaceholder(path string) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().IsRegular() {
			return nil
		}
		return fmt.Errorf("runtime placeholder %s is not a regular file", path)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func ensurePrivateDir(dir string) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("invalid directory path %q", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("path %s is not a directory", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	return nil
}

func validateRelativePlaceholder(rel string) error {
	if rel == "" || filepath.IsAbs(rel) || strings.Contains(rel, "..") || filepath.Clean(rel) != rel {
		return fmt.Errorf("invalid runtime placeholder %q", rel)
	}
	return nil
}

// Create creates the container using the built-in defaults matching
// opts.Profile (default when unset), prepares its private home/runtime
// directories and writes the per-container profile snapshot.
func (c *Creator) Create(ctx context.Context, opts CreateOptions) error {
	kind := profile.NormalizeProfileName(opts.Profile)
	if kind == "" {
		kind = profile.ProfileDefault
	}
	var defaults profile.SandboxProfile
	switch kind {
	case profile.ProfileDefault:
		defaults = profile.DefaultDefault()
	case profile.ProfileStrict:
		defaults = profile.DefaultStrict()
	default:
		return fmt.Errorf("invalid sandbox profile %q (want default or strict)", opts.Profile)
	}
	return c.CreateWithEffectiveProfile(ctx, opts, kind, defaults)
}

// CreateWithProfile creates a container using an explicit effective sandbox
// profile. The legacy helper defaults to strict when opts.Profile is unset.
func (c *Creator) CreateWithProfile(ctx context.Context, opts CreateOptions, p profile.IsolatedProfile) error {
	kind := profile.NormalizeProfileName(opts.Profile)
	if kind == "" {
		kind = profile.ProfileStrict
	}
	return c.CreateWithEffectiveProfile(ctx, opts, kind, p)
}

// CreateWithEffectiveProfile creates a container using an explicit effective
// schema v2 sandbox profile (default or strict). Unless ContainerLockHeld is
// set it acquires the per-container operation lock around creation and
// snapshot writing, which the D-Bus proxy scanner and reconcile code share.
func (c *Creator) CreateWithEffectiveProfile(ctx context.Context, opts CreateOptions, kind string, p profile.IsolatedProfile) error {
	if err := c.Env.Validate(); err != nil {
		return err
	}
	if err := protocol.ValidateContainerName(opts.Container); err != nil {
		return err
	}
	if err := validateImage(opts.Image); err != nil {
		return err
	}
	kind = profile.NormalizeProfileName(kind)
	if kind != profile.ProfileDefault && kind != profile.ProfileStrict {
		return fmt.Errorf("invalid sandbox profile %q (want default or strict)", kind)
	}
	sessionEnv := opts.SessionEnv
	if len(sessionEnv) == 0 {
		sessionEnv = c.BaseEnv
	}
	user, err := ResolveUser(c.Env, sessionEnv, c.UID, c.GID)
	if err != nil {
		return err
	}
	if !c.ContainerLockHeld {
		lockPath, err := c.Env.ContainerLockPath(opts.Container)
		if err != nil {
			return fmt.Errorf("lock container %q: %w", opts.Container, err)
		}
		lock, err := containerlock.Acquire(lockPath)
		if err != nil {
			return fmt.Errorf("lock container %q: %w", opts.Container, err)
		}
		defer func() { _ = lock.Close() }()
	}
	return c.createWithProfile(ctx, opts, user, sessionEnv, kind, p)
}

func (c *Creator) createWithProfile(ctx context.Context, opts CreateOptions, user User, sessionEnv []string, kind string, p profile.IsolatedProfile) error {
	kind = profile.NormalizeProfileName(kind)
	if kind != profile.ProfileDefault && kind != profile.ProfileStrict {
		return fmt.Errorf("invalid sandbox profile %q (want default or strict)", kind)
	}
	canonical, err := profile.CanonicalizeSandbox(p, c.Env.RealHome)
	if err != nil {
		return fmt.Errorf("sandbox profile: %w", err)
	}
	p = canonical
	if kind == profile.ProfileDefault {
		requestedShares, err := profile.ResolveShares(c.Env.RealHome, p.Home.Shares)
		if err != nil {
			return fmt.Errorf("sandbox profile: %w", err)
		}
		if sharesIncludeRelPath(requestedShares, profile.DefaultSharedFolder) {
			if err := ensureHostSharedDir(c.Env.RealHome); err != nil {
				return err
			}
		}
	}
	var isolatedHome string
	if p.Home.Mode != profile.HomeModeIsolated {
		return errors.New("home mode host is not allowed in non-classic profiles")
	}
	isolatedHome, err = c.Env.ContainerHomePath(opts.Container)
	if err != nil {
		return err
	}
	privateHomeExisted := false
	if info, err := os.Lstat(isolatedHome); err == nil {
		privateHomeExisted = true
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("create isolated home %s: not a directory", isolatedHome)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat isolated home %s: %w", isolatedHome, err)
	}
	if err := ensurePrivateDir(isolatedHome); err != nil {
		return fmt.Errorf("create isolated home %s: %w", isolatedHome, err)
	}
	resolvedShares, err := profile.ResolveShares(c.Env.RealHome, p.Home.Shares)
	if err != nil {
		return fmt.Errorf("resolve profile shares: %w", err)
	}
	if privateHomeExisted {
		if snapPath, serr := c.Env.ContainerProfilePath(opts.Container); serr == nil {
			if old, lerr := profile.LoadSnapshot(snapPath, opts.Container, c.Env.RealHome); lerr == nil && old.Sandbox != nil {
				oldShares, rerr := profile.ResolveShares(c.Env.RealHome, old.Sandbox.Home.Shares)
				if rerr != nil {
					c.loggerf("warning: resolve old shares for %q stub cleanup: %v", opts.Container, rerr)
				} else {
					cleanupRemovedShareStubs(isolatedHome, oldShares, resolvedShares, c.loggerf)
				}
			}
		}
	} else if err := initializeContainerHome(isolatedHome, resolvedShares); err != nil {
		return fmt.Errorf("initialize isolated home %s: %w", isolatedHome, err)
	}
	activeShares := make([]profile.ResolvedShare, 0, len(resolvedShares))
	for _, share := range resolvedShares {
		if share.Legacy {
			return fmt.Errorf("legacy v1 share target %q for source %q cannot be used in a new schema v2 container; update the profile to a path-preserving target", share.Target, share.Source)
		}
		if strings.HasPrefix(share.Target, user.Home+"/") {
			rel := strings.TrimPrefix(share.Target, user.Home+"/")
			if err := ensurePrivateSubdir(isolatedHome, rel); err != nil {
				return fmt.Errorf("prepare share mountpoint %s: %w", share.Target, err)
			}
		}
		if !share.Exists {
			c.loggerf("skipping missing share source %q for container %q (target %q); keeping empty mountpoint stub", share.Source, opts.Container, share.Target)
			continue
		}
		activeShares = append(activeShares, share)
	}
	configHash, err := ComputeConfigHash(c.Env.RealHome, kind, p)
	if err != nil {
		return fmt.Errorf("compute container config hash: %w", err)
	}
	runtimeHostDir, err := c.Env.ContainerRuntimePath(opts.Container)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(runtimeHostDir, 0o700); err != nil {
		return fmt.Errorf("create isolated runtime dir %s: %w", runtimeHostDir, err)
	}
	if info, err := os.Lstat(runtimeHostDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("isolated runtime dir %s is not a directory", runtimeHostDir)
	}
	var dbusProxyDir string
	if p.DBus.Mode == profile.DBusModeProxy {
		runtimeBase := c.RuntimeBase
		if runtimeBase == "" {
			runtimeBase = snapenv.HostRuntimeDir(user.UID)
		}
		dbusProxyDir, err = c.Env.DBusProxyDirIn(runtimeBase, opts.Container)
		if err != nil {
			return err
		}
		if err := ensurePrivateDir(dbusProxyDir); err != nil {
			return fmt.Errorf("prepare dbus proxy dir %s: %w", dbusProxyDir, err)
		}
		// Create the nested mount target placeholder inside the private
		// runtime directory so the directory bind works after the parent
		// /run/user/<uid> mount is applied.
		if err := ensurePrivateDir(filepath.Join(runtimeHostDir, "toolbox-dbus")); err != nil {
			return fmt.Errorf("prepare dbus mount placeholder: %w", err)
		}
	}
	hostRoot := c.HostRoot
	if hostRoot == "" {
		hostRoot = "/"
	}
	host := NewHost(hostRoot, user.UID, c.Env.RealHome, sessionEnv)
	features, err := ResolveFeatures(p, host)
	if err != nil {
		return fmt.Errorf("resolve isolated features: %w", err)
	}
	for _, rel := range features.Placeholders {
		if err := validateRelativePlaceholder(rel); err != nil {
			return err
		}
		if err := ensurePlaceholder(filepath.Join(runtimeHostDir, rel)); err != nil {
			return fmt.Errorf("prepare runtime placeholder %s: %w", rel, err)
		}
	}
	if features.X11Display != "" {
		if _, err := CopyXAuth(host, runtimeHostDir); err != nil {
			return fmt.Errorf("copy X authority: %w", err)
		}
	}
	spec := CreateSpec{
		Env:            c.Env,
		Container:      opts.Container,
		Image:          opts.Image,
		User:           user,
		ProfileKind:    kind,
		Profile:        p,
		HostHome:       c.Env.RealHome,
		IsolatedHome:   isolatedHome,
		RuntimeHostDir: runtimeHostDir,
		DBusProxyDir:   dbusProxyDir,
		Features:       features,
		Shares:         activeShares,
	}
	argv, err := BuildCreateArgs(spec)
	if err != nil {
		return err
	}
	podman := c.podmanPath()
	fullArgv := append([]string{podman}, argv...)
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultCreateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env := snapenv.BuildIsolatedPodmanEnv(c.BaseEnv, c.Env)
	res, err := c.runner().Run(runCtx, fullArgv, env)
	if err != nil {
		return fmt.Errorf("create isolated container %q: %w", opts.Container, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("create isolated container %q: podman exit %d: %s", opts.Container, res.ExitCode, commandOutput(res))
	}
	snapshotPath, err := c.Env.ContainerProfilePath(opts.Container)
	if err != nil {
		return err
	}
	runtime := profile.Runtime{
		UID:            user.UID,
		User:           user.Name,
		UserHome:       user.Home,
		HostHome:       c.Env.RealHome,
		WaylandDisplay: features.WaylandDisplay,
		X11Display:     features.X11Display,
		PipeWire:       features.PipeWire,
		Pulse:          features.Pulse,
	}
	snap := profile.NewSnapshot(opts.Container, opts.Image, kind, p, runtime, configHash)
	if err := profile.SaveSnapshot(snapshotPath, snap); err != nil {
		return fmt.Errorf("write profile snapshot %s: %w", snapshotPath, err)
	}
	c.loggerf("created %s-profile container %q from %q", kind, opts.Container, opts.Image)
	return nil
}

func commandOutput(res RunResult) string {
	text := strings.TrimSpace(res.Stderr)
	if text == "" {
		text = strings.TrimSpace(res.Stdout)
	}
	if text == "" {
		return "(no output)"
	}
	text = strings.Join(strings.Fields(text), " ")
	const max = 300
	if len(text) > max {
		text = text[:max] + "..."
	}
	return text
}

// ContainerLabels returns the labels used for a default-profile container.
// It is a convenience helper for tests and callers that inspect labels without
// running podman.
func ContainerLabels() map[string]string {
	labels, _ := snapenv.LabelsForProfile(profile.ProfileDefault)
	return labels
}

// sortedKeys is kept for deterministic diagnostics if needed.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
