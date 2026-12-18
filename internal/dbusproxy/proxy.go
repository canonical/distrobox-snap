// Package dbusproxy manages per-container filtered D-Bus proxies
// (xdg-dbus-proxy) for isolated toolbox containers.
package dbusproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/containerlock"
	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/snapenv"
)

const (
	// SyncFD is the file descriptor passed to xdg-dbus-proxy via --fd and
	// ExtraFiles (first ExtraFiles entry is fd 3).
	SyncFD = 3

	defaultReadyTimeout   = 5 * time.Second
	defaultStopTimeout    = 2 * time.Second
	defaultRestartBackoff = 250 * time.Millisecond
	maxRestartBackoff     = 5 * time.Second
	defaultMonitorPeriod  = 5 * time.Second
	defaultScanPeriod     = 2 * time.Second
)

// ContainerStateFunc reports whether a container exists and is running.
// It is injectable for tests and supplied by toolboxd using the snap podman
// wrapper.
type ContainerStateFunc func(container string) (exists, running bool, err error)

// Config configures a proxy Manager.
type Config struct {
	// Env supplies the snap instance name and staged binary path.
	Env snapenv.Env
	// UID is the host desktop user's uid (real /run/user/<uid> base).
	UID int
	// Binary overrides Env.DBusProxyBinaryPath; empty uses the snap path.
	Binary string
	// RuntimeBase overrides /run/user/<uid> in tests; empty derives from UID.
	RuntimeBase string
	// LibraryPath is passed as LD_LIBRARY_PATH to the staged proxy binary.
	LibraryPath string
	// Logger receives proxy stderr lines and lifecycle diagnostics.
	Logger *log.Logger
	// ReadyTimeout bounds waiting for the readiness byte. Default 5s.
	ReadyTimeout time.Duration
	// StopTimeout bounds waiting for a proxy to exit after closing its pipe.
	StopTimeout time.Duration
	// RestartBackoff is the initial delay after a failed restart attempt.
	RestartBackoff time.Duration
	// MonitorInterval controls checking that an active container still
	// exists; default 5s, negative disables the monitor.
	MonitorInterval time.Duration
	// ScanInterval controls the periodic reconciliation of isolated
	// container snapshots (ensure proxies for existing containers, clean
	// snapshots/proxy dirs for removed containers). Default 2s, negative
	// disables. The scanner is only started when ContainerState is set and
	// Env.UserCommon is non-empty.
	ScanInterval time.Duration
	// ContainerState is called on unexpected proxy exit and by the monitor.
	ContainerState ContainerStateFunc
	// Debug enables xdg-dbus-proxy --log.
	Debug bool
}

// Manager owns all per-container proxy processes for one toolboxd daemon.
type Manager struct {
	env            snapenv.Env
	uid            int
	binary         string
	runtimeBase    string
	libraryPath    string
	logger         *log.Logger
	readyTimeout   time.Duration
	stopTimeout    time.Duration
	restartBackoff time.Duration
	monitorPeriod  time.Duration
	scanPeriod     time.Duration
	containerState ContainerStateFunc
	debug          bool

	mu       sync.Mutex
	slots    map[string]*slot
	closed   bool
	nextGen  uint64
	scanStop chan struct{}
	scanDone chan struct{}
}

type slot struct {
	container   string
	dir         string
	socket      string
	talk        []string
	own         []string
	debug       bool
	policyKey   string
	generation  uint64
	cmd         *exec.Cmd
	syncR       *os.File
	procDone    chan struct{}
	procErr     chan error
	monitorStop chan struct{}
	starting    bool
	stopping    bool
	exited      bool
}

type logWriter struct {
	mu     sync.Mutex
	prefix string
	logger *log.Logger
	buf    string
	tail   []byte
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	const maxTail = 4096
	if len(w.tail)+len(p) > maxTail {
		keep := maxTail - len(p)
		if keep < 0 {
			keep = 0
		}
		w.tail = append([]byte(nil), w.tail[len(w.tail)-keep:]...)
	}
	w.tail = append(w.tail, p...)
	w.buf += string(p)
	for {
		idx := strings.IndexByte(w.buf, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(w.buf[:idx], "\r")
		w.buf = w.buf[idx+1:]
		if line != "" {
			w.logger.Printf("%s%s", w.prefix, line)
		}
	}
	return len(p), nil
}

func (w *logWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if line := strings.TrimSpace(w.buf); line != "" {
		w.logger.Printf("%s%s", w.prefix, line)
	}
	w.buf = ""
}

func (w *logWriter) Tail() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.TrimSpace(string(w.tail))
}

