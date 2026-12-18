package seedimport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/protocol"
)

const (
	// RPCVersion is the seed-import socket protocol version.
	RPCVersion = 1
	// StatusImported means the service imported the image from the seed.
	StatusImported = "imported"
	// StatusSkipped means the container or image already existed.
	StatusSkipped = "skipped"
	// StatusError means the request failed or was rejected.
	StatusError = "error"

	maxRPCMessage         = 4096
	defaultServiceTimeout = 4 * time.Minute
	defaultAcceptTimeout  = 30 * time.Second
	defaultIOTimeout      = 10 * time.Second
	defaultClientTimeout  = 5 * time.Minute
	listenFDStart         = 3
)

// Request is the single fixed-scope request sent from toolboxd to the
// socket-activated seed-import service.
type Request struct {
	Version   int    `json:"version"`
	Image     string `json:"image"`
	Container string `json:"container"`
}

// Response is the single reply from the seed-import service.
type Response struct {
	Status        string `json:"status"`
	VerifiedFiles int    `json:"verified_files,omitempty"`
	Error         string `json:"error,omitempty"`
}

func validateRequest(req Request) error {
	if req.Version != RPCVersion {
		return fmt.Errorf("unsupported seed-import protocol version %d", req.Version)
	}
	if err := validateImageReference(req.Image); err != nil {
		return err
	}
	if err := protocol.ValidateContainerName(req.Container); err != nil {
		return err
	}
	return nil
}

// Client calls the socket-activated seed-import service.
type Client struct {
	// SocketPath is the same-snap user runtime socket path
	// ($XDG_RUNTIME_DIR/seed-import.sock).
	SocketPath string
	// DialTimeout bounds connecting to the socket. Default 5s.
	DialTimeout time.Duration
}

// Ensure asks the seed-import service to ensure the image exists. It returns
// nil for both imported and skipped outcomes and an error for service errors.
func (c *Client) Ensure(ctx context.Context, image, container string) error {
	resp, err := c.EnsureResponse(ctx, image, container)
	if err != nil {
		return err
	}
	switch resp.Status {
	case StatusImported, StatusSkipped:
		return nil
	case StatusError:
		if resp.Error == "" {
			return errors.New("seed-import service reported an error")
		}
		return errors.New(resp.Error)
	default:
		return fmt.Errorf("unexpected seed-import response status %q", resp.Status)
	}
}

// EnsureResponse sends one request and returns the decoded response.
func (c *Client) EnsureResponse(ctx context.Context, image, container string) (Response, error) {
	if c == nil || c.SocketPath == "" {
		return Response{}, errors.New("seed-import socket path is not configured")
	}
	req := Request{Version: RPCVersion, Image: image, Container: container}
	if err := validateRequest(req); err != nil {
		return Response{}, err
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	payload = append(payload, '\n')

	timeout := c.DialTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "unix", c.SocketPath)
	if err != nil {
		return Response{}, fmt.Errorf("connect to seed-import service %s: %w", c.SocketPath, err)
	}
	defer conn.Close()

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(defaultClientTimeout)
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	if _, err := conn.Write(payload); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Response{}, ctxErr
		}
		// A service rejecting the peer can write its error response and
		// close before our request write finishes. Read any response the
		// service already sent before reporting the write failure.
		if resp, rerr := readResponse(conn); rerr == nil {
			return resp, nil
		}
		return Response{}, fmt.Errorf("write seed-import request: %w", err)
	}
	resp, err := readResponse(conn)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Response{}, ctxErr
		}
		return Response{}, err
	}
	return resp, nil
}

func readResponse(conn net.Conn) (Response, error) {
	line, err := readRPCLine(conn)
	if err != nil {
		return Response{}, fmt.Errorf("read seed-import response: %w", err)
	}
	var resp Response
	if err := decodeStrictJSON(line, &resp); err != nil {
		return Response{}, fmt.Errorf("decode seed-import response: %w", err)
	}
	if resp.Error != "" && len(resp.Error) > 512 {
		resp.Error = protocol.SanitizeErrorText(resp.Error)
	}
	return resp, nil
}

func readRPCLine(r io.Reader) ([]byte, error) {
	lr := io.LimitReader(r, int64(maxRPCMessage+1))
	br := bufio.NewReader(lr)
	line, err := br.ReadBytes('\n')
	if err != nil {
		if err == io.EOF {
			if len(line) > maxRPCMessage {
				return nil, fmt.Errorf("message exceeds %d bytes", maxRPCMessage)
			}
			return nil, errors.New("connection closed before newline")
		}
		return nil, err
	}
	if len(line) > maxRPCMessage {
		return nil, fmt.Errorf("message exceeds %d bytes", maxRPCMessage)
	}
	return bytes.TrimSuffix(line, []byte("\n")), nil
}

