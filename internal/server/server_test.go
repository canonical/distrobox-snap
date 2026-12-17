package server_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/server"
)

func shortDir(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TOOLBOX_TEST_TMPDIR")
	if base == "" {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, "tb-")
	if err != nil || len(dir)+24 > 100 {
		if err == nil {
			_ = os.RemoveAll(dir)
		}
		fallback := "/var/tmp/opencode"
		if fi, serr := os.Stat(fallback); serr != nil || !fi.IsDir() {
			fallback = os.TempDir()
		}
		dir, err = os.MkdirTemp(fallback, "tb-")
	}
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type testServer struct {
	srv     *server.Server
	path    string
	cancel  context.CancelFunc
	done    chan error
	once    sync.Once
	waitErr error
}

func (ts *testServer) stop(timeout time.Duration) error {
	ts.once.Do(func() {
		ts.cancel()
		select {
		case ts.waitErr = <-ts.done:
		case <-time.After(timeout):
			ts.waitErr = errors.New("timeout waiting for server shutdown")
		}
	})
	return ts.waitErr
}

func startTestServer(t *testing.T, cfg server.Config) *testServer {
	t.Helper()
	if cfg.SocketPath == "" {
		cfg.SocketPath = filepath.Join(shortDir(t), "s")
	}
	if cfg.Backend == nil {
		cfg.Backend = server.ExecBackend{Argv: []string{"/bin/sh", "-c", "exit 0"}}
	}
	if cfg.BaseEnv == nil {
		cfg.BaseEnv = []string{
			"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
			"TERM=dumb",
			"HOME=/home/test",
			"LANG=C.UTF-8",
		}
	}
	if cfg.HandshakeTimeout == 0 {
		cfg.HandshakeTimeout = time.Second
	}
	if cfg.DrainTimeout == 0 {
		cfg.DrainTimeout = 500 * time.Millisecond
	}
	if cfg.TerminateGrace == 0 {
		cfg.TerminateGrace = 100 * time.Millisecond
	}
	srv, err := server.NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ts := &testServer{srv: srv, path: cfg.SocketPath, cancel: cancel, done: make(chan error, 1)}
	go func() { ts.done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		if err := ts.stop(5 * time.Second); err != nil {
			t.Errorf("server stop: %v", err)
		}
	})
	return ts
}

type testClient struct {
	t          *testing.T
	conn       *net.UnixConn
	fc         *protocol.FramedConn
	output     bytes.Buffer
	exitStatus *protocol.ExitStatus
	serverErr  *protocol.ErrorMessage
}

func dialRaw(t *testing.T, path string) *testClient {
	t.Helper()
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", path, err)
	}
	uc := conn.(*net.UnixConn)
	c := &testClient{t: t, conn: uc, fc: protocol.NewFramedConn(uc)}
	t.Cleanup(func() { _ = uc.Close() })
	return c
}

func (c *testClient) send(typ protocol.MessageType, payload []byte) error {
	return c.fc.WriteFrame(typ, payload)
}

func (c *testClient) mustSend(typ protocol.MessageType, payload []byte) {
	c.t.Helper()
	if err := c.send(typ, payload); err != nil {
		c.t.Fatalf("send %s: %v", typ, err)
	}
}

func (c *testClient) next(timeout time.Duration) (protocol.Frame, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	f, err := c.fc.ReadFrame()
	if err != nil {
		return protocol.Frame{}, err
	}
	switch f.Type {
	case protocol.MsgData:
		c.output.Write(f.Payload)
	case protocol.MsgExit:
		st, perr := protocol.ParseExit(f.Payload)
		if perr != nil {
			return protocol.Frame{}, perr
		}
		c.exitStatus = &st
	case protocol.MsgError:
		em, perr := protocol.ParseError(f.Payload)
		if perr != nil {
			return protocol.Frame{}, perr
		}
		c.serverErr = &em
	}
	return f, nil
}

func (c *testClient) handshake(rows, cols uint16, env []protocol.EnvVar) string {
	c.t.Helper()
	c.mustSend(protocol.MsgHello, protocol.EncodeHello(protocol.Version))
	f, err := c.next(2 * time.Second)
	if err != nil {
		c.t.Fatalf("read HelloAck: %v", err)
	}
	if f.Type != protocol.MsgHelloAck {
		c.t.Fatalf("expected HelloAck, got %s (server error %+v)", f.Type, c.serverErr)
	}
	v, err := protocol.ParseHello(f.Payload)
	if err != nil || v != protocol.Version {
		c.t.Fatalf("HelloAck version = %d, %v", v, err)
	}
	start := protocol.StartRequest{Rows: rows, Cols: cols, Env: env}
	c.mustSend(protocol.MsgStart, start.Encode())
	f, err = c.next(2 * time.Second)
	if err != nil {
		c.t.Fatalf("read Started: %v", err)
	}
	if f.Type == protocol.MsgError {
		c.t.Fatalf("handshake rejected: %s: %s", c.serverErr.Code, c.serverErr.Text)
	}
	if f.Type != protocol.MsgStarted {
		c.t.Fatalf("expected Started, got %s", f.Type)
	}
	name, err := protocol.ParseStarted(f.Payload)
	if err != nil {
		c.t.Fatalf("parse Started: %v", err)
	}
	return name
}

