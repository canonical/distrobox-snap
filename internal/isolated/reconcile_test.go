package isolated

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/canonical/distrobox-snap/internal/profile"
)

func TestCreatorDefaultProfileSharesStubsAndMissingDirs(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	for _, rel := range []string{"Documents", "Photos", "Photos/Trips"} {
		if err := os.MkdirAll(filepath.Join(env.RealHome, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p := profile.DefaultStrict()
	p.Devices.GPU = false
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.Display.Wayland = false
	p.DBus.Mode = profile.DBusModeNone
	p.Home.Shares = []profile.Share{
		{Source: "Photos/Trips", Mode: profile.ShareModeRW},
		{Source: "Documents", Mode: profile.ShareModeRO},
		{Source: "Photos", Mode: profile.ShareModeRW},
		{Source: "Missing/Sub", Mode: profile.ShareModeRW},
	}
	var logs []string
	runner := &recordingRunner{}
	c := &Creator{
		Env:      env,
		Podman:   "/snap/distrobox/x1/bin/podman",
		BaseEnv:  []string{"DISTROBOX_SNAP_APP=distrobox"},
		Runner:   runner,
		UID:      1000,
		GID:      1000,
		HostRoot: filepath.Join(root, "host"),
		Logger:   func(format string, args ...any) { logs = append(logs, format) },
	}
	if err := c.CreateWithEffectiveProfile(context.Background(), CreateOptions{
		Container: "ubuntu", Image: "img:1",
	}, profile.ProfileDefault, p); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("runner calls = %d", len(runner.calls))
	}
	argv := runner.calls[0].argv
	joined := strings.Join(argv, " ")
	for _, want := range []string{
		"--label distrobox.snap.profile=default",
		"--label distrobox.snap.profile.schema=2",
		"--shm-size 512m",
		"--volume " + filepath.Join(env.RealHome, "Documents") + ":/home/alice/Documents:ro,rprivate",
		"--volume " + filepath.Join(env.RealHome, "Photos") + ":/home/alice/Photos:rprivate",
		"--volume " + filepath.Join(env.RealHome, "Photos/Trips") + ":/home/alice/Photos/Trips:rprivate",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("create argv missing %q: %v", want, argv)
		}
	}
	if strings.Contains(joined, "Missing/Sub") {
		t.Errorf("missing host directory was mounted: %v", argv)
	}
	for _, forbidden := range []string{
		"--privileged", "--pid=host", "--ipc=host", "--network host",
		"/run/host", "distrobox-host-exec", "distrobox-export",
		"SSH_AUTH_SOCK", "/run/user/1000/bus",
	} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("default create argv contains forbidden %q: %v", forbidden, argv)
		}
	}
	// Parent-before-child mount ordering.
	parentIdx := strings.Index(joined, ":/home/alice/Photos:rprivate")
	childIdx := strings.Index(joined, ":/home/alice/Photos/Trips:rprivate")
	if parentIdx < 0 || childIdx < 0 || parentIdx > childIdx {
		t.Errorf("nested share ordering wrong: parent=%d child=%d argv=%v", parentIdx, childIdx, argv)
	}
	foundLog := false
	for _, line := range logs {
		if strings.Contains(line, "skipping missing share") {
			foundLog = true
		}
	}
	if !foundLog {
		t.Errorf("missing share warning not logged: %v", logs)
	}
	privateHome, _ := env.ContainerHomePath("ubuntu")
	for _, stub := range []string{"Documents", "Photos", "Photos/Trips", "Missing/Sub"} {
		info, err := os.Lstat(filepath.Join(privateHome, stub))
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			t.Errorf("mountpoint stub %s = %v, %v", stub, info, err)
		}
	}
	snapPath, _ := env.ContainerProfilePath("ubuntu")
	snap, err := profile.LoadSnapshot(snapPath, "ubuntu", env.RealHome)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Version != 2 || snap.Profile != profile.ProfileDefault || snap.ConfigHash == "" {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestCreatorDoesNotFollowSymlinkInPrivateHome(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	hostDir := filepath.Join(env.RealHome, "Documents")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	privateHome, err := env.ContainerHomePath("ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(privateHome, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(hostDir, "sentinel")
	if err := os.Symlink(hostDir, filepath.Join(privateHome, "Documents")); err != nil {
		t.Fatal(err)
	}
	p := profile.DefaultStrict()
	p.Devices.GPU = false
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.Display.Wayland = false
	p.DBus.Mode = profile.DBusModeNone
	p.Home.Shares = []profile.Share{{Source: "Documents", Mode: profile.ShareModeRO}}
	runner := &recordingRunner{}
	c := &Creator{
		Env: env, Podman: "/snap/distrobox/x1/bin/podman", BaseEnv: []string{"DISTROBOX_SNAP_APP=distrobox"},
		Runner: runner, UID: 1000, GID: 1000, HostRoot: filepath.Join(root, "host"),
	}
	err = c.CreateWithEffectiveProfile(context.Background(), CreateOptions{Container: "ubuntu", Image: "img:1"}, profile.ProfileDefault, p)
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("symlink stub error = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("podman ran despite unsafe private home stub: %v", runner.calls)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("host home was modified through private home symlink")
	}
}

func testReconcileHome(t *testing.T) (string, profile.Runtime, profile.SandboxProfile) {
	t.Helper()
	root := shortTempDir(t)
	home := filepath.Join(root, "home", "alice")
	for _, d := range []string{"Documents", "work", "Photos", "Photos/Trips"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: home}
	p := profile.DefaultStrict()
	p.Devices.GPU = false
	p.DBus.Mode = profile.DBusModeNone
	p.Home.Shares = []profile.Share{
		{Source: "Documents", Mode: profile.ShareModeRW},
		{Source: "Photos", Mode: profile.ShareModeRW},
	}
	return home, rt, p
}

func makeReconcileSnapshot(t *testing.T, home string, p profile.SandboxProfile, rt profile.Runtime, kind string) profile.Snapshot {
	t.Helper()
	hash, err := ComputeConfigHash(home, kind, p)
	if err != nil {
		t.Fatal(err)
	}
	return profile.NewSnapshot("ubuntu", "localhost/ubuntu-toolbox:26.04", kind, p, rt, hash)
}

func TestPlanReconcileShareChanges(t *testing.T) {
	home, rt, p := testReconcileHome(t)
	kind := profile.ProfileDefault
	snap := makeReconcileSnapshot(t, home, p, rt, kind)

	// Unchanged configuration (even reordered input shares) plans no action.
	sameOrderChanged := p
	sameOrderChanged.Home.Shares = []profile.Share{
		{Source: "Photos", Mode: profile.ShareModeRW},
		{Source: "Documents", Mode: profile.ShareModeRW},
	}
	plan, err := PlanReconcile(snap, kind, sameOrderChanged, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileNone {
		t.Fatalf("unchanged plan = %+v", plan)
	}

	// Mode change ro/rw requires recreate.
	modeChanged := p
	modeChanged.Home.Shares = []profile.Share{
		{Source: "Documents", Mode: profile.ShareModeRO},
		{Source: "Photos", Mode: profile.ShareModeRW},
	}
	plan, err = PlanReconcile(snap, kind, modeChanged, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileRecreate || len(plan.Shares) != 2 || !plan.Shares[0].ReadOnly {
		t.Fatalf("mode change plan = %+v", plan)
	}

	// Removed share requires recreate.
	removed := p
	removed.Home.Shares = []profile.Share{{Source: "Photos", Mode: profile.ShareModeRW}}
	plan, err = PlanReconcile(snap, kind, removed, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileRecreate {
		t.Fatalf("remove plan = %+v", plan)
	}

	// Added extra directory requires recreate.
	added := p
	added.Home.Shares = append(append([]profile.Share(nil), p.Home.Shares...), profile.Share{Source: "work", Mode: profile.ShareModeRO})
	plan, err = PlanReconcile(snap, kind, added, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileRecreate {
		t.Fatalf("add plan = %+v", plan)
	}

	// Adding a nested share requires recreate and parent-before-child order.
	nested := p
	nested.Home.Shares = append(append([]profile.Share(nil), p.Home.Shares...), profile.Share{Source: "Photos/Trips", Mode: profile.ShareModeRW})
	plan, err = PlanReconcile(snap, kind, nested, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileRecreate || len(plan.Shares) != 3 || plan.Shares[1].Target != "/home/alice/Photos" || plan.Shares[2].Target != "/home/alice/Photos/Trips" {
		t.Fatalf("nested plan = %+v", plan)
	}

	// shm_size change requires recreate.
	shmChanged := p
	shmChanged.ShmSize = "1g"
	plan, err = PlanReconcile(snap, kind, shmChanged, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileRecreate {
		t.Fatalf("shm plan = %+v", plan)
	}
}

func TestPlanReconcileMissingDirectoryAppearsAndDisappears(t *testing.T) {
	home, rt, p := testReconcileHome(t)
	kind := profile.ProfileStrict
	p.Home.Shares = []profile.Share{{Source: "Later", Mode: profile.ShareModeRW}}
	snap := makeReconcileSnapshot(t, home, p, rt, kind)
	plan, err := PlanReconcile(snap, kind, p, home)
	if err != nil || plan.Action != ReconcileNone {
		t.Fatalf("missing unchanged plan = %+v, %v", plan, err)
	}
	if err := os.MkdirAll(filepath.Join(home, "Later"), 0o755); err != nil {
		t.Fatal(err)
	}
	plan, err = PlanReconcile(snap, kind, p, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileRecreate {
		t.Fatalf("missing dir appeared plan = %+v", plan)
	}
	// Snapshot created while present; removing it requires recreate to hide it.
	snap2 := makeReconcileSnapshot(t, home, p, rt, kind)
	if err := os.Remove(filepath.Join(home, "Later")); err != nil {
		t.Fatal(err)
	}
	plan, err = PlanReconcile(snap2, kind, p, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileRecreate {
		t.Fatalf("missing dir disappeared plan = %+v", plan)
	}
}

func TestPlanReconcileNeverRecreatesLegacyOrUnchanged(t *testing.T) {
	home, rt, p := testReconcileHome(t)
	kind := profile.ProfileDefault

	// Legacy v1 snapshot loaded from disk has no config hash.
	legacyPath := filepath.Join(home, "..", "legacy.json")
	content := `{"version":1,"container":"ubuntu","profile":"isolated","image":"img:1","isolated":{"network":"pasta","home":{"mode":"isolated","shares":[]},"display":{"wayland":true,"x11":false},"audio":{"pipewire":true,"pulse":true},"devices":{"gpu":true},"dbus":{"mode":"none","allow":[],"own":[]},"extra_volumes":[]},"runtime":{"uid":1000,"user":"alice","user_home":"/home/alice"}}`
	if err := os.WriteFile(legacyPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy, err := profile.LoadSnapshot(legacyPath, "ubuntu", home)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanReconcile(legacy, kind, p, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileNone || !plan.Legacy {
		t.Fatalf("legacy plan = %+v", plan)
	}

	// A v2 snapshot with an empty hash (old helper/unlabeled) is never
	// auto-recreated.
	old := profile.NewIsolatedSnapshot("ubuntu", "img:1", p, rt)
	plan, err = PlanReconcile(old, kind, p, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileNone {
		t.Fatalf("empty hash plan = %+v", plan)
	}

	// Classic snapshot is never auto-recreated.
	classic := profile.Snapshot{Version: 2, Container: "ubuntu", Profile: profile.ProfileClassic, Image: "img:1"}
	plan, err = PlanReconcile(classic, kind, p, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileNone {
		t.Fatalf("classic plan = %+v", plan)
	}

	// A strict snapshot differs from desired default kind: not auto-recreated.
	strictSnap := makeReconcileSnapshot(t, home, profile.DefaultStrict(), rt, profile.ProfileStrict)
	plan, err = PlanReconcile(strictSnap, kind, p, home)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Action != ReconcileNone {
		t.Fatalf("profile mismatch plan = %+v", plan)
	}
}

func TestCreatorRejectsLegacyShareTarget(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	if err := os.MkdirAll(filepath.Join(env.RealHome, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := profile.DefaultStrict()
	p.Devices.GPU = false
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.Display.Wayland = false
	p.DBus.Mode = profile.DBusModeNone
	p.Home.Shares = []profile.Share{{Source: "work", Mode: profile.ShareModeRO, Target: "/work", Legacy: true}}
	runner := &recordingRunner{}
	c := &Creator{
		Env: env, Podman: "/snap/distrobox/x1/bin/podman", BaseEnv: []string{"DISTROBOX_SNAP_APP=distrobox"},
		Runner: runner, UID: 1000, GID: 1000, HostRoot: filepath.Join(root, "host"),
	}
	err := c.CreateWithEffectiveProfile(context.Background(), CreateOptions{Container: "ubuntu", Image: "img:1"}, profile.ProfileStrict, p)
	if err == nil || !strings.Contains(err.Error(), "legacy") || !strings.Contains(err.Error(), "path-preserving") {
		t.Fatalf("legacy share create error = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("podman ran for legacy share create: %v", runner.calls)
	}
	snapPath, _ := env.ContainerProfilePath("ubuntu")
	if _, err := os.Stat(snapPath); !os.IsNotExist(err) {
		t.Fatalf("snapshot written for rejected legacy share: %v", err)
	}
}

func TestContainerWorkDirFromV1SnapshotLegacyTarget(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	work := filepath.Join(env.RealHome, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.UserCommon, "v1-snapshot.json")
	content := `{"version":1,"container":"ubuntu","profile":"isolated","image":"img:1","isolated":{"network":"pasta","home":{"mode":"isolated","shares":[{"source":"` + work + `","target":"/work","read_only":true}]},"display":{"wayland":true,"x11":false},"audio":{"pipewire":true,"pulse":true},"devices":{"gpu":true},"dbus":{"mode":"none","allow":[],"own":[]},"extra_volumes":[]},"runtime":{"uid":1000,"user":"alice","user_home":"/home/alice","host_home":"` + env.RealHome + `"}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := profile.LoadSnapshot(path, "ubuntu", env.RealHome)
	if err != nil {
		t.Fatalf("load v1 snapshot: %v", err)
	}
	got, err := ContainerWorkDir(work, snap, env, "ubuntu")
	if err != nil || got != "/work" {
		t.Fatalf("v1 legacy workdir = %q, %v", got, err)
	}
}