// NewManager validates cfg and returns a proxy manager.
func NewManager(cfg Config) (*Manager, error) {
	if cfg.UID < 0 {
		return nil, fmt.Errorf("dbusproxy: invalid uid %d", cfg.UID)
	}
	if cfg.Env.Instance == "" {
		return nil, errors.New("dbusproxy: snap instance name is required")
	}
	if cfg.RuntimeBase == "" {
		cfg.RuntimeBase = snapenv.HostRuntimeDir(cfg.UID)
	}
	if cfg.RuntimeBase == "" || !filepath.IsAbs(cfg.RuntimeBase) || strings.ContainsAny(cfg.RuntimeBase, "\x00\r\n") {
		return nil, fmt.Errorf("dbusproxy: invalid runtime base %q", cfg.RuntimeBase)
	}
	cfg.RuntimeBase = filepath.Clean(cfg.RuntimeBase)
	if cfg.Binary == "" {
		cfg.Binary = cfg.Env.DBusProxyBinaryPath()
	}
	if cfg.Binary == "" || !filepath.IsAbs(cfg.Binary) || strings.ContainsAny(cfg.Binary, "\x00\r\n") {
		return nil, fmt.Errorf("dbusproxy: invalid binary path %q", cfg.Binary)
	}
	if cfg.LibraryPath == "" {
		cfg.LibraryPath = snapenv.SnapshotLibraryPath(cfg.Env.SnapRoot)
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(io.Discard, "", 0)
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = defaultReadyTimeout
	}
	if cfg.StopTimeout <= 0 {
		cfg.StopTimeout = defaultStopTimeout
	}
	if cfg.RestartBackoff <= 0 {
		cfg.RestartBackoff = defaultRestartBackoff
	}
	if cfg.MonitorInterval == 0 {
		cfg.MonitorInterval = defaultMonitorPeriod
	}
	if cfg.ScanInterval == 0 {
		cfg.ScanInterval = defaultScanPeriod
	}
	m := &Manager{
		env:            cfg.Env,
		uid:            cfg.UID,
		binary:         cfg.Binary,
		runtimeBase:    cfg.RuntimeBase,
		libraryPath:    cfg.LibraryPath,
		logger:         cfg.Logger,
		readyTimeout:   cfg.ReadyTimeout,
		stopTimeout:    cfg.StopTimeout,
		restartBackoff: cfg.RestartBackoff,
		monitorPeriod:  cfg.MonitorInterval,
		scanPeriod:     cfg.ScanInterval,
		containerState: cfg.ContainerState,
		debug:          cfg.Debug,
		slots:          make(map[string]*slot),
	}
	if cfg.ScanInterval > 0 && cfg.ContainerState != nil && cfg.Env.UserCommon != "" {
		m.scanStop = make(chan struct{})
		m.scanDone = make(chan struct{})
		go m.scanLoop(m.scanStop, m.scanDone)
	}
	return m, nil
}

// HostBusAddress is the session bus address the proxy connects to.
func (m *Manager) HostBusAddress() string {
	return "unix:path=" + filepath.Join(m.runtimeBase, "bus")
}

// ProxyPaths returns the per-container proxy directory and socket path.
func (m *Manager) ProxyPaths(container string) (dir, socket string, err error) {
	dir, err = m.env.DBusProxyDirIn(m.runtimeBase, container)
	if err != nil {
		return "", "", err
	}
	return dir, filepath.Join(dir, "bus"), nil
}

// SocketPath returns the host proxy socket path for a container.
func (m *Manager) SocketPath(container string) (string, error) {
	_, socket, err := m.ProxyPaths(container)
	return socket, err
}

