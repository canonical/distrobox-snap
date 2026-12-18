package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/containerlock"
	"github.com/canonical/distrobox-snap/internal/dbusproxy"
	"github.com/canonical/distrobox-snap/internal/isolated"
	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/snapenv"
)

// DefaultToolboxImage is the local OCI image used to auto-create the fixed
// default container offline. It is pre-seeded in the host/podman image store;
// toolboxd never pulls it.
const DefaultToolboxImage = "localhost/ubuntu-toolbox:26.04"

const defaultCreateTimeout = 5 * time.Minute

// Backend constructs the child command for a session. The container name is
// always the server's configured default; clients never choose it.
type Backend interface {
	Command(container string) (*exec.Cmd, error)
}

// EnvBackend is an optional extension implemented by backends that need the
// validated child environment (for example to run a container auto-create
// step through the same snap wrapper environment).
type EnvBackend interface {
	CommandWithEnv(container string, env []string) (*exec.Cmd, error)
}

// SessionCleanupBackend is an optional extension implemented by backends
// whose session process runs inside a container (podman exec). The server
// calls it when a session ends to terminate any container processes tagged
// with the server-generated session token; killing the local podman client
// alone leaves them running.
type SessionCleanupBackend interface {
	CleanupSession(container, sessionID string, env []string) error
}

// RunResult is the result of one non-interactive helper command.
type RunResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CommandRunner runs helper commands (podman checks and distrobox create).
// It is injectable for tests; a nil Runner uses os/exec.
type CommandRunner interface {
	Run(ctx context.Context, argv []string, env []string) (RunResult, error)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, argv []string, env []string) (RunResult, error) {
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

// DistroboxBackend ensures the configured container exists and then runs
// "distrobox enter <container>" through the snap's wrapper/environment.
//
// SeedImageEnsurer asks the socket-activated seed-import service to ensure
// the fixed offline image is present. Implementations must only accept the
// fixed image/container scope and return nil for imported/skipped outcomes.
type SeedImageEnsurer interface {
	Ensure(ctx context.Context, image, container string) error
}

// When the container is missing, it is created from Image (default
// DefaultToolboxImage) under an in-process mutex and an optional file lock.
// If SeedImporter is configured for the default image, it first calls the
// same-snap socket-activated seed-import service under the same lock; the
// service checks image/container existence first and skips without touching
// the seed when the image already exists. There is no network pull path: a
// missing image/seed is an error.
type DistroboxBackend struct {
	// Binary is the distrobox wrapper/executable path; empty means
	// "distrobox".
	Binary string
	// PodmanBinary is the podman wrapper/executable used for existence
	// checks; empty means "podman".
	PodmanBinary string
	// Image is the offline image for auto-creating a missing container;
	// empty means DefaultToolboxImage.
	Image string
	// Env is the default environment for helper commands (and for the
	// session command when CommandWithEnv is called with a nil/empty env).
	Env []string
	// WorkDir is the working directory for the session's "distrobox enter"
	// command, normally the validated desktop user's home directory. An
	// empty value falls back to HOME from the session environment. Snapd's
	// user unit runs with WorkingDirectory=/var/snap/<snap>/<rev>; without
	// this, distrobox passes that inherited cwd to podman --workdir.
	WorkDir string
	// LockPath, when non-empty, is an flock(2)-locked file serializing
	// auto-create across processes as well as sessions.
	LockPath string
	// Check, when non-nil, is called before a session/auto-create. It guards
	// against serving or creating containers for an ineligible user manager
	// even if the daemon is already running.
	Check func() error
	// Logger receives diagnostics; nil discards them.
	Logger *log.Logger
	// Runner executes helper commands; nil uses os/exec.
	Runner CommandRunner
	// SeedImporter, when non-nil and Image is the default offline image,
	// calls the socket-activated seed-import service under the existing
	// auto-create lock before the image existence/create checks.
	SeedImporter SeedImageEnsurer
	// CreateTimeout bounds each helper command. Default 5 minutes.
	CreateTimeout time.Duration
	// SnapEnv enables the isolated profile and snap path helpers. Nil keeps
	// only the classic path available (isolated creation fails clearly).
	SnapEnv *snapenv.Env
	// ProfileConfigPath overrides the profile configuration path; by default
	// SnapEnv.ProfileConfigPath() is used.
	ProfileConfigPath string
	// SetupTimeout bounds isolated container start/setup waiting. Defaults
	// to CreateTimeout (or 5 minutes).
	SetupTimeout time.Duration
	// SetupPollInterval controls isolated setup log polling. Default 150ms.
	SetupPollInterval time.Duration
	// Now is injectable for setup-log tests; nil uses time.Now.
	Now func() time.Time
	// UID/GID override the container user identity in tests; zero values use
	// the current process uid/gid.
	UID int
	GID int
	// HostRoot overrides the feature-resolution host root in tests; empty
	// means "/".
	HostRoot string
	// ProxyManager manages per-container filtered D-Bus proxies for isolated
	// containers. Required when an isolated snapshot has dbus.mode=proxy.
	ProxyManager *dbusproxy.Manager
	// RuntimeBase overrides /run/user/<uid> for isolated D-Bus proxy paths in
	// tests; empty derives it from the uid.
	RuntimeBase string
}

// autoCreateMu serializes auto-create across DistroboxBackend values in this
// process; LockPath extends the lock to other processes.
var autoCreateMu sync.Mutex

func (b DistroboxBackend) logger() *log.Logger {
	if b.Logger != nil {
		return b.Logger
	}
	return log.New(io.Discard, "", 0)
}

// Command implements Backend using the backend's configured Env.
func (b DistroboxBackend) Command(container string) (*exec.Cmd, error) {
	return b.CommandWithEnv(container, b.Env)
}

// CommandWithEnv implements EnvBackend. The helper checks and create run with
// env (falling back to b.Env), and the returned session command carries it.
// Classic containers keep the upstream "distrobox enter" path; containers
// labeled isolated use direct snap podman start/wait/exec with a strict
// environment allowlist.
func (b DistroboxBackend) CommandWithEnv(container string, env []string) (*exec.Cmd, error) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return nil, err
	}
	if len(env) == 0 {
		env = b.Env
	}
	if b.Check != nil {
		if err := b.Check(); err != nil {
			return nil, fmt.Errorf("desktop user check: %w", err)
		}
	}
	workDir, err := b.sessionWorkDir(env)
	if err != nil {
		return nil, err
	}
	kind, err := b.ensureContainer(container, env)
	if err != nil {
		return nil, err
	}
	if profile.IsSandboxProfile(kind) {
		return b.isolatedCommand(container, env, workDir)
	}
	bin := b.Binary
	if bin == "" {
		bin = "distrobox"
	}
	cmd := exec.Command(bin, "enter", container)
	if env != nil {
		cmd.Env = env
	}
	cmd.Dir = workDir
	return cmd, nil
}

