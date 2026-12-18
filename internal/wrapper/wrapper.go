// Package wrapper implements the distrobox-wrapper CLI interception logic
// for the versioned isolated/classic toolbox profiles.
package wrapper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/canonical/distrobox-snap/internal/containerlock"
	"github.com/canonical/distrobox-snap/internal/isolated"
	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/snapenv"
)

const (
	// DefaultCreateImage matches the seeded offline toolbox image.
	DefaultCreateImage = snapenv.DefaultToolboxImage
	// DefaultCreateName mirrors the upstream distrobox.conf default.
	DefaultCreateName = "my-distrobox"
)

// ExtractProfile removes --profile default|strict|classic (and the legacy
// "isolated" alias for strict) from create args and returns the canonical
// explicit profile (empty when not supplied).
func ExtractProfile(args []string) (string, []string, error) {
	explicit := ""
	remaining := make([]string, 0, len(args))
	parseValue := func(value string) (string, error) {
		switch value {
		case profile.ProfileDefault, profile.ProfileStrict, profile.ProfileClassic:
			return value, nil
		case profile.ProfileIsolated:
			return profile.ProfileStrict, nil
		default:
			return "", fmt.Errorf("invalid --profile %q (want default, strict or classic)", value)
		}
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--profile" {
			if i+1 >= len(args) {
				return "", nil, errors.New("--profile requires a value (default, strict or classic)")
			}
			value, err := parseValue(args[i+1])
			if err != nil {
				return "", nil, err
			}
			if explicit != "" {
				return "", nil, errors.New("--profile specified more than once")
			}
			explicit = value
			i++
			continue
		}
		if strings.HasPrefix(arg, "--profile=") {
			value, err := parseValue(strings.TrimPrefix(arg, "--profile="))
			if err != nil {
				return "", nil, err
			}
			if explicit != "" {
				return "", nil, errors.New("--profile specified more than once")
			}
			explicit = value
			continue
		}
		remaining = append(remaining, arg)
	}
	return explicit, remaining, nil
}

// IsolatedCreateRequest is the parsed subset of distrobox create supported
// by the isolated profile.
type IsolatedCreateRequest struct {
	Name    string
	Image   string
	Yes     bool
	Pull    bool
	Profile string // effective non-classic profile: default or strict
}

func unsupportedFlag(arg string) error {
	return fmt.Errorf("distrobox create flag %q is not supported with the default/strict profiles; use --profile classic for full upstream Distrobox options", arg)
}

func splitFlagValue(args []string, i int, flag string) (string, int, error) {
	if i+1 >= len(args) {
		return "", i, fmt.Errorf("%s requires a value", flag)
	}
	return args[i+1], i + 1, nil
}

// ParseIsolatedCreateArgs parses the create flags accepted by the isolated
// profile. Unknown or upstream-only flags are rejected with guidance to use
// the classic profile.
func ParseIsolatedCreateArgs(args []string) (IsolatedCreateRequest, error) {
	req := IsolatedCreateRequest{Name: DefaultCreateName, Image: DefaultCreateImage}
	positionalSet := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--name" || arg == "-n":
			value, next, err := splitFlagValue(args, i, arg)
			if err != nil {
				return req, err
			}
			req.Name = value
			i = next
		case strings.HasPrefix(arg, "--name="):
			req.Name = strings.TrimPrefix(arg, "--name=")
		case arg == "--image" || arg == "-i":
			value, next, err := splitFlagValue(args, i, arg)
			if err != nil {
				return req, err
			}
			req.Image = value
			i = next
		case strings.HasPrefix(arg, "--image="):
			req.Image = strings.TrimPrefix(arg, "--image=")
		case arg == "--yes" || arg == "-Y":
			req.Yes = true
		case arg == "--pull" || arg == "-p":
			req.Pull = true
		case arg == "--no-entry":
			// Isolated containers never create host desktop entries.
		case arg == "--profile" || strings.HasPrefix(arg, "--profile="):
			return req, unsupportedFlag(arg)
		case strings.HasPrefix(arg, "-"):
			return req, unsupportedFlag(arg)
		default:
			if positionalSet {
				return req, fmt.Errorf("unexpected extra argument %q", arg)
			}
			req.Name = arg
			positionalSet = true
		}
	}
	if err := protocol.ValidateContainerName(req.Name); err != nil {
		return req, fmt.Errorf("invalid container name %q: %w", req.Name, err)
	}
	if req.Image == "" || strings.ContainsAny(req.Image, " \t\x00\r\n") || strings.HasPrefix(req.Image, "-") {
		return req, fmt.Errorf("invalid image reference %q", req.Image)
	}
	return req, nil
}

