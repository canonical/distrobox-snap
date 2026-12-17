package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/protocol"
)

// DefaultToolboxImage is the local OCI image used to auto-create the fixed
// default container offline. It is pre-seeded in the host/podman image store;
// toolboxd never pulls it.
const DefaultToolboxImage = "localhost/ubuntu-toolbox:26.04"

const defaultCreateTimeout = 5 * time.Minute

// Backend constructs the child command for a session. The container name is
// always the server's configured default; clients never choose it.
type Backend interface {
	Command(container string) (*exec.Cmd, error)
}

// EnvBackend is an optional extension implemented by backends that need the
// validated child environment (for example to run a container auto-create
// step through the same snap wrapper environment).
type EnvBackend interface {
	CommandWithEnv(container string, env []string) (*exec.Cmd, error)
}

// RunResult is the result of one non-interactive helper command.
type RunResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CommandRunner runs helper commands (podman checks and distrobox create).
// It is injectable for tests; a nil Runner uses os/exec.
type CommandRunner interface {
	Run(ctx context.Context, argv []string, env []string) (RunResult, error)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, argv []string, env []string) (RunResult, error) {
	if len(argv) == 0 || argv[0] == "" {
		return RunResult{}, errors.New("empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := RunResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		return res, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return res, ctxErr
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	return res, err
}

// DistroboxBackend ensures the configured container exists and then runs
// "distrobox enter <container>" through the snap's wrapper/environment.
//
// SeedImageEnsurer asks the socket-activated seed-import service to ensure
// the fixed offline image is present. Implementations must only accept the
// fixed image/container scope and return nil for imported/skipped outcomes.
type SeedImageEnsurer interface {
	Ensure(ctx context.Context, image, container string) error
}

// When the container is missing, it is created from Image (default
// DefaultToolboxImage) under an in-process mutex and an optional file lock.
// If SeedImporter is configured for the default image, it first calls the
// same-snap socket-activated seed-import service under the same lock; the
// service checks image/container existence first and skips without touching
// the seed when the image already exists. There is no network pull path: a
// missing image/seed is an error.
type DistroboxBackend struct {
	// Binary is the distrobox wrapper/executable path; empty means
	// "distrobox".
	Binary string
	// PodmanBinary is the podman wrapper/executable used for existence
	// checks; empty means "podman".
	PodmanBinary string
	// Image is the offline image for auto-creating a missing container;
	// empty means DefaultToolboxImage.
	Image string
	// Env is the default environment for helper commands (and for the
	// session command when CommandWithEnv is called with a nil/empty env).
	Env []string
	// WorkDir is the working directory for the session's "distrobox enter"
	// command, normally the validated desktop user's home directory. An
	// empty value falls back to HOME from the session environment. Snapd's
	// user unit runs with WorkingDirectory=/var/snap/<snap>/<rev>; without
	// this, distrobox passes that inherited cwd to podman --workdir.
	WorkDir string
	// LockPath, when non-empty, is an flock(2)-locked file serializing
	// auto-create across processes as well as sessions.
	LockPath string
	// Check, when non-nil, is called before a session/auto-create. It guards
	// against serving or creating containers for an ineligible user manager
	// even if the daemon is already running.
	Check func() error
	// Logger receives diagnostics; nil discards them.
	Logger *log.Logger
	// Runner executes helper commands; nil uses os/exec.
	Runner CommandRunner
	// SeedImporter, when non-nil and Image is the default offline image,
	// calls the socket-activated seed-import service under the existing
	// auto-create lock before the image existence/create checks.
	SeedImporter SeedImageEnsurer
	// CreateTimeout bounds each helper command. Default 5 minutes.
	CreateTimeout time.Duration
}

// autoCreateMu serializes auto-create across DistroboxBackend values in this
// process; LockPath extends the lock to other processes.
var autoCreateMu sync.Mutex

func (b DistroboxBackend) logger() *log.Logger {
	if b.Logger != nil {
		return b.Logger
	}
	return log.New(io.Discard, "", 0)
}

// Command implements Backend using the backend's configured Env.
func (b DistroboxBackend) Command(container string) (*exec.Cmd, error) {
	return b.CommandWithEnv(container, b.Env)
}

// CommandWithEnv implements EnvBackend. The helper checks and create run with
// env (falling back to b.Env), and the returned session command carries it.
func (b DistroboxBackend) CommandWithEnv(container string, env []string) (*exec.Cmd, error) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return nil, err
	}
	if len(env) == 0 {
		env = b.Env
	}
	if b.Check != nil {
		if err := b.Check(); err != nil {
			return nil, fmt.Errorf("desktop user check: %w", err)
		}
	}
	workDir, err := b.sessionWorkDir(env)
	if err != nil {
		return nil, err
	}
	if err := b.ensureContainer(container, env); err != nil {
		return nil, err
	}
	bin := b.Binary
	if bin == "" {
		bin = "distrobox"
	}
	cmd := exec.Command(bin, "enter", container)
	if env != nil {
		cmd.Env = env
	}
	cmd.Dir = workDir
	return cmd, nil
}