func (b DistroboxBackend) effectiveUID() int {
	if b.UID > 0 {
		return b.UID
	}
	return os.Getuid()
}

func (b DistroboxBackend) effectiveGID() int {
	if b.GID > 0 {
		return b.GID
	}
	return os.Getgid()
}

func (b DistroboxBackend) realHome() string {
	if b.SnapEnv != nil && b.SnapEnv.RealHome != "" {
		return b.SnapEnv.RealHome
	}
	if b.WorkDir != "" {
		return b.WorkDir
	}
	return ""
}

func (b DistroboxBackend) runner() CommandRunner {
	if b.Runner != nil {
		return b.Runner
	}
	return execCommandRunner{}
}

type isolatedRunnerAdapter struct {
	r CommandRunner
}

func (a isolatedRunnerAdapter) Run(ctx context.Context, argv []string, env []string) (isolated.RunResult, error) {
	res, err := a.r.Run(ctx, argv, env)
	return isolated.RunResult{Stdout: res.Stdout, Stderr: res.Stderr, ExitCode: res.ExitCode}, err
}

func (b DistroboxBackend) profilePath() string {
	if b.ProfileConfigPath != "" {
		return b.ProfileConfigPath
	}
	if b.SnapEnv != nil {
		return b.SnapEnv.ProfileConfigPath()
	}
	return ""
}