func decodeStrictJSON(line []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing JSON value")
		}
		return err
	}
	return nil
}

// PeerUIDFunc extracts the peer UID from a Unix socket connection.
type PeerUIDFunc func(*net.UnixConn) (uint32, error)

// ServiceConfig configures the seed-import service.
type ServiceConfig struct {
	// SeedDir is the read-only seed mount ($SNAP/seed).
	SeedDir string
	// LockPath is the per-user flock path
	// ($SNAP_USER_COMMON/seed-import.lock); temporary copies live beside it.
	LockPath string
	// Podman is the fixed podman wrapper path; empty means "podman".
	Podman string
	// Env is the fixed environment for podman commands.
	Env []string
	// Image is the fixed allowed image reference; empty means DefaultImage.
	Image string
	// Container is the fixed allowed container name; empty means
	// DefaultContainer.
	Container string
	// Runner executes fixed-argv helper commands; nil uses os/exec.
	Runner Runner
	// Timeout bounds request processing; default 4 minutes.
	Timeout time.Duration
	// AcceptTimeout bounds waiting for the activated connection; default 30s.
	AcceptTimeout time.Duration
	// AllowedUID returns the only permitted peer UID; nil means os.Getuid.
	AllowedUID func() uint32
	// PeerUID extracts peer credentials; nil uses SO_PEERCRED.
	PeerUID PeerUIDFunc
	// Logger receives diagnostics; nil discards them.
	Logger *log.Logger
}

// Service handles one socket-activated seed-import request per process.
type Service struct {
	cfg ServiceConfig
}

// NewService validates and returns a seeded service.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Image == "" {
		cfg.Image = DefaultImage
	}
	if cfg.Container == "" {
		cfg.Container = DefaultContainer
	}
	if cfg.Podman == "" {
		cfg.Podman = "podman"
	}
	if err := validateImageReference(cfg.Image); err != nil {
		return nil, err
	}
	if err := protocol.ValidateContainerName(cfg.Container); err != nil {
		return nil, err
	}
	if strings.ContainsAny(cfg.Podman, "\x00\r\n") {
		return nil, fmt.Errorf("invalid podman executable %q", cfg.Podman)
	}
	if cfg.LockPath == "" {
		return nil, errors.New("seed-import service lock path is not configured")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultServiceTimeout
	}
	if cfg.AcceptTimeout <= 0 {
		cfg.AcceptTimeout = defaultAcceptTimeout
	}
	if cfg.AllowedUID == nil {
		cfg.AllowedUID = func() uint32 { return uint32(os.Getuid()) }
	}
	if cfg.PeerUID == nil {
		cfg.PeerUID = unixPeerUID
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(io.Discard, "", 0)
	}
	return &Service{cfg: cfg}, nil
}

func errorResponse(err error) Response {
	return Response{Status: StatusError, Error: protocol.SanitizeErrorText(err.Error())}
}

// Process validates one request against the fixed image/container scope and
// runs the importer. It never panics or returns a raw Go error: all failures
// are encoded in the response.
func (s *Service) Process(ctx context.Context, req Request) Response {
	if err := validateRequest(req); err != nil {
		return errorResponse(err)
	}
	if req.Image != s.cfg.Image {
		return errorResponse(fmt.Errorf("image %q is not the fixed offline image %q", req.Image, s.cfg.Image))
	}
	if req.Container != s.cfg.Container {
		return errorResponse(fmt.Errorf("container %q is not the fixed container %q", req.Container, s.cfg.Container))
	}
	runCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	imp := &Importer{
		SeedDir:   s.cfg.SeedDir,
		LockPath:  s.cfg.LockPath,
		Container: req.Container,
	}
	outcome, err := imp.Ensure(runCtx, s.cfg.Runner, s.cfg.Podman, s.cfg.Env, req.Image)
	if err != nil {
		s.cfg.Logger.Printf("seed-import failed: %v", err)
		return errorResponse(err)
	}
	status := StatusSkipped
	if outcome.Imported {
		status = StatusImported
	}
	return Response{Status: status, VerifiedFiles: outcome.VerifiedFiles}
}

// ServeConn handles a single accepted connection, checking peer credentials,
// reading one request, processing it and writing one response.
func (s *Service) ServeConn(ctx context.Context, conn *net.UnixConn) error {
	_ = conn.SetReadDeadline(time.Now().Add(defaultIOTimeout))
	uid, err := s.cfg.PeerUID(conn)
	if err != nil {
		resp := errorResponse(fmt.Errorf("peer credentials unavailable"))
		_ = s.writeResponse(conn, resp)
		return nil
	}
	if uid != s.cfg.AllowedUID() {
		resp := errorResponse(errors.New("permission denied"))
		_ = s.writeResponse(conn, resp)
		return nil
	}
	line, err := readRPCLine(conn)
	if err != nil {
		resp := errorResponse(fmt.Errorf("read request: %w", err))
		_ = s.writeResponse(conn, resp)
		return nil
	}
	var req Request
	if err := decodeStrictJSON(line, &req); err != nil {
		resp := errorResponse(fmt.Errorf("decode request: %w", err))
		_ = s.writeResponse(conn, resp)
		return nil
	}
	_ = conn.SetReadDeadline(time.Time{})
	resp := s.Process(ctx, req)
	return s.writeResponse(conn, resp)
}

