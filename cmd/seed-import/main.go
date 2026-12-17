// Command seed-import is the short-lived, systemd-socket-activated user
// service that copies and imports the offline ubuntu-toolbox seed image into
// the user's Podman storage.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/seedimport"
	"github.com/canonical/distrobox-snap/internal/snapenv"
	"github.com/canonical/distrobox-snap/internal/userfilter"
)

type activationListenerFunc func(func(string) string, int) (net.Listener, error)

type app struct {
	getenv             func(string) string
	getuid             func() int
	executable         func() (string, error)
	provision          func(snapenv.Env) (bool, error)
	activationListener activationListenerFunc
}

func defaultApp() app {
	return app{
		getenv:             os.Getenv,
		getuid:             os.Getuid,
		executable:         os.Executable,
		provision:          snapenv.Provision,
		activationListener: seedimport.ActivationListener,
	}
}

func main() {
	if err := defaultApp().run(os.Args[1:]); err != nil {
		if !errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "seed-import:", err)
			os.Exit(1)
		}
	}
}

func parseArgs(args []string) (string, error) {
	fs := flag.NewFlagSet("seed-import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	accountFile := fs.String("account-file", userfilter.DefaultAccountFile, "extrausers passwd database for the desktop-user check")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() != 0 {
		return "", errors.New("unexpected positional arguments")
	}
	if *accountFile == "" {
		return "", errors.New("account file path is empty")
	}
	return *accountFile, nil
}

func (a app) run(args []string) error {
	accountFile, err := parseArgs(args)
	if err != nil {
		return err
	}
	executable, err := a.executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}

	// Snapd enables the user socket unit globally, so root, the GDM greeter
	// and the first-boot wizard user managers can activate this service too.
	// Apply the same desktop-user filter as toolboxd before provisioning,
	// opening any activation socket or touching Podman; ineligible managers
	// exit 0 cleanly without creating files or containers.
	uid := a.getuid()
	if err := userfilter.Check(uid, accountFile, a.getenv("SNAP_REAL_HOME")); err != nil {
		fmt.Fprintf(os.Stderr, "seed-import: not starting for uid %d: %v\n", uid, err)
		return nil
	}

	env, err := snapenv.Resolve(a.getenv, executable)
	if err != nil {
		return fmt.Errorf("resolve snap environment: %w", err)
	}
	env.App = "seed-import"
	if err := env.Validate(); err != nil {
		return err
	}
	if _, err := a.provision(env); err != nil {
		return fmt.Errorf("provision user configuration: %w", err)
	}
	baseEnv := snapenv.BuildToolboxdEnv(os.Environ(), env)

	ln, err := a.activationListener(a.getenv, os.Getpid())
	if err != nil {
		return fmt.Errorf("socket activation: %w", err)
	}
	defer ln.Close()

	svc, err := seedimport.NewService(seedimport.ServiceConfig{
		SeedDir:   env.SeedDir(),
		LockPath:  env.SeedImportLockPath(),
		Podman:    env.PodmanWrapperPath(),
		Env:       baseEnv,
		Image:     seedimport.DefaultImage,
		Container: seedimport.DefaultContainer,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	return svc.ServeOne(ctx, ln, 30*time.Second)
}