func (b DistroboxBackend) sessionWorkDir(env []string) (string, error) {
	dir := b.WorkDir
	if dir == "" {
		for _, entry := range env {
			if key, value, ok := strings.Cut(entry, "="); ok && key == "HOME" && value != "" {
				dir = value
			}
		}
	}
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) || strings.ContainsAny(dir, "\x00\r\n") {
		return "", fmt.Errorf("invalid session working directory %q", dir)
	}
	return filepath.Clean(dir), nil
}

func (b DistroboxBackend) ensureContainer(container string, env []string) error {
	autoCreateMu.Lock()
	defer autoCreateMu.Unlock()

	if b.LockPath != "" {
		lock, err := acquireFileLock(b.LockPath)
		if err != nil {
			return fmt.Errorf("lock toolbox container creation: %w", err)
		}
		defer lock.Close()
	}

	podman := b.PodmanBinary
	if podman == "" {
		podman = "podman"
	}
	distrobox := b.Binary
	if distrobox == "" {
		distrobox = "distrobox"
	}
	image := b.Image
	if image == "" {
		image = DefaultToolboxImage
	}
	runner := b.Runner
	if runner == nil {
		runner = execCommandRunner{}
	}
	timeout := b.CreateTimeout
	if timeout <= 0 {
		timeout = defaultCreateTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	res, err := runner.Run(ctx, []string{podman, "container", "exists", container}, env)
	if err != nil {
		return fmt.Errorf("check container %q: %w", container, err)
	}
	switch res.ExitCode {
	case 0:
		return nil
	case 1:
		// Missing; fall through to the offline create path.
	default:
		return fmt.Errorf("check container %q: podman exit %d: %s", container, res.ExitCode, commandOutput(res))
	}

	// Ask the short-lived socket-activated seed-import user service to make
	// the fixed offline image available. The service checks container/image
	// existence first (skipping without touching the seed), copies and
	// verifies the seed payload outside the content mount, and uses its own
	// per-user flock; this whole path is under the auto-create lock above.
	if b.SeedImporter != nil && image == DefaultToolboxImage {
		if err := b.SeedImporter.Ensure(ctx, image, container); err != nil {
			return fmt.Errorf("prepare offline toolbox image %q: %w", image, err)
		}
	}

	// Distrobox create would pull a missing image. Check local storage first
	// so a missing preseeded image fails offline without any network attempt.
	res, err = runner.Run(ctx, []string{podman, "image", "exists", image}, env)
	if err != nil {
		return fmt.Errorf("check toolbox image %q: %w", image, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("offline toolbox image %q is not present in local storage (podman image exists exit %d); refusing to pull: %s", image, res.ExitCode, commandOutput(res))
	}

	res, err = runner.Run(ctx, []string{
		distrobox, "create", "--name", container, "--image", image, "--yes",
	}, env)
	if err != nil {
		return fmt.Errorf("create container %q from %q: %w", container, image, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("create container %q from %q: distrobox exit %d: %s", container, image, res.ExitCode, commandOutput(res))
	}
	b.logger().Printf("auto-created container %q from %q", container, image)
	return nil
}

func commandOutput(res RunResult) string {
	text := strings.TrimSpace(res.Stderr)
	if text == "" {
		text = strings.TrimSpace(res.Stdout)
	}
	if text == "" {
		return "(no output)"
	}
	text = strings.Join(strings.Fields(text), " ")
	const max = 300
	if len(text) > max {
		text = text[:max] + "..."
	}
	return text
}

type fileLock struct {
	f *os.File
}

func (l *fileLock) Close() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}

func acquireFileLock(path string) (*fileLock, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &fileLock{f: f}, nil
}

// ExecBackend runs a fixed argv. It is intended for local tests and for a
// server-side test backend (for example /bin/sh -i); it never uses a shell
// unless the configured argv does so.
type ExecBackend struct {
	// Argv is the exact command line; Argv[0] is the executable.
	Argv []string
}

// Command implements Backend.
func (b ExecBackend) Command(container string) (*exec.Cmd, error) {
	if len(b.Argv) == 0 || b.Argv[0] == "" {
		return nil, errors.New("exec backend: empty argv")
	}
	return exec.Command(b.Argv[0], b.Argv[1:]...), nil
}

// NewExecBackend parses a simple whitespace-separated command line for the
// server-side test backend flag. It intentionally does not implement shell
// quoting; callers that need arguments with spaces should use the Go API.
func NewExecBackend(commandLine string) (ExecBackend, error) {
	fields := strings.Fields(commandLine)
	if len(fields) == 0 {
		return ExecBackend{}, errors.New("exec backend: empty command")
	}
	return ExecBackend{Argv: fields}, nil
}

// String describes the backend for diagnostics.
func (b ExecBackend) String() string {
	return fmt.Sprintf("exec %q", b.Argv)
}
