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
	"strings"
	"syscall"

	"github.com/canonical/distrobox-snap/internal/seedimport"
	"github.com/canonical/distrobox-snap/internal/server"
	"github.com/canonical/distrobox-snap/internal/snapenv"
	"github.com/canonical/distrobox-snap/internal/userfilter"
)

func defaultSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "toolbox.sock")
	}
	return ""
}

func isSnapEnvironment(getenv func(string) string, executable string) bool {
	if getenv("SNAP") != "" {
		return true
	}
	return strings.HasPrefix(executable, "/snap/")
}

func main() {
	var (
		socketPath  = flag.String("socket", defaultSocketPath(), "Unix socket path (default $XDG_RUNTIME_DIR/toolbox.sock)")
		container   = flag.String("container", "ubuntu", "fixed default container for all sessions")
		backendName = flag.String("backend", "distrobox", "backend: distrobox or exec")
		backendCmd  = flag.String("backend-cmd", "/bin/sh -i", "command line for -backend=exec (whitespace separated; testing only)")
		distrobox   = flag.String("distrobox", "distrobox", "distrobox wrapper/executable for -backend=distrobox (default: snap wrapper inside snap)")
		podman      = flag.String("podman", "", "podman wrapper/executable for container checks (default: snap wrapper inside snap)")
		image       = flag.String("image", server.DefaultToolboxImage, "offline image for auto-creating a missing default container")
		accountFile = flag.String("account-file", "", "extrausers passwd database for the desktop-user check (default inside snap: "+userfilter.DefaultAccountFile+"; explicit path enables the check outside snap)")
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

	executable, _ := os.Executable()
	insideSnap := isSnapEnvironment(os.Getenv, executable)
	if *accountFile == "" && insideSnap {
		*accountFile = userfilter.DefaultAccountFile
	}
	filterUsers := *accountFile != ""
	checkUser := func() error {
		if !filterUsers {
			return nil
		}
		return userfilter.Check(os.Getuid(), *accountFile, os.Getenv("SNAP_REAL_HOME"))
	}

	// Snapd enables user-scope daemons globally, so root, the GDM greeter
	// and the first-boot wizard user managers also attempt to start us.
	// Exit cleanly (status 0, so Restart=on-failure does not loop) without
	// creating a socket, provisioning config or auto-creating a container.
	if err := checkUser(); err != nil {
		fmt.Fprintf(os.Stderr, "toolboxd: not starting for uid %d: %v\n", os.Getuid(), err)
		return
	}

	distroboxSet, podmanSet := false, false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "distrobox":
			distroboxSet = true
		case "podman":
			podmanSet = true
		}
	})

	logger := log.New(os.Stderr, "toolboxd: ", log.LstdFlags)
	var (
		backend server.Backend
		baseEnv []string
	)
	switch *backendName {
	case "distrobox":
		env, err := snapenv.Resolve(os.Getenv, executable)
		if err == nil {
			// toolboxd always uses its own app identity so Podman selects
			// the crun wrapper/profile nested under snap.distrobox.toolboxd.
			env.App = "toolboxd"
			if err := env.Validate(); err != nil {
				fmt.Fprintf(os.Stderr, "toolboxd: snap environment: %v\n", err)
				os.Exit(1)
			}
			if _, err := snapenv.Provision(env); err != nil {
				fmt.Fprintf(os.Stderr, "toolboxd: provision user configuration: %v\n", err)
				os.Exit(1)
			}
			baseEnv = snapenv.BuildToolboxdEnv(os.Environ(), env)
			seedSocketPath := env.SeedImportSocketPath()
			if seedSocketPath == "" {
				fmt.Fprintln(os.Stderr, "toolboxd: seed-import socket path unavailable (XDG_RUNTIME_DIR unset)")
				os.Exit(1)
			}
			snapEnv := env
			db := &server.DistroboxBackend{
				Binary:            *distrobox,
				PodmanBinary:      *podman,
				Image:             *image,
				Env:               baseEnv,
				SnapEnv:           &snapEnv,
				ProfileConfigPath: env.ProfileConfigPath(),
				// Snapd's user unit starts us with WorkingDirectory=/var/snap/...
				// Distrobox uses the inherited cwd as podman --workdir; run
				// "distrobox enter" from the validated desktop user's home so
				// the container login shell starts in /home/<user>.
				WorkDir:      env.RealHome,
				LockPath:     filepath.Join(env.UserCommon, "toolboxd-create.lock"),
				SeedImporter: &seedimport.Client{SocketPath: seedSocketPath},
				Logger:       logger,
			}
			if !distroboxSet {
				db.Binary = env.DistroboxWrapperPath()
			}
			if !podmanSet || db.PodmanBinary == "" {
				db.PodmanBinary = env.PodmanWrapperPath()
			}
			if filterUsers {
				db.Check = checkUser
			}
			backend = db
		} else if insideSnap {
			fmt.Fprintf(os.Stderr, "toolboxd: cannot resolve snap environment: %v\n", err)
			os.Exit(1)
		} else {
			// Host/development fallback outside a snap: use whatever
			// distrobox/podman are on PATH and the current environment.
			logger.Printf("warning: not running inside a snap; using raw distrobox backend")
			baseEnv = os.Environ()
			db := &server.DistroboxBackend{
				Binary:       *distrobox,
				PodmanBinary: *podman,
				Image:        *image,
				Env:          baseEnv,
				LockPath:     filepath.Join(os.TempDir(), fmt.Sprintf("toolboxd-create-%d.lock", os.Getuid())),
				Logger:       logger,
			}
			if filterUsers {
				db.Check = checkUser
			}
			backend = db
		}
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

	srv, err := server.NewServer(server.Config{
		SocketPath:  *socketPath,
		Container:   *container,
		Backend:     backend,
		BaseEnv:     baseEnv,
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