// BuildProxyArgs builds the exact xdg-dbus-proxy argv for an isolated
// container: --fd=<sync-fd> global option before the address/socket pair,
// then --filter and --talk entries, followed by opt-in --own entries. No
// --see is ever emitted; --own is omitted when own is empty.
func BuildProxyArgs(binary, hostBusAddress, socketPath string, talk, own []string, syncFD int, debug bool) ([]string, error) {
	if binary == "" || !filepath.IsAbs(binary) || strings.ContainsAny(binary, "\x00\r\n") {
		return nil, fmt.Errorf("invalid xdg-dbus-proxy path %q", binary)
	}
	if hostBusAddress == "" || !strings.HasPrefix(hostBusAddress, "unix:path=/") || strings.ContainsAny(hostBusAddress, "\x00\r\n") {
		return nil, fmt.Errorf("invalid host bus address %q", hostBusAddress)
	}
	if socketPath == "" || !filepath.IsAbs(socketPath) || strings.ContainsAny(socketPath, "\x00\r\n") {
		return nil, fmt.Errorf("invalid proxy socket path %q", socketPath)
	}
	if syncFD <= 2 {
		return nil, fmt.Errorf("invalid sync fd %d", syncFD)
	}
	seen := map[string]bool{}
	talkArgs := make([]string, 0, len(talk))
	for _, name := range talk {
		if err := profile.ValidateDBusPolicyName(name); err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate dbus talk name %q", name)
		}
		seen[name] = true
		talkArgs = append(talkArgs, "--talk="+name)
	}
	seenOwn := map[string]bool{}
	ownArgs := make([]string, 0, len(own))
	for _, name := range own {
		if err := profile.ValidateDBusPolicyName(name); err != nil {
			return nil, err
		}
		if seenOwn[name] {
			return nil, fmt.Errorf("duplicate dbus own name %q", name)
		}
		seenOwn[name] = true
		ownArgs = append(ownArgs, "--own="+name)
	}
	args := []string{
		binary,
		fmt.Sprintf("--fd=%d", syncFD),
		hostBusAddress,
		socketPath,
		"--filter",
	}
	if debug {
		args = append(args, "--log")
	}
	args = append(args, talkArgs...)
	args = append(args, ownArgs...)
	return args, nil
}

func policyKey(talk, own []string, debug bool) string {
	return fmt.Sprintf("debug=%t;talk=%s;own=%s", debug, strings.Join(talk, "\x00"), strings.Join(own, "\x00"))
}

func ensureProxyDir(dir string) error {
	if dir == "" || !filepath.IsAbs(dir) {
		return fmt.Errorf("invalid proxy directory %q", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("proxy path %s is not a directory", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	return nil
}

func removeStaleProxySocket(socket string) error {
	fi, err := os.Lstat(socket)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("proxy socket path %s exists and is not a socket", socket)
	}
	conn, derr := net.DialTimeout("unix", socket, 100*time.Millisecond)
	if derr == nil {
		_ = conn.Close()
		return fmt.Errorf("proxy socket %s is already in use", socket)
	}
	var opErr *net.OpError
	if errors.As(derr, &opErr) && opErr.Timeout() {
		return fmt.Errorf("probe proxy socket %s: timed out; refusing to replace", socket)
	}
	if !errors.Is(derr, syscall.ECONNREFUSED) && !errors.Is(derr, syscall.ENOENT) {
		return fmt.Errorf("probe proxy socket %s: %w", socket, derr)
	}
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale proxy socket %s: %w", socket, err)
	}
	return nil
}

func (m *Manager) proxyEnv() []string {
	env := []string{
		"PATH=/usr/bin:/bin",
		"LANG=C.UTF-8",
	}
	if m.libraryPath != "" {
		env = append(env, "LD_LIBRARY_PATH="+m.libraryPath)
	}
	return env
}

// Ensure starts (or reuses) the filtered proxy for container according to
// the isolated D-Bus profile. It waits for the readiness byte before
// returning. For mode "none" it stops any running proxy and returns "".
func (m *Manager) Ensure(ctx context.Context, container string, dbus profile.DBusProfile) (string, error) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return "", err
	}
	switch dbus.Mode {
	case profile.DBusModeNone:
		m.Stop(container)
		return "", nil
	case profile.DBusModeProxy:
	default:
		return "", fmt.Errorf("invalid dbus mode %q", dbus.Mode)
	}
	dir, socket, err := m.ProxyPaths(container)
	if err != nil {
		return "", err
	}
	key := policyKey(dbus.Allow, dbus.Own, m.debug)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", errors.New("dbus proxy manager is closed")
	}
	if existing := m.slots[container]; existing != nil {
		if existing.policyKey == key && existing.cmd != nil && !existing.exited && !existing.stopping {
			return socket, nil
		}
		delete(m.slots, container)
		m.stopSlotLocked(existing, false)
	}
	newSlot := &slot{
		container: container,
		dir:       dir,
		socket:    socket,
		talk:      append([]string(nil), dbus.Allow...),
		own:       append([]string(nil), dbus.Own...),
		debug:     m.debug,
		policyKey: key,
	}
	if err := m.startSlotLocked(ctx, newSlot); err != nil {
		return "", err
	}
	m.slots[container] = newSlot
	m.startMonitorLocked(newSlot)
	return socket, nil
}