// CreatePlan is the resolved CLI interception plan for `distrobox create`.
type CreatePlan struct {
	Profile  string
	Help     bool
	Isolated *IsolatedCreateRequest
	Classic  []string // arguments after "create" for the upstream binary
}

func hasHelpFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == "--help" || arg == "-h" {
			return true
		}
	}
	return false
}

// CreateHelpText returns the supported `distrobox create` usage for the
// default/strict sandbox profiles.
func CreateHelpText() string {
	return `Usage: distrobox create [OPTIONS] [NAME]

Create a toolbox container using the configured sandbox profile.

Supported options with the default and strict profiles:
  -n, --name NAME       container name (default "my-distrobox")
  -i, --image IMAGE     container image (default "localhost/ubuntu-toolbox:26.04")
      --profile PROFILE default, strict, or classic (legacy "isolated" = strict)
  -Y, --yes             accept defaults (no prompts)
  -p, --pull            pull the image before creating
      --no-entry        do not create host desktop entries
  -h, --help            show this help

Full upstream Distrobox create options require --profile classic.
`
}

// PlanCreate applies --profile/default_profile selection and validates the
// create arguments for the chosen profile.
func PlanCreate(args []string, cfg profile.Profile) (CreatePlan, error) {
	explicit, remaining, err := ExtractProfile(args)
	if err != nil {
		return CreatePlan{}, err
	}
	kind := profile.NormalizeProfileName(cfg.DefaultProfile)
	if explicit != "" {
		kind = explicit
	}
	switch kind {
	case profile.ProfileDefault, profile.ProfileStrict:
		if hasHelpFlag(remaining) {
			return CreatePlan{Profile: kind, Help: true}, nil
		}
		req, err := ParseIsolatedCreateArgs(remaining)
		if err != nil {
			return CreatePlan{}, err
		}
		req.Profile = kind
		return CreatePlan{Profile: kind, Isolated: &req}, nil
	case profile.ProfileClassic:
		classic, err := ClassicCreateArgs(remaining)
		if err != nil {
			return CreatePlan{}, err
		}
		return CreatePlan{Profile: profile.ProfileClassic, Classic: classic}, nil
	default:
		return CreatePlan{}, fmt.Errorf("invalid default profile %q", kind)
	}
}

// ClassicCreateArgs injects profile labels into the upstream distrobox create
// argument list while leaving the upstream path unchanged.
func ClassicCreateArgs(args []string) ([]string, error) {
	labelArgs, err := snapenv.LabelArgsForProfile(profile.ProfileClassic)
	if err != nil {
		return nil, err
	}
	parts := make([]string, 0, len(labelArgs))
	for i := 0; i+1 < len(labelArgs); i += 2 {
		parts = append(parts, labelArgs[i], labelArgs[i+1])
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, "--additional-flags", strings.Join(parts, " "))
	out = append(out, args...)
	return out, nil
}

// RunIsolatedCreate executes the shared isolated creator for CLI create,
// checking container/image state and pulling the image when missing or when
// --pull was requested.
func RunIsolatedCreate(ctx context.Context, env snapenv.Env, baseEnv []string, req IsolatedCreateRequest, runner isolated.Runner) error {
	if runner == nil {
		runner = isolated.ExecRunner{}
	}
	if err := protocol.ValidateContainerName(req.Name); err != nil {
		return fmt.Errorf("invalid container name %q: %w", req.Name, err)
	}
	lockPath, err := env.ContainerLockPath(req.Name)
	if err != nil {
		return fmt.Errorf("lock container %q: %w", req.Name, err)
	}
	lock, err := containerlock.Acquire(lockPath)
	if err != nil {
		return fmt.Errorf("lock container %q: %w", req.Name, err)
	}
	defer func() { _ = lock.Close() }()
	podman := env.PodmanWrapperPath()
	podmanEnv := snapenv.BuildIsolatedPodmanEnv(baseEnv, env)
	check := func(argv ...string) (isolated.RunResult, error) {
		return runner.Run(ctx, append([]string{podman}, argv...), podmanEnv)
	}
	res, err := check("container", "exists", req.Name)
	if err != nil {
		return fmt.Errorf("check container %q: %w", req.Name, err)
	}
	switch res.ExitCode {
	case 0:
		return fmt.Errorf("container named %q already exists", req.Name)
	case 1:
	default:
		return fmt.Errorf("check container %q: podman exit %d", req.Name, res.ExitCode)
	}
	imageRes, err := check("image", "exists", req.Image)
	if err != nil {
		return fmt.Errorf("check image %q: %w", req.Image, err)
	}
	if req.Pull || imageRes.ExitCode != 0 {
		pullRes, err := check("pull", req.Image)
		if err != nil {
			return fmt.Errorf("pull image %q: %w", req.Image, err)
		}
		if pullRes.ExitCode != 0 {
			return fmt.Errorf("pull image %q: podman exit %d", req.Image, pullRes.ExitCode)
		}
	}
	cfg, err := profile.Load(env.ProfileConfigPath(), env.RealHome)
	if err != nil {
		return fmt.Errorf("load toolbox profile config: %w", err)
	}
	canonical, err := cfg.Canonicalize(env.RealHome)
	if err != nil {
		return fmt.Errorf("resolve sandbox profile: %w", err)
	}
	kind := profile.NormalizeProfileName(req.Profile)
	if kind == "" {
		kind = profile.NormalizeProfileName(cfg.DefaultProfile)
	}
	if !profile.IsSandboxProfile(kind) {
		kind = profile.ProfileDefault
	}
	sandbox, err := canonical.SandboxFor(kind)
	if err != nil {
		return err
	}
	creator := &isolated.Creator{
		Env:               env,
		Podman:            podman,
		BaseEnv:           baseEnv,
		Runner:            runner,
		UID:               os.Getuid(),
		GID:               os.Getgid(),
		ContainerLockHeld: true,
	}
	if err := creator.CreateWithEffectiveProfile(ctx, isolated.CreateOptions{
		Container:  req.Name,
		Image:      req.Image,
		SessionEnv: baseEnv,
	}, kind, sandbox); err != nil {
		return err
	}
	fmt.Printf("Distrobox '%s' successfully created (%s profile).\nTo enter, run:\n\ndistrobox enter %s\n\n", req.Name, kind, req.Name)
	return nil
}