func (c *testClient) waitOutput(substr string, timeout time.Duration) string {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for !strings.Contains(c.output.String(), substr) {
		rem := time.Until(deadline)
		if rem <= 0 {
			c.t.Fatalf("timeout waiting for %q in output %q (exit=%v err=%+v)", substr, c.output.String(), c.exitStatus, c.serverErr)
		}
		f, err := c.next(rem)
		if err != nil {
			c.t.Fatalf("read waiting for %q: %v (output %q)", substr, err, c.output.String())
		}
		switch f.Type {
		case protocol.MsgError:
			c.t.Fatalf("server error (%s): %s", c.serverErr.Code, c.serverErr.Text)
		case protocol.MsgExit:
			c.t.Fatalf("session exited (%+v) before output %q; output %q", *c.exitStatus, substr, c.output.String())
		}
	}
	return c.output.String()
}

func (c *testClient) waitExit(timeout time.Duration) protocol.ExitStatus {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for c.exitStatus == nil {
		rem := time.Until(deadline)
		if rem <= 0 {
			c.t.Fatalf("timeout waiting for Exit (output %q)", c.output.String())
		}
		f, err := c.next(rem)
		if err != nil {
			c.t.Fatalf("read waiting for Exit: %v (output %q)", err, c.output.String())
		}
		if f.Type == protocol.MsgError {
			c.t.Fatalf("server error (%s): %s", c.serverErr.Code, c.serverErr.Text)
		}
	}
	return *c.exitStatus
}

func (c *testClient) expectClosed(timeout time.Duration) {
	c.t.Helper()
	_, err := c.next(timeout)
	if err == nil {
		c.t.Fatalf("expected connection close, got frame")
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		c.t.Fatalf("timeout waiting for connection close: %v", err)
	}
}

func (c *testClient) readError(timeout time.Duration) protocol.ErrorMessage {
	c.t.Helper()
	f, err := c.next(timeout)
	if err != nil {
		c.t.Fatalf("read Error frame: %v", err)
	}
	if f.Type != protocol.MsgError || c.serverErr == nil {
		c.t.Fatalf("expected Error frame, got %s", f.Type)
	}
	return *c.serverErr
}

func TestSpawnExitAndTrailingOutput(t *testing.T) {
	ts := startTestServer(t, server.Config{
		Backend: server.ExecBackend{Argv: []string{"/bin/sh", "-c", "printf 'hello world\\n'; exit 7"}},
	})
	c := dialRaw(t, ts.path)
	if name := c.handshake(24, 80, nil); name != "ubuntu" {
		t.Fatalf("Started container = %q", name)
	}
	c.waitOutput("hello world", 2*time.Second)
	st := c.waitExit(2 * time.Second)
	if st.ExitCode != 7 || st.Signal != 0 {
		t.Fatalf("exit status = %+v, want code 7", st)
	}
	c.expectClosed(time.Second)
}