// startSlotLocked starts one proxy process and waits for its readiness byte.
// Caller holds m.mu.
func (m *Manager) startSlotLocked(ctx context.Context, slot *slot) error {
	if err := ensureProxyDir(slot.dir); err != nil {
		return fmt.Errorf("prepare dbus proxy dir %s: %w", slot.dir, err)
	}
	if err := removeStaleProxySocket(slot.socket); err != nil {
		return err
	}
	argv, err := BuildProxyArgs(m.binary, m.HostBusAddress(), slot.socket, slot.talk, slot.own, SyncFD, slot.debug)
	if err != nil {
		return err
	}
	syncR, syncW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create dbus proxy sync pipe: %w", err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.ExtraFiles = []*os.File{syncW}
	cmd.Env = m.proxyEnv()
	writer := &logWriter{prefix: "dbus-proxy[" + slot.container + "]: ", logger: m.logger}
	cmd.Stdout = writer
	cmd.Stderr = writer
	if err := cmd.Start(); err != nil {
		_ = syncR.Close()
		_ = syncW.Close()
		return fmt.Errorf("start xdg-dbus-proxy: %w", err)
	}
	_ = syncW.Close()
	m.nextGen++
	gen := m.nextGen
	procDone := make(chan struct{})
	procErr := make(chan error, 1)
	slot.generation = gen
	slot.cmd = cmd
	slot.syncR = syncR
	slot.procDone = procDone
	slot.procErr = procErr
	slot.starting = true
	slot.stopping = false
	slot.exited = false
	slot.monitorStop = nil

	go m.waitProcess(slot, gen, cmd, procDone, procErr, writer)

	readyCh := make(chan error, 1)
	go func() {
		var b [1]byte
		_, rerr := io.ReadFull(syncR, b[:])
		readyCh <- rerr
	}()
	timer := time.NewTimer(m.readyTimeout)
	defer timer.Stop()
	select {
	case err := <-readyCh:
		if err != nil {
			m.abortStartLocked(slot)
			return fmt.Errorf("xdg-dbus-proxy readiness failed: %w%s", err, errorSuffix(writer.Tail()))
		}
	case <-procDone:
		var waitErr error
		select {
		case waitErr = <-procErr:
		default:
		}
		m.abortStartLocked(slot)
		writer.flush()
		return fmt.Errorf("xdg-dbus-proxy exited before ready: %v%s", waitErr, errorSuffix(writer.Tail()))
	case <-timer.C:
		m.abortStartLocked(slot)
		return fmt.Errorf("xdg-dbus-proxy readiness timed out after %s%s", m.readyTimeout, errorSuffix(writer.Tail()))
	case <-ctx.Done():
		m.abortStartLocked(slot)
		return fmt.Errorf("wait for xdg-dbus-proxy readiness: %w", ctx.Err())
	}
	slot.starting = false
	return nil
}