// EnterTarget extracts the container name from distrobox enter arguments
// without changing the arguments passed to the upstream binary. It handles
// --name/-n (space or = form) and the first positional container name.
func EnterTarget(args []string, defaultName string) (string, bool) {
	name := ""
	positional := ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == "--name" || arg == "-n":
			if i+1 >= len(args) {
				return "", false
			}
			name = args[i+1]
			i++
		case strings.HasPrefix(arg, "--name="):
			name = strings.TrimPrefix(arg, "--name=")
		case strings.HasPrefix(arg, "-n="):
			name = strings.TrimPrefix(arg, "-n=")
		case arg == "--additional-flags" || arg == "-a":
			if i+1 >= len(args) {
				return "", false
			}
			i++
		case strings.HasPrefix(arg, "--additional-flags=") || strings.HasPrefix(arg, "-a="):
		case strings.HasPrefix(arg, "-"):
			// Boolean enter flags (--exec, --dry-run, --clean-path, --yes,
			// --no-tty, --no-workdir, --verbose, ...). Unknown flags are left
			// for upstream to validate.
		default:
			if positional == "" {
				positional = arg
			}
		}
		if positional != "" && name != "" {
			break
		}
	}
	chosen := name
	if chosen == "" {
		chosen = positional
	}
	if chosen == "" {
		chosen = defaultName
	}
	if protocol.ValidateContainerName(chosen) != nil {
		return "", false
	}
	return chosen, true
}

