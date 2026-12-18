package server_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/containerlock"
	"github.com/canonical/distrobox-snap/internal/dbusproxy"
	"github.com/canonical/distrobox-snap/internal/isolated"
	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/server"
	"github.com/canonical/distrobox-snap/internal/snapenv"
)

func isolatedTestSnapEnv(t *testing.T) snapenv.Env {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home", "alice")
	common := filepath.Join(home, "snap", "distrobox", "common")
	snapRoot := filepath.Join(root, "snaproot")
	scripts := filepath.Join(common, "distrobox-scripts")
	for _, d := range []string{
		home, common, scripts,
		filepath.Join(snapRoot, "bin"),
		filepath.Join(snapRoot, "etc", "containers"),
		filepath.Join(snapRoot, "usr", "share", "containers"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(scripts, "distrobox-init"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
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

func writeIsolatedConfig(t *testing.T, env snapenv.Env, modify func(*profile.SandboxProfile)) string {
	t.Helper()
	cfg := profile.Default()
	if modify != nil {
		modify(&cfg.Default)
	}
	path := env.ProfileConfigPath()
	if err := profile.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	return path
}

func minimalIsolatedProfile() profile.SandboxProfile {
	p := profile.DefaultStrict()
	p.Devices.GPU = false
	p.Display.Wayland = false
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.DBus.Mode = profile.DBusModeNone
	return p
}

func writeSnapshotFor(t *testing.T, env snapenv.Env, container string, p profile.SandboxProfile, rt profile.Runtime) {
	t.Helper()
	snap := profile.NewIsolatedSnapshot(container, "localhost/ubuntu-toolbox:26.04", p, rt)
	path, err := env.ContainerProfilePath(container)
	if err != nil {
		t.Fatal(err)
	}
	if err := profile.SaveSnapshot(path, snap); err != nil {
		t.Fatal(err)
	}
}

func TestDistroboxBackendAutoCreatesIsolatedByDefault(t *testing.T) {
	env := isolatedTestSnapEnv(t)
	p := minimalIsolatedProfile()
	configPath := writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = p })
	var mu sync.Mutex
	created := false
	var calls []string
	createLock := filepath.Join(t.TempDir(), "create.lock")
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		mu.Lock()
		defer mu.Unlock()
		cmd := strings.Join(argv, " ")
		calls = append(calls, cmd)
		switch {
		case cmd == "podman container exists ubuntu":
			if created {
				return server.RunResult{ExitCode: 0}, nil
			}
			return server.RunResult{ExitCode: 1}, nil
		case cmd == "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 0}, nil
		case strings.Contains(cmd, " create "):
			created = true
			for _, want := range []string{
				"--name ubuntu",
				"--label distrobox.snap.profile=default",
				"--label distrobox.snap.profile.schema=2",
				"--label manager=distrobox",
				"--label distrobox.version=2",
				"--label distrobox.unshare_groups=0",
				"--userns keep-id:size=65536",
				"--user root:root",
				"--cap-add SYS_ADMIN",
				"--entrypoint /usr/bin/entrypoint",
				"/dev/null:/run/.distrobox.rootless:ro",
				"HOME=/home/alice",
				"CONTAINER_ID=ubuntu",
				"TERMINFO_DIRS=/usr/share/terminfo",
			} {
				if !strings.Contains(cmd, want) {
					t.Errorf("isolated create argv missing %q: %s", want, cmd)
				}
			}
			for _, bad := range []string{
				"--privileged", "--pid=host", "--ipc=host", "--network host",
				"label=disable", "apparmor=unconfined", "unmask=all", "/run/host",
				"distrobox-host-exec", "distrobox-export",
			} {
				if strings.Contains(cmd, bad) {
					t.Errorf("isolated create argv contains forbidden %q: %s", bad, cmd)
				}
			}
			envMap := mapOf(commandEnv)
			for _, secret := range []string{"SSH_AUTH_SOCK", "DBUS_SESSION_BUS_ADDRESS", "ARBITRARY_SECRET", "SNAP"} {
				if _, ok := envMap[secret]; ok {
					t.Errorf("isolated create env leaked %s", secret)
				}
			}
			return server.RunResult{ExitCode: 0}, nil
		case cmd == "podman inspect --type container --format {{.State.Status}} ubuntu":
			return server.RunResult{Stdout: "running\n"}, nil
		case cmd == "podman logs ubuntu":
			return server.RunResult{Stdout: "container_setup_done\n"}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	ensurer := &fakeSeedEnsurer{ensure: func(ctx context.Context, image, container string) error {
		f, err := os.OpenFile(createLock, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		_ = f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("create lock not held during seed import: %v", err)
		}
		return nil
	}}
	snapEnv := env
	b := &server.DistroboxBackend{
		Binary:            "distrobox-wrapper",
		PodmanBinary:      "podman",
		Env:               []string{"HOME=" + env.RealHome, "DISTROBOX_SNAP_APP=toolboxd"},
		SnapEnv:           &snapEnv,
		ProfileConfigPath: configPath,
		WorkDir:           env.RealHome,
		LockPath:          createLock,
		SeedImporter:      ensurer,
		Runner:            runner,
		UID:               1000,
		GID:               1000,
		HostRoot:          "/",
		SetupPollInterval: 1,
	}
	sessionEnv := []string{
		"HOME=" + env.RealHome,
		"TERM=xterm-256color",
		"SSH_AUTH_SOCK=/run/user/1000/openssh_agent",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
		"ARBITRARY_SECRET=leak",
		"DISTROBOX_SNAP_APP=toolboxd",
	}
	cmd, err := b.CommandWithEnv("ubuntu", sessionEnv)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Args) < 2 || cmd.Args[0] != "podman" || cmd.Args[1] != "exec" {
		t.Fatalf("isolated session command = %v", cmd.Args)
	}
	if cmd.Dir != env.RealHome {
		t.Fatalf("cmd.Dir = %q, want %q", cmd.Dir, env.RealHome)
	}
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, "--user alice") || !strings.Contains(joined, "--workdir /home/alice") {
		t.Fatalf("isolated exec argv missing user/workdir: %v", cmd.Args)
	}
	for _, bad := range []string{"SSH_AUTH_SOCK", "DBUS_SESSION_BUS_ADDRESS", "ARBITRARY_SECRET"} {
		if strings.Contains(joined, bad) {
			t.Errorf("isolated exec argv leaked %s: %s", bad, joined)
		}
	}
	cmdEnv := mapOf(cmd.Env)
	for _, secret := range []string{"SSH_AUTH_SOCK", "DBUS_SESSION_BUS_ADDRESS", "ARBITRARY_SECRET"} {
		if _, ok := cmdEnv[secret]; ok {
			t.Errorf("isolated exec process env leaked %s", secret)
		}
	}
	if calls := ensurer.recorded(); len(calls) != 1 || calls[0].image != server.DefaultToolboxImage || calls[0].container != "ubuntu" {
		t.Fatalf("seed calls = %+v", calls)
	}
	snapPath, _ := env.ContainerProfilePath("ubuntu")
	snap, err := profile.LoadSnapshot(snapPath, "ubuntu", env.RealHome)
	if err != nil {
		t.Fatalf("snapshot after isolated auto-create: %v", err)
	}
	if snap.Profile != profile.ProfileDefault || snap.Runtime.User != "alice" || snap.Sandbox == nil {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestDistroboxBackendExistingContainerRoutingByLabel(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
	}{
		{"legacy unlabeled classic", nil},
		{"explicit classic", map[string]string{"distrobox.snap.profile": "classic"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{run: func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
				cmd := strings.Join(argv, " ")
				switch cmd {
				case "podman container exists ubuntu":
					return server.RunResult{ExitCode: 0}, nil
				case "podman inspect --type container --format json ubuntu":
					return inspectLabelsResult(tc.labels), nil
				default:
					t.Fatalf("unexpected command %q (legacy/classic must not be recreated)", argv)
					return server.RunResult{}, nil
				}
			}}
			b := &server.DistroboxBackend{
				Binary:            "distrobox-wrapper",
				PodmanBinary:      "podman",
				Env:               []string{"HOME=/home/alice", "DISTROBOX_SNAP_APP=toolboxd"},
				ProfileConfigPath: classicProfileConfig(t),
				Runner:            runner,
			}
			cmd, err := b.Command("ubuntu")
			if err != nil {
				t.Fatal(err)
			}
			if len(cmd.Args) != 3 || cmd.Args[0] != "distrobox-wrapper" || cmd.Args[1] != "enter" || cmd.Args[2] != "ubuntu" {
				t.Fatalf("classic route command = %v", cmd.Args)
			}
			if calls := runner.recorded(); len(calls) != 2 {
				t.Fatalf("calls = %v, want exists+inspect only", calls)
			}
		})
	}
}

func TestDistroboxBackendExistingIsolatedLabelUsesDirectExecEvenWithClassicDefault(t *testing.T) {
	env := isolatedTestSnapEnv(t)
	p := minimalIsolatedProfile()
	configPath := writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = p })
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	writeSnapshotFor(t, env, "ubuntu", p, rt)
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		cmd := strings.Join(argv, " ")
		switch cmd {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 0}, nil
		case "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(map[string]string{"distrobox.snap.profile": "isolated"}), nil
		case "podman inspect --type container --format {{.State.Status}} ubuntu":
			return server.RunResult{Stdout: "running\n"}, nil
		case "podman logs ubuntu":
			return server.RunResult{Stdout: "container_setup_done\n"}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	snapEnv := env
	b := &server.DistroboxBackend{
		Binary:            "distrobox-wrapper",
		PodmanBinary:      "podman",
		Env:               []string{"HOME=" + env.RealHome, "DISTROBOX_SNAP_APP=toolboxd"},
		SnapEnv:           &snapEnv,
		ProfileConfigPath: configPath,
		WorkDir:           env.RealHome,
		Runner:            runner,
		UID:               1000,
		GID:               1000,
	}
	cmd, err := b.CommandWithEnv("ubuntu", []string{"HOME=" + env.RealHome, "TERM=xterm"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Args) < 2 || cmd.Args[0] != "podman" || cmd.Args[1] != "exec" {
		t.Fatalf("command = %v, want direct podman exec", cmd.Args)
	}
}

