package wrapper_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/containerlock"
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
		{"space default", []string{"--profile", "default", "--name", "box"}, "default", []string{"--name", "box"}, false},
		{"space strict", []string{"--profile", "strict", "--name", "box"}, "strict", []string{"--name", "box"}, false},
		{"legacy isolated alias", []string{"--profile", "isolated", "--name", "box"}, "strict", []string{"--name", "box"}, false},
		{"equals classic", []string{"--name=box", "--profile=classic"}, "classic", []string{"--name=box"}, false},
		{"invalid", []string{"--profile", "other"}, "", nil, true},
		{"missing value", []string{"--profile"}, "", nil, true},
		{"duplicate", []string{"--profile=default", "--profile", "classic"}, "", nil, true},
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
		"--label distrobox.snap.profile.schema=2",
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
	if plan.Profile != profile.ProfileDefault || plan.Isolated == nil || plan.Isolated.Name != "box" || plan.Isolated.Profile != profile.ProfileDefault {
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
	if plan.Profile != profile.ProfileStrict || plan.Isolated == nil || plan.Isolated.Profile != profile.ProfileStrict {
		t.Fatalf("legacy isolated alias plan = %+v", plan)
	}
	plan, err = wrapper.PlanCreate([]string{"--profile", "strict", "--name", "box", "--image", "img:1"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Profile != profile.ProfileStrict {
		t.Fatalf("explicit strict plan = %+v", plan)
	}
	plan, err = wrapper.PlanCreate([]string{"--profile", "default", "--name", "box", "--image", "img:1"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Profile != profile.ProfileDefault {
		t.Fatalf("explicit default plan = %+v", plan)
	}
	if _, err := wrapper.PlanCreate([]string{"--profile", "strict", "--init", "--name", "box"}, cfg); err == nil {
		t.Fatal("PlanCreate accepted unsupported sandbox flag")
	}
}

func TestPlanCreateHelpForSandboxProfiles(t *testing.T) {
	cfg := profile.Default()
	cases := []struct {
		args        []string
		wantProfile string
	}{
		{[]string{"--help"}, profile.ProfileDefault},
		{[]string{"-h"}, profile.ProfileDefault},
		{[]string{"--profile", "strict", "--help"}, profile.ProfileStrict},
		{[]string{"--profile=default", "-h"}, profile.ProfileDefault},
	}
	for _, tc := range cases {
		plan, err := wrapper.PlanCreate(tc.args, cfg)
		if err != nil {
			t.Fatalf("PlanCreate(%v): %v", tc.args, err)
		}
		if !plan.Help || plan.Profile != tc.wantProfile || plan.Isolated != nil || plan.Classic != nil {
			t.Fatalf("PlanCreate(%v) = %+v, want help for %s", tc.args, plan, tc.wantProfile)
		}
	}
	text := wrapper.CreateHelpText()
	for _, want := range []string{
		"Usage: distrobox create", "--name", "--image", "--profile", "default", "strict", "classic", "--help", "Full upstream Distrobox create options require --profile classic.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("CreateHelpText missing %q:\n%s", want, text)
		}
	}
	// Classic create help stays on the upstream path unchanged.
	plan, err := wrapper.PlanCreate([]string{"--profile", "classic", "--help"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Help || plan.Profile != profile.ProfileClassic || len(plan.Classic) == 0 {
		t.Fatalf("classic help plan = %+v, want upstream classic args", plan)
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
	p.Default.Devices.GPU = false
	p.Default.Display.Wayland = false
	p.Default.Audio.PipeWire = false
	p.Default.Audio.Pulse = false
	p.Default.DBus.Mode = profile.DBusModeNone
	writeProfileConfig(t, env, p)
	runner := &fakeRunner{handle: func(argv []string) isolated.RunResult {
		switch {
		case len(argv) >= 3 && argv[1] == "container" && argv[2] == "exists":
			return isolated.RunResult{ExitCode: 1}
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			return isolated.RunResult{ExitCode: 0}
		case len(argv) >= 2 && argv[1] == "create":
			lockPath, err := env.ContainerLockPath("devbox")
			if err != nil {
				t.Fatal(err)
			}
			lock, ok, err := containerlock.TryAcquire(lockPath)
			if err != nil || ok {
				t.Errorf("container lock not held during isolated create: ok=%v err=%v", ok, err)
				if ok {
					_ = lock.Close()
				}
			}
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
		"--name devbox", "--label distrobox.snap.profile=default",
		"--label distrobox.snap.profile.schema=2",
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
	p.Default.Devices.GPU = false
	p.Default.Display.Wayland = false
	p.Default.Audio.PipeWire = false
	p.Default.Audio.Pulse = false
	p.Default.DBus.Mode = profile.DBusModeNone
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

func TestEnterTargetParsing(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"box"}, "box"},
		{[]string{"--name", "box"}, "box"},
		{[]string{"--name=box"}, "box"},
		{[]string{"-n", "box", "--", "/bin/sh"}, "box"},
		{[]string{"--yes", "--no-tty", "box"}, "box"},
		{[]string{"--additional-flags", "--env=X=1", "box"}, "box"},
		{[]string{"--name=box", "other"}, "box"},
		{nil, wrapper.DefaultCreateName},
	}
	for _, tc := range cases {
		got, ok := wrapper.EnterTarget(tc.args, wrapper.DefaultCreateName)
		if !ok || got != tc.want {
			t.Errorf("EnterTarget(%v) = (%q, %v), want (%q, true)", tc.args, got, ok, tc.want)
		}
	}
	for _, args := range [][]string{{"--name"}, {"--name", "bad name"}, {"--additional-flags"}} {
		if got, ok := wrapper.EnterTarget(args, wrapper.DefaultCreateName); ok {
			t.Errorf("EnterTarget(%v) = (%q, true), want false", args, got)
		}
	}
}

func shortWrapperDir(t *testing.T) string {
	t.Helper()
	bases := []string{}
	if b := os.Getenv("TOOLBOX_TEST_TMPDIR"); b != "" {
		bases = append(bases, b)
	}
	if b := os.Getenv("TMPDIR"); b != "" {
		bases = append(bases, b)
	}
	bases = append(bases, "/tmp")
	for _, base := range bases {
		dir, err := os.MkdirTemp(base, "wr-")
		if err != nil {
			continue
		}
		if len(filepath.Join(dir, "snap.distrobox", "dbus-proxy", "box", "bus")) <= 100 {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
		_ = os.RemoveAll(dir)
	}
	t.Fatal("no short temp dir for wrapper socket tests")
	return ""
}

func TestWaitForProxySocketAndDBusProxy(t *testing.T) {
	ctx := context.Background()
	root := shortWrapperDir(t)
	// Missing socket times out briefly.
	missing := filepath.Join(root, "missing.sock")
	if err := wrapper.WaitForProxySocket(ctx, missing, 120*time.Millisecond, 20*time.Millisecond); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("missing socket error = %v", err)
	}
	// Socket appearing shortly after the wait starts is accepted.
	socketPath := filepath.Join(root, "late.sock")
	lnErr := make(chan error, 1)
	go func() {
		time.Sleep(80 * time.Millisecond)
		ln, err := net.Listen("unix", socketPath)
		if err != nil {
			lnErr <- err
			return
		}
		lnErr <- nil
		defer ln.Close()
		time.Sleep(300 * time.Millisecond)
	}()
	if err := wrapper.WaitForProxySocket(ctx, socketPath, 2*time.Second, 20*time.Millisecond); err != nil {
		t.Fatalf("WaitForProxySocket late listener: %v", err)
	}
	if err := <-lnErr; err != nil {
		t.Fatal(err)
	}
	// WaitForDBusProxy: missing snapshot and dbus.mode=none are no-ops.
	env := snapenv.Env{
		SnapName: "distrobox", Instance: "distrobox", Revision: "x1",
		SnapRoot: "/snap/distrobox/x1", UserCommon: filepath.Join(root, "common"),
		RealHome: filepath.Join(root, "home"),
	}
	if err := wrapper.WaitForDBusProxy(ctx, env, "box", filepath.Join(root, "rt"), 100*time.Millisecond); err != nil {
		t.Fatalf("missing snapshot wait = %v", err)
	}
	p := profile.DefaultIsolated()
	p.DBus.Mode = profile.DBusModeNone
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	snapPath := filepath.Join(env.UserCommon, "containers", "box", "profile.json")
	if err := profile.SaveSnapshot(snapPath, profile.NewIsolatedSnapshot("box", "img:1", p, rt)); err != nil {
		t.Fatal(err)
	}
	if err := wrapper.WaitForDBusProxy(ctx, env, "box", filepath.Join(root, "rt"), 100*time.Millisecond); err != nil {
		t.Fatalf("none mode wait = %v", err)
	}
	// Proxy mode waits for the exact per-container proxy socket.
	p.DBus.Mode = profile.DBusModeProxy
	if err := profile.SaveSnapshot(snapPath, profile.NewIsolatedSnapshot("box", "img:1", p, rt)); err != nil {
		t.Fatal(err)
	}
	runtimeBase := filepath.Join(root, "rt")
	proxyDir := filepath.Join(runtimeBase, "snap.distrobox", "dbus-proxy", "box")
	if err := os.MkdirAll(proxyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	proxySock := filepath.Join(proxyDir, "bus")
	ln, err := net.Listen("unix", proxySock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := wrapper.WaitForDBusProxy(ctx, env, "box", runtimeBase, time.Second); err != nil {
		t.Fatalf("proxy mode wait = %v", err)
	}
}

func TestReconcileForEnterRecreatesChangedV2SharesAndSkipsLegacyLabels(t *testing.T) {
	env := wrapperTestEnv(t)
	documents := filepath.Join(env.RealHome, "Documents")
	if err := os.MkdirAll(documents, 0o755); err != nil {
		t.Fatal(err)
	}
	oldProfile := profile.DefaultStrict()
	oldProfile.Devices.GPU = false
	oldProfile.Display.Wayland = false
	oldProfile.Audio.PipeWire = false
	oldProfile.Audio.Pulse = false
	oldProfile.DBus.Mode = profile.DBusModeNone
	oldProfile.Home.Shares = []profile.Share{{Source: "Documents", Mode: profile.ShareModeRW}}
	cfg := profile.Default()
	cfg.Default = oldProfile
	writeProfileConfig(t, env, cfg)
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	oldHash, err := isolated.ComputeConfigHash(env.RealHome, profile.ProfileDefault, oldProfile)
	if err != nil {
		t.Fatal(err)
	}
	snapPath, _ := env.ContainerProfilePath("box")
	if err := profile.SaveSnapshot(snapPath, profile.NewSnapshot("box", "img:1", profile.ProfileDefault, oldProfile, rt, oldHash)); err != nil {
		t.Fatal(err)
	}
	newProfile := oldProfile
	newProfile.Home.Shares = []profile.Share{{Source: "Documents", Mode: profile.ShareModeRO}}
	cfg.Default = newProfile
	writeProfileConfig(t, env, cfg)
	lockPath, err := env.ContainerLockPath("box")
	if err != nil {
		t.Fatal(err)
	}
	assertContainerLocked := func(stage string) {
		lock, ok, err := containerlock.TryAcquire(lockPath)
		if err != nil {
			t.Errorf("probe container lock during %s: %v", stage, err)
			return
		}
		if ok {
			_ = lock.Close()
			t.Errorf("container lock not held during %s", stage)
		}
	}

	removed, created := false, false
	runner := &fakeRunner{handle: func(argv []string) isolated.RunResult {
		cmd := strings.Join(argv, " ")
		switch {
		case cmd == env.PodmanWrapperPath()+" inspect --type container --format json box":
			return isolated.RunResult{Stdout: `[{"Config":{"Labels":{"distrobox.snap.profile":"default","distrobox.snap.profile.schema":"2"}}}]`}
		case cmd == env.PodmanWrapperPath()+" image exists img:1":
			return isolated.RunResult{}
		case cmd == env.PodmanWrapperPath()+" rm -f box":
			assertContainerLocked("rm -f")
			removed = true
			return isolated.RunResult{}
		case !created && strings.HasPrefix(cmd, env.PodmanWrapperPath()+" create "):
			if !removed {
				t.Fatalf("create before rm")
			}
			assertContainerLocked("create")
			created = true
			if !strings.Contains(cmd, "--volume "+documents+":/home/alice/Documents:ro,rprivate") {
				t.Errorf("recreated argv missing ro share: %s", cmd)
			}
			return isolated.RunResult{}
		default:
			t.Fatalf("unexpected command %v", argv)
			return isolated.RunResult{}
		}
	}}
	if err := wrapper.ReconcileForEnter(context.Background(), env, []string{"DISTROBOX_SNAP_APP=distrobox", "HOME=" + env.RealHome}, "box", runner); err != nil {
		t.Fatal(err)
	}
	if !removed || !created {
		t.Fatalf("reconcile calls removed=%v created=%v", removed, created)
	}
	lock, ok, err := containerlock.TryAcquire(lockPath)
	if err != nil || !ok {
		t.Fatalf("container lock not released after reconcile: ok=%v err=%v", ok, err)
	}
	_ = lock.Close()

	// Legacy isolated label is never auto-recreated, even with a changed hash.
	legacy := &fakeRunner{handle: func(argv []string) isolated.RunResult {
		cmd := strings.Join(argv, " ")
		if cmd == env.PodmanWrapperPath()+" inspect --type container --format json box" {
			return isolated.RunResult{Stdout: `[{"Config":{"Labels":{"distrobox.snap.profile":"isolated"}}}]`}
		}
		t.Fatalf("legacy label triggered command %v", argv)
		return isolated.RunResult{}
	}}
	if err := wrapper.ReconcileForEnter(context.Background(), env, []string{"DISTROBOX_SNAP_APP=distrobox", "HOME=" + env.RealHome}, "box", legacy); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileForEnterReleasesLockAndKeepsSnapshotOnFailure(t *testing.T) {
	env := wrapperTestEnv(t)
	documents := filepath.Join(env.RealHome, "Documents")
	if err := os.MkdirAll(documents, 0o755); err != nil {
		t.Fatal(err)
	}
	oldProfile := profile.DefaultStrict()
	oldProfile.Devices.GPU = false
	oldProfile.Display.Wayland = false
	oldProfile.Audio.PipeWire = false
	oldProfile.Audio.Pulse = false
	oldProfile.DBus.Mode = profile.DBusModeNone
	oldProfile.Home.Shares = []profile.Share{{Source: "Documents", Mode: profile.ShareModeRW}}
	cfg := profile.Default()
	cfg.Default = oldProfile
	writeProfileConfig(t, env, cfg)
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	oldHash, err := isolated.ComputeConfigHash(env.RealHome, profile.ProfileDefault, oldProfile)
	if err != nil {
		t.Fatal(err)
	}
	snapPath, _ := env.ContainerProfilePath("box")
	if err := profile.SaveSnapshot(snapPath, profile.NewSnapshot("box", "img:1", profile.ProfileDefault, oldProfile, rt, oldHash)); err != nil {
		t.Fatal(err)
	}
	newProfile := oldProfile
	newProfile.Home.Shares = []profile.Share{{Source: "Documents", Mode: profile.ShareModeRO}}
	cfg.Default = newProfile
	writeProfileConfig(t, env, cfg)
	lockPath, err := env.ContainerLockPath("box")
	if err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{handle: func(argv []string) isolated.RunResult {
		cmd := strings.Join(argv, " ")
		switch {
		case cmd == env.PodmanWrapperPath()+" inspect --type container --format json box":
			return isolated.RunResult{Stdout: `[{"Config":{"Labels":{"distrobox.snap.profile":"default","distrobox.snap.profile.schema":"2"}}}]`}
		case cmd == env.PodmanWrapperPath()+" image exists img:1":
			return isolated.RunResult{}
		case cmd == env.PodmanWrapperPath()+" rm -f box":
			return isolated.RunResult{}
		case strings.HasPrefix(cmd, env.PodmanWrapperPath()+" create "):
			// Confirm the lock is held while create fails too.
			lock, ok, err := containerlock.TryAcquire(lockPath)
			if err != nil || ok {
				t.Errorf("container lock not held during failing create: ok=%v err=%v", ok, err)
				if ok {
					_ = lock.Close()
				}
			}
			return isolated.RunResult{ExitCode: 1, Stderr: "boom"}
		default:
			t.Fatalf("unexpected command %v", argv)
			return isolated.RunResult{}
		}
	}}
	if err := wrapper.ReconcileForEnter(context.Background(), env, []string{"DISTROBOX_SNAP_APP=distrobox", "HOME=" + env.RealHome}, "box", runner); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("reconcile failure error = %v, want boom", err)
	}
	lock, ok, err := containerlock.TryAcquire(lockPath)
	if err != nil || !ok {
		t.Fatalf("container lock not released after failed reconcile: ok=%v err=%v", ok, err)
	}
	_ = lock.Close()
	snap, err := profile.LoadSnapshot(snapPath, "box", env.RealHome)
	if err != nil {
		t.Fatalf("old snapshot missing after failed recreate: %v", err)
	}
	if snap.ConfigHash != oldHash || snap.Sandbox == nil || snap.Sandbox.Home.Shares[0].Mode != profile.ShareModeRW {
		t.Fatalf("snapshot changed on failed recreate: %+v", snap)
	}
}