func (s *Service) writeResponse(conn *net.UnixConn, resp Response) error {
	_ = conn.SetWriteDeadline(time.Now().Add(defaultIOTimeout))
	payload, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	_, err = conn.Write(payload)
	return err
}

// ServeOne accepts exactly one connection from an inherited systemd
// activation listener, serves one request, closes the connection and returns.
// The process exits afterwards, so the next activation gets a fresh mount
// namespace and fresh seed view.
func (s *Service) ServeOne(ctx context.Context, ln net.Listener, acceptTimeout time.Duration) error {
	if acceptTimeout <= 0 {
		acceptTimeout = s.cfg.AcceptTimeout
	}
	if uln, ok := ln.(*net.UnixListener); ok {
		_ = uln.SetDeadline(time.Now().Add(acceptTimeout))
		defer func() { _ = uln.SetDeadline(time.Time{}) }()
	}
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()

	var (
		conn net.Conn
		err  error
	)
	if uln, ok := ln.(*net.UnixListener); ok {
		conn, err = uln.AcceptUnix()
	} else {
		conn, err = ln.Accept()
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("accept seed-import connection: %w", err)
	}
	defer conn.Close()
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("seed-import activation socket is not a Unix stream socket")
	}
	return s.ServeConn(ctx, unixConn)
}

func unixPeerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		cred  *syscall.Ucred
		credE error
	)
	err = raw.Control(func(fd uintptr) {
		cred, credE = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if err != nil {
		return 0, err
	}
	if credE != nil {
		return 0, credE
	}
	if cred == nil {
		return 0, errors.New("no peer credentials")
	}
	return cred.Uid, nil
}

// parseActivationFD validates the systemd socket-activation environment and
// returns the listening file descriptor number.
func parseActivationFD(getenv func(string) string, pid int) (int, error) {
	pidText := getenv("LISTEN_PID")
	if pidText == "" {
		return 0, errors.New("LISTEN_PID is not set (not started by systemd socket activation)")
	}
	listenPID, err := strconv.Atoi(pidText)
	if err != nil || listenPID <= 0 {
		return 0, fmt.Errorf("invalid LISTEN_PID %q", pidText)
	}
	if listenPID != pid {
		return 0, fmt.Errorf("LISTEN_PID %d does not match process pid %d", listenPID, pid)
	}
	fdsText := getenv("LISTEN_FDS")
	if fdsText == "" {
		return 0, errors.New("LISTEN_FDS is not set (not started by systemd socket activation)")
	}
	n, err := strconv.Atoi(fdsText)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid LISTEN_FDS %q", fdsText)
	}
	if n != 1 {
		return 0, fmt.Errorf("expected exactly one socket activation fd, got %d", n)
	}
	return listenFDStart, nil
}

// ActivationListener wraps the listening socket inherited from systemd socket
// activation (fd 3). It does not bind, unlink or chmod the socket path; the
// systemd socket unit owns the listening socket and its mode.
func ActivationListener(getenv func(string) string, pid int) (net.Listener, error) {
	fd, err := parseActivationFD(getenv, pid)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "seed-import-listener")
	if file == nil {
		return nil, fmt.Errorf("invalid activation fd %d", fd)
	}
	ln, err := net.FileListener(file)
	closeErr := file.Close()
	if err != nil {
		return nil, fmt.Errorf("use activation fd %d: %w", fd, err)
	}
	if closeErr != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("close activation file: %w", closeErr)
	}
	uln, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		return nil, errors.New("activation fd is not a Unix stream listening socket")
	}
	raw, err := uln.SyscallConn()
	if err != nil {
		_ = uln.Close()
		return nil, err
	}
	var (
		acceptConn int
		sockErr    error
	)
	if err := raw.Control(func(fd uintptr) {
		acceptConn, sockErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN)
	}); err != nil {
		_ = uln.Close()
		return nil, err
	}
	if sockErr != nil {
		_ = uln.Close()
		return nil, fmt.Errorf("inspect activation socket: %w", sockErr)
	}
	if acceptConn == 0 {
		_ = uln.Close()
		return nil, errors.New("activation fd is not a listening socket")
	}
	return uln, nil
}