func TestDistroboxBackendIsolatedDirectExecExitStatus(t *testing.T) {
	env := isolatedTestSnapEnv(t)
	p := minimalIsolatedProfile()
	configPath := writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = p })
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	writeSnapshotFor(t, env, "ubuntu", p, rt)
	script := filepath.Join(t.TempDir(), "fake-podman")
	content := `#!/bin/sh
case "$*" in
  "container exists ubuntu") exit 0 ;;
  "inspect --type container --format json ubuntu")
    printf '%s' '[{"Config":{"Labels":{"distrobox.snap.profile":"isolated"}}}]' ;;
  "inspect --type container --format {{.State.Status}} ubuntu") echo running ;;
  logs*) echo container_setup_done ;;
  exec*) exit 42 ;;
  *) exit 99 ;;
esac
`
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	snapEnv := env
	b := &server.DistroboxBackend{
		PodmanBinary:      script,
		SnapEnv:           &snapEnv,
		ProfileConfigPath: configPath,
		WorkDir:           env.RealHome,
		UID:               1000,
		GID:               1000,
	}
	sessionEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + env.RealHome,
		"TERM=xterm-256color",
		"SSH_AUTH_SOCK=/secret",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
	}
	cmd, err := b.CommandWithEnv("ubuntu", sessionEnv)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, "--user alice") || !strings.Contains(joined, "--env=TERM=xterm-256color") {
		t.Fatalf("direct exec args = %v", cmd.Args)
	}
	if strings.Contains(joined, "SSH_AUTH_SOCK") || strings.Contains(joined, "DBUS_SESSION_BUS_ADDRESS") {
		t.Fatalf("direct exec args leaked secrets: %v", cmd.Args)
	}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
			t.Fatalf("direct podman exec exit = %v, want 42", err)
		}
	} else {
		t.Fatal("direct podman exec exited 0, want 42")
	}
}

