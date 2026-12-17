package integration_test

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/pty"
)

var (
	toolboxdPath     string
	toolboxShellPath string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tb-bin-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration: mktemp: %v\n", err)
		os.Exit(1)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration: root: %v\n", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	build := func(name, pkg string) (string, error) {
		out := filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Dir = root
		env := make([]string, 0, len(os.Environ())+1)
		for _, e := range os.Environ() {
			if !strings.HasPrefix(e, "CGO_ENABLED=") {
				env = append(env, e)
			}
		}
		cmd.Env = append(env, "CGO_ENABLED=0")
		if b, berr := cmd.CombinedOutput(); berr != nil {
			return "", fmt.Errorf("go build %s: %v\n%s", pkg, berr, b)
		}
		return out, nil
	}
	if toolboxdPath, err = build("toolboxd", "./cmd/toolboxd"); err != nil {
		fmt.Fprintf(os.Stderr, "integration: %v\n", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	if toolboxShellPath, err = build("toolbox-shell", "./cmd/toolbox-shell"); err != nil {
		fmt.Fprintf(os.Stderr, "integration: %v\n", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func shortDir(t *testing.T) string {
	t.Helper()
	var bases []string
	if b := os.Getenv("TOOLBOX_TEST_TMPDIR"); b != "" {
		bases = append(bases, b)
	}
	if b := os.TempDir(); len(bases) == 0 || bases[len(bases)-1] != b {
		bases = append(bases, b)
	}
	var lastErr error
	for _, base := range bases {
		dir, err := os.MkdirTemp(base, "t")
		if err != nil {
			lastErr = err
			continue
		}
		if len(filepath.Join(dir, "s")) <= 100 {
			dir := dir
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		}
		_ = os.RemoveAll(dir)
		lastErr = fmt.Errorf("path under %q is too long for a unix socket", base)
	}
	t.Fatalf("no short temporary directory for unix socket (set TOOLBOX_TEST_TMPDIR or TMPDIR): %v", lastErr)
	return ""
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type daemon struct {
	t        *testing.T
	cmd      *exec.Cmd
	path     string
	exited   chan struct{}
	waitErr  error
	stopOnce sync.Once
	stderr   syncBuffer
}

func startDaemon(t *testing.T, args []string, extraEnv []string) *daemon {
	t.Helper()
	dir := shortDir(t)
	path := filepath.Join(dir, "s")
	cmd := exec.Command(toolboxdPath, append([]string{"-socket", path}, args...)...)
	cmd.Env = append(os.Environ(), extraEnv...)
	d := &daemon{t: t, cmd: cmd, path: path, exited: make(chan struct{})}
	cmd.Stderr = &d.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start toolboxd: %v", err)
	}
	go func() {
		d.waitErr = cmd.Wait()
		close(d.exited)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			break
		}
		select {
		case <-d.exited:
			t.Fatalf("toolboxd exited before socket appeared: %v\n%s", d.waitErr, d.stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			<-d.exited
			t.Fatalf("toolboxd did not create socket; stderr:\n%s", d.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { d.stop() })
	return d
}

func (d *daemon) stop() {
	d.stopOnce.Do(func() {
		select {
		case <-d.exited:
			return
		default:
		}
		_ = d.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-d.exited:
		case <-time.After(3 * time.Second):
			_ = d.cmd.Process.Kill()
			<-d.exited
		}
	})
}

func (d *daemon) killAbrupt() {
	select {
	case <-d.exited:
		return
	default:
	}
	_ = d.cmd.Process.Kill()
	<-d.exited
}

func defaultClientEnv() []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/home/test",
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"LANG=en_US.UTF-8",
		"LC_ALL=C.UTF-8",
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=wayland-0",
		"XAUTHORITY=/run/user/0/snap.ubuntu-desktop-session/.mutter-Xwaylandauth.TEST",
		"XDG_SESSION_TYPE=wayland",
		"XDG_CURRENT_DESKTOP=ubuntu:GNOME",
		"XDG_SESSION_DESKTOP=ubuntu",
		"PULSE_SERVER=unix:/run/user/0/pulse/native",
		"PIPEWIRE_RUNTIME_DIR=/run/user/0",
		"SNAP_NAME=client-snap",
		"LD_PRELOAD=/should-not-pass.so",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/0/bus",
		// Strict client snaps see their own private runtime dir; explicit
		// -socket must win over this default. It is used only to normalize
		// relative WAYLAND_DISPLAY and is not forwarded.
		"XDG_RUNTIME_DIR=/run/user/0/snap.client-runtime",
	}
}

type ptyClient struct {
	t       *testing.T
	cmd     *exec.Cmd
	master  *os.File
	slave   *os.File
	orig    syscall.Termios
	exited  chan struct{}
	waitErr error

	mu      sync.Mutex
	out     bytes.Buffer
	readErr error
}

func newPTYClient(t *testing.T, socketPath string, env []string, rows, cols uint16) *ptyClient {
	t.Helper()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	if err := pty.SetWinsizeFile(slave, pty.Winsize{Rows: rows, Cols: cols}); err != nil {
		t.Fatalf("SetWinsize: %v", err)
	}
	orig, err := pty.GetTermiosFile(slave)
	if err != nil {
		t.Fatalf("GetTermios: %v", err)
	}
	if env == nil {
		env = defaultClientEnv()
	}
	cmd := exec.Command(toolboxShellPath, "-socket", socketPath)
	cmd.Env = env
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		_ = master.Close()
		_ = slave.Close()
		t.Fatalf("start toolbox-shell: %v", err)
	}
	pc := &ptyClient{
		t:      t,
		cmd:    cmd,
		master: master,
		slave:  slave,
		orig:   orig,
		exited: make(chan struct{}),
	}
	go func() {
		pc.waitErr = cmd.Wait()
		close(pc.exited)
	}()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := master.Read(buf)
			if n > 0 {
				pc.mu.Lock()
				pc.out.Write(buf[:n])
				pc.mu.Unlock()
			}
			if rerr != nil {
				pc.mu.Lock()
				pc.readErr = rerr
				pc.mu.Unlock()
				return
			}
		}
	}()
	t.Cleanup(func() { pc.cleanup() })
	return pc
}

