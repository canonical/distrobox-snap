package client_test

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/client"
	"github.com/canonical/distrobox-snap/internal/protocol"
)

func shortSocketDir(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TOOLBOX_TEST_TMPDIR")
	if base == "" {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, "c")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if len(filepath.Join(dir, "s")) > 100 {
		t.Fatalf("temporary path too long for unix socket (set TOOLBOX_TEST_TMPDIR or TMPDIR to a short path)")
	}
	return dir
}

func TestRunStdinPumpCancelable(t *testing.T) {
	dir := shortSocketDir(t)
	path := filepath.Join(dir, "s")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	defer func() {
		_ = ln.Close()
		_ = os.Remove(path)
	}()

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := ln.AcceptUnix()
		if err != nil {
			return
		}
		defer conn.Close()
		fc := protocol.NewFramedConn(conn)
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		f, err := fc.ReadFrame()
		if err != nil || f.Type != protocol.MsgHello {
			return
		}
		if err := fc.WriteFrame(protocol.MsgHelloAck, protocol.EncodeHello(protocol.Version)); err != nil {
			return
		}
		f, err = fc.ReadFrame()
		if err != nil || f.Type != protocol.MsgStart {
			return
		}
		if err := fc.WriteFrame(protocol.MsgStarted, protocol.EncodeStarted("ubuntu")); err != nil {
			return
		}
		_ = fc.WriteFrame(protocol.MsgExit, protocol.EncodeExit(protocol.ExitStatus{ExitCode: 0}))
	}()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type result struct {
		code int
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		code, rerr := client.Run(ctx, client.Config{
			SocketPath:       path,
			Stdin:            r,
			Stdout:           io.Discard,
			Stderr:           io.Discard,
			Environ:          []string{"TERM=xterm"},
			HandshakeTimeout: time.Second,
		})
		resCh <- result{code: code, err: rerr}
	}()

	select {
	case res := <-resCh:
		if res.code != 0 || res.err != nil {
			t.Fatalf("Run = (%d, %v), want (0, nil)", res.code, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client.Run did not return while stdin pipe was open and idle")
	}
	select {
	case <-serverDone:
	case <-time.After(time.Second):
		t.Fatal("fake server did not finish")
	}

	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	if strings.Contains(string(buf[:n]), "readStdinCancelable") {
		t.Fatal("stdin reader goroutine still running after Run returned")
	}

	// No lingering reader consumed the pipe after Run returned.
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	_ = r.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	var one [1]byte
	if _, err := io.ReadFull(r, one[:]); err != nil {
		t.Fatalf("stdin pipe not readable after Run returned: %v", err)
	}
	if one[0] != 'x' {
		t.Fatalf("read %q from stdin pipe, want x", one)
	}
}

func TestRunAllowsSlowStartedWithStartTimeout(t *testing.T) {
	dir := shortSocketDir(t)
	path := filepath.Join(dir, "s")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	defer func() {
		_ = ln.Close()
		_ = os.Remove(path)
	}()

	serverDone := make(chan error, 1)
	go func() {
		conn, err := ln.AcceptUnix()
		if err != nil {
			serverDone <- err
			return
		}
		defer conn.Close()
		fc := protocol.NewFramedConn(conn)
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if f, err := fc.ReadFrame(); err != nil || f.Type != protocol.MsgHello {
			serverDone <- err
			return
		}
		if err := fc.WriteFrame(protocol.MsgHelloAck, protocol.EncodeHello(protocol.Version)); err != nil {
			serverDone <- err
			return
		}
		if f, err := fc.ReadFrame(); err != nil || f.Type != protocol.MsgStart {
			serverDone <- err
			return
		}
		// Simulate auto-create delay longer than HandshakeTimeout but shorter
		// than StartTimeout.
		time.Sleep(300 * time.Millisecond)
		if err := fc.WriteFrame(protocol.MsgStarted, protocol.EncodeStarted("ubuntu")); err != nil {
			serverDone <- err
			return
		}
		if err := fc.WriteFrame(protocol.MsgExit, protocol.EncodeExit(protocol.ExitStatus{ExitCode: 0})); err != nil {
			serverDone <- err
			return
		}
		serverDone <- nil
	}()

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	code, runErr := client.Run(context.Background(), client.Config{
		SocketPath:       path,
		Stdin:            devNull,
		Stdout:           io.Discard,
		Stderr:           io.Discard,
		Environ:          []string{"TERM=xterm"},
		HandshakeTimeout: 100 * time.Millisecond,
		StartTimeout:     time.Second,
	})
	if code != 0 || runErr != nil {
		t.Fatalf("Run = (%d, %v), want (0, nil)", code, runErr)
	}
	if err := <-serverDone; err != nil {
		t.Fatalf("fake server: %v", err)
	}
}
