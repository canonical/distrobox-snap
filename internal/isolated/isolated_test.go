package isolated

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/snapenv"
)

func shortTempDir(t *testing.T) string {
	t.Helper()
	bases := []string{}
	if b := os.Getenv("TOOLBOX_TEST_TMPDIR"); b != "" {
		bases = append(bases, b)
	}
	if b := os.Getenv("TMPDIR"); b != "" {
		for _, existing := range bases {
			if existing == b {
				goto have
			}
		}
		bases = append(bases, b)
	}
	if len(bases) == 0 {
		bases = append(bases, "/tmp")
	}
have:
	for _, base := range bases {
		dir, err := os.MkdirTemp(base, "iso-")
		if err != nil {
			continue
		}
		if len(filepath.Join(dir, "run/user/1000/snap.session/wayland-0")) <= 100 {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
		_ = os.RemoveAll(dir)
	}
	t.Fatal("no short temp dir for unix sockets")
	return ""
}

func makeSocket(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatalf("bind unix socket %s: %v", path, err)
	}
}

func makeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hostPath(root, logical string) string {
	return filepath.Join(root, strings.TrimPrefix(logical, "/"))
}

func TestResolveFeaturesDefaultIsolated(t *testing.T) {
	root := shortTempDir(t)
	makeSocket(t, hostPath(root, "/run/user/1000/pipewire-0"))
	makeSocket(t, hostPath(root, "/run/user/1000/pipewire-0-manager"))
	makeSocket(t, hostPath(root, "/run/user/1000/pulse/native"))
	makeSocket(t, hostPath(root, "/run/user/1000/snap.session/wayland-0"))
	if err := os.Symlink("snap.session/wayland-0", hostPath(root, "/run/user/1000/wayland-0")); err != nil {
		t.Fatal(err)
	}
	makeFile(t, hostPath(root, "/dev/dri/renderD128"), "")
	makeFile(t, hostPath(root, "/dev/dri/card0"), "")
	makeFile(t, hostPath(root, "/dev/input/js0"), "")
	makeFile(t, hostPath(root, "/dev/input/event0"), "")
	makeFile(t, hostPath(root, "/dev/hidraw0"), "")
	makeSocket(t, hostPath(root, "/tmp/.X11-unix/X0"))

	h := Host{
		Root: root, UID: 1000, Home: "/home/alice",
		SessionEnv: map[string]string{
			"WAYLAND_DISPLAY": "wayland-0",
			"XDG_RUNTIME_DIR": "/run/user/1000/snap.distrobox",
			"DISPLAY":         ":0",
		},
	}
	f, err := ResolveFeatures(profile.DefaultIsolated(), h)
	if err != nil {
		t.Fatal(err)
	}
	wantMounts := []Mount{
		{Source: "/run/user/1000/pipewire-0", Target: "/run/user/1000/pipewire-0"},
		{Source: "/run/user/1000/pulse/native", Target: "/run/user/1000/pulse/native"},
		{Source: "/run/user/1000/snap.session/wayland-0", Target: "/run/user/1000/wayland-0"},
	}
	if !reflect.DeepEqual(f.Mounts, wantMounts) {
		t.Fatalf("mounts = %+v, want %+v", f.Mounts, wantMounts)
	}
	if !reflect.DeepEqual(f.Devices, []string{"/dev/dri/renderD128"}) {
		t.Fatalf("devices = %v, want only renderD128", f.Devices)
	}
	if !reflect.DeepEqual(f.Placeholders, []string{"pipewire-0", "pulse/native", "wayland-0"}) {
		t.Fatalf("placeholders = %v", f.Placeholders)
	}
	if !f.PipeWire || !f.Pulse || f.WaylandDisplay != "wayland-0" || f.X11Display != "" {
		t.Fatalf("runtime flags = %+v", f)
	}
	for _, m := range f.Mounts {
		if strings.Contains(m.Source, "manager") || m.Source == "/run/user/1000" {
			t.Fatalf("unsafe socket mount: %+v", m)
		}
	}
	for _, d := range f.Devices {
		if strings.Contains(d, "card") || d == "/dev" || strings.Contains(d, "input") {
			t.Fatalf("unsafe device: %q", d)
		}
	}
}