func TestDistroboxBackendIsolatedRejectsMissingSnapshot(t *testing.T) {
	env := isolatedTestSnapEnv(t)
	p := minimalIsolatedProfile()
	configPath := writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = p })
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		cmd := strings.Join(argv, " ")
		switch cmd {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 0}, nil
		case "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(map[string]string{"distrobox.snap.profile": "isolated"}), nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	snapEnv := env
	b := &server.DistroboxBackend{
		PodmanBinary:      "podman",
		SnapEnv:           &snapEnv,
		ProfileConfigPath: configPath,
		WorkDir:           env.RealHome,
		Runner:            runner,
		UID:               1000,
		GID:               1000,
	}
	if _, err := b.CommandWithEnv("ubuntu", []string{"HOME=" + env.RealHome}); err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("missing snapshot error = %v", err)
	}
}

func TestBuildChildEnvStillPreservesClassicBaseAndClientOverlay(t *testing.T) {
	// Regression check that altering isolated exec environment did not change
	// the shared BuildChildEnv behavior used by classic sessions.
	env, err := server.BuildChildEnv([]string{"PATH=/bin", "DBUS_SESSION_BUS_ADDRESS=unix:path=/x"}, []protocol.EnvVar{{Key: "TERM", Value: "xterm"}})
	if err != nil {
		t.Fatal(err)
	}
	m := mapOf(env)
	if m["TERM"] != "xterm" || m["DBUS_SESSION_BUS_ADDRESS"] != "unix:path=/x" {
		t.Fatalf("BuildChildEnv = %v", env)
	}
}

