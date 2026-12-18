package isolated

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/snapenv"
)

var (
	termValueRe    = regexp.MustCompile(`^[A-Za-z0-9._+:@/-]+$`)
	localeValueRe  = regexp.MustCompile(`^[A-Za-z0-9._@+-]+$`)
	localeKeyRe    = regexp.MustCompile(`^LC_[A-Za-z0-9_]+$`)
	sessionValueRe = regexp.MustCompile(`^[A-Za-z0-9._:+-]+$`)
	sessionIDRe    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	vteVersionRe   = regexp.MustCompile(`^[0-9]{1,10}$`)
)

// ValidSessionID reports whether id is a server-generated per-session token.
func ValidSessionID(id string) bool {
	return sessionIDRe.MatchString(id)
}

func validTermValue(v string) bool {
	return v != "" && len(v) <= 128 && termValueRe.MatchString(v)
}

func validLocaleValue(v string) bool {
	return len(v) <= 256 && localeValueRe.MatchString(v)
}

// ContainerWorkDir maps a validated host working directory into the
// container: the container home for the private home (or unmapped paths) and
// the corresponding shared target for a validated share/extra volume.
func ContainerWorkDir(hostDir string, snap profile.Snapshot, e snapenv.Env, container string) (string, error) {
	if !profile.IsSandboxProfile(snap.Profile) || snap.Sandbox == nil || snap.Runtime == nil {
		return "", errors.New("not a sandbox profile snapshot")
	}
	home := snap.Runtime.UserHome
	if home == "" {
		return "", errors.New("snapshot has no container home")
	}
	if hostDir == "" {
		return home, nil
	}
	if !filepath.IsAbs(hostDir) || strings.ContainsAny(hostDir, "\x00\r\n") {
		return "", fmt.Errorf("invalid working directory %q", hostDir)
	}
	hostDir = filepath.Clean(hostDir)
	realHome := filepath.Clean(e.RealHome)
	rel, err := filepath.Rel(realHome, hostDir)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
		if rel == "." {
			return home, nil
		}
		if snap.Sandbox.Home.Mode == profile.HomeModeHost {
			return filepath.Join(home, rel), nil
		}
		// Private home: unmapped host paths never leak into the container.
	}
	resolvedShares, err := profile.ResolveShares(e.RealHome, snap.Sandbox.Home.Shares)
	if err != nil {
		return "", err
	}
	bestTarget := ""
	bestLen := -1
	for _, v := range resolvedShares {
		src := filepath.Clean(v.Source)
		r, err := filepath.Rel(src, hostDir)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
			continue
		}
		if len(src) > bestLen {
			bestLen = len(src)
			if r == "." {
				bestTarget = v.Target
			} else {
				bestTarget = filepath.Join(v.Target, r)
			}
		}
	}
	if bestTarget != "" {
		return bestTarget, nil
	}
	return home, nil
}