func errorSuffix(tail string) string {
	if tail == "" {
		return ""
	}
	const max = 512
	if len(tail) > max {
		tail = tail[len(tail)-max:]
	}
	return " (stderr: " + tail + ")"
}

// abortStartLocked stops a proxy whose startup failed or was cancelled.
// Caller holds m.mu. Wait goroutine closes procDone before taking m.mu, so
// waiting for procDone while holding m.mu is safe.
func (m *Manager) abortStartLocked(slot *slot) {
	slot.stopping = true
	slot.starting = false
	slot.generation++
	if slot.monitorStop != nil {
		close(slot.monitorStop)
		slot.monitorStop = nil
	}
	syncR := slot.syncR
	slot.syncR = nil
	if syncR != nil {
		_ = syncR.Close()
	}
	cmd := slot.cmd
	done := slot.procDone
	slot.cmd = nil
	if done != nil {
		select {
		case <-done:
		case <-time.After(m.stopTimeout):
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			select {
			case <-done:
			case <-time.After(time.Second):
			}
		}
	}
	slot.exited = true
	_ = os.Remove(slot.socket)
}

func (m *Manager) waitProcess(slot *slot, gen uint64, cmd *exec.Cmd, procDone chan struct{}, procErr chan error, writer *logWriter) {
	err := cmd.Wait()
	writer.flush()
	procErr <- err
	close(procDone)

	m.mu.Lock()
	current := !m.closed && m.slots[slot.container] == slot &&
		slot.generation == gen && !slot.stopping && !slot.starting
	if !current {
		m.mu.Unlock()
		return
	}
	slot.cmd = nil
	if slot.syncR != nil {
		_ = slot.syncR.Close()
		slot.syncR = nil
	}
	if slot.monitorStop != nil {
		close(slot.monitorStop)
		slot.monitorStop = nil
	}
	slot.exited = true
	talk := append([]string(nil), slot.talk...)
	own := append([]string(nil), slot.own...)
	debug := slot.debug
	m.mu.Unlock()

	m.logger.Printf("dbus-proxy[%s] exited unexpectedly: %v%s", slot.container, err, errorSuffix(writer.Tail()))
	go m.restartLoop(slot.container, slot, gen, talk, own, debug)
}

// stopSlotLocked stops one proxy process and removes its socket. If
// removeDir is true the per-container proxy directory is removed too.
// Caller holds m.mu.
func (m *Manager) stopSlotLocked(slot *slot, removeDir bool) {
	slot.stopping = true
	slot.starting = false
	slot.generation++
	if slot.monitorStop != nil {
		close(slot.monitorStop)
		slot.monitorStop = nil
	}
	syncR := slot.syncR
	slot.syncR = nil
	if syncR != nil {
		_ = syncR.Close()
	}
	cmd := slot.cmd
	done := slot.procDone
	slot.cmd = nil
	if done != nil {
		select {
		case <-done:
		case <-time.After(m.stopTimeout):
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			select {
			case <-done:
			case <-time.After(time.Second):
			}
		}
	}
	slot.exited = true
	_ = os.Remove(slot.socket)
	if removeDir && slot.dir != "" {
		_ = os.RemoveAll(slot.dir)
	}
}

// Stop stops the proxy for container and removes its socket, keeping the
// directory inode stable for existing container bind mounts.
func (m *Manager) Stop(container string) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	slot := m.slots[container]
	delete(m.slots, container)
	if slot == nil {
		if _, socket, err := m.ProxyPaths(container); err == nil {
			_ = os.Remove(socket)
		}
		return
	}
	m.stopSlotLocked(slot, false)
}