func TestHandshakeErrors(t *testing.T) {
	ts := startTestServer(t, server.Config{
		Backend: server.ExecBackend{Argv: []string{"/bin/sh", "-c", "exit 0"}},
	})

	t.Run("expected Hello", func(t *testing.T) {
		c := dialRaw(t, ts.path)
		c.mustSend(protocol.MsgStart, (protocol.StartRequest{Rows: 24, Cols: 80}).Encode())
		em := c.readError(2 * time.Second)
		if em.Code != protocol.ErrCodeProtocol {
			t.Fatalf("error code = %v, want protocol", em.Code)
		}
		c.expectClosed(time.Second)
	})

	t.Run("version mismatch", func(t *testing.T) {
		c := dialRaw(t, ts.path)
		c.mustSend(protocol.MsgHello, protocol.EncodeHello(protocol.Version+1))
		em := c.readError(2 * time.Second)
		if em.Code != protocol.ErrCodeVersion {
			t.Fatalf("error code = %v, want version", em.Code)
		}
		c.expectClosed(time.Second)
	})

	t.Run("invalid Hello payload", func(t *testing.T) {
		c := dialRaw(t, ts.path)
		c.mustSend(protocol.MsgHello, []byte{1})
		em := c.readError(2 * time.Second)
		if em.Code != protocol.ErrCodeProtocol {
			t.Fatalf("error code = %v, want protocol", em.Code)
		}
		c.expectClosed(time.Second)
	})

	t.Run("disallowed environment", func(t *testing.T) {
		c := dialRaw(t, ts.path)
		c.mustSend(protocol.MsgHello, protocol.EncodeHello(protocol.Version))
		f, err := c.next(2 * time.Second)
		if err != nil || f.Type != protocol.MsgHelloAck {
			t.Fatalf("HelloAck: frame=%v err=%v", f.Type, err)
		}
		req := protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "LD_PRELOAD", Value: "/evil.so"}}}
		c.mustSend(protocol.MsgStart, req.Encode())
		em := c.readError(2 * time.Second)
		if em.Code != protocol.ErrCodeBadRequest {
			t.Fatalf("error code = %v, want bad_request", em.Code)
		}
		c.expectClosed(time.Second)
	})

	t.Run("bad Start size", func(t *testing.T) {
		c := dialRaw(t, ts.path)
		c.mustSend(protocol.MsgHello, protocol.EncodeHello(protocol.Version))
		if f, err := c.next(2 * time.Second); err != nil || f.Type != protocol.MsgHelloAck {
			t.Fatalf("HelloAck: %v %v", f.Type, err)
		}
		req := protocol.StartRequest{Rows: protocol.MaxRows + 1, Cols: 80}
		c.mustSend(protocol.MsgStart, req.Encode())
		em := c.readError(2 * time.Second)
		if em.Code != protocol.ErrCodeBadRequest {
			t.Fatalf("error code = %v, want bad_request", em.Code)
		}
	})
}

func TestHandshakeTimeout(t *testing.T) {
	ts := startTestServer(t, server.Config{
		HandshakeTimeout: 100 * time.Millisecond,
		Backend:          server.ExecBackend{Argv: []string{"/bin/sh", "-c", "exit 0"}},
	})
	conn, err := net.DialTimeout("unix", ts.path, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 256)
	_, rerr := conn.Read(buf)
	elapsed := time.Since(start)
	var ne net.Error
	if errors.As(rerr, &ne) && ne.Timeout() {
		t.Fatal("client read timed out; server did not close idle handshake")
	}
	if elapsed > time.Second {
		t.Fatalf("idle connection took %v to close", elapsed)
	}
	_ = conn.Close()

	// Daemon still works afterwards.
	c := dialRaw(t, ts.path)
	c.handshake(24, 80, nil)
	c.waitExit(2 * time.Second)
}

func TestMalformedSessionAndDaemonSurvives(t *testing.T) {
	ts := startTestServer(t, server.Config{
		Backend: server.ExecBackend{Argv: []string{"/bin/sh", "-c", "echo READY; cat"}},
	})

	cases := []struct {
		name string
		send func(c *testClient)
	}{
		{"resize too large", func(c *testClient) {
			c.mustSend(protocol.MsgResize, protocol.EncodeResize(protocol.Resize{Rows: 5000, Cols: 80}))
		}},
		{"resize truncated", func(c *testClient) {
			c.mustSend(protocol.MsgResize, []byte{1, 2, 3})
		}},
		{"invalid signal", func(c *testClient) {
			c.mustSend(protocol.MsgSignal, protocol.EncodeSignal(9)) // SIGKILL not allowed
		}},
		{"signal wrong length", func(c *testClient) {
			c.mustSend(protocol.MsgSignal, []byte{2, 3})
		}},
		{"oversized data", func(c *testClient) {
			c.mustSend(protocol.MsgData, make([]byte, protocol.MaxDataPayload+1))
		}},
		{"unexpected message", func(c *testClient) {
			c.mustSend(protocol.MsgStart, (protocol.StartRequest{Rows: 24, Cols: 80}).Encode())
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := dialRaw(t, ts.path)
			c.handshake(24, 80, nil)
			c.waitOutput("READY", 2*time.Second)
			tc.send(c)
			em := c.readError(2 * time.Second)
			if em.Code != protocol.ErrCodeProtocol {
				t.Fatalf("error code = %v, want protocol", em.Code)
			}
			c.expectClosed(2 * time.Second)
		})
	}

	// The daemon must still accept and run a fresh session.
	c := dialRaw(t, ts.path)
	c.handshake(24, 80, nil)
	c.waitOutput("READY", 2*time.Second)
	c.mustSend(protocol.MsgClose, nil)
	c.waitExit(2 * time.Second)
}

