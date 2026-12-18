// Package server implements the toolboxd session server: a per-user Unix
// socket daemon that allocates a PTY, starts the configured backend
// (distrobox enter by default), and relays bytes, resizes and signals to a
// toolbox-shell client.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/pty"
)

// Config configures a Server. SocketPath, Backend and Container are the only
// required fields.
type Config struct {
	// SocketPath is the Unix socket path. The socket is created with mode 0600.
	SocketPath string
	// Container is the fixed default container used for every session.
	Container string
	// Backend creates the child command. Clients cannot influence it beyond
	// the configured container name.
	Backend Backend
	// BaseEnv is the daemon environment used for child processes. A nil value
	// means os.Environ(). SNAP* and LD_* entries are always scrubbed.
	BaseEnv []string
	// AllowedUID returns the UID permitted to connect. A nil value means the
	// current real UID.
	AllowedUID func() uint32
	// PeerUID extracts the peer UID from a connection. It is injectable for
	// tests; a nil value uses SO_PEERCRED.
	PeerUID func(*net.UnixConn) (uint32, error)
	// HandshakeTimeout bounds the Hello/Start handshake. Default 5s.
	HandshakeTimeout time.Duration
	// DrainTimeout bounds output draining after the child exits. Default 2s.
	DrainTimeout time.Duration
	// WriteTimeout bounds each frame write to a client. Default 5s.
	WriteTimeout time.Duration
	// TerminateGrace is the delay between SIGHUP, SIGTERM and SIGKILL when
	// ending a session. Default 1s.
	TerminateGrace time.Duration
	// MaxSessions is the maximum number of concurrent sessions. Default 16.
	MaxSessions int
	// Logger receives diagnostics; nil discards them.
	Logger *log.Logger
}

// Server is the toolboxd daemon.
type Server struct {
	cfg    Config
	logger *log.Logger

	socketMu         sync.Mutex
	ln               *net.UnixListener
	sockDev, sockIno uint64
	sockIdentity     bool

	mu           sync.Mutex
	conns        map[*net.UnixConn]struct{}
	sessions     map[*session]struct{}
	sem          chan struct{}
	wg           sync.WaitGroup
	shutdownCh   chan struct{}
	shutdownOnce sync.Once
}

var listenMu sync.Mutex