// Remove stops the proxy for container and removes its socket and directory.
// It is used when a container is removed or found missing; callers that race
// with create/reconcile hold the shared container lock first.
func (m *Manager) Remove(container string) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	slot := m.slots[container]
	delete(m.slots, container)
	if slot != nil {
		m.stopSlotLocked(slot, true)
		return
	}
	dir, socket, err := m.ProxyPaths(container)
	if err != nil {
		return
	}
	_ = os.Remove(socket)
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// Close stops all proxies and removes their sockets. Per-container
// directories are kept so a surviving container's directory bind mount
// continues to refer to the same inode on the next toolboxd start.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	scanStop := m.scanStop
	scanDone := m.scanDone
	m.scanStop = nil
	m.scanDone = nil
	m.mu.Unlock()
	if scanStop != nil {
		close(scanStop)
		<-scanDone
	}
	m.mu.Lock()
	slots := make([]*slot, 0, len(m.slots))
	for _, slot := range m.slots {
		slots = append(slots, slot)
	}
	m.slots = make(map[string]*slot)
	for _, slot := range slots {
		m.stopSlotLocked(slot, false)
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) startMonitorLocked(slot *slot) {
	if m.containerState == nil || m.monitorPeriod < 0 {
		return
	}
	if slot.monitorStop != nil {
		return
	}
	stopCh := make(chan struct{})
	slot.monitorStop = stopCh
	go m.monitor(slot.container, slot, slot.generation, stopCh)
}

func (m *Manager) monitor(container string, slot *slot, gen uint64, stop <-chan struct{}) {
	period := m.monitorPeriod
	if period <= 0 {
		period = defaultMonitorPeriod
	}
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			exists, _, err := m.containerState(container)
			if err != nil {
				m.logger.Printf("dbus-proxy[%s] container state check: %v", container, err)
				continue
			}
			if exists {
				continue
			}
			lock, ok := m.tryLockContainer(container)
			if !ok {
				// Create/reconcile holds the per-container lock across the
				// temporary absence; recheck on the next tick.
				continue
			}
			exists, _, err = m.containerState(container)
			if err != nil {
				releaseContainerLock(lock)
				m.logger.Printf("dbus-proxy[%s] container state check: %v", container, err)
				continue
			}
			if exists {
				releaseContainerLock(lock)
				continue
			}
			m.mu.Lock()
			current := m.slots[container] == slot && slot.generation == gen && !slot.stopping
			if current {
				delete(m.slots, container)
				m.stopSlotLocked(slot, true)
			}
			m.mu.Unlock()
			releaseContainerLock(lock)
			if current {
				m.logger.Printf("dbus-proxy[%s] container removed; proxy stopped", container)
			}
			return
		}
	}
}

func (m *Manager) restartLoop(container string, old *slot, oldGen uint64, talk, own []string, debug bool) {
	backoff := m.restartBackoff
	if backoff <= 0 {
		backoff = defaultRestartBackoff
	}
	for {
		if m.containerState != nil {
			exists, running, err := m.containerState(container)
			if err != nil {
				m.logger.Printf("dbus-proxy[%s] restart state check: %v", container, err)
			} else if !exists {
				m.mu.Lock()
				if m.slots[container] == old {
					delete(m.slots, container)
				}
				m.mu.Unlock()
				return
			} else if !running {
				m.logger.Printf("dbus-proxy[%s] container not running; not restarting proxy", container)
				return
			}
		}
		m.mu.Lock()
		if m.closed || m.slots[container] != old || old.stopping || old.generation != oldGen {
			m.mu.Unlock()
			return
		}
		newSlot := &slot{
			container: container,
			dir:       old.dir,
			socket:    old.socket,
			talk:      append([]string(nil), talk...),
			own:       append([]string(nil), own...),
			debug:     debug,
			policyKey: policyKey(talk, own, debug),
		}
		if err := m.startSlotLocked(context.Background(), newSlot); err == nil {
			m.slots[container] = newSlot
			m.startMonitorLocked(newSlot)
			m.mu.Unlock()
			m.logger.Printf("dbus-proxy[%s] restarted", container)
			return
		} else {
			m.logger.Printf("dbus-proxy[%s] restart failed: %v", container, err)
		}
		m.mu.Unlock()
		select {
		case <-time.After(backoff):
		}
		if backoff < maxRestartBackoff {
			backoff *= 2
			if backoff > maxRestartBackoff {
				backoff = maxRestartBackoff
			}
		}
	}
}

func (m *Manager) scanLoop(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	m.scanOnce()
	ticker := time.NewTicker(m.scanPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			m.scanOnce()
		}
	}
}