func makeBackendFakeProxy(t *testing.T, fail bool) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "xdg-dbus-proxy")
	content := "#!/bin/sh\n: > \"$3\"\nprintf x >&3\nwhile :; do sleep 1; done\n"
	if fail {
		content = "#!/bin/sh\necho backend fake proxy failure >&2\nexit 9\n"
	}
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func TestDistroboxBackendStartsDBusProxyBeforeIsolatedExec(t *testing.T) {
	env := isolatedTestSnapEnv(t)
	p := minimalIsolatedProfile()
	p.DBus.Mode = profile.DBusModeProxy
	p.DBus.Allow = []string{"org.freedesktop.Notifications", "org.mpris.MediaPlayer2.*"}
	configPath := writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = p })
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	writeSnapshotFor(t, env, "ubuntu", p, rt)
	runtimeBase := t.TempDir()
	proxyScript := makeBackendFakeProxy(t, false)
	proxyDir := filepath.Join(runtimeBase, "snap.distrobox", "dbus-proxy", "ubuntu")
	socket := filepath.Join(proxyDir, "bus")
	proxyMgr, err := dbusproxy.NewManager(dbusproxy.Config{
		Env:             env,
		UID:             1000,
		Binary:          proxyScript,
		RuntimeBase:     runtimeBase,
		ReadyTimeout:    time.Second,
		StopTimeout:     100 * time.Millisecond,
		MonitorInterval: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyMgr.Close() })

	sawProxyBeforeExec := false
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		cmd := strings.Join(argv, " ")
		switch cmd {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 0}, nil
		case "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(map[string]string{"distrobox.snap.profile": "isolated"}), nil
		case "podman inspect --type container --format {{.State.Status}} ubuntu":
			if _, err := os.Lstat(socket); err != nil {
				t.Errorf("proxy socket/readiness missing before container start: %v", err)
			} else {
				sawProxyBeforeExec = true
			}
			return server.RunResult{Stdout: "running\n"}, nil
		case "podman logs ubuntu":
			return server.RunResult{Stdout: "container_setup_done\n"}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	snapEnv := env
	b := &server.DistroboxBackend{
		PodmanBinary:      "podman",
		SnapEnv:           &snapEnv,
		ProfileConfigPath: configPath,
		ProxyManager:      proxyMgr,
		WorkDir:           env.RealHome,
		Runner:            runner,
		UID:               1000,
		GID:               1000,
		SetupPollInterval: 1,
	}
	sessionEnv := []string{
		"HOME=" + env.RealHome,
		"TERM=xterm-256color",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
		"SSH_AUTH_SOCK=/secret",
	}
	cmd, err := b.CommandWithEnv("ubuntu", sessionEnv)
	if err != nil {
		t.Fatal(err)
	}
	if !sawProxyBeforeExec {
		t.Fatal("proxy was not started before container start/exec")
	}
	joined := strings.Join(cmd.Args, " ")
	if !strings.Contains(joined, "--env=DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/toolbox-dbus/bus") {
		t.Fatalf("isolated exec missing proxy bus env: %v", cmd.Args)
	}
	if strings.Contains(joined, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus") {
		t.Fatalf("isolated exec leaked host bus env: %v", cmd.Args)
	}
	if strings.Contains(joined, "SSH_AUTH_SOCK") {
		t.Fatalf("isolated exec leaked SSH_AUTH_SOCK: %v", cmd.Args)
	}
	info, err := os.Stat(proxyDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("proxy dir = %v, %v, want 0700 dir", info, err)
	}
}