// BuildExecEnv builds the strict container environment allowlist for an
// isolated exec session. Feature variables are rewritten to the container
// paths created by the profile; host secrets, D-Bus, SSH agent, systemd
// manager variables and arbitrary host env are never copied.
func BuildExecEnv(snap profile.Snapshot, sessionEnv []string, xauthAvailable bool) ([]string, error) {
	if !profile.IsSandboxProfile(snap.Profile) || snap.Sandbox == nil || snap.Runtime == nil {
		return nil, errors.New("exec environment requires a sandbox profile snapshot")
	}
	rt := snap.Runtime
	uid := rt.UID
	if uid < 0 {
		return nil, fmt.Errorf("invalid runtime uid %d", uid)
	}
	input := EnvMap(sessionEnv)
	out := map[string]string{
		"HOME":                     rt.UserHome,
		"USER":                     rt.User,
		"LOGNAME":                  rt.User,
		"container":                "podman",
		"CONTAINER_ID":             snap.Container,
		"TERMINFO_DIRS":            "/usr/share/terminfo",
		"GSETTINGS_BACKEND":        "keyfile",
		"DEBIAN_FRONTEND":          "noninteractive",
		"APT_LISTCHANGES_FRONTEND": "none",
		"PATH":                     "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"XDG_RUNTIME_DIR":          fmt.Sprintf("/run/user/%d", uid),
		"XDG_CONFIG_HOME":          rt.UserHome + "/.config",
		"XDG_DATA_HOME":            rt.UserHome + "/.local/share",
		"XDG_CACHE_HOME":           rt.UserHome + "/.cache",
		"XDG_STATE_HOME":           rt.UserHome + "/.local/state",
	}
	if v, ok := input["TERM"]; ok && validTermValue(v) {
		out["TERM"] = v
	}
	if v, ok := input["COLORTERM"]; ok && validTermValue(v) {
		out["COLORTERM"] = v
	}
	if v, ok := input["VTE_VERSION"]; ok && vteVersionRe.MatchString(v) {
		out["VTE_VERSION"] = v
	}
	// Server-generated only (not in the client protocol allowlist): tags
	// this container shell session so toolboxd can terminate its container
	// processes when the terminal client disconnects.
	if v, ok := input["TOOLBOX_SESSION_ID"]; ok && ValidSessionID(v) {
		out["TOOLBOX_SESSION_ID"] = v
	}
	if v, ok := input["LANG"]; ok && validLocaleValue(v) {
		out["LANG"] = v
	}
	for k, v := range input {
		if localeKeyRe.MatchString(k) && validLocaleValue(v) {
			out[k] = v
		}
	}
	for _, k := range []string{"XDG_SESSION_TYPE", "XDG_CURRENT_DESKTOP", "XDG_SESSION_DESKTOP"} {
		if v, ok := input[k]; ok && len(v) <= 256 && sessionValueRe.MatchString(v) {
			out[k] = v
		}
	}
	if snap.Sandbox.Display.Wayland && rt.WaylandDisplay != "" {
		if !waylandRe.MatchString(rt.WaylandDisplay) || strings.Contains(rt.WaylandDisplay, "/") || strings.Contains(rt.WaylandDisplay, "..") {
			return nil, fmt.Errorf("invalid snapshot wayland display %q", rt.WaylandDisplay)
		}
		out["WAYLAND_DISPLAY"] = fmt.Sprintf("/run/user/%d/%s", uid, rt.WaylandDisplay)
	}
	if snap.Sandbox.Display.X11 && rt.X11Display != "" {
		hostDisplay := input["DISPLAY"]
		useX11 := false
		if hostDisplay == "" {
			useX11 = true
		} else if _, display, ok := parseX11Display(hostDisplay); ok && display == rt.X11Display {
			useX11 = true
		}
		if useX11 {
			out["DISPLAY"] = rt.X11Display
			if xauthAvailable {
				out["XAUTHORITY"] = fmt.Sprintf("/run/user/%d/Xauthority", uid)
			}
		}
	}
	if snap.Sandbox.Audio.PipeWire && rt.PipeWire {
		out["PIPEWIRE_RUNTIME_DIR"] = fmt.Sprintf("/run/user/%d", uid)
	}
	if snap.Sandbox.Audio.Pulse && rt.Pulse {
		out["PULSE_SERVER"] = fmt.Sprintf("unix:/run/user/%d/pulse/native", uid)
	}
	if snap.Sandbox.DBus.Mode == profile.DBusModeProxy {
		out["DBUS_SESSION_BUS_ADDRESS"] = snapenv.DBusContainerBusAddress(uid)
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+out[k])
	}
	return env, nil
}

// ExecOptions are the inputs for one direct podman exec session.
type ExecOptions struct {
	Env            snapenv.Env
	Container      string
	Snapshot       profile.Snapshot
	SessionEnv     []string
	WorkDirHost    string
	HostRoot       string // "/" in production; fake root in tests
	Podman         string
	RuntimeHostDir string // override for tests; defaults to Env.ContainerRuntimePath
}

// ExecSpec is the resolved direct podman exec invocation.
type ExecSpec struct {
	Argv           []string
	ProcessEnv     []string
	ContainerEnv   []string
	WorkDir        string
	RuntimeHostDir string
}

// PrepareExec resolves the workdir, strict container environment, private
// X authority copy and direct podman exec argv.
func PrepareExec(opts ExecOptions) (ExecSpec, error) {
	if err := protocol.ValidateContainerName(opts.Container); err != nil {
		return ExecSpec{}, err
	}
	if err := opts.Env.Validate(); err != nil {
		return ExecSpec{}, err
	}
	snap := opts.Snapshot
	if err := snap.Validate(opts.Container, opts.Env.RealHome); err != nil {
		return ExecSpec{}, err
	}
	if !profile.IsSandboxProfile(snap.Profile) || snap.Sandbox == nil || snap.Runtime == nil {
		return ExecSpec{}, errors.New("direct exec requires a sandbox profile snapshot")
	}
	sessionEnv := opts.SessionEnv
	if len(sessionEnv) == 0 {
		sessionEnv = nil
	}
	workDir, err := ContainerWorkDir(opts.WorkDirHost, snap, opts.Env, opts.Container)
	if err != nil {
		return ExecSpec{}, err
	}
	runtimeHostDir := opts.RuntimeHostDir
	if runtimeHostDir == "" {
		runtimeHostDir, err = opts.Env.ContainerRuntimePath(opts.Container)
		if err != nil {
			return ExecSpec{}, err
		}
	}
	hostRoot := opts.HostRoot
	if hostRoot == "" {
		hostRoot = "/"
	}
	xauthAvailable := false
	// Refresh the private xauth copy only when X11 is enabled, bound, and the
	// session display matches the bound socket.
	if snap.Sandbox.Display.X11 && snap.Runtime.X11Display != "" {
		input := EnvMap(sessionEnv)
		hostDisplay := input["DISPLAY"]
		match := hostDisplay == ""
		if !match {
			if _, display, ok := parseX11Display(hostDisplay); ok && display == snap.Runtime.X11Display {
				match = true
			}
		}
		if match {
			host := NewHost(hostRoot, snap.Runtime.UID, opts.Env.RealHome, sessionEnv)
			if err := ensureRuntimeDir(runtimeHostDir); err != nil {
				return ExecSpec{}, err
			}
			xauthAvailable, err = CopyXAuth(host, runtimeHostDir)
			if err != nil {
				return ExecSpec{}, fmt.Errorf("copy X authority: %w", err)
			}
		}
	}
	containerEnv, err := BuildExecEnv(snap, sessionEnv, xauthAvailable)
	if err != nil {
		return ExecSpec{}, err
	}
	podman := opts.Podman
	if podman == "" {
		podman = opts.Env.PodmanWrapperPath()
	}
	argv := []string{
		podman, "exec",
		"--interactive",
		"--tty",
		"--user", snap.Runtime.User,
		"--workdir", workDir,
	}
	for _, entry := range containerEnv {
		argv = append(argv, "--env="+entry)
	}
	argv = append(argv, "--env=PWD="+workDir)
	argv = append(argv, opts.Container, "/bin/sh", "-c", `exec "$(getent passwd "$(id -un)" | cut -f 7 -d :)" -l`)
	processEnv := snapenv.BuildIsolatedPodmanEnv(sessionEnv, opts.Env)
	return ExecSpec{
		Argv:           argv,
		ProcessEnv:     processEnv,
		ContainerEnv:   containerEnv,
		WorkDir:        workDir,
		RuntimeHostDir: runtimeHostDir,
	}, nil
}

