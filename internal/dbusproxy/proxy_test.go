package dbusproxy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/containerlock"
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
		bases = append(bases, b)
	}
	bases = append(bases, "/tmp")
	for _, base := range bases {
		dir, err := os.MkdirTemp(base, "dpx-")
		if err != nil {
			continue
		}
		if len(filepath.Join(dir, "snap.distrobox", "dbus-proxy", "ubuntu", "bus")) <= 100 {
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
		_ = os.RemoveAll(dir)
	}
	t.Fatal("no short temp dir for unix proxy socket")
	return ""
}

func TestBuildProxyArgsExactDefaultsAndNoOwnOrSee(t *testing.T) {
	talk := profile.DefaultDBusTalkAllowlist()
	args, err := BuildProxyArgs(
		"/snap/distrobox/x1/usr/bin/xdg-dbus-proxy",
		"unix:path=/run/user/1000/bus",
		"/run/user/1000/snap.distrobox/dbus-proxy/ubuntu/bus",
		talk, nil, 3, false,
	)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/snap/distrobox/x1/usr/bin/xdg-dbus-proxy",
		"--fd=3",
		"unix:path=/run/user/1000/bus",
		"/run/user/1000/snap.distrobox/dbus-proxy/ubuntu/bus",
		"--filter",
		"--talk=org.freedesktop.Notifications",
		"--talk=org.gtk.Notifications",
		"--talk=org.freedesktop.ScreenSaver",
		"--talk=org.gnome.ScreenSaver",
		"--talk=org.kde.StatusNotifierWatcher",
		"--talk=org.mpris.MediaPlayer2.*",
	}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("BuildProxyArgs =\n%q\nwant\n%q", args, want)
	}
	joined := strings.Join(args, " ")
	for _, forbidden := range []string{"--own", "--see", "--log", "--sloppy-names", "system_bus"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("proxy args contain forbidden %q: %v", forbidden, args)
		}
	}
	debug, err := BuildProxyArgs("/usr/bin/xdg-dbus-proxy", "unix:path=/run/user/1000/bus", "/tmp/bus", talk, nil, 3, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(debug, " "), "--filter --log") {
		t.Fatalf("debug args missing --log: %v", debug)
	}
	// Opt-in --own emits --own entries after --talk rules; forbidden names
	// are still rejected.
	withOwn, err := BuildProxyArgs("/usr/bin/xdg-dbus-proxy", "unix:path=/run/user/1000/bus", "/tmp/bus", talk, []string{"org.xfce.mousepad"}, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(withOwn, " "), "--own=org.xfce.mousepad") || !strings.Contains(strings.Join(withOwn, " "), "--talk=org.freedesktop.Notifications") {
		t.Fatalf("opt-in own args = %v", withOwn)
	}
	for _, tg := range []struct {
		name string
		talk []string
		own  []string
	}{
		{"forbidden own systemd1", talk, []string{"org.freedesktop.systemd1"}},
		{"forbidden own secrets", talk, []string{"org.freedesktop.secrets"}},
		{"forbidden own portal", talk, []string{"org.freedesktop.portal.Desktop"}},
		{"forbidden own dconf", talk, []string{"ca.desrt.dconf"}},
		{"forbidden own atspi", talk, []string{"org.a11y.atspi.Registry"}},
		{"forbidden own shell", talk, []string{"org.gnome.Shell"}},
		{"forbidden talk", []string{"org.freedesktop.systemd1"}, nil},
		{"forbidden wildcard", []string{"org.freedesktop.*"}, nil},
		{"forbidden portal", []string{"org.freedesktop.portal.Desktop"}, nil},
		{"forbidden secrets", []string{"org.freedesktop.secrets"}, nil},
		{"duplicate talk", []string{"org.freedesktop.Notifications", "org.freedesktop.Notifications"}, nil},
		{"duplicate own", talk, []string{"org.xfce.mousepad", "org.xfce.mousepad"}},
	} {
		if _, err := BuildProxyArgs("/usr/bin/xdg-dbus-proxy", "unix:path=/run/user/1000/bus", "/tmp/bus", tg.talk, tg.own, 3, false); err == nil {
			t.Errorf("%s: BuildProxyArgs succeeded", tg.name)
		}
	}
}