func TestDistroboxBackendDBusProxyFailureStopsSession(t *testing.T) {
	env := isolatedTestSnapEnv(t)
	p := minimalIsolatedProfile()
	p.DBus.Mode = profile.DBusModeProxy
	configPath := writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = p })
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	writeSnapshotFor(t, env, "ubuntu", p, rt)
	proxyMgr, err := dbusproxy.NewManager(dbusproxy.Config{
		Env:             env,
		UID:             1000,
		Binary:          makeBackendFakeProxy(t, true),
		RuntimeBase:     t.TempDir(),
		ReadyTimeout:    time.Second,
		StopTimeout:     100 * time.Millisecond,
		MonitorInterval: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyMgr.Close() })
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		cmd := strings.Join(argv, " ")
		switch cmd {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 0}, nil
		case "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(map[string]string{"distrobox.snap.profile": "isolated"}), nil
		default:
			t.Fatalf("session proceeded despite proxy failure: %q", argv)
			return server.RunResult{}, nil
		}
	}}
	snapEnv := env
	b := &server.DistroboxBackend{
		PodmanBinary:      "podman",
		SnapEnv:           &snapEnv,
		ProfileConfigPath: configPath,
		ProxyManager:      proxyMgr,
		WorkDir:           env.RealHome,
		Runner:            runner,
		UID:               1000,
		GID:               1000,
	}
	_, err = b.CommandWithEnv("ubuntu", []string{"HOME=" + env.RealHome, "TERM=xterm"})
	if err == nil || !strings.Contains(err.Error(), "start isolated D-Bus proxy") || !strings.Contains(err.Error(), "backend fake proxy failure") {
		t.Fatalf("proxy failure error = %v", err)
	}
}