// WaitForProxySocket waits until socketPath accepts Unix socket connections
// (meaning xdg-dbus-proxy has written its readiness byte and is listening).
func WaitForProxySocket(ctx context.Context, socketPath string, timeout, poll time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if poll <= 0 {
		poll = 50 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		conn, err := net.DialTimeout("unix", socketPath, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		lastErr = err
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out after %s waiting for isolated D-Bus proxy socket %s: %w", timeout, socketPath, lastErr)
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// WaitForDBusProxy waits briefly for the per-container proxy socket when an
// isolated container snapshot uses dbus.mode=proxy. It is a no-op for classic
// containers, missing snapshots, and dbus.mode=none. runtimeBase defaults to
// /run/user/<uid> derived from the current uid.
func WaitForDBusProxy(ctx context.Context, env snapenv.Env, container, runtimeBase string, timeout time.Duration) error {
	if err := protocol.ValidateContainerName(container); err != nil {
		return nil
	}
	snapPath, err := env.ContainerProfilePath(container)
	if err != nil {
		return nil
	}
	snap, err := profile.LoadSnapshot(snapPath, container, env.RealHome)
	if err != nil {
		// Classic containers have no snapshot; a corrupt snapshot is left for
		// upstream/toolboxd diagnostics rather than blocking CLI enter.
		return nil
	}
	if !profile.IsSandboxProfile(snap.Profile) || snap.Sandbox == nil ||
		snap.Sandbox.DBus.Mode != profile.DBusModeProxy {
		return nil
	}
	if runtimeBase == "" {
		runtimeBase = snapenv.HostRuntimeDir(os.Getuid())
	}
	socketPath, err := env.DBusProxySocketPathIn(runtimeBase, container)
	if err != nil {
		return err
	}
	return WaitForProxySocket(ctx, socketPath, timeout, 50*time.Millisecond)
}

type inspectContainerJSON struct {
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	Labels map[string]string `json:"Labels"`
}

// ReconcileForEnter applies share/config changes to an existing schema v2
// default/strict container before a CLI `distrobox enter`. Because Podman
// cannot change container mounts or --shm-size in place, changed
// configurations recreate the container from the same image while preserving
// the private home directory. Legacy v1 snapshots, unlabeled/classic
// containers, legacy isolated-labeled containers, and containers whose
// configuration hash is unchanged are never recreated.
func ReconcileForEnter(ctx context.Context, env snapenv.Env, baseEnv []string, container string, runner isolated.Runner) error {
	if err := protocol.ValidateContainerName(container); err != nil {
		return nil
	}
	if runner == nil {
		runner = isolated.ExecRunner{}
	}
	// Hold the per-container lock across snapshot inspection, rm -f and
	// recreate so the D-Bus proxy scanner cannot delete the proxy directory
	// or snapshot while the container is briefly absent.
	lockPath, err := env.ContainerLockPath(container)
	if err != nil {
		return fmt.Errorf("lock container %q: %w", container, err)
	}
	lock, err := containerlock.Acquire(lockPath)
	if err != nil {
		return fmt.Errorf("lock container %q: %w", container, err)
	}
	defer func() { _ = lock.Close() }()
	snapPath, err := env.ContainerProfilePath(container)
	if err != nil {
		return nil
	}
	snapshot, err := profile.LoadSnapshot(snapPath, container, env.RealHome)
	if err != nil {
		return nil
	}
	if snapshot.Legacy || snapshot.ConfigHash == "" {
		return nil
	}
	if snapshot.Profile != profile.ProfileDefault && snapshot.Profile != profile.ProfileStrict {
		return nil
	}
	podman := env.PodmanWrapperPath()
	podmanEnv := snapenv.BuildIsolatedPodmanEnv(baseEnv, env)
	res, err := runner.Run(ctx, []string{
		podman, "inspect", "--type", "container", "--format", "json", container,
	}, podmanEnv)
	if err != nil || res.ExitCode != 0 {
		return nil
	}
	var items []inspectContainerJSON
	if err := json.Unmarshal([]byte(res.Stdout), &items); err != nil || len(items) == 0 {
		return nil
	}
	labels := items[0].Config.Labels
	if labels == nil {
		labels = items[0].Labels
	}
	labelKind := labels[snapenv.LabelProfile]
	if labelKind != snapshot.Profile {
		return nil
	}
	cfg, err := profile.Load(env.ProfileConfigPath(), env.RealHome)
	if err != nil {
		return fmt.Errorf("load toolbox profile config: %w", err)
	}
	desired, err := cfg.SandboxFor(snapshot.Profile)
	if err != nil {
		return err
	}
	plan, err := isolated.PlanReconcile(snapshot, snapshot.Profile, desired, env.RealHome)
	if err != nil {
		return fmt.Errorf("plan reconcile container %q: %w", container, err)
	}
	if plan.Action != isolated.ReconcileRecreate {
		return nil
	}
	image := snapshot.Image
	if image == "" {
		return fmt.Errorf("container %q has no recorded image for reconcile", container)
	}
	res, err = runner.Run(ctx, []string{podman, "image", "exists", image}, podmanEnv)
	if err != nil {
		return fmt.Errorf("check toolbox image %q: %w", image, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("offline toolbox image %q is not present in local storage; cannot recreate container %q", image, container)
	}
	res, err = runner.Run(ctx, []string{podman, "rm", "-f", container}, podmanEnv)
	if err != nil {
		return fmt.Errorf("remove container %q for reconcile: %w", container, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("remove container %q for reconcile: podman exit %d", container, res.ExitCode)
	}
	creator := &isolated.Creator{
		Env:               env,
		Podman:            podman,
		BaseEnv:           baseEnv,
		Runner:            runner,
		UID:               os.Getuid(),
		GID:               os.Getgid(),
		ContainerLockHeld: true,
	}
	if err := creator.CreateWithEffectiveProfile(ctx, isolated.CreateOptions{
		Container:  container,
		Image:      image,
		SessionEnv: baseEnv,
	}, snapshot.Profile, plan.Sandbox); err != nil {
		return fmt.Errorf("recreate container %q: %w", container, err)
	}
	fmt.Fprintf(os.Stderr, "distrobox: recreated %s-profile container %q to apply share/config changes (private home preserved; container rootfs and installed packages reset)\n", snapshot.Profile, container)
	return nil
}