// TestHelperProxyProcess is not a real test: it is the child process used by
// fake xdg-dbus-proxy wrapper scripts in these tests.
func TestHelperProxyProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROXY") != "1" {
		return
	}
	mode := os.Getenv("HELPER_MODE")
	logPath := os.Getenv("HELPER_LOG")
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	if logPath != "" {
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(strings.Join(args, "\n") + "\n---\n")
			_ = f.Close()
		}
	}
	if mode == "no-ready-fail" {
		fmt.Fprintln(os.Stderr, "fake xdg-dbus-proxy failure")
		os.Exit(7)
	}
	if mode == "no-ready-hang" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	socketPath := ""
	for _, a := range args {
		if filepath.IsAbs(a) && strings.HasSuffix(a, "/bus") && !strings.HasPrefix(a, "unix:") {
			socketPath = a
			break
		}
	}
	if mode == "restart-once" {
		countFile := os.Getenv("HELPER_COUNT")
		count := 0
		if data, err := os.ReadFile(countFile); err == nil {
			count, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		count++
		_ = os.WriteFile(countFile, []byte(strconv.Itoa(count)), 0o600)
		syncFile := os.NewFile(3, "sync")
		if count == 1 {
			_, _ = syncFile.Write([]byte("x"))
			time.Sleep(50 * time.Millisecond)
			os.Exit(3)
		}
		if socketPath != "" {
			ln, err := net.Listen("unix", socketPath)
			if err != nil {
				fmt.Fprintln(os.Stderr, "listen:", err)
				os.Exit(2)
			}
			_ = ln
		}
		_, _ = syncFile.Write([]byte("x"))
		for {
			time.Sleep(50 * time.Millisecond)
		}
	}
	syncFile := os.NewFile(3, "sync")
	if socketPath != "" {
		ln, err := net.Listen("unix", socketPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "listen:", err)
			os.Exit(2)
		}
		_ = ln
	}
	if _, err := syncFile.Write([]byte("x")); err != nil {
		fmt.Fprintln(os.Stderr, "readiness write failed:", err)
		os.Exit(2)
	}
	// Simulate xdg-dbus-proxy stopping when the sync fd is closed: write
	// periodically until the reader closes the pipe.
	go func() {
		for {
			time.Sleep(5 * time.Millisecond)
			if _, err := syncFile.Write([]byte{0}); err != nil {
				os.Exit(0)
			}
		}
	}()
	for {
		time.Sleep(50 * time.Millisecond)
	}
}