func TestDistroboxBackendProxyModeRequiresManager(t *testing.T) {
	env := isolatedTestSnapEnv(t)
	p := minimalIsolatedProfile()
	p.DBus.Mode = profile.DBusModeProxy
	configPath := writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = p })
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	writeSnapshotFor(t, env, "ubuntu", p, rt)
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		cmd := strings.Join(argv, " ")
		switch cmd {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 0}, nil
		case "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(map[string]string{"distrobox.snap.profile": "isolated"}), nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	snapEnv := env
	b := &server.DistroboxBackend{
		PodmanBinary:      "podman",
		SnapEnv:           &snapEnv,
		ProfileConfigPath: configPath,
		WorkDir:           env.RealHome,
		Runner:            runner,
		UID:               1000,
		GID:               1000,
	}
	if _, err := b.CommandWithEnv("ubuntu", []string{"HOME=" + env.RealHome, "TERM=xterm"}); err == nil || !strings.Contains(err.Error(), "proxy manager is not configured") {
		t.Fatalf("missing proxy manager error = %v", err)
	}
}

func TestDistroboxBackendReconcilesV2ShareChangesPreservingPrivateHome(t *testing.T) {
	env := isolatedTestSnapEnv(t)
	documents := filepath.Join(env.RealHome, "Documents")
	if err := os.MkdirAll(documents, 0o755); err != nil {
		t.Fatal(err)
	}
	oldProfile := minimalIsolatedProfile()
	oldProfile.Home.Shares = []profile.Share{{Source: "Documents", Mode: profile.ShareModeRW}}
	writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = oldProfile })
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	oldHash, err := isolated.ComputeConfigHash(env.RealHome, profile.ProfileDefault, oldProfile)
	if err != nil {
		t.Fatal(err)
	}
	snapPath, _ := env.ContainerProfilePath("ubuntu")
	if err := profile.SaveSnapshot(snapPath, profile.NewSnapshot("ubuntu", "localhost/ubuntu-toolbox:26.04", profile.ProfileDefault, oldProfile, rt, oldHash)); err != nil {
		t.Fatal(err)
	}
	privateHome, _ := env.ContainerHomePath("ubuntu")
	if err := os.MkdirAll(privateHome, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(privateHome, "keep.txt")
	if err := os.WriteFile(keep, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	newProfile := minimalIsolatedProfile()
	newProfile.Home.Shares = []profile.Share{{Source: "Documents", Mode: profile.ShareModeRO}}
	writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = newProfile })

	removed := false
	created := false
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		cmd := strings.Join(argv, " ")
		switch {
		case cmd == "podman container exists ubuntu":
			return server.RunResult{ExitCode: 0}, nil
		case cmd == "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(map[string]string{
				"distrobox.snap.profile":        "default",
				"distrobox.snap.profile.schema": "2",
			}), nil
		case cmd == "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 0}, nil
		case !removed && cmd == "podman rm -f ubuntu":
			removed = true
			return server.RunResult{ExitCode: 0}, nil
		case !created && strings.Contains(cmd, " create "):
			if !removed {
				t.Fatalf("create ran before rm -f")
			}
			created = true
			joined := cmd
			for _, want := range []string{
				"--label distrobox.snap.profile=default",
				"--label distrobox.snap.profile.schema=2",
				"--volume " + documents + ":/home/alice/Documents:ro,rprivate",
				"--shm-size 512m",
			} {
				if !strings.Contains(joined, want) {
					t.Errorf("reconciled create missing %q: %s", want, joined)
				}
			}
			return server.RunResult{ExitCode: 0}, nil
		case cmd == "podman inspect --type container --format {{.State.Status}} ubuntu":
			return server.RunResult{Stdout: "running\n"}, nil
		case cmd == "podman logs ubuntu":
			return server.RunResult{Stdout: "container_setup_done\n"}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	snapEnv := env
	b := &server.DistroboxBackend{
		PodmanBinary:      "podman",
		SnapEnv:           &snapEnv,
		ProfileConfigPath: env.ProfileConfigPath(),
		WorkDir:           env.RealHome,
		Runner:            runner,
		UID:               1000,
		GID:               1000,
		SetupPollInterval: 1,
	}
	if _, err := b.CommandWithEnv("ubuntu", []string{"HOME=" + env.RealHome, "TERM=xterm"}); err != nil {
		t.Fatal(err)
	}
	if !removed || !created {
		t.Fatalf("share mode change did not recreate the container (removed=%v created=%v)", removed, created)
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "preserve" {
		t.Fatalf("private home not preserved: %q, %v", data, err)
	}
	updated, err := profile.LoadSnapshot(snapPath, "ubuntu", env.RealHome)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ConfigHash == "" || updated.ConfigHash == oldHash || updated.Sandbox == nil || updated.Sandbox.Home.Shares[0].Mode != profile.ShareModeRO {
		t.Fatalf("updated snapshot = %+v", updated)
	}

	// Unchanged configuration on the next enter does not remove/recreate.
	callsBefore := len(runner.recorded())
	if _, err := b.CommandWithEnv("ubuntu", []string{"HOME=" + env.RealHome, "TERM=xterm"}); err != nil {
		t.Fatal(err)
	}
	for _, call := range runner.recorded()[callsBefore:] {
		joined := strings.Join(call.argv, " ")
		if strings.Contains(joined, " rm ") || strings.Contains(joined, " create ") || strings.Contains(joined, " image exists ") {
			t.Fatalf("unchanged config triggered reconcile command %q", joined)
		}
	}
}

