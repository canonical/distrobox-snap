package client

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/pty"
)

func TestClampWinsize(t *testing.T) {
	cases := []struct {
		name string
		in   pty.Winsize
		want pty.Winsize
	}{
		{"within bounds", pty.Winsize{Rows: 24, Cols: 80, XPixel: 640, YPixel: 480}, pty.Winsize{Rows: 24, Cols: 80, XPixel: 640, YPixel: 480}},
		{"rows too large", pty.Winsize{Rows: protocol.MaxRows + 1, Cols: 80, XPixel: 1, YPixel: 2}, pty.Winsize{Rows: protocol.MaxRows, Cols: 80, XPixel: 1, YPixel: 2}},
		{"cols too large", pty.Winsize{Rows: 24, Cols: protocol.MaxCols + 1, XPixel: 3, YPixel: 4}, pty.Winsize{Rows: 24, Cols: protocol.MaxCols, XPixel: 3, YPixel: 4}},
		{"both too large", pty.Winsize{Rows: 65535, Cols: 65535, XPixel: 5, YPixel: 6}, pty.Winsize{Rows: protocol.MaxRows, Cols: protocol.MaxCols, XPixel: 5, YPixel: 6}},
		{"zero rows and cols", pty.Winsize{Rows: 0, Cols: 0, XPixel: 7, YPixel: 8}, pty.Winsize{Rows: 0, Cols: 0, XPixel: 7, YPixel: 8}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clampWinsize(tc.in); got != tc.want {
				t.Fatalf("clampWinsize(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func testSocketDir(t *testing.T) string {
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
		t.Fatal("temporary path too long for unix socket (set TOOLBOX_TEST_TMPDIR or TMPDIR to a short path)")
	}
	return dir
}

func captureClientStart(t *testing.T, stdin *os.File, defaultWS pty.Winsize) protocol.StartRequest {
	t.Helper()
	dir := testSocketDir(t)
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

	startCh := make(chan protocol.StartRequest, 1)
	serverErr := make(chan error, 1)
	go func() {
		conn, err := ln.AcceptUnix()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		fc := protocol.NewFramedConn(conn)
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		f, err := fc.ReadFrame()
		if err != nil || f.Type != protocol.MsgHello {
			serverErr <- err
			return
		}
		if err := fc.WriteFrame(protocol.MsgHelloAck, protocol.EncodeHello(protocol.Version)); err != nil {
			serverErr <- err
			return
		}
		f, err = fc.ReadFrame()
		if err != nil {
			serverErr <- err
			return
		}
		if f.Type != protocol.MsgStart {
			serverErr <- nil
			return
		}
		req, err := protocol.ParseStart(f.Payload)
		if err != nil {
			serverErr <- err
			return
		}
		startCh <- req
		if err := fc.WriteFrame(protocol.MsgStarted, protocol.EncodeStarted("ubuntu")); err != nil {
			serverErr <- err
			return
		}
		if err := fc.WriteFrame(protocol.MsgExit, protocol.EncodeExit(protocol.ExitStatus{ExitCode: 0})); err != nil {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	code, runErr := Run(ctx, Config{
		SocketPath:       path,
		Stdin:            stdin,
		Stdout:           io.Discard,
		Stderr:           io.Discard,
		Environ:          []string{"TERM=xterm"},
		DefaultWinsize:   defaultWS,
		HandshakeTimeout: time.Second,
	})
	if code != 0 || runErr != nil {
		t.Fatalf("Run = (%d, %v), want (0, nil)", code, runErr)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("fake server: %v", err)
	}
	select {
	case req := <-startCh:
		return req
	case <-time.After(time.Second):
		t.Fatal("client did not send Start")
		return protocol.StartRequest{}
	}
}

func TestInitialStartWinsizeClamped(t *testing.T) {
	t.Run("tty geometry", func(t *testing.T) {
		master, slave, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		defer slave.Close()
		oversized := pty.Winsize{
			Rows:   protocol.MaxRows + 500,
			Cols:   protocol.MaxCols + 500,
			XPixel: 321,
			YPixel: 654,
		}
		if err := pty.SetWinsizeFile(slave, oversized); err != nil {
			t.Fatal(err)
		}
		req := captureClientStart(t, slave, pty.Winsize{})
		if req.Rows != protocol.MaxRows || req.Cols != protocol.MaxCols {
			t.Fatalf("Start winsize = %dx%d, want clamped to %dx%d", req.Rows, req.Cols, protocol.MaxRows, protocol.MaxCols)
		}
		if req.XPixel != oversized.XPixel || req.YPixel != oversized.YPixel {
			t.Fatalf("Start pixel size = %dx%d, want %dx%d", req.XPixel, req.YPixel, oversized.XPixel, oversized.YPixel)
		}
	})

	t.Run("default geometry when stdin is not a tty", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		oversized := pty.Winsize{
			Rows:   protocol.MaxRows + 500,
			Cols:   protocol.MaxCols + 500,
			XPixel: 7,
			YPixel: 8,
		}
		req := captureClientStart(t, r, oversized)
		if req.Rows != protocol.MaxRows || req.Cols != protocol.MaxCols {
			t.Fatalf("Start winsize = %dx%d, want clamped to %dx%d", req.Rows, req.Cols, protocol.MaxRows, protocol.MaxCols)
		}
		if req.XPixel != oversized.XPixel || req.YPixel != oversized.YPixel {
			t.Fatalf("Start pixel size = %dx%d, want %dx%d", req.XPixel, req.YPixel, oversized.XPixel, oversized.YPixel)
		}
	})
}