func (pc *ptyClient) cleanup() {
	select {
	case <-pc.exited:
	default:
		_ = pc.cmd.Process.Kill()
		select {
		case <-pc.exited:
		case <-time.After(2 * time.Second):
		}
	}
	_ = pc.master.Close()
	_ = pc.slave.Close()
}

func (pc *ptyClient) output() string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.out.String()
}

func (pc *ptyClient) waitOutput(substr string, timeout time.Duration) string {
	pc.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		out := pc.output()
		if strings.Contains(out, substr) {
			return out
		}
		if time.Now().After(deadline) {
			pc.t.Fatalf("timeout waiting for %q; output:\n%s", substr, out)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (pc *ptyClient) send(s string) {
	pc.t.Helper()
	if _, err := pc.master.Write([]byte(s)); err != nil {
		pc.t.Fatalf("write local pty: %v", err)
	}
}

func (pc *ptyClient) setSize(rows, cols uint16) {
	pc.t.Helper()
	if err := pty.SetWinsizeFile(pc.master, pty.Winsize{Rows: rows, Cols: cols}); err != nil {
		pc.t.Fatalf("SetWinsize local: %v", err)
	}
}

func (pc *ptyClient) waitRaw(timeout time.Duration) {
	pc.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		tm, err := pty.GetTermiosFile(pc.slave)
		if err == nil &&
			tm.Lflag&(syscall.ICANON|syscall.ECHO|syscall.ISIG|syscall.IEXTEN) == 0 &&
			tm.Iflag&syscall.ICRNL == 0 &&
			tm.Oflag&syscall.OPOST == 0 {
			return
		}
		if time.Now().After(deadline) {
			pc.t.Fatalf("client terminal did not enter raw mode: termios=%+v err=%v output=%q", tm, err, pc.output())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (pc *ptyClient) waitExit(timeout time.Duration) int {
	pc.t.Helper()
	select {
	case <-pc.exited:
	case <-time.After(timeout):
		_ = pc.cmd.Process.Kill()
		<-pc.exited
		pc.t.Fatalf("timeout waiting for toolbox-shell exit; output:\n%s", pc.output())
	}
	if pc.waitErr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(pc.waitErr, &ee) {
		return ee.ExitCode()
	}
	pc.t.Fatalf("wait toolbox-shell: %v", pc.waitErr)
	return -1
}

func (pc *ptyClient) assertRestored() {
	pc.t.Helper()
	got, err := pty.GetTermiosFile(pc.slave)
	if err != nil {
		pc.t.Fatalf("GetTermios: %v", err)
	}
	if got.Iflag != pc.orig.Iflag || got.Oflag != pc.orig.Oflag ||
		got.Cflag != pc.orig.Cflag || got.Lflag != pc.orig.Lflag ||
		got.Cc != pc.orig.Cc {
		pc.t.Fatalf("terminal attributes not restored:\n got=%+v\nwant=%+v", got, pc.orig)
	}
}

func serverEnv() []string {
	return []string{
		"SNAP_NAME=server-snap",
		"SNAP_USER_DATA=/server-data",
		"LD_LIBRARY_PATH=/should-not-pass",
		"TERM=dumb",
	}
}

func TestEndToEndRawModeResizeExit(t *testing.T) {
	d := startDaemon(t, []string{"-backend", "exec", "-backend-cmd", "/bin/sh -i"}, serverEnv())
	pc := newPTYClient(t, d.path, defaultClientEnv(), 24, 80)
	pc.waitRaw(3 * time.Second)

	pc.send("echo MARKER-42; stty size; env\n")
	out := pc.waitOutput("MARKER-42", 3*time.Second)
	pc.waitOutput("24 80", 3*time.Second)
	// Wait for env output lines too.
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(pc.output(), "TERM=xterm-256color") {
		if time.Now().After(deadline) {
			t.Fatalf("env output missing TERM; output:\n%s", pc.output())
		}
		time.Sleep(10 * time.Millisecond)
	}
	out = pc.output()
	for _, want := range []string{
		"COLORTERM=truecolor", "LANG=en_US.UTF-8", "LC_ALL=C.UTF-8",
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=/run/user/0/snap.client-runtime/wayland-0",
		"XAUTHORITY=/run/user/0/snap.ubuntu-desktop-session/.mutter-Xwaylandauth.TEST",
		"XDG_SESSION_TYPE=wayland",
		"XDG_CURRENT_DESKTOP=ubuntu:GNOME",
		"XDG_SESSION_DESKTOP=ubuntu",
		"PULSE_SERVER=unix:/run/user/0/pulse/native",
		"PIPEWIRE_RUNTIME_DIR=/run/user/0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("env output missing %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{
		"SNAP_NAME=", "SNAP_USER_DATA=", "LD_PRELOAD=", "LD_LIBRARY_PATH=",
		"XDG_RUNTIME_DIR=/run/user/0/snap.client-runtime",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/0/bus",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("env output contains %q:\n%s", bad, out)
		}
	}

	// Local terminal resize -> SIGWINCH -> resize frame -> child sees size.
	// Query repeatedly because the Resize frame and the stdin frame are sent
	// by different goroutines and may race on the wire.
	pc.setSize(40, 100)
	resizeDeadline := time.Now().Add(3 * time.Second)
	resized := false
	for !resized {
		pc.send("stty size\n")
		pollEnd := time.Now().Add(150 * time.Millisecond)
		for time.Now().Before(pollEnd) {
			if strings.Contains(pc.output(), "40 100") {
				resized = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !resized && time.Now().After(resizeDeadline) {
			t.Fatalf("resize was not propagated; output:\n%s", pc.output())
		}
	}

	// Normal exit restores raw mode and propagates status.
	pc.send("exit 7\n")
	code := pc.waitExit(3 * time.Second)
	if code != 7 {
		t.Fatalf("toolbox-shell exit = %d, want 7; output:\n%s", code, pc.output())
	}
	pc.assertRestored()
}

func TestRawModeRestoredOnErrorAndDisconnect(t *testing.T) {
	t.Run("handshake error", func(t *testing.T) {
		dir := shortDir(t)
		path := filepath.Join(dir, "s")
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = ln.Close()
			_ = os.Remove(path)
		}()
		go func() {
			conn, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			defer conn.Close()
			fc := protocol.NewFramedConn(conn)
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := fc.ReadFrame(); err != nil {
				return
			}
			_ = fc.WriteError(protocol.ErrCodeVersion, "unsupported version")
		}()
		pc := newPTYClient(t, path, defaultClientEnv(), 24, 80)
		code := pc.waitExit(3 * time.Second)
		if code != 1 {
			t.Fatalf("exit = %d, want 1; output:\n%s", code, pc.output())
		}
		pc.assertRestored()
	})

	t.Run("session error after raw mode", func(t *testing.T) {
		dir := shortDir(t)
		path := filepath.Join(dir, "s")
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = ln.Close()
			_ = os.Remove(path)
		}()
		sendError := make(chan struct{})
		go func() {
			conn, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			defer conn.Close()
			fc := protocol.NewFramedConn(conn)
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			if f, err := fc.ReadFrame(); err != nil || f.Type != protocol.MsgHello {
				return
			}
			if err := fc.WriteFrame(protocol.MsgHelloAck, protocol.EncodeHello(protocol.Version)); err != nil {
				return
			}
			if f, err := fc.ReadFrame(); err != nil || f.Type != protocol.MsgStart {
				return
			}
			if err := fc.WriteFrame(protocol.MsgStarted, protocol.EncodeStarted("ubuntu")); err != nil {
				return
			}
			_ = conn.SetDeadline(time.Time{})
			<-sendError
			_ = fc.WriteError(protocol.ErrCodeInternal, "boom after raw")
		}()
		pc := newPTYClient(t, path, defaultClientEnv(), 24, 80)
		pc.waitRaw(3 * time.Second)
		close(sendError)
		code := pc.waitExit(3 * time.Second)
		if code != 1 {
			t.Fatalf("exit = %d, want 1; output:\n%s", code, pc.output())
		}
		pc.assertRestored()
	})

	t.Run("connect error", func(t *testing.T) {
		dir := shortDir(t)
		pc := newPTYClient(t, filepath.Join(dir, "missing.sock"), defaultClientEnv(), 24, 80)
		code := pc.waitExit(3 * time.Second)
		if code != 1 {
			t.Fatalf("exit = %d, want 1; output:\n%s", code, pc.output())
		}
		pc.assertRestored()
	})

	t.Run("daemon killed while raw", func(t *testing.T) {
		d := startDaemon(t, []string{"-backend", "exec", "-backend-cmd", "/bin/sh -i"}, serverEnv())
		pc := newPTYClient(t, d.path, defaultClientEnv(), 24, 80)
		pc.waitRaw(3 * time.Second)
		pc.send("echo ALIVE\n")
		pc.waitOutput("ALIVE", 3*time.Second)
		d.killAbrupt()
		code := pc.waitExit(3 * time.Second)
		if code != 255 {
			t.Fatalf("exit = %d, want 255; output:\n%s", code, pc.output())
		}
		pc.assertRestored()
	})
}

func TestRawModeRestoredOnSignalAndReconnect(t *testing.T) {
	d := startDaemon(t, []string{"-backend", "exec", "-backend-cmd", "/bin/sh -i"}, serverEnv())
	pc := newPTYClient(t, d.path, defaultClientEnv(), 24, 80)
	pc.waitRaw(3 * time.Second)
	pc.send("echo READY\n")
	pc.waitOutput("READY", 3*time.Second)

	if err := pc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal client: %v", err)
	}
	code := pc.waitExit(3 * time.Second)
	if code != 143 {
		t.Fatalf("exit after SIGTERM = %d, want 143; output:\n%s", code, pc.output())
	}
	pc.assertRestored()

	// Daemon remains usable for a second session after the first client
	// disconnected via a forwarded fatal signal.
	pc2 := newPTYClient(t, d.path, defaultClientEnv(), 24, 80)
	pc2.waitRaw(3 * time.Second)
	pc2.send("echo SECOND; exit 0\n")
	pc2.waitOutput("SECOND", 3*time.Second)
	if code := pc2.waitExit(3 * time.Second); code != 0 {
		t.Fatalf("second client exit = %d; output:\n%s", code, pc2.output())
	}
	pc2.assertRestored()
}

func runShellNoTTY(t *testing.T, socketPath string, stdin string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(toolboxShellPath, "-socket", socketPath)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start toolbox-shell: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("timeout running toolbox-shell; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if err == nil {
		return stdout.String(), stderr.String(), 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return stdout.String(), stderr.String(), ee.ExitCode()
	}
	t.Fatalf("wait toolbox-shell: %v", err)
	return "", "", -1
}

func TestStalledStdoutSIGTERMRestoresTerminal(t *testing.T) {
	yesPath, err := exec.LookPath("yes")
	if err != nil {
		dir := shortDir(t)
		yesPath = filepath.Join(dir, "spam.sh")
		if werr := os.WriteFile(yesPath, []byte("#!/bin/sh\nwhile :; do printf '%0400d\\n' 0; done\n"), 0755); werr != nil {
			t.Fatal(werr)
		}
	}
	d := startDaemon(t, []string{"-backend", "exec", "-backend-cmd", yesPath}, serverEnv())

	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.SetWinsizeFile(slave, pty.Winsize{Rows: 24, Cols: 80}); err != nil {
		t.Fatal(err)
	}
	orig, err := pty.GetTermiosFile(slave)
	if err != nil {
		t.Fatal(err)
	}
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()

	cmd := exec.Command(toolboxShellPath, "-socket", d.path)
	cmd.Env = defaultClientEnv()
	cmd.Stdin = slave
	cmd.Stdout = writeEnd
	cmd.Stderr = writeEnd
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		_ = writeEnd.Close()
		t.Fatal(err)
	}
	_ = writeEnd.Close()
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		tm, terr := pty.GetTermiosFile(slave)
		if terr == nil && tm.Lflag&(syscall.ICANON|syscall.ECHO|syscall.ISIG) == 0 {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			<-waited
			t.Fatalf("client never entered raw mode: %+v err=%v", tm, terr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Give the server and client time to fill the stdout pipe so the client's
	// main goroutine is blocked writing to stdout.
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-waited:
		t.Fatalf("client exited early before SIGTERM: %v", err)
	default:
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal client: %v", err)
	}
	start := time.Now()
	var waitErr error
	select {
	case waitErr = <-waited:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-waited
		t.Fatal("client did not exit promptly on SIGTERM with stalled stdout")
	}
	elapsed := time.Since(start)
	code := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			code = ee.ExitCode()
		} else {
			t.Fatalf("wait client: %v", waitErr)
		}
	}
	if code != 143 {
		t.Fatalf("exit code = %d, want 143", code)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("SIGTERM exit took %v with stalled stdout", elapsed)
	}
	got, err := pty.GetTermiosFile(slave)
	if err != nil {
		t.Fatalf("GetTermiosFile: %v", err)
	}
	if got.Iflag != orig.Iflag || got.Oflag != orig.Oflag ||
		got.Cflag != orig.Cflag || got.Lflag != orig.Lflag ||
		got.Cc != orig.Cc {
		t.Fatalf("terminal not restored after stalled-stdout SIGTERM:\n got=%+v\nwant=%+v", got, orig)
	}
}

func TestSignalTSTPIgnoredNoWedge(t *testing.T) {
	d := startDaemon(t, []string{"-backend", "exec", "-backend-cmd", "/bin/sh -i"}, serverEnv())
	pc := newPTYClient(t, d.path, defaultClientEnv(), 24, 80)
	pc.waitRaw(3 * time.Second)
	pc.send("echo BEFORE\n")
	pc.waitOutput("BEFORE", 3*time.Second)

	if err := pc.cmd.Process.Signal(syscall.SIGTSTP); err != nil {
		t.Fatalf("signal client: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	select {
	case err := <-pc.exited:
		t.Fatalf("client exited after SIGTSTP: %v", err)
	default:
	}
	pc.send("echo AFTER\n")
	pc.waitOutput("AFTER", 3*time.Second)
	pc.send("exit 0\n")
	if code := pc.waitExit(3 * time.Second); code != 0 {
		t.Fatalf("exit = %d, output:\n%s", code, pc.output())
	}
	pc.assertRestored()
}

func TestClientHalfCloseAndExitStatus(t *testing.T) {
	t.Run("stdin EOF reaches canonical reader", func(t *testing.T) {
		d := startDaemon(t, []string{"-backend", "exec", "-backend-cmd", "/bin/cat"}, serverEnv())
		stdout, stderr, code := runShellNoTTY(t, d.path, "hello pipe")
		if code != 0 {
			t.Fatalf("exit = %d, stdout=%q stderr=%q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "hello pipe") {
			t.Fatalf("stdout missing input: %q", stdout)
		}
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
	})

	t.Run("trailing output and nonzero status", func(t *testing.T) {
		dir := shortDir(t)
		script := filepath.Join(dir, "backend.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'OUT-BEFORE-EXIT\\n'\nexit 9\n"), 0755); err != nil {
			t.Fatal(err)
		}
		d := startDaemon(t, []string{"-backend", "exec", "-backend-cmd", script}, serverEnv())
		stdout, stderr, code := runShellNoTTY(t, d.path, "")
		if code != 9 {
			t.Fatalf("exit = %d, want 9; stdout=%q stderr=%q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "OUT-BEFORE-EXIT") {
			t.Fatalf("stdout missing trailing output: %q", stdout)
		}
		if stderr != "" {
			t.Fatalf("unexpected stderr: %q", stderr)
		}
	})
}