func (b DistroboxBackend) isolatedCommand(container string, env []string, workDir string) (*exec.Cmd, error) {
	if b.SnapEnv == nil {
		return nil, errors.New("isolated container requires snap environment paths")
	}
	snap := *b.SnapEnv
	snapshotPath, err := snap.ContainerProfilePath(container)
	if err != nil {
		return nil, err
	}
	snapshot, err := profile.LoadSnapshot(snapshotPath, container, snap.RealHome)
	if err != nil {
		return nil, fmt.Errorf("load isolated profile snapshot for %q: %w", container, err)
	}
	if snapshot.Sandbox == nil {
		return nil, fmt.Errorf("sandbox snapshot for %q has no sandbox profile", container)
	}
	if snapshot.Sandbox.DBus.Mode == profile.DBusModeProxy {
		if b.ProxyManager == nil {
			return nil, errors.New("isolated D-Bus proxy manager is not configured")
		}
		if _, err := b.ProxyManager.Ensure(context.Background(), container, snapshot.Sandbox.DBus); err != nil {
			return nil, fmt.Errorf("start isolated D-Bus proxy for %q: %w", container, err)
		}
	} else if b.ProxyManager != nil {
		b.ProxyManager.Stop(container)
	}
	podman := b.PodmanBinary
	if podman == "" {
		podman = "podman"
	}
	runner := isolatedRunnerAdapter{r: b.runner()}
	podmanEnv := snapenv.BuildIsolatedPodmanEnv(env, snap)
	timeout := b.SetupTimeout
	if timeout <= 0 {
		timeout = b.CreateTimeout
	}
	poll := b.SetupPollInterval
	if poll <= 0 {
		poll = 150 * time.Millisecond
	}
	if err := isolated.EnsureSession(context.Background(), runner, podman, container, podmanEnv, timeout, poll, b.Now); err != nil {
		return nil, err
	}
	spec, err := isolated.PrepareExec(isolated.ExecOptions{
		Env:         snap,
		Container:   container,
		Snapshot:    snapshot,
		SessionEnv:  env,
		WorkDirHost: workDir,
		HostRoot:    b.HostRoot,
		Podman:      podman,
	})
	if err != nil {
		return nil, err
	}
	if len(spec.Argv) == 0 {
		return nil, errors.New("isolated exec produced empty argv")
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Env = spec.ProcessEnv
	cmd.Dir = workDir
	return cmd, nil
}

// CleanupSession terminates processes in a sandbox container that were
// tagged with the server-generated per-session token. The local podman exec
// client exiting does not close the container-side exec PTY, so the shell
// would otherwise survive a terminal being closed or killed.
func (b DistroboxBackend) CleanupSession(container, sessionID string, env []string) error {
	if err := protocol.ValidateContainerName(container); err != nil {
		return err
	}
	if !isolated.ValidSessionID(sessionID) {
		return errors.New("invalid session id")
	}
	if b.SnapEnv == nil {
		return nil
	}
	snapshotPath, err := b.SnapEnv.ContainerProfilePath(container)
	if err != nil {
		return nil
	}
	if _, err := os.Stat(snapshotPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	snapshot, err := profile.LoadSnapshot(snapshotPath, container, b.SnapEnv.RealHome)
	if err != nil {
		return fmt.Errorf("load snapshot for session cleanup: %w", err)
	}
	if !profile.IsSandboxProfile(snapshot.Profile) || snapshot.Sandbox == nil || snapshot.Runtime == nil {
		return nil
	}
	podman := b.PodmanBinary
	if podman == "" {
		podman = "podman"
	}
	script := fmt.Sprintf(`token='%s'
for p in /proc/[0-9]*; do
  [ -r "$p/environ" ] || continue
  if grep -qzx "TOOLBOX_SESSION_ID=$token" "$p/environ" 2>/dev/null; then
    pid=${p#/proc/}
    [ "$pid" = "$$" ] && continue
    kill -TERM "$pid" 2>/dev/null || true
  fi
done
sleep 0.3
for p in /proc/[0-9]*; do
  [ -r "$p/environ" ] || continue
  if grep -qzx "TOOLBOX_SESSION_ID=$token" "$p/environ" 2>/dev/null; then
    pid=${p#/proc/}
    [ "$pid" = "$$" ] && continue
    kill -KILL "$pid" 2>/dev/null || true
  fi
done
`, sessionID)
	podmanEnv := snapenv.BuildIsolatedPodmanEnv(env, *b.SnapEnv)
	timeout := b.SetupTimeout
	if timeout <= 0 || timeout > 10*time.Second {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	res, err := b.runner().Run(ctx, []string{
		podman, "exec", "--user", snapshot.Runtime.User,
		container, "/bin/sh", "-c", script,
	}, podmanEnv)
	if err != nil {
		return fmt.Errorf("cleanup session in %q: %w", container, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("cleanup session in %q: podman exit %d: %s", container, res.ExitCode, commandOutput(res))
	}
	return nil
}

func (b DistroboxBackend) sessionWorkDir(env []string) (string, error) {
	dir := b.WorkDir
	if dir == "" {
		for _, entry := range env {
			if key, value, ok := strings.Cut(entry, "="); ok && key == "HOME" && value != "" {
				dir = value
			}
		}
	}
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) || strings.ContainsAny(dir, "\x00\r\n") {
		return "", fmt.Errorf("invalid session working directory %q", dir)
	}
	return filepath.Clean(dir), nil
}

type inspectContainerJSON struct {
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	Labels map[string]string `json:"Labels"`
}

func (b DistroboxBackend) inspectLabels(ctx context.Context, runner CommandRunner, podman, container string, env []string) (map[string]string, error) {
	res, err := runner.Run(ctx, []string{
		podman, "inspect", "--type", "container", "--format", "json", container,
	}, env)
	if err != nil {
		return nil, fmt.Errorf("inspect container %q: %w", container, err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("inspect container %q: podman exit %d: %s", container, res.ExitCode, commandOutput(res))
	}
	var items []inspectContainerJSON
	if err := json.Unmarshal([]byte(res.Stdout), &items); err != nil {
		return nil, fmt.Errorf("parse inspect output for container %q: %w", container, err)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("inspect container %q returned no data", container)
	}
	if items[0].Config.Labels != nil {
		return items[0].Config.Labels, nil
	}
	if items[0].Labels != nil {
		return items[0].Labels, nil
	}
	return map[string]string{}, nil
}

func classifyProfileLabels(labels map[string]string) (string, error) {
	kind := labels[snapenv.LabelProfile]
	switch kind {
	case "", profile.ProfileClassic:
		return profile.ProfileClassic, nil
	case profile.ProfileDefault, profile.ProfileStrict, profile.ProfileIsolated:
		return kind, nil
	default:
		return "", fmt.Errorf("unknown %s label %q", snapenv.LabelProfile, kind)
	}
}

func (b DistroboxBackend) loadProfileConfig() (profile.Profile, error) {
	path := b.profilePath()
	if path == "" {
		return profile.Default(), nil
	}
	return profile.Load(path, b.realHome())
}

func (b DistroboxBackend) ensureContainer(container string, env []string) (string, error) {
	autoCreateMu.Lock()
	defer autoCreateMu.Unlock()

	if b.LockPath != "" {
		lock, err := acquireFileLock(b.LockPath)
		if err != nil {
			return "", fmt.Errorf("lock toolbox container creation: %w", err)
		}
		defer lock.Close()
	}
	// The per-container lock stays held across the existence check,
	// reconcile rm -f and recreate/create so the proxy scanner and monitor
	// never treat the briefly absent container as removed. It is separate
	// from the broader process-global creation lock.
	if b.SnapEnv != nil {
		lockPath, err := b.SnapEnv.ContainerLockPath(container)
		if err != nil {
			return "", fmt.Errorf("lock toolbox container %q: %w", container, err)
		}
		lock, err := containerlock.Acquire(lockPath)
		if err != nil {
			return "", fmt.Errorf("lock toolbox container %q: %w", container, err)
		}
		defer func() { _ = lock.Close() }()
	}

	podman := b.PodmanBinary
	if podman == "" {
		podman = "podman"
	}
	distrobox := b.Binary
	if distrobox == "" {
		distrobox = "distrobox"
	}
	image := b.Image
	if image == "" {
		image = DefaultToolboxImage
	}
	runner := b.runner()
	timeout := b.CreateTimeout
	if timeout <= 0 {
		timeout = defaultCreateTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	res, err := runner.Run(ctx, []string{podman, "container", "exists", container}, env)
	if err != nil {
		return "", fmt.Errorf("check container %q: %w", container, err)
	}
	switch res.ExitCode {
	case 0:
		labels, err := b.inspectLabels(ctx, runner, podman, container, env)
		if err != nil {
			return "", err
		}
		kind, err := classifyProfileLabels(labels)
		if err != nil {
			return "", err
		}
		if kind == profile.ProfileDefault || kind == profile.ProfileStrict {
			if err := b.reconcileExistingContainer(ctx, runner, podman, container, kind, env); err != nil {
				return "", err
			}
		}
		return kind, nil
	case 1:
		// Missing; clean any stale proxy state before the offline create path.
		if b.ProxyManager != nil {
			b.ProxyManager.Remove(container)
		}
	default:
		return "", fmt.Errorf("check container %q: podman exit %d: %s", container, res.ExitCode, commandOutput(res))
	}

	// Ask the short-lived socket-activated seed-import user service to make
	// the fixed offline image available. The service checks container/image
	// existence first (skipping without touching the seed), copies and
	// verifies the seed payload outside the content mount, and uses its own
	// per-user flock; this whole path is under the auto-create lock above.
	if b.SeedImporter != nil && image == DefaultToolboxImage {
		if err := b.SeedImporter.Ensure(ctx, image, container); err != nil {
			return "", fmt.Errorf("prepare offline toolbox image %q: %w", image, err)
		}
	}

	// Distrobox create would pull a missing image. Check local storage first
	// so a missing preseeded image fails offline without any network attempt.
	res, err = runner.Run(ctx, []string{podman, "image", "exists", image}, env)
	if err != nil {
		return "", fmt.Errorf("check toolbox image %q: %w", image, err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("offline toolbox image %q is not present in local storage (podman image exists exit %d); refusing to pull: %s", image, res.ExitCode, commandOutput(res))
	}

	cfg, err := b.loadProfileConfig()
	if err != nil {
		return "", fmt.Errorf("load toolbox profile config: %w", err)
	}
	switch cfg.DefaultProfile {
	case profile.ProfileDefault, profile.ProfileStrict:
		if b.SnapEnv == nil {
			return "", errors.New("sandbox profile requires snap environment paths")
		}
		canonical, err := cfg.Canonicalize(b.realHome())
		if err != nil {
			return "", fmt.Errorf("resolve %s profile: %w", cfg.DefaultProfile, err)
		}
		sandbox, err := canonical.SandboxFor(cfg.DefaultProfile)
		if err != nil {
			return "", err
		}
		creator := &isolated.Creator{
			Env:               *b.SnapEnv,
			Podman:            podman,
			BaseEnv:           env,
			Runner:            isolatedRunnerAdapter{r: runner},
			UID:               b.effectiveUID(),
			GID:               b.effectiveGID(),
			HostRoot:          b.HostRoot,
			RuntimeBase:       b.RuntimeBase,
			Timeout:           timeout,
			Logger:            b.logger().Printf,
			ContainerLockHeld: true,
		}
		if err := creator.CreateWithEffectiveProfile(ctx, isolated.CreateOptions{
			Container:  container,
			Image:      image,
			SessionEnv: env,
		}, cfg.DefaultProfile, sandbox); err != nil {
			return "", err
		}
		b.logger().Printf("auto-created %s-profile container %q from %q", cfg.DefaultProfile, container, image)
		return cfg.DefaultProfile, nil
	case profile.ProfileClassic:
		res, err := runner.Run(ctx, []string{
			distrobox, "create", "--name", container, "--image", image, "--yes",
		}, env)
		if err != nil {
			return "", fmt.Errorf("create container %q from %q: %w", container, image, err)
		}
		if res.ExitCode != 0 {
			return "", fmt.Errorf("create container %q from %q: distrobox exit %d: %s", container, image, res.ExitCode, commandOutput(res))
		}
		b.logger().Printf("auto-created container %q from %q", container, image)
		return profile.ProfileClassic, nil
	default:
		return "", fmt.Errorf("invalid default profile %q", cfg.DefaultProfile)
	}
}

func (b DistroboxBackend) reconcileExistingContainer(ctx context.Context, runner CommandRunner, podman, container, kind string, env []string) error {
	if b.SnapEnv == nil {
		return nil
	}
	snapEnv := *b.SnapEnv
	snapshotPath, err := snapEnv.ContainerProfilePath(container)
	if err != nil {
		return err
	}
	snapshot, err := profile.LoadSnapshot(snapshotPath, container, snapEnv.RealHome)
	if err != nil {
		// Leave missing/corrupt snapshots to isolatedCommand for a focused
		// error; legacy containers without snapshots are never recreated.
		return nil
	}
	if snapshot.Legacy || snapshot.ConfigHash == "" {
		return nil
	}
	cfg, err := b.loadProfileConfig()
	if err != nil {
		return fmt.Errorf("load toolbox profile config: %w", err)
	}
	desired, err := cfg.SandboxFor(snapshot.Profile)
	if err != nil {
		return err
	}
	plan, err := isolated.PlanReconcile(snapshot, snapshot.Profile, desired, snapEnv.RealHome)
	if err != nil {
		return fmt.Errorf("plan reconcile container %q: %w", container, err)
	}
	if plan.Action != isolated.ReconcileRecreate {
		return nil
	}
	image := snapshot.Image
	if image == "" {
		image = b.Image
	}
	if image == "" {
		image = DefaultToolboxImage
	}
	// Verify the image is present before removing the existing container so
	// a missing image can never destroy a working container.
	res, err := runner.Run(ctx, []string{podman, "image", "exists", image}, env)
	if err != nil {
		return fmt.Errorf("check toolbox image %q: %w", image, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("offline toolbox image %q is not present in local storage; cannot recreate container %q: %s", image, container, commandOutput(res))
	}
	if b.ProxyManager != nil {
		b.ProxyManager.Stop(container)
	}
	res, err = runner.Run(ctx, []string{podman, "rm", "-f", container}, env)
	if err != nil {
		return fmt.Errorf("remove container %q for reconcile: %w", container, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("remove container %q for reconcile: podman exit %d: %s", container, res.ExitCode, commandOutput(res))
	}
	creator := &isolated.Creator{
		Env:               snapEnv,
		Podman:            podman,
		BaseEnv:           env,
		Runner:            isolatedRunnerAdapter{r: runner},
		UID:               b.effectiveUID(),
		GID:               b.effectiveGID(),
		HostRoot:          b.HostRoot,
		RuntimeBase:       b.RuntimeBase,
		Timeout:           b.CreateTimeout,
		Logger:            b.logger().Printf,
		ContainerLockHeld: true,
	}
	if err := creator.CreateWithEffectiveProfile(ctx, isolated.CreateOptions{
		Container:  container,
		Image:      image,
		SessionEnv: env,
	}, snapshot.Profile, plan.Sandbox); err != nil {
		return fmt.Errorf("recreate container %q: %w", container, err)
	}
	b.logger().Printf("recreated %s-profile container %q to apply share/config changes (private home preserved; container rootfs and installed packages reset)", snapshot.Profile, container)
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

type fileLock struct {
	f *os.File
}

func (l *fileLock) Close() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}

func acquireFileLock(path string) (*fileLock, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &fileLock{f: f}, nil
}

// ExecBackend runs a fixed argv. It is intended for local tests and for a
// server-side test backend (for example /bin/sh -i); it never uses a shell
// unless the configured argv does so.
type ExecBackend struct {
	// Argv is the exact command line; Argv[0] is the executable.
	Argv []string
}

// Command implements Backend.
func (b ExecBackend) Command(container string) (*exec.Cmd, error) {
	if len(b.Argv) == 0 || b.Argv[0] == "" {
		return nil, errors.New("exec backend: empty argv")
	}
	return exec.Command(b.Argv[0], b.Argv[1:]...), nil
}

// NewExecBackend parses a simple whitespace-separated command line for the
// server-side test backend flag. It intentionally does not implement shell
// quoting; callers that need arguments with spaces should use the Go API.
func NewExecBackend(commandLine string) (ExecBackend, error) {
	fields := strings.Fields(commandLine)
	if len(fields) == 0 {
		return ExecBackend{}, errors.New("exec backend: empty command")
	}
	return ExecBackend{Argv: fields}, nil
}

// String describes the backend for diagnostics.
func (b ExecBackend) String() string {
	return fmt.Sprintf("exec %q", b.Argv)
}
