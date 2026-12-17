// Package wrapper implements the distrobox-wrapper CLI interception logic
// for the versioned isolated/classic toolbox profiles.
package wrapper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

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

// ExtractProfile removes --profile isolated|classic from create args and
// returns the explicit profile (empty when not supplied).
func ExtractProfile(args []string) (string, []string, error) {
	explicit := ""
	remaining := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--profile" {
			if i+1 >= len(args) {
				return "", nil, errors.New("--profile requires a value (isolated or classic)")
			}
			value := args[i+1]
			if explicit != "" {
				return "", nil, errors.New("--profile specified more than once")
			}
			if value != profile.ProfileIsolated && value != profile.ProfileClassic {
				return "", nil, fmt.Errorf("invalid --profile %q (want isolated or classic)", value)
			}
			explicit = value
			i++
			continue
		}
		if strings.HasPrefix(arg, "--profile=") {
			value := strings.TrimPrefix(arg, "--profile=")
			if explicit != "" {
				return "", nil, errors.New("--profile specified more than once")
			}
			if value != profile.ProfileIsolated && value != profile.ProfileClassic {
				return "", nil, fmt.Errorf("invalid --profile %q (want isolated or classic)", value)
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
	Name  string
	Image string
	Yes   bool
	Pull  bool
}

func unsupportedFlag(arg string) error {
	return fmt.Errorf("distrobox create flag %q is not supported with the isolated profile; use --profile classic for full upstream Distrobox options", arg)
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
	Isolated *IsolatedCreateRequest
	Classic  []string // arguments after "create" for the upstream binary
}

// PlanCreate applies --profile/default_profile selection and validates the
// create arguments for the chosen profile.
func PlanCreate(args []string, cfg profile.Profile) (CreatePlan, error) {
	explicit, remaining, err := ExtractProfile(args)
	if err != nil {
		return CreatePlan{}, err
	}
	kind := cfg.DefaultProfile
	if explicit != "" {
		kind = explicit
	}
	switch kind {
	case profile.ProfileIsolated:
		req, err := ParseIsolatedCreateArgs(remaining)
		if err != nil {
			return CreatePlan{}, err
		}
		return CreatePlan{Profile: profile.ProfileIsolated, Isolated: &req}, nil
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
		return fmt.Errorf("resolve isolated profile: %w", err)
	}
	creator := &isolated.Creator{
		Env:     env,
		Podman:  podman,
		BaseEnv: baseEnv,
		Runner:  runner,
		UID:     os.Getuid(),
		GID:     os.Getgid(),
	}
	if err := creator.CreateWithProfile(ctx, isolated.CreateOptions{
		Container:  req.Name,
		Image:      req.Image,
		SessionEnv: baseEnv,
	}, canonical.Isolated); err != nil {
		return err
	}
	fmt.Printf("Distrobox '%s' successfully created (isolated profile).\nTo enter, run:\n\ndistrobox enter %s\n\n", req.Name, req.Name)
	return nil
}
