package server

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/canonical/distrobox-snap/internal/protocol"
)

// Backend constructs the child command for a session. The container name is
// always the server's configured default; clients never choose it.
type Backend interface {
	Command(container string) (*exec.Cmd, error)
}

// DistroboxBackend runs "distrobox enter <container>".
type DistroboxBackend struct {
	// Binary is the distrobox executable path; empty means "distrobox".
	Binary string
}

// Command implements Backend.
func (b DistroboxBackend) Command(container string) (*exec.Cmd, error) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return nil, err
	}
	bin := b.Binary
	if bin == "" {
		bin = "distrobox"
	}
	return exec.Command(bin, "enter", container), nil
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