// NewServer validates cfg and returns a Server that has not started listening.
func NewServer(cfg Config) (*Server, error) {
	if cfg.SocketPath == "" {
		return nil, errors.New("server: socket path is required")
	}
	if cfg.Container == "" {
		cfg.Container = "ubuntu"
	}
	if err := protocol.ValidateContainerName(cfg.Container); err != nil {
		return nil, fmt.Errorf("server: invalid container: %w", err)
	}
	if cfg.Backend == nil {
		return nil, errors.New("server: backend is required")
	}
	if cfg.BaseEnv == nil {
		cfg.BaseEnv = os.Environ()
	}
	if cfg.AllowedUID == nil {
		uid := uint32(os.Getuid())
		cfg.AllowedUID = func() uint32 { return uid }
	}
	if cfg.PeerUID == nil {
		cfg.PeerUID = systemPeerUID
	}
	if cfg.HandshakeTimeout <= 0 {
		cfg.HandshakeTimeout = 5 * time.Second
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = 2 * time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 5 * time.Second
	}
	if cfg.TerminateGrace <= 0 {
		cfg.TerminateGrace = time.Second
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 16
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &Server{
		cfg:        cfg,
		logger:     logger,
		conns:      make(map[*net.UnixConn]struct{}),
		sessions:   make(map[*session]struct{}),
		sem:        make(chan struct{}, cfg.MaxSessions),
		shutdownCh: make(chan struct{}),
	}, nil
}

// SocketPath returns the configured socket path.
func (s *Server) SocketPath() string {
	return s.cfg.SocketPath
}

// Container returns the fixed default container name.
func (s *Server) Container() string {
	return s.cfg.Container
}

// Listen creates the Unix socket with mode 0600. The parent directory must be
// owned by the current user and not group/world writable. It replaces a stale
// socket owned by the current user, but refuses to replace a non-socket file,
// a socket owned by someone else, or a live socket answered by a running
// daemon.
func (s *Server) Listen() error {
	s.socketMu.Lock()
	defer s.socketMu.Unlock()
	if s.ln != nil {
		return errors.New("server: already listening")
	}
	ln, dev, ino, err := listenUnixSocket(s.cfg.SocketPath)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.ln = ln
	s.sockDev = dev
	s.sockIno = ino
	s.sockIdentity = true
	s.mu.Unlock()
	return nil
}

// Serve runs the accept loop until ctx is cancelled or the listener fails.
// On return the socket is closed and removed and all sessions have exited.
func (s *Server) Serve(ctx context.Context) error {
	s.socketMu.Lock()
	ln := s.ln
	s.socketMu.Unlock()
	if ln == nil {
		if err := s.Listen(); err != nil {
			return err
		}
		s.socketMu.Lock()
		ln = s.ln
		s.socketMu.Unlock()
	}
	acceptDone := make(chan error, 1)
	go func() { acceptDone <- s.acceptLoop(ln) }()

	var runErr error
	select {
	case <-ctx.Done():
		s.Shutdown()
		if aerr := <-acceptDone; aerr != nil {
			runErr = aerr
		}
	case aerr := <-acceptDone:
		// The accept loop stopped on its own (listener closed or error).
		runErr = aerr
		s.Shutdown()
	}
	// Wait for the accept loop before waiting on sessions so no WaitGroup
	// additions race with Wait. In the ctx.Done branch acceptDone was drained
	// above; in the other branch acceptLoop had already returned.
	s.wg.Wait()
	s.removeSocket()
	return runErr
}

// Shutdown stops accepting connections, closes active connections and wakes
// all sessions so they terminate their children. It is safe to call multiple
// times.
func (s *Server) Shutdown() {
	s.shutdownOnce.Do(func() {
		close(s.shutdownCh)
	})
	s.mu.Lock()
	ln := s.ln
	conns := make([]*net.UnixConn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	for _, sess := range sessions {
		sess.requestShutdown()
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *Server) acceptLoop(ln *net.UnixListener) error {
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if s.isShuttingDown() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		s.trackConn(conn)
		select {
		case s.sem <- struct{}{}:
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer func() { <-s.sem }()
				defer s.untrackConn(conn)
				s.handleConn(conn)
			}()
		default:
			// Best-effort Busy error; never block the accept loop.
			_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
			_ = protocol.NewFramedConn(conn).WriteError(protocol.ErrCodeBusy, "too many sessions")
			s.untrackConn(conn)
			_ = conn.Close()
		}
	}
}

func (s *Server) trackConn(conn *net.UnixConn) {
	s.mu.Lock()
	s.conns[conn] = struct{}{}
	s.mu.Unlock()
}

func (s *Server) untrackConn(conn *net.UnixConn) {
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
	_ = conn.Close()
}

func (s *Server) registerSession(sess *session) {
	s.mu.Lock()
	s.sessions[sess] = struct{}{}
	s.mu.Unlock()
}

func (s *Server) unregisterSession(sess *session) {
	s.mu.Lock()
	delete(s.sessions, sess)
	s.mu.Unlock()
}

func (s *Server) isShuttingDown() bool {
	select {
	case <-s.shutdownCh:
		return true
	default:
		return false
	}
}

const (
	maxUnixSocketPath  = 107
	socketProbeTimeout = 250 * time.Millisecond
)

func (s *Server) removeSocket() {
	path := s.cfg.SocketPath
	fi, err := os.Lstat(path)
	if err != nil {
		return
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || fi.Mode()&os.ModeSocket == 0 || int(st.Uid) != os.Getuid() {
		return
	}
	s.mu.Lock()
	have := s.sockIdentity
	dev, ino := s.sockDev, s.sockIno
	s.mu.Unlock()
	if have && (uint64(st.Dev) != dev || st.Ino != ino) {
		// Another server has replaced the socket at this path; leave it.
		return
	}
	_ = os.Remove(path)
}

func validateSocketDirectory(path string) error {
	dir := filepath.Dir(path)
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("server: socket directory %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("server: socket directory %s is not a directory", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("server: cannot stat socket directory %s", dir)
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("server: socket directory %s is not owned by current user", dir)
	}
	if perm := fi.Mode().Perm(); perm&0022 != 0 {
		return fmt.Errorf("server: socket directory %s is writable by group or others (mode %04o)", dir, perm)
	}
	return nil
}

// prepareExistingSocket checks an existing path before binding. A live socket
// answering a short DialTimeout is refused; only an owned, refused (stale)
// socket is removed.
func prepareExistingSocket(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("server: stat socket path: %w", err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("server: %q exists and is not a socket", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("server: stale socket %q is not owned by current user", path)
	}
	conn, derr := net.DialTimeout("unix", path, socketProbeTimeout)
	if derr == nil {
		_ = conn.Close()
		return fmt.Errorf("server: socket %s is live (another daemon is listening)", path)
	}
	var ne net.Error
	if errors.As(derr, &ne) && ne.Timeout() {
		return fmt.Errorf("server: probing socket %s timed out; refusing to replace", path)
	}
	if errors.Is(derr, syscall.ENOENT) {
		return nil
	}
	if !errors.Is(derr, syscall.ECONNREFUSED) {
		return fmt.Errorf("server: probing socket %s: %w", path, derr)
	}
	// Re-check identity before unlinking to narrow the stale-socket race.
	fi2, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("server: restat socket path: %w", err)
	}
	st2, ok := fi2.Sys().(*syscall.Stat_t)
	if !ok || fi2.Mode()&os.ModeSocket == 0 || int(st2.Uid) != os.Getuid() || !os.SameFile(fi, fi2) {
		return fmt.Errorf("server: socket %s changed while checking staleness; refusing to replace", path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("server: remove stale socket: %w", err)
	}
	return nil
}

func listenUnixSocket(path string) (*net.UnixListener, uint64, uint64, error) {
	if path == "" {
		return nil, 0, 0, errors.New("server: socket path is required")
	}
	if len(path) > maxUnixSocketPath {
		return nil, 0, 0, fmt.Errorf("server: socket path too long (%d bytes, max %d)", len(path), maxUnixSocketPath)
	}
	if err := validateSocketDirectory(path); err != nil {
		return nil, 0, 0, err
	}
	if err := prepareExistingSocket(path); err != nil {
		return nil, 0, 0, err
	}

	// Create the socket with mode 0600 from the start via the process umask;
	// this avoids a chmod-by-path race after bind. Serialize the temporary
	// umask change.
	listenMu.Lock()
	old := syscall.Umask(0177)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	syscall.Umask(old)
	listenMu.Unlock()
	if err != nil {
		return nil, 0, 0, fmt.Errorf("server: listen %s: %w", path, err)
	}
	ln.SetUnlinkOnClose(false)
	fi, err := os.Lstat(path)
	if err != nil {
		_ = ln.Close()
		return nil, 0, 0, fmt.Errorf("server: stat socket: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || fi.Mode()&os.ModeSocket == 0 || int(st.Uid) != os.Getuid() || fi.Mode().Perm() != 0600 {
		_ = ln.Close()
		if ok && fi.Mode()&os.ModeSocket != 0 && int(st.Uid) == os.Getuid() {
			_ = os.Remove(path)
		}
		return nil, 0, 0, fmt.Errorf("server: socket %s has unexpected type, owner or mode", path)
	}
	return ln, uint64(st.Dev), st.Ino, nil
}

func systemPeerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var ucred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		ucred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	if ucred == nil {
		return 0, errors.New("SO_PEERCRED returned no credentials")
	}
	return ucred.Uid, nil
}

func (s *Server) handleConn(conn *net.UnixConn) {
	fc := protocol.NewFramedConn(conn)

	if s.isShuttingDown() {
		_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		_ = fc.WriteError(protocol.ErrCodeShutdown, "server is shutting down")
		return
	}

	peerUID, err := s.cfg.PeerUID(conn)
	if err != nil {
		s.logger.Printf("peer credential check failed: %v", err)
		_ = fc.WriteError(protocol.ErrCodePermission, "cannot determine peer credentials")
		return
	}
	if peerUID != s.cfg.AllowedUID() {
		s.logger.Printf("rejecting peer uid %d (allowed %d)", peerUID, s.cfg.AllowedUID())
		_ = fc.WriteError(protocol.ErrCodePermission, "peer uid not allowed")
		return
	}

	if err := conn.SetDeadline(time.Now().Add(s.cfg.HandshakeTimeout)); err != nil {
		return
	}

	frame, err := fc.ReadFrame()
	if err != nil {
		s.handshakeError(fc, err)
		return
	}
	if frame.Type != protocol.MsgHello {
		_ = fc.WriteError(protocol.ErrCodeProtocol, fmt.Sprintf("expected Hello, got %s", frame.Type))
		return
	}
	version, err := protocol.ParseHello(frame.Payload)
	if err != nil {
		_ = fc.WriteError(protocol.ErrCodeProtocol, err.Error())
		return
	}
	if version != protocol.Version {
		_ = fc.WriteError(protocol.ErrCodeVersion, fmt.Sprintf("unsupported protocol version %d (server supports %d)", version, protocol.Version))
		return
	}
	if err := fc.WriteFrame(protocol.MsgHelloAck, protocol.EncodeHello(protocol.Version)); err != nil {
		return
	}

	frame, err = fc.ReadFrame()
	if err != nil {
		s.handshakeError(fc, err)
		return
	}
	if frame.Type != protocol.MsgStart {
		_ = fc.WriteError(protocol.ErrCodeProtocol, fmt.Sprintf("expected Start, got %s", frame.Type))
		return
	}
	req, err := protocol.ParseStart(frame.Payload)
	if err != nil {
		_ = fc.WriteError(protocol.ErrCodeBadRequest, err.Error())
		return
	}
	if s.isShuttingDown() {
		_ = fc.WriteError(protocol.ErrCodeShutdown, "server is shutting down")
		return
	}

	// The Hello/Start handshake is complete. Clear the handshake deadline
	// before running backend preparation/auto-create, which may take a while
	// on the first session.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return
	}

	env, err := BuildChildEnv(s.cfg.BaseEnv, req.Env)
	if err != nil {
		_ = fc.WriteError(protocol.ErrCodeBadRequest, err.Error())
		return
	}
	sessionID, err := newSessionID()
	if err != nil {
		_ = fc.WriteError(protocol.ErrCodeInternal, "cannot generate session id")
		return
	}
	env = append(env, "TOOLBOX_SESSION_ID="+sessionID)
	var cmd *exec.Cmd
	if eb, ok := s.cfg.Backend.(EnvBackend); ok {
		cmd, err = eb.CommandWithEnv(s.cfg.Container, env)
	} else {
		cmd, err = s.cfg.Backend.Command(s.cfg.Container)
	}
	if err != nil {
		_ = fc.WriteError(protocol.ErrCodeBackend, err.Error())
		return
	}
	ws := pty.Winsize{Rows: req.Rows, Cols: req.Cols, XPixel: req.XPixel, YPixel: req.YPixel}
	master, err := startPTYCommand(cmd, env, ws)
	if err != nil {
		s.logger.Printf("spawn backend: %v", err)
		_ = fc.WriteError(protocol.ErrCodeBackend, sprintfSafe("spawn backend: %v", err))
		return
	}
	if err := fc.WriteFrame(protocol.MsgStarted, protocol.EncodeStarted(s.cfg.Container)); err != nil {
		s.cleanupUnstarted(cmd, master)
		return
	}

	sess := newSession(s, conn, fc, cmd, master)
	s.registerSession(sess)
	defer s.unregisterSession(sess)
	sess.run()
	if cleaner, ok := s.cfg.Backend.(SessionCleanupBackend); ok {
		if err := cleaner.CleanupSession(s.cfg.Container, sessionID, env); err != nil {
			s.logger.Printf("session cleanup: %v", err)
		}
	}
}

func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Server) handshakeError(fc *protocol.FramedConn, err error) {
	// Best effort; client may already be gone.
	_ = fc.WriteError(protocol.ErrCodeProtocol, err.Error())
}

func (s *Server) cleanupUnstarted(cmd *exec.Cmd, master *os.File) {
	_ = master.Close()
	var reaped atomic.Bool
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		reaped.Store(true)
		close(done)
	}()
	if cmd.Process != nil && !reaped.Load() {
		select {
		case <-done:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
		}
	}
	timer := time.NewTimer(s.cfg.TerminateGrace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		if !reaped.Load() && cmd.Process != nil {
			select {
			case <-done:
			default:
				// Re-check after draining done to avoid signaling a reused pgrp.
				if !reaped.Load() {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
			}
		}
		<-done
	}
}

func startPTYCommand(cmd *exec.Cmd, env []string, ws pty.Winsize) (*os.File, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	if err := pty.SetWinsizeFile(slave, ws); err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, err
	}
	// A backend may return a pre-sanitized process environment (isolated
	// profile exec uses a strict allowlist); only fall back to the session
	// environment when the backend did not set one.
	if len(cmd.Env) == 0 {
		cmd.Env = env
	}
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}
	if err := cmd.Start(); err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, err
	}
	_ = slave.Close()
	return master, nil
}

func sprintfSafe(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}