func TestDistroboxBackendReconcileLockProtectsFromProxyScanner(t *testing.T) {
	env := isolatedTestSnapEnv(t)
	documents := filepath.Join(env.RealHome, "Documents")
	if err := os.MkdirAll(documents, 0o755); err != nil {
		t.Fatal(err)
	}
	oldProfile := minimalIsolatedProfile()
	oldProfile.DBus.Mode = profile.DBusModeProxy
	oldProfile.Home.Shares = []profile.Share{{Source: "Documents", Mode: profile.ShareModeRW}}
	writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = oldProfile })
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: env.RealHome}
	oldHash, err := isolated.ComputeConfigHash(env.RealHome, profile.ProfileDefault, oldProfile)
	if err != nil {
		t.Fatal(err)
	}
	snapPath, _ := env.ContainerProfilePath("ubuntu")
	if err := profile.SaveSnapshot(snapPath, profile.NewSnapshot("ubuntu", "localhost/ubuntu-toolbox:26.04", profile.ProfileDefault, oldProfile, rt, oldHash)); err != nil {
		t.Fatal(err)
	}
	privateHome, _ := env.ContainerHomePath("ubuntu")
	if err := os.MkdirAll(privateHome, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(privateHome, "keep.txt")
	if err := os.WriteFile(keep, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	newProfile := oldProfile
	newProfile.Home.Shares = []profile.Share{{Source: "Documents", Mode: profile.ShareModeRO}}
	writeIsolatedConfig(t, env, func(ip *profile.SandboxProfile) { *ip = newProfile })

	runtimeBase := t.TempDir()
	proxyDir := filepath.Join(runtimeBase, "snap.distrobox", "dbus-proxy", "ubuntu")
	if err := os.MkdirAll(proxyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	present := true
	removed := false
	created := false
	lockHeldOnRm := false
	lockHeldOnCreate := false
	snapshotSurvivedGap := false
	proxySurvivedCreate := false
	lockPath, err := env.ContainerLockPath("ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	probeLock := func() bool {
		lock, ok, err := containerlock.TryAcquire(lockPath)
		if err != nil {
			t.Errorf("probe container lock: %v", err)
			return false
		}
		if ok {
			_ = lock.Close()
			return false
		}
		return true
	}
	proxyMgr, err := dbusproxy.NewManager(dbusproxy.Config{
		Env:             env,
		UID:             1000,
		Binary:          makeBackendFakeProxy(t, false),
		RuntimeBase:     runtimeBase,
		ReadyTimeout:    time.Second,
		StopTimeout:     100 * time.Millisecond,
		MonitorInterval: -1,
		ScanInterval:    10 * time.Millisecond,
		ContainerState: func(string) (bool, bool, error) {
			mu.Lock()
			defer mu.Unlock()
			return present, present, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyMgr.Close() })
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		cmd := strings.Join(argv, " ")
		switch {
		case cmd == "podman container exists ubuntu":
			mu.Lock()
			p := present
			mu.Unlock()
			if p {
				return server.RunResult{ExitCode: 0}, nil
			}
			return server.RunResult{ExitCode: 1}, nil
		case cmd == "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(map[string]string{
				"distrobox.snap.profile":        "default",
				"distrobox.snap.profile.schema": "2",
			}), nil
		case cmd == "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 0}, nil
		case cmd == "podman rm -f ubuntu":
			removed = true
			mu.Lock()
			present = false
			mu.Unlock()
			lockHeldOnRm = probeLock()
			// Keep the container absent across several scanner ticks so an
			// unprotected scanner would delete the snapshot and proxy dir.
			time.Sleep(120 * time.Millisecond)
			if _, err := os.Stat(snapPath); err == nil {
				snapshotSurvivedGap = true
			}
			return server.RunResult{ExitCode: 0}, nil
		case strings.Contains(cmd, " create "):
			lockHeldOnCreate = probeLock()
			// Simulate a slow podman create while the container is absent.
			time.Sleep(120 * time.Millisecond)
			_, dirErr := os.Stat(proxyDir)
			proxySurvivedCreate = dirErr == nil
			created = true
			mu.Lock()
			present = true
			mu.Unlock()
			if dirErr != nil {
				return server.RunResult{ExitCode: 125, Stderr: "Error: statfs " + proxyDir + ": no such file or directory"}, nil
			}
			return server.RunResult{ExitCode: 0}, nil
		case cmd == "podman inspect --type container --format {{.State.Status}} ubuntu":
			return server.RunResult{Stdout: "running\n"}, nil
		case cmd == "podman logs ubuntu":
			return server.RunResult{Stdout: "container_setup_done\n"}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	snapEnv := env
	b := &server.DistroboxBackend{
		PodmanBinary:      "podman",
		SnapEnv:           &snapEnv,
		ProfileConfigPath: env.ProfileConfigPath(),
		ProxyManager:      proxyMgr,
		RuntimeBase:       runtimeBase,
		WorkDir:           env.RealHome,
		Runner:            runner,
		UID:               1000,
		GID:               1000,
		SetupPollInterval: 1,
	}
	if _, err := b.CommandWithEnv("ubuntu", []string{"HOME=" + env.RealHome, "TERM=xterm"}); err != nil {
		t.Fatalf("reconcile with scanner: %v", err)
	}
	if !removed || !created || !snapshotSurvivedGap || !proxySurvivedCreate {
		t.Fatalf("reconcile race test state: removed=%v created=%v snapshotSurvivedGap=%v proxySurvivedCreate=%v", removed, created, snapshotSurvivedGap, proxySurvivedCreate)
	}
	if !lockHeldOnRm || !lockHeldOnCreate {
		t.Fatalf("container lock not held across reconcile: rm=%v create=%v", lockHeldOnRm, lockHeldOnCreate)
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "preserve" {
		t.Fatalf("private home not preserved: %q, %v", data, err)
	}
	updated, err := profile.LoadSnapshot(snapPath, "ubuntu", env.RealHome)
	if err != nil {
		t.Fatalf("updated snapshot: %v", err)
	}
	if updated.ConfigHash == "" || updated.ConfigHash == oldHash || updated.Sandbox == nil || updated.Sandbox.Home.Shares[0].Mode != profile.ShareModeRO {
		t.Fatalf("updated snapshot = %+v", updated)
	}
	// After the lock is released, a truly removed container is still cleaned
	// by the scanner.
	mu.Lock()
	present = false
	mu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, snapErr := os.Stat(snapPath)
		_, dirErr := os.Stat(proxyDir)
		if os.IsNotExist(snapErr) && os.IsNotExist(dirErr) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scanner cleanup after reconcile/unlock incomplete: snapshot=%v proxyDir=%v", snapErr, dirErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