// tryLockContainer attempts to take the shared per-container operation lock
// without blocking. It returns ok=false while a create/reconcile holds the
// lock so the caller leaves the container's proxy dir and snapshot untouched.
func (m *Manager) tryLockContainer(container string) (*containerlock.Lock, bool) {
	if m.env.UserCommon == "" {
		// No shared snap user-common location configured (for example
		// minimal unit-test managers): keep single-process behavior.
		return nil, true
	}
	lockPath, err := m.env.ContainerLockPath(container)
	if err != nil {
		m.logger.Printf("dbus-proxy[%s] container lock: %v", container, err)
		return nil, false
	}
	lock, ok, err := containerlock.TryAcquire(lockPath)
	if err != nil {
		m.logger.Printf("dbus-proxy[%s] container lock: %v", container, err)
		return nil, false
	}
	if !ok {
		return nil, false
	}
	return lock, true
}

func releaseContainerLock(lock *containerlock.Lock) {
	if lock != nil {
		_ = lock.Close()
	}
}

// scanOnce reconciles isolated container snapshots and proxy directories:
// existing isolated containers with dbus.mode=proxy get a managed proxy,
// mode=none containers have proxy state removed, and snapshots/proxy dirs
// for removed containers are cleaned up. It never removes a proxy for a
// container that still exists. Per-container scan work takes the shared
// operation lock non-blockingly and skips containers being created or
// reconciled (rm -f + recreate) so their snapshot and proxy dir survive the
// temporary absence.
func (m *Manager) scanOnce() {
	if m.containerState == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	containersDir := m.env.ContainersDir()
	processed := map[string]bool{}
	if entries, err := os.ReadDir(containersDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			container := entry.Name()
			if protocol.ValidateContainerName(container) != nil {
				continue
			}
			processed[container] = true
			m.scanContainer(ctx, containersDir, container)
		}
	} else if !os.IsNotExist(err) {
		m.logger.Printf("dbus-proxy scan: read containers dir %s: %v", containersDir, err)
	}

	// Remove orphan proxy directories whose container no longer exists.
	proxyRoot := filepath.Join(m.runtimeBase, "snap."+m.env.Instance, "dbus-proxy")
	if entries, err := os.ReadDir(proxyRoot); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			container := entry.Name()
			if protocol.ValidateContainerName(container) != nil || processed[container] {
				continue
			}
			lock, ok := m.tryLockContainer(container)
			if !ok {
				continue
			}
			exists, _, stateErr := m.containerState(container)
			if stateErr == nil && !exists {
				m.Remove(container)
				_ = os.RemoveAll(filepath.Join(containersDir, container))
			}
			releaseContainerLock(lock)
		}
	}
}

func (m *Manager) scanContainer(ctx context.Context, containersDir, container string) {
	lock, ok := m.tryLockContainer(container)
	if !ok {
		return
	}
	defer releaseContainerLock(lock)
	snapPath := filepath.Join(containersDir, container, "profile.json")
	snap, err := profile.LoadSnapshot(snapPath, container, m.env.RealHome)
	if err != nil {
		exists, _, stateErr := m.containerState(container)
		if stateErr == nil && !exists {
			m.Remove(container)
			_ = os.RemoveAll(filepath.Join(containersDir, container))
			return
		}
		m.logger.Printf("dbus-proxy scan: load snapshot %s: %v", snapPath, err)
		return
	}
	exists, _, stateErr := m.containerState(container)
	if stateErr != nil {
		m.logger.Printf("dbus-proxy scan: container %q state: %v", container, stateErr)
		return
	}
	if !exists {
		m.Remove(container)
		_ = os.RemoveAll(filepath.Join(containersDir, container))
		return
	}
	if profile.IsSandboxProfile(snap.Profile) && snap.Sandbox != nil &&
		snap.Sandbox.DBus.Mode == profile.DBusModeProxy {
		if _, err := m.Ensure(ctx, container, snap.Sandbox.DBus); err != nil {
			m.logger.Printf("dbus-proxy scan: ensure %q: %v", container, err)
		}
	} else if profile.IsSandboxProfile(snap.Profile) {
		// dbus.mode=none (or no proxy policy): remove any proxy
		// state. Snapshot says the container has no proxy mount.
		m.Remove(container)
	}
}