func TestResolveFeaturesDevicesOptInAndSensitiveRejection(t *testing.T) {
	root := shortTempDir(t)
	makeFile(t, hostPath(root, "/dev/dri/renderD128"), "")
	makeFile(t, hostPath(root, "/dev/dri/card0"), "")
	if err := os.Symlink("/etc/passwd", hostPath(root, "/dev/dri/renderD999")); err != nil {
		t.Fatal(err)
	}
	makeFile(t, hostPath(root, "/dev/input/js0"), "")
	makeFile(t, hostPath(root, "/dev/input/js1"), "")
	if err := os.MkdirAll(hostPath(root, "/dev/input/js2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("js0", hostPath(root, "/dev/input/js3")); err != nil {
		t.Fatal(err)
	}
	makeFile(t, hostPath(root, "/dev/input/event0"), "")
	makeFile(t, hostPath(root, "/dev/input/mouse0"), "")
	makeFile(t, hostPath(root, "/dev/hidraw0"), "")
	makeFile(t, hostPath(root, "/dev/hidraw1"), "")
	if err := os.Symlink("hidraw0", hostPath(root, "/dev/hidraw2")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hostPath(root, "/dev/hidraw3"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hostPath(root, "/dev/bus/usb/001"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hostPath(root, "/dev/snd"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := profile.DefaultIsolated()
	p.Devices.GPU = true
	p.Devices.Controllers = true
	p.Devices.Hidraw = true
	p.Devices.USB = true
	p.Devices.ALSA = true
	h := Host{Root: root, UID: 1000, Home: "/home/alice"}
	f, err := ResolveFeatures(p, h)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/dev/bus/usb",
		"/dev/dri/renderD128",
		"/dev/hidraw0",
		"/dev/hidraw1",
		"/dev/input/js0",
		"/dev/input/js1",
		"/dev/snd",
	}
	if !reflect.DeepEqual(f.Devices, want) {
		t.Fatalf("devices = %v, want %v", f.Devices, want)
	}
	for _, d := range f.Devices {
		if d == "/dev/input" || strings.Contains(d, "event") || strings.Contains(d, "mouse") || strings.Contains(d, "card") {
			t.Fatalf("unsafe device exposed: %q", d)
		}
	}
	p.Devices.Input = true
	if _, err := ResolveFeatures(p, h); err == nil {
		t.Fatal("ResolveFeatures accepted raw input devices")
	}
}

func TestResolveFeaturesWaylandRejectsEscape(t *testing.T) {
	root := shortTempDir(t)
	makeSocket(t, hostPath(root, "/tmp/evil.sock"))
	makeSocket(t, hostPath(root, "/run/user/1000/wayland-outside"))
	// A socket outside the runtime dir referenced by WAYLAND_DISPLAY is rejected.
	if err := os.MkdirAll(hostPath(root, "/run/user/1000"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../tmp/evil.sock", hostPath(root, "/run/user/1000/wayland-0")); err != nil {
		t.Fatal(err)
	}
	h := Host{
		Root: root, UID: 1000, Home: "/home/alice",
		SessionEnv: map[string]string{"WAYLAND_DISPLAY": "wayland-0"},
	}
	if _, err := ResolveFeatures(profile.DefaultIsolated(), h); err == nil {
		t.Fatal("ResolveFeatures accepted wayland socket escaping runtime dir")
	}
	h.SessionEnv = map[string]string{"WAYLAND_DISPLAY": "/tmp/evil.sock"}
	if _, err := ResolveFeatures(profile.DefaultIsolated(), h); err == nil {
		t.Fatal("ResolveFeatures accepted absolute wayland socket outside runtime dir")
	}
}

func TestResolveFeaturesX11AndPrivateXAuthCopy(t *testing.T) {
	root := shortTempDir(t)
	makeSocket(t, hostPath(root, "/tmp/.X11-unix/X0"))
	makeSocket(t, hostPath(root, "/tmp/.X11-unix/X1"))
	xauth := hostPath(root, "/run/user/1000/snap.session/.mutter-Xauth")
	makeFile(t, xauth, "cookie-data")
	rt := shortTempDir(t)
	h := Host{
		Root: root, UID: 1000, Home: "/home/alice",
		SessionEnv: map[string]string{
			"DISPLAY": ":0", "XAUTHORITY": "/run/user/1000/snap.session/.mutter-Xauth",
		},
	}
	p := profile.DefaultIsolated()
	p.Display.Wayland = false
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.Devices.GPU = false
	p.Display.X11 = true
	f, err := ResolveFeatures(p, h)
	if err != nil {
		t.Fatal(err)
	}
	wantMounts := []Mount{{Source: "/tmp/.X11-unix/X0", Target: "/tmp/.X11-unix/X0"}}
	if !reflect.DeepEqual(f.Mounts, wantMounts) {
		t.Fatalf("x11 mounts = %+v, want %+v", f.Mounts, wantMounts)
	}
	if f.X11Display != ":0" {
		t.Fatalf("X11 display = %q", f.X11Display)
	}
	ok, err := CopyXAuth(h, rt)
	if err != nil || !ok {
		t.Fatalf("CopyXAuth = %v, %v", ok, err)
	}
	copied, err := os.ReadFile(filepath.Join(rt, "Xauthority"))
	if err != nil {
		t.Fatal(err)
	}
	if string(copied) != "cookie-data" {
		t.Fatalf("xauth copy = %q", copied)
	}
	if info, err := os.Stat(filepath.Join(rt, "Xauthority")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("xauth copy mode = %v, %v", info, err)
	}
	if _, err := os.Stat(xauth); err != nil {
		t.Fatalf("host xauth source removed/changed: %v", err)
	}
	// Remote/TCP DISPLAY must not bind anything.
	h.SessionEnv["DISPLAY"] = "localhost:10.0"
	f2, err := ResolveFeatures(p, h)
	if err != nil {
		t.Fatal(err)
	}
	if len(f2.Mounts) != 0 || f2.X11Display != "" {
		t.Fatalf("remote DISPLAY resolved unexpectedly: %+v", f2)
	}
}

func testCreateEnv(t *testing.T, root string) snapenv.Env {
	t.Helper()
	home := filepath.Join(root, "home", "alice")
	common := filepath.Join(home, "snap", "distrobox", "common")
	snapRoot := filepath.Join(root, "snaproot")
	for _, d := range []string{
		home, common, filepath.Join(snapRoot, "bin"),
		filepath.Join(snapRoot, "etc", "containers"),
		filepath.Join(snapRoot, "usr", "share", "containers"),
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
		App:        "toolboxd",
	}
}

func TestBuildCreateArgsGolden(t *testing.T) {
	env := snapenv.Env{
		SnapName:   "distrobox",
		Instance:   "distrobox",
		Revision:   "x1",
		SnapRoot:   "/snap/distrobox/x1",
		UserCommon: "/home/alice/snap/distrobox/common",
		RealHome:   "/home/alice",
		App:        "toolboxd",
	}
	p := profile.DefaultIsolated()
	p.Home.Shares = []profile.Share{
		{Source: "/home/alice/Documents", Mode: profile.ShareModeRO},
		{Source: "/home/alice/Photos/Trips", Mode: profile.ShareModeRW},
		{Source: "/home/alice/Photos", Mode: profile.ShareModeRW},
	}
	spec := CreateSpec{
		Env:       env,
		Container: "ubuntu",
		Image:     "localhost/ubuntu-toolbox:26.04",
		User: User{
			Name: "alice", UID: 1000, GID: 1000, Home: "/home/alice", ShellName: "bash",
		},
		ProfileKind:    profile.ProfileDefault,
		Profile:        p,
		HostHome:       "/home/alice",
		IsolatedHome:   "/home/alice/snap/distrobox/common/homes/ubuntu-deadbeef",
		RuntimeHostDir: "/home/alice/snap/distrobox/common/runtime/ubuntu-deadbeef",
		DBusProxyDir:   "/run/user/1000/snap.distrobox/dbus-proxy/ubuntu",
		Shares: []profile.ResolvedShare{
			{Source: "/home/alice/Photos/Trips", Target: "/home/alice/Photos/Trips", Mode: profile.ShareModeRW, Exists: true},
			{Source: "/home/alice/Documents", Target: "/home/alice/Documents", Mode: profile.ShareModeRO, ReadOnly: true, Exists: true},
			{Source: "/home/alice/Photos", Target: "/home/alice/Photos", Mode: profile.ShareModeRW, Exists: true},
		},
		DistroboxInit: "/home/alice/snap/distrobox/common/distrobox-scripts/distrobox-init",
		Features: Features{
			Mounts: []Mount{
				{Source: "/run/user/1000/pipewire-0", Target: "/run/user/1000/pipewire-0"},
				{Source: "/run/user/1000/pulse/native", Target: "/run/user/1000/pulse/native"},
				{Source: "/run/user/1000/snap.session/wayland-0", Target: "/run/user/1000/wayland-0"},
			},
			Devices: []string{"/dev/dri/renderD128"},
		},
	}
	got, err := BuildCreateArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"create",
		"--hostname", "ubuntu",
		"--name", "ubuntu",
		"--label", "distrobox.snap.profile=default",
		"--label", "distrobox.snap.profile.schema=2",
		"--label", "distrobox.unshare_groups=0",
		"--label", "distrobox.version=2",
		"--label", "manager=distrobox",
		"--pids-limit", "4096",
		"--user", "root:root",
		"--cap-add", "SYS_ADMIN",
		"--network", "pasta",
		"--shm-size", "512m",
		"--ipc", "private",
		"--pid", "private",
		"--userns", "keep-id:size=65536",
		"--runtime", "crun",
		"--annotation", "run.oci.keep_original_groups=1",
		"--env", "HOME=/home/alice",
		"--env", "SHELL=bash",
		"--env", "USER=alice",
		"--env", "container=podman",
		"--env", "CONTAINER_ID=ubuntu",
		"--env", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/toolbox-dbus/bus",
		"--env", "DEBIAN_FRONTEND=noninteractive",
		"--env", "APT_LISTCHANGES_FRONTEND=none",
		"--env", "GSETTINGS_BACKEND=keyfile",
		"--env", "TERMINFO_DIRS=/usr/share/terminfo",
		"--volume", "/dev/null:/run/.distrobox.rootless:ro",
		"--volume", "/dev/null:/run/.distrobox.isolated:ro",
		"--volume", "/home/alice/snap/distrobox/common/distrobox-scripts/distrobox-init:/usr/bin/entrypoint:ro",
		"--volume", "/home/alice/snap/distrobox/common/homes/ubuntu-deadbeef:/home/alice:rprivate",
		"--volume", "/home/alice/snap/distrobox/common/runtime/ubuntu-deadbeef:/run/user/1000:rprivate",
		"--volume", "/run/user/1000/snap.distrobox/dbus-proxy/ubuntu:/run/user/1000/toolbox-dbus:ro,rprivate",
		"--volume", "/run/user/1000/pipewire-0:/run/user/1000/pipewire-0:rprivate",
		"--volume", "/run/user/1000/pulse/native:/run/user/1000/pulse/native:rprivate",
		"--volume", "/run/user/1000/snap.session/wayland-0:/run/user/1000/wayland-0:rprivate",
		"--volume", "/home/alice/Documents:/home/alice/Documents:ro,rprivate",
		"--volume", "/home/alice/Photos:/home/alice/Photos:rprivate",
		"--volume", "/home/alice/Photos/Trips:/home/alice/Photos/Trips:rprivate",
		"--device", "/dev/dri/renderD128",
		"--entrypoint", "/usr/bin/entrypoint",
		"localhost/ubuntu-toolbox:26.04",
		"--name", "alice",
		"--user", "1000",
		"--group", "1000",
		"--home", "/home/alice",
		"--init", "0",
		"--nvidia", "0",
		"--pre-init-hooks", "",
		"--additional-packages", "",
		"--", "",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BuildCreateArgs mismatch:\n got: %#v\nwant: %#v", got, want)
	}
	joined := strings.Join(got, " ")
	for _, forbidden := range []string{
		"--privileged", "--pid=host", "--pid host", "--ipc=host", "--ipc host",
		"--network host", "--net=host", "label=disable", "apparmor=unconfined",
		"unmask=all", "/run/host", "distrobox-host-exec", "distrobox-export",
		"/:rslave", "/tmp:/tmp", "/dev:/dev", "/sys:/sys", "/run/user/1000:/run/user/1000",
		"unix:path=/run/user/1000/bus",
	} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("create args contain forbidden %q: %v", forbidden, got)
		}
	}
	for _, required := range []string{
		"keep-id:size=65536", "--user root:root", "--cap-add SYS_ADMIN",
		"--pids-limit 4096", "/usr/bin/entrypoint", "/run/.distrobox.rootless:ro",
		"HOME=/home/alice", "SHELL=bash", "container=podman", "CONTAINER_ID=ubuntu",
		"DEBIAN_FRONTEND=noninteractive", "APT_LISTCHANGES_FRONTEND=none",
		"TERMINFO_DIRS=/usr/share/terminfo", "manager=distrobox", "distrobox.version=2",
		"distrobox.unshare_groups=0", "distrobox.snap.profile=default",
	} {
		if !strings.Contains(joined, required) {
			t.Errorf("create args missing %q", required)
		}
	}
}

func TestBuildCreateArgsOptInModes(t *testing.T) {
	env := snapenv.Env{SnapRoot: "/snap/distrobox/x1", UserCommon: "/home/alice/snap/distrobox/common", RealHome: "/home/alice", App: "distrobox"}
	p := profile.DefaultIsolated()
	p.Network = profile.NetworkHost
	p.Devices.GPU = false
	p.ShmSize = "1g"
	spec := CreateSpec{
		Env: env, Container: "box", Image: "img:1",
		User:           User{Name: "alice", UID: 1000, GID: 1000, Home: "/home/alice", ShellName: "bash"},
		ProfileKind:    profile.ProfileStrict,
		Profile:        p,
		HostHome:       "/home/alice",
		IsolatedHome:   "/home/alice/snap/distrobox/common/homes/unused",
		RuntimeHostDir: "/home/alice/snap/distrobox/common/runtime/box",
		DBusProxyDir:   "/run/user/1000/snap.distrobox/dbus-proxy/box",
		Shares:         []profile.ResolvedShare{},
	}
	got, err := BuildCreateArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(got, " ")
	if !strings.Contains(joined, "--network host") {
		t.Fatalf("host network opt-in missing: %v", got)
	}
	if !strings.Contains(joined, "--shm-size 1g") {
		t.Fatalf("shm size missing: %v", got)
	}
	if strings.Contains(joined, "/home/alice:/home/alice") {
		t.Fatalf("strict mode mounted host home: %v", got)
	}
	// Host home mode is rejected for non-classic profiles.
	spec.Profile.Home.Mode = profile.HomeModeHost
	if _, err := BuildCreateArgs(spec); err == nil {
		t.Fatal("BuildCreateArgs accepted host home mode")
	}
}

type recordingRunner struct {
	calls []struct {
		argv []string
		env  []string
	}
	result RunResult
	err    error
}

func (r *recordingRunner) Run(ctx context.Context, argv []string, env []string) (RunResult, error) {
	r.calls = append(r.calls, struct {
		argv []string
		env  []string
	}{append([]string(nil), argv...), append([]string(nil), env...)})
	return r.result, r.err
}

func TestCreatorCreateWithProfileWritesHomeRuntimeAndSnapshot(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	// Fake host root for /dev/dri only.
	fakeRoot := filepath.Join(root, "host")
	makeFile(t, hostPath(fakeRoot, "/dev/dri/renderD128"), "")
	makeFile(t, hostPath(fakeRoot, "/dev/dri/card0"), "")
	p := profile.DefaultIsolated()
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.Display.Wayland = false
	p.DBus.Mode = profile.DBusModeNone
	p.Devices.GPU = true
	runner := &recordingRunner{}
	c := &Creator{
		Env:      env,
		Podman:   "/snap/distrobox/x1/bin/podman",
		BaseEnv:  []string{"PATH=/usr/bin:/bin", "SSH_AUTH_SOCK=/secret", "DISTROBOX_SNAP_APP=toolboxd", "HOME=/tmp/wrong"},
		Runner:   runner,
		UID:      1000,
		GID:      1000,
		HostRoot: fakeRoot,
	}
	if err := c.CreateWithProfile(context.Background(), CreateOptions{Container: "ubuntu", Image: "localhost/ubuntu-toolbox:26.04"}, p); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.calls))
	}
	call := runner.calls[0]
	if call.argv[0] != "/snap/distrobox/x1/bin/podman" || len(call.argv) < 2 || call.argv[1] != "create" {
		t.Fatalf("create argv = %v", call.argv)
	}
	joined := strings.Join(call.argv, " ")
	if !strings.Contains(joined, "--label distrobox.snap.profile=strict") || !strings.Contains(joined, "--label distrobox.snap.profile.schema=2") || !strings.Contains(joined, "--device /dev/dri/renderD128") {
		t.Fatalf("create argv missing isolated labels/device: %v", call.argv)
	}
	if strings.Contains(joined, "--privileged") || strings.Contains(joined, "/run/host") {
		t.Fatalf("unsafe isolated create argv: %v", call.argv)
	}
	envMap := map[string]string{}
	for _, e := range call.env {
		if k, v, ok := strings.Cut(e, "="); ok {
			envMap[k] = v
		}
	}
	if _, ok := envMap["SSH_AUTH_SOCK"]; ok {
		t.Fatalf("SSH_AUTH_SOCK leaked into create env: %v", call.env)
	}
	if envMap["HOME"] != env.UserCommon {
		t.Fatalf("podman wrapper HOME = %q, want %q", envMap["HOME"], env.UserCommon)
	}
	home, err := env.ContainerHomePath("ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(home); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("isolated home = %v, %v", info, err)
	}
	rt, _ := env.ContainerRuntimePath("ubuntu")
	if info, err := os.Stat(rt); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("isolated runtime = %v, %v", info, err)
	}
	snapPath, _ := env.ContainerProfilePath("ubuntu")
	snap, err := profile.LoadSnapshot(snapPath, "ubuntu", env.RealHome)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Version != 2 || snap.Profile != profile.ProfileStrict || snap.Sandbox == nil || snap.ConfigHash == "" || snap.Runtime.User != "alice" || snap.Runtime.UID != 1000 || snap.Runtime.UserHome != "/home/alice" {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestCreatorCreateFailureDoesNotWriteSnapshot(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	p := profile.DefaultIsolated()
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.Display.Wayland = false
	p.DBus.Mode = profile.DBusModeNone
	p.Devices.GPU = false
	runner := &recordingRunner{result: RunResult{ExitCode: 1, Stderr: "boom"}}
	c := &Creator{
		Env: env, Podman: "/snap/distrobox/x1/bin/podman", BaseEnv: []string{"DISTROBOX_SNAP_APP=toolboxd"},
		Runner: runner, UID: 1000, GID: 1000, HostRoot: filepath.Join(root, "host"),
	}
	err := c.CreateWithProfile(context.Background(), CreateOptions{Container: "ubuntu", Image: "img:1"}, p)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Create error = %v, want podman failure", err)
	}
	snapPath, _ := env.ContainerProfilePath("ubuntu")
	if _, err := os.Stat(snapPath); !os.IsNotExist(err) {
		t.Fatalf("snapshot exists after failed create: %v", err)
	}
}