func ensureRuntimeDir(dir string) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("invalid runtime directory %q", dir)
	}
	return os.MkdirAll(dir, 0o700)
}

// Isolated labels used by the server backend for routing.
func SnapshotProfileName(snap profile.Snapshot) string {
	return snap.Profile
}

// EnsureSession makes sure the isolated container is running and its
// distrobox-init setup completed (container_setup_done) without an Error:.
func EnsureSession(ctx context.Context, runner Runner, podman, container string, env []string, timeout, poll time.Duration, now func() time.Time) error {
	if runner == nil {
		runner = ExecRunner{}
	}
	if timeout <= 0 {
		timeout = defaultCreateTimeout
	}
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}
	if now == nil {
		now = time.Now
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	status, err := inspectStatus(ctx, runner, podman, container, env)
	if err != nil {
		return err
	}
	initiallyRunning := status == "running"
	since := ""
	if !initiallyRunning {
		since = now().UTC().Format(time.RFC3339Nano)
		res, err := runner.Run(ctx, []string{podman, "start", container}, env)
		if err != nil {
			return fmt.Errorf("start container %q: %w", container, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("start container %q: podman exit %d: %s", container, res.ExitCode, commandOutput(res))
		}
	}
	first := true
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("wait for container %q setup: %w", container, err)
		}
		if !first {
			status, err := inspectStatus(ctx, runner, podman, container, env)
			if err != nil {
				return err
			}
			if status != "running" {
				logsRes, _ := runner.Run(ctx, []string{podman, "logs", container}, env)
				detail := strings.TrimSpace(logsRes.Stderr + " " + logsRes.Stdout)
				if detail == "" {
					detail = "(no logs)"
				}
				return fmt.Errorf("container %q stopped during setup (status=%s): %s", container, status, detail)
			}
		}
		first = false
		logsArgv := []string{podman, "logs"}
		if since != "" {
			logsArgv = append(logsArgv, "--since", since)
		}
		logsArgv = append(logsArgv, container)
		res, err := runner.Run(ctx, logsArgv, env)
		if err != nil {
			return fmt.Errorf("read logs for container %q: %w", container, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("read logs for container %q: podman exit %d: %s", container, res.ExitCode, commandOutput(res))
		}
		done, scanErr := scanSetupLogs(res.Stdout + "\n" + res.Stderr)
		if scanErr != nil {
			return scanErr
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for container %q setup: %w", container, ctx.Err())
		case <-time.After(poll):
		}
	}
}

func inspectStatus(ctx context.Context, runner Runner, podman, container string, env []string) (string, error) {
	res, err := runner.Run(ctx, []string{
		podman, "inspect", "--type", "container", "--format", "{{.State.Status}}", container,
	}, env)
	if err != nil {
		return "", fmt.Errorf("inspect container %q: %w", container, err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("inspect container %q: podman exit %d: %s", container, res.ExitCode, commandOutput(res))
	}
	return strings.ToLower(strings.TrimSpace(res.Stdout)), nil
}

func scanSetupLogs(text string) (bool, error) {
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "Error:") {
			return false, fmt.Errorf("container setup error: %s", line)
		}
		if strings.HasPrefix(line, "container_setup_done") {
			return true, nil
		}
	}
	return false, nil
}
