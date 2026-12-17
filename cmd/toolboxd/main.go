// Command toolboxd is the per-user session daemon for the distrobox snap.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/canonical/distrobox-snap/internal/server"
)

func defaultSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "toolbox.sock")
	}
	return ""
}

func main() {
	var (
		socketPath  = flag.String("socket", defaultSocketPath(), "Unix socket path (default $XDG_RUNTIME_DIR/toolbox.sock)")
		container   = flag.String("container", "ubuntu", "fixed default container for all sessions")
		backendName = flag.String("backend", "distrobox", "backend: distrobox or exec")
		backendCmd  = flag.String("backend-cmd", "/bin/sh -i", "command line for -backend=exec (whitespace separated; testing only)")
		distrobox   = flag.String("distrobox", "distrobox", "distrobox executable for -backend=distrobox")
		maxSessions = flag.Int("max-sessions", 16, "maximum concurrent sessions")
		socketMode  = flag.Uint("socket-mode", 0600, "socket mode (must be 0600)")
	)
	flag.Parse()

	if *socketPath == "" {
		fmt.Fprintln(os.Stderr, "toolboxd: no socket path and XDG_RUNTIME_DIR is unset")
		os.Exit(2)
	}
	if *socketMode != 0600 {
		fmt.Fprintln(os.Stderr, "toolboxd: socket mode must be 0600")
		os.Exit(2)
	}
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "toolboxd: unexpected positional arguments")
		os.Exit(2)
	}

	var backend server.Backend
	switch *backendName {
	case "distrobox":
		backend = server.DistroboxBackend{Binary: *distrobox}
	case "exec":
		b, err := server.NewExecBackend(*backendCmd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "toolboxd: %v\n", err)
			os.Exit(2)
		}
		backend = b
	default:
		fmt.Fprintf(os.Stderr, "toolboxd: unknown backend %q (want distrobox or exec)\n", *backendName)
		os.Exit(2)
	}

	logger := log.New(os.Stderr, "toolboxd: ", log.LstdFlags)
	srv, err := server.NewServer(server.Config{
		SocketPath:  *socketPath,
		Container:   *container,
		Backend:     backend,
		MaxSessions: *maxSessions,
		Logger:      logger,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "toolboxd: %v\n", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	logger.Printf("listening on %s (container %s)", *socketPath, *container)
	if err := srv.Serve(ctx); err != nil {
		logger.Printf("serve: %v", err)
		stop()
		os.Exit(1)
	}
}