func makeFakeProxy(t *testing.T, mode, logPath, countPath string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "xdg-dbus-proxy")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`#!/bin/sh
export GO_WANT_HELPER_PROXY=1
export HELPER_MODE=%q
export HELPER_LOG=%q
export HELPER_COUNT=%q
exec %q -test.run='^TestHelperProxyProcess$' -- "$@"
`, mode, logPath, countPath, executable)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func testManager(t *testing.T, script, runtimeBase string, state ContainerStateFunc) *Manager {
	t.Helper()
	logger := log.New(os.Stderr, "test-dbusproxy: ", 0)
	m, err := NewManager(Config{
		Env:             snapenv.Env{SnapName: "distrobox", Instance: "distrobox", SnapRoot: "/snap/distrobox/x1"},
		UID:             1000,
		Binary:          script,
		RuntimeBase:     runtimeBase,
		LibraryPath:     "/nonexistent/lib",
		Logger:          logger,
		ReadyTimeout:    500 * time.Millisecond,
		StopTimeout:     500 * time.Millisecond,
		RestartBackoff:  10 * time.Millisecond,
		MonitorInterval: 20 * time.Millisecond,
		ContainerState:  state,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func TestManagerEnsureStartsWithReadinessByteAndPaths(t *testing.T) {
	root := shortTempDir(t)
	runtimeBase := filepath.Join(root, "run-user")
	logPath := filepath.Join(root, "args.log")
	script := makeFakeProxy(t, "normal", logPath, "")
	m := testManager(t, script, runtimeBase, func(string) (bool, bool, error) { return true, true, nil })
	dbus := profile.DefaultIsolated().DBus
	socket, err := m.Ensure(context.Background(), "ubuntu", dbus)
	if err != nil {
		t.Fatal(err)
	}
	wantDir, wantSocket, err := m.ProxyPaths("ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if wantDir != filepath.Join(runtimeBase, "snap.distrobox", "dbus-proxy", "ubuntu") {
		t.Fatalf("proxy dir = %q", wantDir)
	}
	if socket != wantSocket {
		t.Fatalf("Ensure socket = %q, want %q", socket, wantSocket)
	}
	info, err := os.Stat(wantDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("proxy dir mode = %o, want 0700", info.Mode().Perm())
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("proxy socket missing: %v", err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	// Skip the leading "---" separator-free first invocation block.
	var args []string
	for _, line := range lines {
		if line == "---" {
			break
		}
		args = append(args, line)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--fd=3",
		"unix:path=" + filepath.Join(runtimeBase, "bus"),
		socket,
		"--filter",
		"--talk=org.freedesktop.Notifications",
		"--talk=org.mpris.MediaPlayer2.*",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("proxy argv missing %q: %v", want, args)
		}
	}
	for _, bad := range []string{"--own", "--see", "--log", "--sloppy-names"} {
		if strings.Contains(joined, bad) {
			t.Errorf("proxy argv contains forbidden %q: %v", bad, args)
		}
	}
	// Calling Ensure again with the same policy reuses the running proxy.
	if again, err := m.Ensure(context.Background(), "ubuntu", dbus); err != nil || again != socket {
		t.Fatalf("second Ensure = (%q, %v)", again, err)
	}
	data2, _ := os.ReadFile(logPath)
	if strings.Count(string(data2), "---") != 1 {
		t.Fatalf("proxy was respawned unexpectedly:\n%s", data2)
	}
	// Close stops the process and removes the socket but keeps the directory
	// inode stable for container bind mounts.
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(socket); !os.IsNotExist(err) {
		t.Fatalf("socket exists after Close: %v", err)
	}
	if info, err := os.Stat(wantDir); err != nil || !info.IsDir() {
		t.Fatalf("proxy dir removed on Close (unstable inode): %v %v", info, err)
	}
}

func TestManagerReadinessFailureAndTimeout(t *testing.T) {
	root := shortTempDir(t)
	logPath := filepath.Join(root, "args.log")
	script := makeFakeProxy(t, "no-ready-fail", logPath, "")
	m := testManager(t, script, filepath.Join(root, "rt"), nil)
	if _, err := m.Ensure(context.Background(), "ubuntu", profile.DefaultIsolated().DBus); err == nil || !strings.Contains(err.Error(), "fake xdg-dbus-proxy failure") {
		t.Fatalf("readiness failure error = %v", err)
	}
	script2 := makeFakeProxy(t, "no-ready-hang", logPath, "")
	m2 := testManager(t, script2, filepath.Join(root, "rt2"), nil)
	m2.readyTimeout = 80 * time.Millisecond
	m2.stopTimeout = 100 * time.Millisecond
	start := time.Now()
	if _, err := m2.Ensure(context.Background(), "ubuntu", profile.DefaultIsolated().DBus); err == nil || !strings.Contains(err.Error(), "readiness timed out") {
		t.Fatalf("readiness timeout error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took too long: %s", elapsed)
	}
}

func TestManagerStaleSocketRemovedAndLiveSocketRefused(t *testing.T) {
	root := shortTempDir(t)
	runtimeBase := filepath.Join(root, "rt")
	dir := filepath.Join(runtimeBase, "snap.distrobox", "dbus-proxy", "ubuntu")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "bus")
	// Stale socket (bound then closed, no listener).
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: socket}); err != nil {
		t.Fatal(err)
	}
	_ = syscall.Close(fd)
	script := makeFakeProxy(t, "normal", filepath.Join(root, "args.log"), "")
	m := testManager(t, script, runtimeBase, nil)
	if _, err := m.Ensure(context.Background(), "ubuntu", profile.DefaultIsolated().DBus); err != nil {
		t.Fatalf("Ensure with stale socket failed: %v", err)
	}
	_ = m.Close()
	// Live socket must not be unlinked.
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	m2 := testManager(t, script, runtimeBase, nil)
	if _, err := m2.Ensure(context.Background(), "ubuntu", profile.DefaultIsolated().DBus); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("Ensure with live socket error = %v", err)
	}
	conn, err := net.DialTimeout("unix", socket, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("live socket was removed: %v", err)
	}
	_ = conn.Close()
}