func testExecSnapshot(t *testing.T, env snapenv.Env, root string) profile.Snapshot {
	t.Helper()
	p := profile.DefaultIsolated()
	p.Devices.GPU = false
	p.Display.X11 = true
	rt := profile.Runtime{
		UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome,
		WaylandDisplay: "wayland-0", X11Display: ":0", PipeWire: true, Pulse: true,
	}
	return profile.NewIsolatedSnapshot("ubuntu", "img:1", p, rt)
}

func TestPrepareExecStrictEnvAndRewrites(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	snap := testExecSnapshot(t, env, root)
	fakeRoot := filepath.Join(root, "host")
	makeFile(t, hostPath(fakeRoot, "/run/user/1000/snap.session/.mutter-Xauth"), "xauth-secret")
	rtHost := filepath.Join(env.UserCommon, "runtime", "test")
	session := []string{
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"VTE_VERSION=8400",
		"LANG=en_US.UTF-8",
		"LC_ALL=C.UTF-8",
		"LC_BAD=bad value",
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=/run/user/1000/snap.session/wayland-0",
		"XAUTHORITY=/run/user/1000/snap.session/.mutter-Xauth",
		"PULSE_SERVER=unix:/run/user/1000/pulse/native",
		"PIPEWIRE_RUNTIME_DIR=/run/user/1000",
		"XDG_SESSION_TYPE=wayland",
		"XDG_CURRENT_DESKTOP=ubuntu:GNOME",
		"XDG_SESSION_DESKTOP=ubuntu",
		"XDG_RUNTIME_DIR=/run/user/1000/snap.distrobox",
		"SSH_AUTH_SOCK=/run/user/1000/openssh_agent",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
		"SYSTEMD_EXEC_PID=1",
		"XDG_ACTIVATION_TOKEN=secret-token",
		"ARBITRARY_SECRET=leak",
		"PATH=/evil/snap/bin:/usr/bin",
		"DISTROBOX_SNAP_APP=toolboxd",
		"LD_PRELOAD=/evil.so",
		"TOOLBOX_SESSION_ID=0123456789abcdef0123456789abcdef",
	}
	spec, err := PrepareExec(ExecOptions{
		Env: env, Container: "ubuntu", Snapshot: snap, SessionEnv: session,
		WorkDirHost: env.RealHome, HostRoot: fakeRoot, Podman: "/snap/distrobox/x1/bin/podman",
		RuntimeHostDir: rtHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Argv[0] != "/snap/distrobox/x1/bin/podman" || spec.Argv[1] != "exec" {
		t.Fatalf("argv = %v", spec.Argv)
	}
	joined := strings.Join(spec.Argv, " ")
	for _, want := range []string{
		"--interactive", "--tty", "--user alice", "--workdir /home/alice",
		"--env=HOME=/home/alice", "--env=USER=alice", "--env=LOGNAME=alice",
		"--env=TERM=xterm-256color", "--env=COLORTERM=truecolor",
		"--env=VTE_VERSION=8400",
		"--env=LANG=en_US.UTF-8", "--env=LC_ALL=C.UTF-8",
		"--env=WAYLAND_DISPLAY=/run/user/1000/wayland-0",
		"--env=DISPLAY=:0", "--env=XAUTHORITY=/run/user/1000/Xauthority",
		"--env=PULSE_SERVER=unix:/run/user/1000/pulse/native",
		"--env=PIPEWIRE_RUNTIME_DIR=/run/user/1000",
		"--env=XDG_RUNTIME_DIR=/run/user/1000",
		"--env=DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/toolbox-dbus/bus",
		"--env=DEBIAN_FRONTEND=noninteractive",
		"--env=APT_LISTCHANGES_FRONTEND=none",
		"--env=GSETTINGS_BACKEND=keyfile",
		"--env=XDG_SESSION_TYPE=wayland", "--env=XDG_CURRENT_DESKTOP=ubuntu:GNOME",
		"--env=XDG_SESSION_DESKTOP=ubuntu",
		"--env=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"--env=PWD=/home/alice",
		"--env=TOOLBOX_SESSION_ID=0123456789abcdef0123456789abcdef",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("exec argv missing %q:\n%s", want, joined)
		}
	}
	for _, bad := range []string{
		"SSH_AUTH_SOCK", "unix:path=/run/user/1000/bus", "SYSTEMD_EXEC_PID",
		"XDG_ACTIVATION_TOKEN", "ARBITRARY_SECRET", "LC_BAD", "snap.distrobox",
		"/evil/snap/bin", "/run/user/1000/snap.session", "LD_PRELOAD",
		"TOOLBOX_SESSION_ID=bad",
	} {
		if strings.Contains(joined, bad) {
			t.Errorf("exec argv leaked %q:\n%s", bad, joined)
		}
	}
	for _, e := range spec.ContainerEnv {
		if strings.HasPrefix(e, "SSH_AUTH_SOCK=") || strings.HasPrefix(e, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus") ||
			strings.HasPrefix(e, "ARBITRARY_SECRET=") || strings.HasPrefix(e, "XDG_ACTIVATION_TOKEN=") {
			t.Errorf("container env leaked %q", e)
		}
	}
	if spec.WorkDir != "/home/alice" {
		t.Errorf("container workdir = %q", spec.WorkDir)
	}
	copied, err := os.ReadFile(filepath.Join(rtHost, "Xauthority"))
	if err != nil || string(copied) != "xauth-secret" {
		t.Fatalf("private xauth copy = %q, %v", copied, err)
	}
	procEnv := map[string]string{}
	for _, e := range spec.ProcessEnv {
		if k, v, ok := strings.Cut(e, "="); ok {
			procEnv[k] = v
		}
	}
	for _, bad := range []string{
		"SSH_AUTH_SOCK", "DBUS_SESSION_BUS_ADDRESS", "SYSTEMD_EXEC_PID",
		"XDG_ACTIVATION_TOKEN", "ARBITRARY_SECRET", "LD_PRELOAD",
	} {
		if _, ok := procEnv[bad]; ok {
			t.Errorf("podman process env leaked %s", bad)
		}
	}
	if procEnv["HOME"] != env.UserCommon || procEnv["DISTROBOX_SNAP_APP"] != "toolboxd" {
		t.Errorf("podman process env wrong: %+v", procEnv)
	}
	if procEnv["LD_LIBRARY_PATH"] != snapenv.SnapshotLibraryPath(env.SnapRoot) {
		t.Errorf("podman process LD_LIBRARY_PATH = %q", procEnv["LD_LIBRARY_PATH"])
	}
}

func TestContainerWorkDirSharesAndHome(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	shareSrc := filepath.Join(env.RealHome, "work")
	if err := os.MkdirAll(filepath.Join(shareSrc, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := profile.DefaultIsolated()
	p.Home.Shares = []profile.Share{{Source: "work", Mode: profile.ShareModeRO}}
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice"}
	snap := profile.NewIsolatedSnapshot("ubuntu", "img:1", p, rt)
	got, err := ContainerWorkDir(filepath.Join(shareSrc, "sub"), snap, env, "ubuntu")
	if err != nil || got != "/home/alice/work/sub" {
		t.Fatalf("shared workdir = %q, %v", got, err)
	}
	got, err = ContainerWorkDir(env.RealHome, snap, env, "ubuntu")
	if err != nil || got != "/home/alice" {
		t.Fatalf("home workdir = %q, %v", got, err)
	}
	got, err = ContainerWorkDir(filepath.Join(env.RealHome, "unmapped"), snap, env, "ubuntu")
	if err != nil || got != "/home/alice" {
		t.Fatalf("unmapped private home workdir = %q, %v", got, err)
	}
}

func TestPrepareExecX11DisplayMismatchOmitsX11(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	snap := testExecSnapshot(t, env, root)
	rtHost := filepath.Join(env.UserCommon, "runtime", "mismatch")
	fakeRoot := filepath.Join(root, "host")
	makeFile(t, hostPath(fakeRoot, "/run/user/1000/.Xauthority"), "x")
	spec, err := PrepareExec(ExecOptions{
		Env: env, Container: "ubuntu", Snapshot: snap,
		SessionEnv:  []string{"DISPLAY=:1"},
		WorkDirHost: env.RealHome, HostRoot: fakeRoot,
		RuntimeHostDir: rtHost, Podman: "/bin/podman",
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(spec.Argv, " ")
	if strings.Contains(joined, "--env=DISPLAY") || strings.Contains(joined, "XAUTHORITY") {
		t.Fatalf("mismatched DISPLAY still passed X11 env: %s", joined)
	}
}

func TestEnsureSessionWaitsForSetupAndSurfacesError(t *testing.T) {
	podmanEnv := []string{"HOME=/x"}
	// Use RunnerFunc directly for clarity.
	var calls [][]string
	responses := []RunResult{
		{Stdout: "exited\n"},
		{},
		{Stdout: "distrobox: Starting...\ncontainer_setup_done\n"},
	}
	i := 0
	runner := RunnerFunc(func(ctx context.Context, argv []string, env []string) (RunResult, error) {
		calls = append(calls, append([]string(nil), argv...))
		if i >= len(responses) {
			t.Fatalf("unexpected call %v", argv)
		}
		res := responses[i]
		i++
		return res, nil
	})
	fixed := time.Date(2026, 12, 17, 12, 0, 0, 123456789, time.UTC)
	err := EnsureSession(context.Background(), runner, "podman", "ubuntu", podmanEnv, time.Second, time.Millisecond, func() time.Time { return fixed })
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 {
		t.Fatalf("calls = %v", calls)
	}
	if !reflect.DeepEqual(calls[0], []string{"podman", "inspect", "--type", "container", "--format", "{{.State.Status}}", "ubuntu"}) {
		t.Fatalf("inspect call = %v", calls[0])
	}
	if !reflect.DeepEqual(calls[1], []string{"podman", "start", "ubuntu"}) {
		t.Fatalf("start call = %v", calls[1])
	}
	if !reflect.DeepEqual(calls[2], []string{"podman", "logs", "--since", fixed.Format(time.RFC3339Nano), "ubuntu"}) {
		t.Fatalf("logs call = %v", calls[2])
	}

	// Already-running container: no start, logs without --since.
	calls = nil
	i = 0
	responses = []RunResult{
		{Stdout: "running\n"},
		{Stdout: "container_setup_done\n"},
	}
	if err := EnsureSession(context.Background(), runner, "podman", "ubuntu", podmanEnv, time.Second, time.Millisecond, time.Now); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || !reflect.DeepEqual(calls[1], []string{"podman", "logs", "ubuntu"}) {
		t.Fatalf("already running calls = %v", calls)
	}

	// Error: line fails setup.
	calls = nil
	i = 0
	responses = []RunResult{
		{Stdout: "running\n"},
		{Stdout: "distrobox: ...\nError: package setup failed\n"},
	}
	if err := EnsureSession(context.Background(), runner, "podman", "ubuntu", podmanEnv, time.Second, time.Millisecond, time.Now); err == nil || !strings.Contains(err.Error(), "package setup failed") {
		t.Fatalf("setup error = %v", err)
	}

	// Container stopped during setup.
	calls = nil
	i = 0
	responses = []RunResult{
		{Stdout: "exited\n"},
		{},
		{},
		{Stdout: "exited\n"},
		{Stderr: "fatal log\n"},
	}
	if err := EnsureSession(context.Background(), runner, "podman", "ubuntu", podmanEnv, time.Second, time.Millisecond, time.Now); err == nil || !strings.Contains(err.Error(), "stopped during setup") {
		t.Fatalf("stopped error = %v", err)
	}
}

func TestExecPreservesExactExitStatus(t *testing.T) {
	dir := shortTempDir(t)
	script := filepath.Join(dir, "fake-podman")
	content := "#!/bin/sh\ncase \"$1\" in\n  exec) exit 42 ;;\n  *) exit 99 ;;\nesac\n"
	makeFile(t, script, content)
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	snap := testExecSnapshot(t, env, root)
	spec, err := PrepareExec(ExecOptions{
		Env: env, Container: "ubuntu", Snapshot: snap,
		SessionEnv:  []string{"TERM=xterm", "SSH_AUTH_SOCK=/secret"},
		WorkDirHost: env.RealHome, Podman: script,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Env = spec.ProcessEnv
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("exec err=%v output=%q, want exit 42", err, out)
	}
}

func TestBuildCreateArgsDBusNoneOmitsProxyMountAndEnv(t *testing.T) {
	env := snapenv.Env{
		SnapRoot:   "/snap/distrobox/x1",
		UserCommon: "/home/alice/snap/distrobox/common",
		RealHome:   "/home/alice",
		App:        "toolboxd",
	}
	p := profile.DefaultIsolated()
	p.DBus.Mode = profile.DBusModeNone
	p.Devices.GPU = false
	spec := CreateSpec{
		Env: env, Container: "box", Image: "img:1",
		User:           User{Name: "alice", UID: 1000, GID: 1000, Home: "/home/alice", ShellName: "bash"},
		Profile:        p,
		HostHome:       "/home/alice",
		IsolatedHome:   "/home/alice/snap/distrobox/common/homes/unused",
		RuntimeHostDir: "/home/alice/snap/distrobox/common/runtime/box",
	}
	got, err := BuildCreateArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(got, " ")
	for _, forbidden := range []string{"toolbox-dbus", "DBUS_SESSION_BUS_ADDRESS", "dbus-proxy"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("dbus.mode=none args contain %q: %v", forbidden, got)
		}
	}
	if !strings.Contains(joined, "DEBIAN_FRONTEND=noninteractive") || !strings.Contains(joined, "APT_LISTCHANGES_FRONTEND=none") {
		t.Errorf("dbus.mode=none create args missing apt noninteractive env: %v", got)
	}
}

func TestCreatorCreatesDBusProxyDirAndMount(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	fakeRoot := filepath.Join(root, "host")
	runtimeBase := filepath.Join(root, "runuser")
	p := profile.DefaultIsolated()
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.Display.Wayland = false
	p.Devices.GPU = false
	runner := &recordingRunner{}
	c := &Creator{
		Env:         env,
		Podman:      "/snap/distrobox/x1/bin/podman",
		BaseEnv:     []string{"DISTROBOX_SNAP_APP=toolboxd"},
		Runner:      runner,
		UID:         1000,
		GID:         1000,
		HostRoot:    fakeRoot,
		RuntimeBase: runtimeBase,
	}
	if err := c.CreateWithProfile(context.Background(), CreateOptions{Container: "ubuntu", Image: "img:1"}, p); err != nil {
		t.Fatal(err)
	}
	proxyDir := filepath.Join(runtimeBase, "snap.distrobox", "dbus-proxy", "ubuntu")
	info, err := os.Stat(proxyDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("proxy dir = %v, %v, want 0700 dir", info, err)
	}
	rtHost, _ := env.ContainerRuntimePath("ubuntu")
	placeholder := filepath.Join(rtHost, "toolbox-dbus")
	if info, err := os.Stat(placeholder); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("runtime dbus placeholder = %v, %v, want 0700 dir", info, err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("runner calls = %d", len(runner.calls))
	}
	joined := strings.Join(runner.calls[0].argv, " ")
	for _, want := range []string{
		"--env DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/toolbox-dbus/bus",
		"--volume " + proxyDir + ":/run/user/1000/toolbox-dbus:ro,rprivate",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("create argv missing %q: %v", want, runner.calls[0].argv)
		}
	}
	snapPath, _ := env.ContainerProfilePath("ubuntu")
	snap, err := profile.LoadSnapshot(snapPath, "ubuntu", env.RealHome)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Sandbox == nil || snap.Sandbox.DBus.Mode != profile.DBusModeProxy || len(snap.Sandbox.DBus.Allow) == 0 {
		t.Fatalf("snapshot dbus profile = %+v", snap.Sandbox.DBus)
	}
}

func TestCreatorCreateUsesMatchingProfileDefaults(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	if err := os.MkdirAll(filepath.Join(env.RealHome, "Documents"), 0o755); err != nil {
		t.Fatal(err)
	}
	runtimeBase := filepath.Join(root, "runuser")
	fakeRoot := filepath.Join(root, "host")
	newCreator := func(runner *recordingRunner) *Creator {
		return &Creator{
			Env:         env,
			Podman:      "/snap/distrobox/x1/bin/podman",
			BaseEnv:     []string{"DISTROBOX_SNAP_APP=toolboxd"},
			Runner:      runner,
			UID:         1000,
			GID:         1000,
			HostRoot:    fakeRoot,
			RuntimeBase: runtimeBase,
		}
	}

	strictRunner := &recordingRunner{}
	if err := newCreator(strictRunner).Create(context.Background(), CreateOptions{
		Container: "strictbox", Image: "img:1", Profile: profile.ProfileStrict,
	}); err != nil {
		t.Fatalf("Create strict: %v", err)
	}
	if len(strictRunner.calls) != 1 {
		t.Fatalf("strict create calls = %d", len(strictRunner.calls))
	}
	strictArgs := strings.Join(strictRunner.calls[0].argv, " ")
	if !strings.Contains(strictArgs, "--label distrobox.snap.profile=strict") {
		t.Errorf("strict Create argv missing strict label: %s", strictArgs)
	}
	if strings.Contains(strictArgs, ":/home/alice/Documents") || strings.Contains(strictArgs, ":/home/alice/Shared") {
		t.Errorf("strict Create mounted default profile shares: %s", strictArgs)
	}
	if _, err := os.Lstat(filepath.Join(env.RealHome, "Shared")); !os.IsNotExist(err) {
		t.Errorf("strict Create created host Shared: %v", err)
	}
	strictSnapPath, _ := env.ContainerProfilePath("strictbox")
	strictSnap, err := profile.LoadSnapshot(strictSnapPath, "strictbox", env.RealHome)
	if err != nil {
		t.Fatalf("load strict snapshot: %v", err)
	}
	if strictSnap.Profile != profile.ProfileStrict || len(strictSnap.Sandbox.Home.Shares) != 0 {
		t.Fatalf("strict snapshot = %+v shares=%+v", strictSnap, strictSnap.Sandbox.Home.Shares)
	}

	defaultRunner := &recordingRunner{}
	if err := newCreator(defaultRunner).Create(context.Background(), CreateOptions{
		Container: "defaultbox", Image: "img:1", Profile: profile.ProfileDefault,
	}); err != nil {
		t.Fatalf("Create default: %v", err)
	}
	if len(defaultRunner.calls) != 1 {
		t.Fatalf("default create calls = %d", len(defaultRunner.calls))
	}
	defaultArgs := strings.Join(defaultRunner.calls[0].argv, " ")
	if !strings.Contains(defaultArgs, "--label distrobox.snap.profile=default") {
		t.Errorf("default Create argv missing default label: %s", defaultArgs)
	}
	if !strings.Contains(defaultArgs, "--volume "+filepath.Join(env.RealHome, "Shared")+":/home/alice/Shared:rprivate") {
		t.Errorf("default Create argv missing Shared share: %s", defaultArgs)
	}
	if strings.Contains(defaultArgs, ":/home/alice/Documents") {
		t.Errorf("default Create mounted non-default Documents share: %s", defaultArgs)
	}
	if info, err := os.Lstat(filepath.Join(env.RealHome, "Shared")); err != nil || !info.IsDir() {
		t.Errorf("default Create did not create host Shared: %v, %v", info, err)
	}
	defaultSnapPath, _ := env.ContainerProfilePath("defaultbox")
	defaultSnap, err := profile.LoadSnapshot(defaultSnapPath, "defaultbox", env.RealHome)
	if err != nil {
		t.Fatalf("load default snapshot: %v", err)
	}
	if defaultSnap.Profile != profile.ProfileDefault || len(defaultSnap.Sandbox.Home.Shares) != len(profile.DefaultHomeShares()) {
		t.Fatalf("default snapshot = %+v shares=%+v", defaultSnap, defaultSnap.Sandbox.Home.Shares)
	}

	badRunner := &recordingRunner{}
	if err := newCreator(badRunner).Create(context.Background(), CreateOptions{
		Container: "badbox", Image: "img:1", Profile: profile.ProfileClassic,
	}); err == nil {
		t.Fatal("Create accepted classic profile")
	}
	if len(badRunner.calls) != 0 {
		t.Fatalf("Create ran podman for classic profile: %v", badRunner.calls)
	}
}

func TestPrepareExecDBusModeProxyAndNone(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	snap := testExecSnapshot(t, env, root)
	hostDBus := "unix:path=/run/user/1000/bus"
	session := []string{"TERM=xterm", "DBUS_SESSION_BUS_ADDRESS=" + hostDBus, "SSH_AUTH_SOCK=/secret"}
	spec, err := PrepareExec(ExecOptions{
		Env: env, Container: "ubuntu", Snapshot: snap, SessionEnv: session,
		WorkDirHost: env.RealHome, Podman: "/bin/podman",
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(spec.Argv, " ")
	if !strings.Contains(joined, "--env=DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/toolbox-dbus/bus") {
		t.Fatalf("proxy exec env missing container bus address: %s", joined)
	}
	if strings.Contains(joined, "DBUS_SESSION_BUS_ADDRESS="+hostDBus) {
		t.Fatalf("proxy exec env leaked host bus address: %s", joined)
	}
	if !strings.Contains(joined, "--env=XDG_RUNTIME_DIR=/run/user/1000") {
		t.Fatalf("proxy exec env missing container runtime dir: %s", joined)
	}
	if strings.Contains(joined, "SSH_AUTH_SOCK") {
		t.Fatalf("exec env leaked SSH_AUTH_SOCK: %s", joined)
	}

	// mode none: no D-Bus env at all, host DBUS_SESSION_BUS_ADDRESS never passed.
	snapNone := snap
	pNone := *snap.Sandbox
	pNone.DBus.Mode = profile.DBusModeNone
	snapNone.Sandbox = &pNone
	specNone, err := PrepareExec(ExecOptions{
		Env: env, Container: "ubuntu", Snapshot: snapNone, SessionEnv: session,
		WorkDirHost: env.RealHome, Podman: "/bin/podman",
	})
	if err != nil {
		t.Fatal(err)
	}
	joinedNone := strings.Join(specNone.Argv, " ")
	if strings.Contains(joinedNone, "DBUS_SESSION_BUS_ADDRESS") {
		t.Fatalf("mode none passed DBUS_SESSION_BUS_ADDRESS: %s", joinedNone)
	}
	if !strings.Contains(joinedNone, "--env=XDG_RUNTIME_DIR=/run/user/1000") {
		t.Fatalf("mode none missing XDG_RUNTIME_DIR: %s", joinedNone)
	}
	if !strings.Contains(joinedNone, "--env=GSETTINGS_BACKEND=keyfile") {
		t.Fatalf("mode none missing GSETTINGS_BACKEND=keyfile: %s", joinedNone)
	}
	if !strings.Contains(joinedNone, "--env=DEBIAN_FRONTEND=noninteractive") ||
		!strings.Contains(joinedNone, "--env=APT_LISTCHANGES_FRONTEND=none") {
		t.Fatalf("mode none missing apt noninteractive env: %s", joinedNone)
	}
}
