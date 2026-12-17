// Package client implements toolbox-shell: it connects to toolboxd, performs
// the protocol handshake, puts the local terminal in raw mode, and relays
// stdin/stdout, window size changes and signals over the Unix socket.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/pty"
)

// Config configures a client run. Zero values use process defaults.
type Config struct {
	SocketPath       string
	Stdin            *os.File
	Stdout           io.Writer
	Stderr           io.Writer
	Environ          []string
	HandshakeTimeout time.Duration
	DefaultWinsize   pty.Winsize
}

// Run connects to toolboxd, runs one session, and returns the exit code that
// should be propagated to the caller. It restores the local terminal on all
// return paths, including errors and signals.
func Run(ctx context.Context, cfg Config) (code int, err error) {
	if cfg.SocketPath == "" {
		return 1, errors.New("socket path is required")
	}
	if cfg.Stdin == nil {
		cfg.Stdin = os.Stdin
	}
	if cfg.Stdout == nil {
		cfg.Stdout = os.Stdout
	}
	if cfg.Stderr == nil {
		cfg.Stderr = os.Stderr
	}
	if cfg.Environ == nil {
		cfg.Environ = os.Environ()
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = 5 * time.Second
	}
	if cfg.DefaultWinsize.Rows == 0 && cfg.DefaultWinsize.Cols == 0 {
		cfg.DefaultWinsize = pty.Winsize{Rows: 24, Cols: 80}
	}

	// Make SIGPIPE non-fatal so a closed stdout cannot kill us before the
	// terminal is restored.
	sigpipe := make(chan os.Signal, 1)
	signal.Notify(sigpipe, syscall.SIGPIPE)
	defer signal.Stop(sigpipe)

	conn, err := net.DialTimeout("unix", cfg.SocketPath, cfg.HandshakeTimeout)
	if err != nil {
		return 1, fmt.Errorf("connect %s: %w", cfg.SocketPath, err)
	}
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		conn.Close()
		return 1, errors.New("unexpected non-unix connection")
	}
	fc := protocol.NewFramedConn(unixConn)
	defer conn.Close()

	// Handshake.
	if err := conn.SetDeadline(time.Now().Add(cfg.HandshakeTimeout)); err != nil {
		return 1, err
	}
	if err := fc.WriteFrame(protocol.MsgHello, protocol.EncodeHello(protocol.Version)); err != nil {
		return 1, fmt.Errorf("send Hello: %w", err)
	}
	frame, err := fc.ReadFrame()
	if err != nil {
		return 1, fmt.Errorf("read HelloAck: %w", err)
	}
	if frame.Type == protocol.MsgError {
		em, perr := protocol.ParseError(frame.Payload)
		if perr != nil {
			return 1, fmt.Errorf("read HelloAck: %w", perr)
		}
		return 1, fmt.Errorf("server error (%s): %s", em.Code, em.Text)
	}
	if frame.Type != protocol.MsgHelloAck {
		return 1, fmt.Errorf("expected HelloAck, got %s", frame.Type)
	}
	version, err := protocol.ParseHello(frame.Payload)
	if err != nil {
		return 1, fmt.Errorf("parse HelloAck: %w", err)
	}
	if version != protocol.Version {
		return 1, fmt.Errorf("server protocol version %d, client supports %d", version, protocol.Version)
	}

	ws := cfg.DefaultWinsize
	if pty.IsTerminal(cfg.Stdin.Fd()) {
		if got, err := pty.GetWinsize(cfg.Stdin.Fd()); err == nil {
			ws = got
		}
	}
	start := protocol.StartRequest{
		Rows:   ws.Rows,
		Cols:   ws.Cols,
		XPixel: ws.XPixel,
		YPixel: ws.YPixel,
		Env:    protocol.FilterClientEnv(cfg.Environ),
	}
	if err := fc.WriteFrame(protocol.MsgStart, start.Encode()); err != nil {
		return 1, fmt.Errorf("send Start: %w", err)
	}
	frame, err = fc.ReadFrame()
	if err != nil {
		return 1, fmt.Errorf("read Started: %w", err)
	}
	if frame.Type == protocol.MsgError {
		em, perr := protocol.ParseError(frame.Payload)
		if perr != nil {
			return 1, fmt.Errorf("read Started: %w", perr)
		}
		return 1, fmt.Errorf("server error (%s): %s", em.Code, em.Text)
	}
	if frame.Type != protocol.MsgStarted {
		return 1, fmt.Errorf("expected Started, got %s", frame.Type)
	}
	if _, err := protocol.ParseStarted(frame.Payload); err != nil {
		return 1, fmt.Errorf("parse Started: %w", err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return 1, err
	}

	// Raw mode after the handshake succeeded so connection errors do not
	// perturb the terminal.
	var (
		rawOriginal syscall.Termios
		rawActive   bool
	)
	restoreTerminal := func() error {
		if !rawActive {
			return nil
		}
		rawActive = false
		return pty.SetTermios(cfg.Stdin.Fd(), rawOriginal)
	}
	defer func() {
		if rerr := restoreTerminal(); rerr != nil && err == nil {
			err = fmt.Errorf("restore terminal: %w", rerr)
			if code == 0 {
				code = 1
			}
		}
	}()
	if pty.IsTerminal(cfg.Stdin.Fd()) {
		orig, rerr := pty.MakeRaw(cfg.Stdin.Fd())
		if rerr != nil {
			return 1, fmt.Errorf("set raw mode: %w", rerr)
		}
		rawOriginal = orig
		rawActive = true
	}

	var (
		fatalSig  atomic.Int32
		canceled  atomic.Bool
		done      = make(chan struct{})
		closeOnce sync.Once
		closeConn = func() { closeOnce.Do(func() { _ = conn.Close() }) }
		sigCh     = make(chan os.Signal, 16)
		winchCh   = make(chan os.Signal, 1)
	)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGTSTP)
	signal.Notify(winchCh, syscall.SIGWINCH)
	defer signal.Stop(sigCh)
	defer signal.Stop(winchCh)
	defer close(done)

	// Context cancellation closes the connection so the read loop exits.
	if ctx != nil {
		go func() {
			select {
			case <-ctx.Done():
				canceled.Store(true)
				closeConn()
			case <-done:
			}
		}()
	}

	sendResize := func() {
		if !pty.IsTerminal(cfg.Stdin.Fd()) {
			return
		}
		got, gerr := pty.GetWinsize(cfg.Stdin.Fd())
		if gerr != nil {
			return
		}
		if got.Rows > protocol.MaxRows {
			got.Rows = protocol.MaxRows
		}
		if got.Cols > protocol.MaxCols {
			got.Cols = protocol.MaxCols
		}
		r := protocol.Resize{Rows: got.Rows, Cols: got.Cols, XPixel: got.XPixel, YPixel: got.YPixel}
		_ = fc.WriteFrame(protocol.MsgResize, protocol.EncodeResize(r))
	}

	// Signal handling goroutine.
	go func() {
		for {
			select {
			case sig := <-sigCh:
				psig, ok := protocolSignal(sig)
				if !ok {
					continue
				}
				_ = fc.WriteFrame(protocol.MsgSignal, protocol.EncodeSignal(psig))
				if sig == syscall.SIGTERM || sig == syscall.SIGHUP {
					fatalSig.Store(int32(psig))
					closeConn()
					return
				}
			case <-winchCh:
				sendResize()
			case <-done:
				return
			}
		}
	}()

	// Stdin pump goroutine.
	go func() {
		buf := make([]byte, protocol.MaxDataPayload)
		for {
			n, rerr := cfg.Stdin.Read(buf)
			if n > 0 {
				if werr := fc.WriteFrame(protocol.MsgData, buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				// Any stdin termination (EOF, closed pipe, hung-up tty)
				// is a half-close of the input stream. Output continues
				// until the server reports Exit.
				_ = fc.WriteFrame(protocol.MsgEOF, nil)
				return
			}
		}
	}()

	var exitStatus *protocol.ExitStatus
	for {
		frame, rerr := fc.ReadFrame()
		if rerr != nil {
			if sig := fatalSig.Load(); sig != 0 {
				return 128 + int(sig), nil
			}
			if canceled.Load() {
				if ctx != nil && ctx.Err() != nil {
					return 1, ctx.Err()
				}
				return 1, errors.New("cancelled")
			}
			if exitStatus != nil && errors.Is(rerr, io.EOF) {
				break
			}
			return 255, fmt.Errorf("connection lost: %w", rerr)
		}
		switch frame.Type {
		case protocol.MsgData:
			if werr := writeAll(cfg.Stdout, frame.Payload); werr != nil {
				closeConn()
				return 1, fmt.Errorf("write stdout: %w", werr)
			}
		case protocol.MsgExit:
			st, perr := protocol.ParseExit(frame.Payload)
			if perr != nil {
				closeConn()
				return 255, fmt.Errorf("parse Exit: %w", perr)
			}
			exitStatus = &st
			// Continue reading until the server closes the stream so all
			// trailing data is drained; server sends Exit last.
		case protocol.MsgError:
			em, perr := protocol.ParseError(frame.Payload)
			closeConn()
			if perr != nil {
				return 1, fmt.Errorf("parse Error: %w", perr)
			}
			return 1, fmt.Errorf("server error (%s): %s", em.Code, em.Text)
		default:
			closeConn()
			return 255, fmt.Errorf("unexpected message %s", frame.Type)
		}
	}
	if exitStatus == nil {
		return 255, errors.New("connection closed without exit status")
	}
	return exitStatus.ExitCodeValue(), nil
}

func protocolSignal(sig os.Signal) (uint8, bool) {
	switch sig {
	case syscall.SIGHUP:
		return protocol.SigHup, true
	case syscall.SIGINT:
		return protocol.SigInt, true
	case syscall.SIGQUIT:
		return protocol.SigQuit, true
	case syscall.SIGTERM:
		return protocol.SigTerm, true
	case syscall.SIGTSTP:
		return protocol.SigTstp, true
	default:
		return 0, false
	}
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}