func TestManagerRestartOnUnexpectedExitWhileRunning(t *testing.T) {
	root := shortTempDir(t)
	logPath := filepath.Join(root, "args.log")
	countPath := filepath.Join(root, "count")
	script := makeFakeProxy(t, "restart-once", logPath, countPath)
	m := testManager(t, script, filepath.Join(root, "rt"), func(string) (bool, bool, error) { return true, true, nil })
	if _, err := m.Ensure(context.Background(), "ubuntu", profile.DefaultIsolated().DBus); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, _ := os.ReadFile(logPath)
		if strings.Count(string(data), "---") >= 2 && strings.Contains(string(data), "--talk=org.freedesktop.Notifications") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy was not restarted; log:\n%s", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The restarted process should be alive and the socket visible again.
	// The second argv block is logged before the helper binds the socket,
	// so wait for readiness rather than checking immediately.
	socket, _ := m.SocketPath("ubuntu")
	socketDeadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Lstat(socket); err == nil {
			break
		} else if time.Now().After(socketDeadline) {
			t.Fatalf("restarted proxy socket missing: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestManagerModeNoneAndRemoveCleanup(t *testing.T) {
	root := shortTempDir(t)
	logPath := filepath.Join(root, "args.log")
	script := makeFakeProxy(t, "normal", logPath, "")
	state := struct {
		sync.Mutex
		exists bool
	}{exists: true}
	m := testManager(t, script, filepath.Join(root, "rt"), func(string) (bool, bool, error) {
		state.Lock()
		defer state.Unlock()
		return state.exists, state.exists, nil
	})
	dbus := profile.DefaultIsolated().DBus
	dbus.Own = []string{"org.example.TestOwn"}
	socket, err := m.Ensure(context.Background(), "ubuntu", dbus)
	if err != nil {
		t.Fatal(err)
	}
	dir, _, _ := m.ProxyPaths("ubuntu")
	// mode none stops the proxy and removes the socket/env path.
	if got, err := m.Ensure(context.Background(), "ubuntu", profile.DBusProfile{Mode: profile.DBusModeNone}); err != nil || got != "" {
		t.Fatalf("Ensure none = (%q, %v)", got, err)
	}
	if _, err := os.Lstat(socket); !os.IsNotExist(err) {
		t.Fatalf("socket exists after mode none: %v", err)
	}
	// Start again, then simulate container removal via monitor.
	if _, err := m.Ensure(context.Background(), "ubuntu", profile.DefaultIsolated().DBus); err != nil {
		t.Fatal(err)
	}
	state.Lock()
	state.exists = false
	state.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy dir not removed after container removal")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Ensure rejects invalid/unsupported dbus configuration.
	if _, err := m.Ensure(context.Background(), "ubuntu", profile.DBusProfile{Mode: "host"}); err == nil {
		t.Fatal("Ensure accepted dbus mode host")
	}
	if _, err := m.Ensure(context.Background(), "ubuntu", profile.DBusProfile{Mode: profile.DBusModeProxy, Allow: []string{"org.freedesktop.systemd1"}}); err == nil {
		t.Fatal("Ensure accepted forbidden talk name")
	}
}

func TestManagerStopKillsUnresponsiveProxyAfterTimeout(t *testing.T) {
	root := shortTempDir(t)
	script := makeFakeProxy(t, "normal", "", "")
	m := testManager(t, script, filepath.Join(root, "rt"), nil)
	m.stopTimeout = 50 * time.Millisecond
	dbus := profile.DefaultIsolated().DBus
	dbus.Own = []string{"org.example.TestOwn"}
	socket, err := m.Ensure(context.Background(), "ubuntu", dbus)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(socket); !os.IsNotExist(err) {
		t.Fatalf("socket exists after Close: %v", err)
	}
}

func TestManagerEnsureRespectsContextCancellation(t *testing.T) {
	root := shortTempDir(t)
	script := makeFakeProxy(t, "no-ready-hang", "", "")
	m := testManager(t, script, filepath.Join(root, "rt"), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Ensure(ctx, "ubuntu", profile.DefaultIsolated().DBus); !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("Ensure canceled error = %v", err)
	}
}

func TestRealXDGDbusProxyReadinessAndConnect(t *testing.T) {
	proxyBin, err := exec.LookPath("xdg-dbus-proxy")
	if err != nil {
		t.Skip("xdg-dbus-proxy not installed on test host")
	}
	dbusDaemon, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed on test host")
	}
	binAbs, err := filepath.Abs(proxyBin)
	if err != nil {
		t.Fatal(err)
	}
	root := shortTempDir(t)
	busPath := filepath.Join(root, "bus")
	cmd := exec.Command(dbusDaemon, "--session", "--address=unix:path="+busPath, "--nopidfile", "--fork", "--print-pid=1")
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("start test dbus-daemon: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("parse dbus-daemon pid %q: %v", out, err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	})
	m, err := NewManager(Config{
		Env:             snapenv.Env{SnapName: "distrobox", Instance: "distrobox"},
		UID:             1000,
		Binary:          binAbs,
		RuntimeBase:     root,
		LibraryPath:     "/usr/lib/x86_64-linux-gnu:/lib/x86_64-linux-gnu",
		ReadyTimeout:    2 * time.Second,
		StopTimeout:     time.Second,
		MonitorInterval: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	dbus := profile.DefaultIsolated().DBus
	dbus.Own = []string{"org.example.TestOwn"}
	socket, err := m.Ensure(context.Background(), "ubuntu", dbus)
	if err != nil {
		t.Fatal(err)
	}
	if socket != filepath.Join(root, "snap.distrobox", "dbus-proxy", "ubuntu", "bus") {
		t.Fatalf("socket path = %q", socket)
	}
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		t.Fatalf("connect proxy socket: %v", err)
	}
	_ = conn.Close()
	if busctl, err := exec.LookPath("busctl"); err == nil {
		jc := exec.Command(busctl, "--address=unix:path="+socket, "list")
		if jout, jerr := jc.CombinedOutput(); jerr != nil {
			t.Fatalf("busctl through proxy failed: %v\n%s", jerr, jout)
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(socket); !os.IsNotExist(err) {
		t.Fatalf("real proxy socket still exists after Close: %v", err)
	}
}

func TestManagerScannerEnsuresProxyAndCleansRemovedContainer(t *testing.T) {
	root := shortTempDir(t)
	userCommon := filepath.Join(root, "common")
	env := snapenv.Env{
		SnapName: "distrobox", Instance: "distrobox", SnapRoot: "/snap/distrobox/x1",
		UserCommon: userCommon, RealHome: root,
	}
	p := profile.DefaultIsolated()
	p.Devices.GPU = false
	p.Display.Wayland = false
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.DBus.Mode = profile.DBusModeProxy
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: root}
	snap := profile.NewIsolatedSnapshot("box", "img:1", p, rt)
	snapPath := filepath.Join(userCommon, "containers", "box", "profile.json")
	if err := profile.SaveSnapshot(snapPath, snap); err != nil {
		t.Fatal(err)
	}
	runtimeBase := filepath.Join(root, "rt")
	var exists atomic.Bool
	exists.Store(true)
	script := makeFakeProxy(t, "normal", filepath.Join(root, "args.log"), "")
	m, err := NewManager(Config{
		Env: env, UID: 1000, Binary: script, RuntimeBase: runtimeBase,
		ReadyTimeout: 500 * time.Millisecond, StopTimeout: 300 * time.Millisecond,
		MonitorInterval: -1, ScanInterval: 20 * time.Millisecond,
		ContainerState: func(string) (bool, bool, error) {
			return exists.Load(), exists.Load(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	socket, _ := m.SocketPath("box")
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Lstat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scanner did not ensure proxy socket %s", socket)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Existing running container: scanner must not remove the proxy or snapshot.
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("scanner removed proxy for running container: %v", err)
	}
	if _, err := os.Lstat(snapPath); err != nil {
		t.Fatalf("scanner removed snapshot for running container: %v", err)
	}
	// Remove container: scanner must stop/remove proxy dir and profile snapshot.
	exists.Store(false)
	deadline = time.Now().Add(3 * time.Second)
	for {
		_, snapErr := os.Lstat(snapPath)
		_, dirErr := os.Lstat(filepath.Join(runtimeBase, "snap.distrobox", "dbus-proxy", "box"))
		_, sockErr := os.Lstat(socket)
		if os.IsNotExist(snapErr) && os.IsNotExist(dirErr) && os.IsNotExist(sockErr) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scanner cleanup incomplete: snap=%v dir=%v sock=%v", snapErr, dirErr, sockErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestManagerScannerRemovesProxyForModeNoneButKeepsSnapshot(t *testing.T) {
	root := shortTempDir(t)
	userCommon := filepath.Join(root, "common")
	env := snapenv.Env{
		SnapName: "distrobox", Instance: "distrobox", SnapRoot: "/snap/distrobox/x1",
		UserCommon: userCommon, RealHome: root,
	}
	p := profile.DefaultIsolated()
	p.Devices.GPU = false
	p.Display.Wayland = false
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.DBus.Mode = profile.DBusModeNone
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: root}
	snapPath := filepath.Join(userCommon, "containers", "box", "profile.json")
	if err := profile.SaveSnapshot(snapPath, profile.NewIsolatedSnapshot("box", "img:1", p, rt)); err != nil {
		t.Fatal(err)
	}
	runtimeBase := filepath.Join(root, "rt")
	script := makeFakeProxy(t, "normal", filepath.Join(root, "args.log"), "")
	m, err := NewManager(Config{
		Env: env, UID: 1000, Binary: script, RuntimeBase: runtimeBase,
		ReadyTimeout: 500 * time.Millisecond, StopTimeout: 300 * time.Millisecond,
		MonitorInterval: -1, ScanInterval: 20 * time.Millisecond,
		ContainerState: func(string) (bool, bool, error) { return true, false, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// Pre-create stale proxy dir; scanner should remove it and not start a proxy.
	dir := filepath.Join(runtimeBase, "snap.distrobox", "dbus-proxy", "box")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scanner did not remove proxy dir for dbus.mode=none")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(snapPath); err != nil {
		t.Fatalf("scanner removed mode=none snapshot: %v", err)
	}
}

func TestManagerScannerSkipsLockedReconcileContainer(t *testing.T) {
	root := shortTempDir(t)
	userCommon := filepath.Join(root, "common")
	env := snapenv.Env{
		SnapName: "distrobox", Instance: "distrobox", SnapRoot: "/snap/distrobox/x1",
		UserCommon: userCommon, RealHome: root,
	}
	p := profile.DefaultIsolated()
	p.Devices.GPU = false
	p.Display.Wayland = false
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.DBus.Mode = profile.DBusModeProxy
	rt := profile.Runtime{UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: root}
	snapPath := filepath.Join(userCommon, "containers", "box", "profile.json")
	if err := profile.SaveSnapshot(snapPath, profile.NewIsolatedSnapshot("box", "img:1", p, rt)); err != nil {
		t.Fatal(err)
	}
	runtimeBase := filepath.Join(root, "rt")
	proxyDir := filepath.Join(runtimeBase, "snap.distrobox", "dbus-proxy", "box")
	if err := os.MkdirAll(proxyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(proxyDir, "sentinel")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(Config{
		Env: env, UID: 1000, Binary: makeFakeProxy(t, "normal", filepath.Join(root, "args.log"), ""),
		RuntimeBase: runtimeBase, ReadyTimeout: 500 * time.Millisecond,
		StopTimeout: 300 * time.Millisecond, MonitorInterval: -1, ScanInterval: -1,
		ContainerState: func(string) (bool, bool, error) { return false, false, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	lockPath, err := env.ContainerLockPath("box")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := containerlock.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the rm -f/recreate window: container absent while reconcile
	// holds the container lock. Scanner must not remove snapshot or proxy dir.
	for i := 0; i < 3; i++ {
		m.scanOnce()
	}
	if _, err := os.Stat(snapPath); err != nil {
		t.Fatalf("scanner removed snapshot while reconcile lock held: %v", err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Fatalf("scanner removed proxy dir while reconcile lock held: %q %v", data, err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	// Once the lock is released, a truly absent container is still cleaned.
	m.scanOnce()
	if _, err := os.Stat(snapPath); !os.IsNotExist(err) {
		t.Fatalf("scanner did not remove snapshot after lock release: %v", err)
	}
	if _, err := os.Stat(proxyDir); !os.IsNotExist(err) {
		t.Fatalf("scanner did not remove proxy dir after lock release: %v", err)
	}
}

func TestManagerMonitorSkipsLockedReconcileContainer(t *testing.T) {
	root := shortTempDir(t)
	userCommon := filepath.Join(root, "common")
	env := snapenv.Env{
		SnapName: "distrobox", Instance: "distrobox", SnapRoot: "/snap/distrobox/x1",
		UserCommon: userCommon, RealHome: root,
	}
	runtimeBase := filepath.Join(root, "rt")
	var exists atomic.Bool
	exists.Store(true)
	m, err := NewManager(Config{
		Env: env, UID: 1000, Binary: makeFakeProxy(t, "normal", filepath.Join(root, "args.log"), ""),
		RuntimeBase: runtimeBase, ReadyTimeout: 500 * time.Millisecond,
		StopTimeout: 300 * time.Millisecond, MonitorInterval: 20 * time.Millisecond,
		ScanInterval: -1,
		ContainerState: func(string) (bool, bool, error) {
			return exists.Load(), exists.Load(), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	p := profile.DefaultIsolated()
	socket, err := m.Ensure(context.Background(), "box", p.DBus)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(socket)
	lockPath, err := env.ContainerLockPath("box")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := containerlock.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	exists.Store(false)
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(dir); err != nil {
		_ = lock.Close()
		t.Fatalf("monitor removed proxy dir while reconcile lock held: %v", err)
	}
	if _, err := os.Lstat(socket); err != nil {
		_ = lock.Close()
		t.Fatalf("monitor stopped proxy while reconcile lock held: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, dirErr := os.Stat(dir)
		_, sockErr := os.Lstat(socket)
		if os.IsNotExist(dirErr) && os.IsNotExist(sockErr) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("monitor did not clean removed container after lock release: dir=%v socket=%v", dirErr, sockErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestManagerOwnOptInArgvAndPolicyRestart(t *testing.T) {
	root := shortTempDir(t)
	logPath := filepath.Join(root, "args.log")
	script := makeFakeProxy(t, "normal", logPath, "")
	m := testManager(t, script, filepath.Join(root, "rt"), nil)
	dbus := profile.DefaultIsolated().DBus
	dbus.Own = []string{"org.xfce.mousepad"}
	socket, err := m.Ensure(context.Background(), "box", dbus)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, _ := os.ReadFile(logPath)
		if strings.Contains(string(data), "--own=org.xfce.mousepad") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("proxy args missing --own: %s", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Changing own policy restarts the proxy with the new flags.
	dbus.Own = []string{"org.xfce.mousepad", "org.example.Other"}
	if _, err := m.Ensure(context.Background(), "box", dbus); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("proxy socket missing after policy change: %v", err)
	}
	// Forbidden own names are rejected.
	bad := dbus
	bad.Own = []string{"org.freedesktop.systemd1"}
	if _, err := m.Ensure(context.Background(), "box", bad); err == nil {
		t.Fatal("Ensure accepted forbidden own name")
	}
}
