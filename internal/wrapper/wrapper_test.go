package wrapper_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/canonical/distrobox-snap/internal/isolated"
	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/snapenv"
	"github.com/canonical/distrobox-snap/internal/wrapper"
)

func TestExtractProfile(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		want      string
		remaining []string
		wantErr   bool
	}{
		{"absent", []string{"--name", "box"}, "", []string{"--name", "box"}, false},
		{"space isolated", []string{"--profile", "isolated", "--name", "box"}, "isolated", []string{"--name", "box"}, false},
		{"equals classic", []string{"--name=box", "--profile=classic"}, "classic", []string{"--name=box"}, false},
		{"invalid", []string{"--profile", "other"}, "", nil, true},
		{"missing value", []string{"--profile"}, "", nil, true},
		{"duplicate", []string{"--profile=isolated", "--profile", "classic"}, "", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, remaining, err := wrapper.ExtractProfile(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ExtractProfile(%v) succeeded", tc.args)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want || !reflect.DeepEqual(remaining, tc.remaining) {
				t.Fatalf("ExtractProfile = (%q, %v), want (%q, %v)", got, remaining, tc.want, tc.remaining)
			}
		})
	}
}

func TestParseIsolatedCreateArgs(t *testing.T) {
	req, err := wrapper.ParseIsolatedCreateArgs([]string{"--name", "devbox", "--image=ubuntu:24.04", "--yes", "--pull", "--no-entry"})
	if err != nil {
		t.Fatal(err)
	}
	if req.Name != "devbox" || req.Image != "ubuntu:24.04" || !req.Yes || !req.Pull {
		t.Fatalf("parsed request = %+v", req)
	}
	req, err = wrapper.ParseIsolatedCreateArgs([]string{"--name=first", "positional"})
	if err != nil {
		t.Fatal(err)
	}
	if req.Name != "positional" {
		t.Fatalf("positional name = %q", req.Name)
	}
	req, err = wrapper.ParseIsolatedCreateArgs(nil)
	if err != nil {
		t.Fatal(err)
	}
	if req.Name != wrapper.DefaultCreateName || req.Image != wrapper.DefaultCreateImage {
		t.Fatalf("defaults = %+v", req)
	}
	for _, args := range [][]string{
		{"--name"},
		{"--image"},
		{"--name", "bad name"},
		{"--name", "ok", "--image", "-bad"},
		{"--additional-flags", "--env=X=1"},
		{"--volume", "/x:/y"},
		{"--home", "/x"},
		{"--init"},
		{"--nvidia"},
		{"--unshare-all"},
		{"--privileged"},
		{"--profile", "classic"},
		{"--name", "a", "extra", "too-many"},
	} {
		if _, err := wrapper.ParseIsolatedCreateArgs(args); err == nil {
			t.Errorf("ParseIsolatedCreateArgs(%v) succeeded, want unsupported-flag error", args)
		} else if strings.Contains(args[0], "--volume") && !strings.Contains(err.Error(), "classic") {
			t.Errorf("unsupported flag error does not guide to classic: %v", err)
		}
	}
}

func TestClassicCreateArgsInjectsLabels(t *testing.T) {
	args, err := wrapper.ClassicCreateArgs([]string{"--name", "box", "--image", "img:1", "--yes"})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) < 2 || args[0] != "--additional-flags" {
		t.Fatalf("classic args = %v", args)
	}
	flags := args[1]
	for _, want := range []string{
		"--label manager=distrobox",
		"--label distrobox.version=2",
		"--label distrobox.unshare_groups=0",
		"--label distrobox.snap.profile=classic",
		"--label distrobox.snap.profile.schema=1",
	} {
		if !strings.Contains(flags, want) {
			t.Errorf("classic additional flags %q missing %q", flags, want)
		}
	}
	if !reflect.DeepEqual(args[2:], []string{"--name", "box", "--image", "img:1", "--yes"}) {
		t.Fatalf("classic original args not preserved: %v", args[2:])
	}
}