func TestMalformedFramingAndTruncatedInput(t *testing.T) {
	ts := startTestServer(t, server.Config{
		Backend: server.ExecBackend{Argv: []string{"/bin/sh", "-c", "echo ALIVE; exit 0"}},
	})

	writeRaw := func(t *testing.T, raw []byte, closeConn bool) {
		t.Helper()
		conn, err := net.DialTimeout("unix", ts.path, 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		if _, err := conn.Write(raw); err != nil {
			t.Logf("raw write: %v", err)
		}
		if closeConn {
			_ = conn.Close()
		} else {
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			buf := make([]byte, 512)
			n, _ := conn.Read(buf)
			if n == 0 {
				t.Fatalf("expected Error frame before close")
			}
			_ = conn.Close()
		}
	}

	hdr := func(length uint32, typ byte) []byte {
		b := make([]byte, 5)
		binary.BigEndian.PutUint32(b[:4], length)
		b[4] = typ
		return b
	}

	t.Run("oversized frame length", func(t *testing.T) {
		writeRaw(t, hdr(protocol.MaxFramePayload+1, byte(protocol.MsgHello)), false)
	})
	t.Run("unknown message type", func(t *testing.T) {
		writeRaw(t, hdr(0, 200), false)
	})
	t.Run("truncated Hello payload", func(t *testing.T) {
		raw := append(hdr(2, byte(protocol.MsgHello)), 0)
		writeRaw(t, raw, true)
	})
	t.Run("truncated Start payload after Hello", func(t *testing.T) {
		raw := hdr(2, byte(protocol.MsgHello))
		raw = append(raw, 0, 1)
		raw = append(raw, hdr(10, byte(protocol.MsgStart))...)
		raw = append(raw, 0, 0)
		writeRaw(t, raw, true)
	})
	t.Run("empty connection", func(t *testing.T) {
		writeRaw(t, nil, true)
	})

	// Fresh session still works after all malformed connections.
	c := dialRaw(t, ts.path)
	c.handshake(24, 80, nil)
	c.waitOutput("ALIVE", 2*time.Second)
	st := c.waitExit(2 * time.Second)
	if st.ExitCode != 0 {
		t.Fatalf("exit = %+v", st)
	}
}

func TestEnvironmentFiltering(t *testing.T) {
	envPath, err := exec.LookPath("env")
	if err != nil {
		t.Skip("env executable not found")
	}
	base := []string{
		"PATH=/usr/bin:/bin",
		"TERM=base-term",
		"LANG=C.UTF-8",
		"HOME=/home/tester",
		"KEEP=yes",
		"SNAP=distrobox-snap",
		"SNAP_NAME=distrobox",
		"SNAP_USER_DATA=/snap/data",
		"LD_PRELOAD=/evil.so",
		"LD_LIBRARY_PATH=/evil",
		"LD_AUDIT=/audit.so",
	}
	clientEnv := []protocol.EnvVar{
		{Key: "COLORTERM", Value: "truecolor"},
		{Key: "LANG", Value: "en_US.UTF-8"},
		{Key: "LC_ALL", Value: "C.UTF-8"},
		{Key: "LC_CTYPE", Value: "C.UTF-8"},
		{Key: "TERM", Value: "xterm-256color"},
	}
	ts := startTestServer(t, server.Config{
		Backend: server.ExecBackend{Argv: []string{envPath}},
		BaseEnv: base,
	})
	c := dialRaw(t, ts.path)
	c.handshake(24, 80, clientEnv)
	st := c.waitExit(2 * time.Second)
	if st.ExitCode != 0 {
		t.Fatalf("env exit = %+v, output=%q", st, c.output.String())
	}
	out := c.output.String()
	for _, want := range []string{
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"LANG=en_US.UTF-8",
		"LC_ALL=C.UTF-8",
		"LC_CTYPE=C.UTF-8",
		"KEEP=yes",
		"HOME=/home/tester",
		"PATH=/usr/bin:/bin",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{
		"SNAP=", "SNAP_NAME=", "SNAP_USER_DATA=",
		"LD_PRELOAD=", "LD_LIBRARY_PATH=", "LD_AUDIT=",
		"TERM=base-term",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("output contains forbidden %q:\n%s", bad, out)
		}
	}
}

func TestBuildChildEnvUnit(t *testing.T) {
	base := []string{"PATH=/bin", "SNAP_NAME=x", "LD_PRELOAD=/x.so", "TERM=dumb", "bad-entry", "NUL=a\x00b"}
	env, err := server.BuildChildEnv(base, []protocol.EnvVar{{Key: "TERM", Value: "vt100"}, {Key: "LC_ALL", Value: "C"}})
	if err != nil {
		t.Fatalf("BuildChildEnv: %v", err)
	}
	got := strings.Join(env, "\n")
	for _, want := range []string{"LC_ALL=C", "PATH=/bin", "TERM=vt100"} {
		if !strings.Contains(got, want) {
			t.Errorf("env %q missing %q", got, want)
		}
	}
	for _, bad := range []string{"SNAP", "LD_", "bad-entry", "NUL"} {
		if strings.Contains(got, bad) {
			t.Errorf("env %q contains forbidden %q", got, bad)
		}
	}
	if _, err := server.BuildChildEnv(base, []protocol.EnvVar{{Key: "LD_PRELOAD", Value: "/x"}}); err == nil {
		t.Fatal("BuildChildEnv accepted LD_PRELOAD")
	}
	if _, err := server.BuildChildEnv(base, []protocol.EnvVar{{Key: "TERM", Value: "a\x00b"}}); err == nil {
		t.Fatal("BuildChildEnv accepted NUL value")
	}
}

func TestInitialWinsizeAndResizeSIGWINCHAndEOF(t *testing.T) {
	script := `trap 'echo WINCH; stty size' WINCH; stty size; while read line; do echo "GOT:$line"; done`
	ts := startTestServer(t, server.Config{
		Backend: server.ExecBackend{Argv: []string{"/bin/sh", "-c", script}},
	})
	c := dialRaw(t, ts.path)
	c.handshake(24, 80, nil)
	c.waitOutput("24 80", 2*time.Second)

	c.mustSend(protocol.MsgResize, protocol.EncodeResize(protocol.Resize{
		Rows: 41, Cols: 132, XPixel: 1320, YPixel: 880,
	}))
	c.waitOutput("WINCH", 2*time.Second)
	c.waitOutput("41 132", 2*time.Second)

	c.mustSend(protocol.MsgData, []byte("ping\n"))
	c.waitOutput("GOT:ping", 2*time.Second)

	// Half-close stdin: server translates EOF to VEOF for canonical read.
	c.mustSend(protocol.MsgEOF, nil)
	st := c.waitExit(2 * time.Second)
	if st.ExitCode != 0 || st.Signal != 0 {
		t.Fatalf("exit = %+v, output=%q", st, c.output.String())
	}
}

func TestSignalForwarding(t *testing.T) {
	script := `trap 'echo GOTINT; exit 42' INT; echo READY; while true; do sleep 0.05; done`
	ts := startTestServer(t, server.Config{
		Backend: server.ExecBackend{Argv: []string{"/bin/sh", "-c", script}},
	})
	c := dialRaw(t, ts.path)
	c.handshake(24, 80, nil)
	c.waitOutput("READY", 2*time.Second)
	c.mustSend(protocol.MsgSignal, protocol.EncodeSignal(protocol.SigInt))
	c.waitOutput("GOTINT", 2*time.Second)
	st := c.waitExit(2 * time.Second)
	if st.ExitCode != 42 || st.Signal != 0 {
		t.Fatalf("exit after SIGINT = %+v, output=%q", st, c.output.String())
	}
}

type countingBackend struct {
	calls atomic.Int32
	argv  []string
}

func (b *countingBackend) Command(container string) (*exec.Cmd, error) {
	b.calls.Add(1)
	return exec.Command(b.argv[0], b.argv[1:]...), nil
}

func TestPeerUIDRejection(t *testing.T) {
	t.Run("real SO_PEERCRED mismatch", func(t *testing.T) {
		backend := &countingBackend{argv: []string{"/bin/sh", "-c", "exit 0"}}
		ts := startTestServer(t, server.Config{
			Backend: backend,
			AllowedUID: func() uint32 {
				return uint32(os.Getuid()) + 1
			},
		})
		c := dialRaw(t, ts.path)
		em := c.readError(2 * time.Second)
		if em.Code != protocol.ErrCodePermission {
			t.Fatalf("error code = %v, want permission", em.Code)
		}
		c.expectClosed(time.Second)
		if backend.calls.Load() != 0 {
			t.Fatalf("backend called %d times", backend.calls.Load())
		}
	})

	t.Run("injected peer mismatch", func(t *testing.T) {
		backend := &countingBackend{argv: []string{"/bin/sh", "-c", "exit 0"}}
		ts := startTestServer(t, server.Config{
			Backend:    backend,
			AllowedUID: func() uint32 { return 1000 },
			PeerUID: func(*net.UnixConn) (uint32, error) {
				return 4242, nil
			},
		})
		c := dialRaw(t, ts.path)
		em := c.readError(2 * time.Second)
		if em.Code != protocol.ErrCodePermission {
			t.Fatalf("error code = %v, want permission", em.Code)
		}
		if backend.calls.Load() != 0 {
			t.Fatalf("backend called %d times", backend.calls.Load())
		}
	})

	t.Run("peer credentials error", func(t *testing.T) {
		backend := &countingBackend{argv: []string{"/bin/sh", "-c", "exit 0"}}
		ts := startTestServer(t, server.Config{
			Backend: backend,
			PeerUID: func(*net.UnixConn) (uint32, error) {
				return 0, errors.New("no credentials")
			},
		})
		c := dialRaw(t, ts.path)
		em := c.readError(2 * time.Second)
		if em.Code != protocol.ErrCodePermission {
			t.Fatalf("error code = %v, want permission", em.Code)
		}
		if backend.calls.Load() != 0 {
			t.Fatalf("backend called %d times", backend.calls.Load())
		}
	})

	t.Run("real SO_PEERCRED accepted", func(t *testing.T) {
		backend := &countingBackend{argv: []string{"/bin/sh", "-c", "exit 0"}}
		ts := startTestServer(t, server.Config{Backend: backend})
		c := dialRaw(t, ts.path)
		c.handshake(24, 80, nil)
		c.waitExit(2 * time.Second)
		if backend.calls.Load() != 1 {
			t.Fatalf("backend called %d times, want 1", backend.calls.Load())
		}
	})
}

func TestConcurrentSessions(t *testing.T) {
	ts := startTestServer(t, server.Config{
		Backend: server.ExecBackend{Argv: []string{"/bin/sh", "-c", `read line; echo "ECHO:$line"; exit 3`}},
	})
	const n = 6
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			err := runRawSession(ts.path, id)
			if err != nil {
				errs <- fmt.Errorf("session %d: %w", id, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func runRawSession(path string, id int) error {
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	uc := conn.(*net.UnixConn)
	fc := protocol.NewFramedConn(uc)
	deadline := time.Now().Add(5 * time.Second)
	_ = uc.SetDeadline(deadline)

	if err := fc.WriteFrame(protocol.MsgHello, protocol.EncodeHello(protocol.Version)); err != nil {
		return err
	}
	f, err := fc.ReadFrame()
	if err != nil {
		return fmt.Errorf("read HelloAck: %w", err)
	}
	if f.Type != protocol.MsgHelloAck {
		return fmt.Errorf("expected HelloAck, got %s", f.Type)
	}
	req := protocol.StartRequest{Rows: 24, Cols: 80}
	if err := fc.WriteFrame(protocol.MsgStart, req.Encode()); err != nil {
		return err
	}
	f, err = fc.ReadFrame()
	if err != nil {
		return fmt.Errorf("read Started: %w", err)
	}
	if f.Type != protocol.MsgStarted {
		return fmt.Errorf("expected Started, got %s", f.Type)
	}
	msg := fmt.Sprintf("msg-%d\n", id)
	if err := fc.WriteFrame(protocol.MsgData, []byte(msg)); err != nil {
		return err
	}
	var out bytes.Buffer
	for {
		f, err := fc.ReadFrame()
		if err != nil {
			return fmt.Errorf("read after data: %w", err)
		}
		switch f.Type {
		case protocol.MsgData:
			out.Write(f.Payload)
			if strings.Contains(out.String(), fmt.Sprintf("ECHO:msg-%d", id)) {
				// keep reading for Exit
			}
		case protocol.MsgExit:
			st, perr := protocol.ParseExit(f.Payload)
			if perr != nil {
				return perr
			}
			if st.ExitCode != 3 {
				return fmt.Errorf("exit = %+v", st)
			}
			if !strings.Contains(out.String(), fmt.Sprintf("ECHO:msg-%d", id)) {
				return fmt.Errorf("output %q missing own echo", out.String())
			}
			return nil
		case protocol.MsgError:
			em, _ := protocol.ParseError(f.Payload)
			return fmt.Errorf("server error (%s): %s", em.Code, em.Text)
		default:
			return fmt.Errorf("unexpected frame %s", f.Type)
		}
	}
}

func TestMaxSessions(t *testing.T) {
	ts := startTestServer(t, server.Config{
		Backend:     server.ExecBackend{Argv: []string{"/bin/cat"}},
		MaxSessions: 2,
	})
	var clients []*testClient
	for i := 0; i < 2; i++ {
		c := dialRaw(t, ts.path)
		c.handshake(24, 80, nil)
		clients = append(clients, c)
	}
	third := dialRaw(t, ts.path)
	em := third.readError(2 * time.Second)
	if em.Code != protocol.ErrCodeBusy {
		t.Fatalf("third session error = %v, want busy", em.Code)
	}

	for _, c := range clients {
		c.mustSend(protocol.MsgClose, nil)
	}
	for _, c := range clients {
		c.waitExit(2 * time.Second)
	}
	// Wait for a slot to become available again.
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, err := net.DialTimeout("unix", ts.path, 200*time.Millisecond)
		if err == nil {
			fc := protocol.NewFramedConn(conn)
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			_ = fc.WriteFrame(protocol.MsgHello, protocol.EncodeHello(protocol.Version))
			f, rerr := fc.ReadFrame()
			_ = conn.Close()
			if rerr == nil && f.Type == protocol.MsgHelloAck {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("session slot was not released after Close")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSocketSecurity(t *testing.T) {
	t.Run("mode 0600", func(t *testing.T) {
		ts := startTestServer(t, server.Config{})
		fi, err := os.Lstat(ts.path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSocket == 0 {
			t.Fatalf("path is not a socket: %v", fi.Mode())
		}
		if perm := fi.Mode().Perm(); perm != 0600 {
			t.Fatalf("socket mode = %04o, want 0600", perm)
		}
	})

	t.Run("mode 0600 with permissive umask", func(t *testing.T) {
		dir := shortDir(t)
		path := filepath.Join(dir, "s")
		srv, err := server.NewServer(server.Config{
			SocketPath: path,
			Backend:    server.ExecBackend{Argv: []string{"/bin/true"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		old := syscall.Umask(0)
		lerr := srv.Listen()
		syscall.Umask(old)
		if lerr != nil {
			t.Fatalf("Listen: %v", lerr)
		}
		defer func() {
			srv.Shutdown()
			_ = os.Remove(path)
		}()
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0600 {
			t.Fatalf("socket mode = %04o with umask 0, want 0600", perm)
		}
	})

	t.Run("refuses regular file", func(t *testing.T) {
		dir := shortDir(t)
		path := filepath.Join(dir, "s")
		if err := os.WriteFile(path, []byte("keep me"), 0644); err != nil {
			t.Fatal(err)
		}
		srv, err := server.NewServer(server.Config{
			SocketPath: path,
			Backend:    server.ExecBackend{Argv: []string{"/bin/true"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Listen(); err == nil {
			t.Fatal("Listen replaced a regular file")
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil || string(data) != "keep me" {
			t.Fatalf("file changed: %q, %v", data, rerr)
		}
	})

	t.Run("refuses symlink", func(t *testing.T) {
		dir := shortDir(t)
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "s")
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		srv, err := server.NewServer(server.Config{
			SocketPath: path,
			Backend:    server.ExecBackend{Argv: []string{"/bin/true"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Listen(); err == nil {
			t.Fatal("Listen replaced a symlink")
		}
		if fi, lerr := os.Lstat(path); lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink no longer present: %v %v", fi, lerr)
		}
	})

	t.Run("replaces stale socket", func(t *testing.T) {
		dir := shortDir(t)
		path := filepath.Join(dir, "s")
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		ln.SetUnlinkOnClose(false)
		_ = ln.Close()
		if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSocket == 0 {
			t.Fatalf("stale socket missing: %v %v", fi, err)
		}
		ts := startTestServer(t, server.Config{
			SocketPath: path,
			Backend:    server.ExecBackend{Argv: []string{"/bin/sh", "-c", "exit 0"}},
		})
		fi, err := os.Lstat(ts.path)
		if err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("replacement socket: %v %v", fi, err)
		}
		c := dialRaw(t, ts.path)
		c.handshake(24, 80, nil)
		c.waitExit(2 * time.Second)
	})

	t.Run("path too long", func(t *testing.T) {
		dir := shortDir(t)
		path := filepath.Join(dir, strings.Repeat("s", 120))
		srv, err := server.NewServer(server.Config{
			SocketPath: path,
			Backend:    server.ExecBackend{Argv: []string{"/bin/true"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Listen(); err == nil {
			t.Fatal("Listen accepted an overlong socket path")
		}
	})
}

func TestShutdownAndReconnect(t *testing.T) {
	ts := startTestServer(t, server.Config{
		Backend: server.ExecBackend{Argv: []string{"/bin/sh", "-c", `read line; echo "OK:$line"; exit 0`}},
	})
	for _, word := range []string{"one", "two"} {
		c := dialRaw(t, ts.path)
		c.handshake(24, 80, nil)
		c.mustSend(protocol.MsgData, []byte(word+"\n"))
		c.waitOutput("OK:"+word, 2*time.Second)
		st := c.waitExit(2 * time.Second)
		if st.ExitCode != 0 {
			t.Fatalf("exit = %+v", st)
		}
	}

	// Shutdown with an active child: child is terminated, socket removed,
	// and the path can be reused by a new server.
	dir := shortDir(t)
	path := filepath.Join(dir, "s")
	pidFile := filepath.Join(dir, "child.pid")
	script := fmt.Sprintf(`echo $$ > %s; trap '' HUP; echo READY; sleep 30`, pidFile)
	ts2 := startTestServer(t, server.Config{
		SocketPath:     path,
		Backend:        server.ExecBackend{Argv: []string{"/bin/sh", "-c", script}},
		TerminateGrace: 100 * time.Millisecond,
	})
	c := dialRaw(t, ts2.path)
	c.handshake(24, 80, nil)
	c.waitOutput("READY", 2*time.Second)
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	var childPID int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(pidBytes)), "%d", &childPID); err != nil || childPID <= 0 {
		t.Fatalf("bad pid file %q: %v", pidBytes, err)
	}
	if err := ts2.stop(5 * time.Second); err != nil {
		t.Fatalf("stop server: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket still exists after shutdown: %v", err)
	}
	// Connection must be closed.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := c.next(200 * time.Millisecond); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("client connection stayed open after server shutdown")
		}
	}
	// Child and its process group must be gone (reaped).
	deadline = time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %d still alive after shutdown (kill 0 err=%v)", childPID, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Reuse the same path with a new server.
	ts3 := startTestServer(t, server.Config{
		SocketPath: path,
		Backend:    server.ExecBackend{Argv: []string{"/bin/sh", "-c", "exit 0"}},
	})
	c2 := dialRaw(t, ts3.path)
	c2.handshake(24, 80, nil)
	c2.waitExit(2 * time.Second)
}

func TestClientCloseAndDisconnectTerminateChild(t *testing.T) {
	t.Run("Close escalates and reports exit", func(t *testing.T) {
		script := `trap '' HUP; echo READY; sleep 30`
		ts := startTestServer(t, server.Config{
			Backend:        server.ExecBackend{Argv: []string{"/bin/sh", "-c", script}},
			TerminateGrace: 100 * time.Millisecond,
		})
		c := dialRaw(t, ts.path)
		c.handshake(24, 80, nil)
		c.waitOutput("READY", 2*time.Second)
		c.mustSend(protocol.MsgClose, nil)
		st := c.waitExit(2 * time.Second)
		if st.ExitCodeValue() != 143 {
			t.Fatalf("exit after Close = %+v (value %d), want TERM/143", st, st.ExitCodeValue())
		}
	})

	t.Run("disconnect kills child", func(t *testing.T) {
		dir := shortDir(t)
		pidFile := filepath.Join(dir, "child.pid")
		script := fmt.Sprintf(`echo $$ > %s; trap '' HUP; echo READY; sleep 30`, pidFile)
		ts := startTestServer(t, server.Config{
			Backend:        server.ExecBackend{Argv: []string{"/bin/sh", "-c", script}},
			TerminateGrace: 100 * time.Millisecond,
		})
		c := dialRaw(t, ts.path)
		c.handshake(24, 80, nil)
		c.waitOutput("READY", 2*time.Second)
		pidBytes, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read pid file: %v", err)
		}
		var childPID int
		if _, err := fmt.Sscanf(strings.TrimSpace(string(pidBytes)), "%d", &childPID); err != nil || childPID <= 0 {
			t.Fatalf("bad pid file %q: %v", pidBytes, err)
		}
		_ = c.conn.Close()
		deadline := time.Now().Add(3 * time.Second)
		for {
			err := syscall.Kill(childPID, 0)
			if errors.Is(err, syscall.ESRCH) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("child %d still alive after disconnect (err=%v)", childPID, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		// Daemon still serves a new connection.
		deadline = time.Now().Add(2 * time.Second)
		for {
			conn, derr := net.DialTimeout("unix", ts.path, 200*time.Millisecond)
			if derr == nil {
				fc := protocol.NewFramedConn(conn)
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				_ = fc.WriteFrame(protocol.MsgHello, protocol.EncodeHello(protocol.Version))
				f, rerr := fc.ReadFrame()
				_ = conn.Close()
				if rerr == nil && f.Type == protocol.MsgHelloAck {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("daemon did not accept new connection after disconnect")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}