func TestPlanCreateSelectsProfile(t *testing.T) {
	cfg := profile.Default()
	plan, err := wrapper.PlanCreate([]string{"--name", "box", "--image", "img:1", "--yes"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Profile != profile.ProfileIsolated || plan.Isolated == nil || plan.Isolated.Name != "box" {
		t.Fatalf("default plan = %+v", plan)
	}
	plan, err = wrapper.PlanCreate([]string{"--profile", "classic", "--name", "box", "--image", "img:1"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Profile != profile.ProfileClassic || plan.Isolated != nil || len(plan.Classic) == 0 {
		t.Fatalf("explicit classic plan = %+v", plan)
	}
	cfg.DefaultProfile = profile.ProfileClassic
	plan, err = wrapper.PlanCreate([]string{"--name", "box", "--image", "img:1"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Profile != profile.ProfileClassic {
		t.Fatalf("config classic plan = %+v", plan)
	}
	plan, err = wrapper.PlanCreate([]string{"--profile=isolated", "--name", "box", "--image", "img:1"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Profile != profile.ProfileIsolated {
		t.Fatalf("explicit isolated override plan = %+v", plan)
	}
	if _, err := wrapper.PlanCreate([]string{"--profile", "isolated", "--init", "--name", "box"}, cfg); err == nil {
		t.Fatal("PlanCreate accepted unsupported isolated flag")
	}
}

type fakeRunner struct {
	calls []struct {
		argv []string
		env  []string
	}
	handle func(argv []string) isolated.RunResult
}

func (f *fakeRunner) Run(ctx context.Context, argv []string, env []string) (isolated.RunResult, error) {
	f.calls = append(f.calls, struct {
		argv []string
		env  []string
	}{append([]string(nil), argv...), append([]string(nil), env...)})
	return f.handle(argv), nil
}

func wrapperTestEnv(t *testing.T) snapenv.Env {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home", "alice")
	common := filepath.Join(home, "snap", "distrobox", "common")
	snapRoot := filepath.Join(root, "snaproot")
	for _, d := range []string{
		home, common, filepath.Join(snapRoot, "bin"),
		filepath.Join(snapRoot, "etc", "containers"),
		filepath.Join(snapRoot, "usr", "share", "containers"),
		filepath.Join(home, ".ssh"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return snapenv.Env{
		SnapName:   "distrobox",
		Instance:   "distrobox",
		Revision:   "x1",
		SnapRoot:   snapRoot,
		UserCommon: common,
		UserData:   filepath.Join(home, "snap", "distrobox", "x1"),
		RealHome:   home,
		RuntimeDir: "/run/user/1000/snap.distrobox",
		App:        "distrobox",
	}
}

func writeProfileConfig(t *testing.T, env snapenv.Env, p profile.Profile) {
	t.Helper()
	if err := profile.Save(env.ProfileConfigPath(), p); err != nil {
		t.Fatal(err)
	}
}

func TestRunIsolatedCreateUsesSharedCreator(t *testing.T) {
	env := wrapperTestEnv(t)
	p := profile.Default()
	p.Isolated.Devices.GPU = false
	p.Isolated.Display.Wayland = false
	p.Isolated.Audio.PipeWire = false
	p.Isolated.Audio.Pulse = false
	p.Isolated.DBus.Mode = profile.DBusModeNone
	writeProfileConfig(t, env, p)
	runner := &fakeRunner{handle: func(argv []string) isolated.RunResult {
		switch {
		case len(argv) >= 3 && argv[1] == "container" && argv[2] == "exists":
			return isolated.RunResult{ExitCode: 1}
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			return isolated.RunResult{ExitCode: 0}
		case len(argv) >= 2 && argv[1] == "create":
			return isolated.RunResult{}
		default:
			t.Fatalf("unexpected command %v", argv)
			return isolated.RunResult{}
		}
	}}
	req := wrapper.IsolatedCreateRequest{Name: "devbox", Image: "localhost/ubuntu-toolbox:26.04", Yes: true}
	baseEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/alice",
		"SSH_AUTH_SOCK=/run/user/1000/openssh_agent",
		"DISTROBOX_SNAP_APP=distrobox",
	}
	if err := wrapper.RunIsolatedCreate(context.Background(), env, baseEnv, req, runner); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("calls = %v", runner.calls)
	}
	create := runner.calls[2]
	if create.argv[0] != env.PodmanWrapperPath() || create.argv[1] != "create" {
		t.Fatalf("create argv = %v", create.argv)
	}
	joined := strings.Join(create.argv, " ")
	for _, want := range []string{
		"--name devbox", "--label distrobox.snap.profile=isolated",
		"--label manager=distrobox", "--userns keep-id:size=65536",
		"--cap-add SYS_ADMIN", "--entrypoint /usr/bin/entrypoint",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("create argv missing %q: %v", want, create.argv)
		}
	}
	for _, bad := range []string{"--privileged", "/run/host", "distrobox-host-exec", "/dev/dri"} {
		if strings.Contains(joined, bad) {
			t.Errorf("create argv contains %q", bad)
		}
	}
	for _, e := range create.env {
		if strings.HasPrefix(e, "SSH_AUTH_SOCK=") || strings.HasPrefix(e, "SNAP=") {
			t.Errorf("podman env leaked %q", e)
		}
	}
	snapPath, err := env.ContainerProfilePath("devbox")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := profile.LoadSnapshot(snapPath, "devbox", env.RealHome); err != nil {
		t.Fatalf("snapshot missing/invalid: %v", err)
	}
	home, _ := env.ContainerHomePath("devbox")
	if info, err := os.Stat(home); err != nil || !info.IsDir() {
		t.Fatalf("isolated home not created: %v %v", info, err)
	}
}

func TestRunIsolatedCreatePullsMissingImageAndRejectsExistingContainer(t *testing.T) {
	env := wrapperTestEnv(t)
	p := profile.Default()
	p.Isolated.Devices.GPU = false
	p.Isolated.Display.Wayland = false
	p.Isolated.Audio.PipeWire = false
	p.Isolated.Audio.Pulse = false
	p.Isolated.DBus.Mode = profile.DBusModeNone
	writeProfileConfig(t, env, p)

	var imageExists = 1
	runner := &fakeRunner{handle: func(argv []string) isolated.RunResult {
		switch {
		case len(argv) >= 3 && argv[1] == "container" && argv[2] == "exists":
			return isolated.RunResult{ExitCode: 1}
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			return isolated.RunResult{ExitCode: imageExists}
		case len(argv) >= 2 && argv[1] == "pull":
			imageExists = 0
			return isolated.RunResult{}
		case len(argv) >= 2 && argv[1] == "create":
			return isolated.RunResult{}
		default:
			t.Fatalf("unexpected command %v", argv)
			return isolated.RunResult{}
		}
	}}
	req := wrapper.IsolatedCreateRequest{Name: "devbox", Image: "img:1"}
	if err := wrapper.RunIsolatedCreate(context.Background(), env, []string{"DISTROBOX_SNAP_APP=distrobox"}, req, runner); err != nil {
		t.Fatal(err)
	}
	foundPull := false
	for _, c := range runner.calls {
		if len(c.argv) >= 2 && c.argv[1] == "pull" {
			foundPull = true
		}
	}
	if !foundPull {
		t.Fatalf("missing image did not trigger pull: %v", runner.calls)
	}

	existing := &fakeRunner{handle: func(argv []string) isolated.RunResult {
		if len(argv) >= 3 && argv[1] == "container" && argv[2] == "exists" {
			return isolated.RunResult{ExitCode: 0}
		}
		t.Fatalf("unexpected command after existing container: %v", argv)
		return isolated.RunResult{}
	}}
	if err := wrapper.RunIsolatedCreate(context.Background(), env, []string{"DISTROBOX_SNAP_APP=distrobox"}, req, existing); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("existing container error = %v", err)
	}
}
