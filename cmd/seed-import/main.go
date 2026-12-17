// Command seed-import is the short-lived, systemd-socket-activated user
// service that copies and imports the offline ubuntu-toolbox seed image into
// the user's Podman storage.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/seedimport"
	"github.com/canonical/distrobox-snap/internal/snapenv"
)

func main() {
	if err := run(); err != nil {
		if !errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "seed-import:", err)
			os.Exit(1)
		}
	}
}

func run() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	env, err := snapenv.Resolve(os.Getenv, exe)
	if err != nil {
		return fmt.Errorf("resolve snap environment: %w", err)
	}
	env.App = "seed-import"
	if err := env.Validate(); err != nil {
		return err
	}
	if _, err := snapenv.Provision(env); err != nil {
		return fmt.Errorf("provision user configuration: %w", err)
	}
	baseEnv := snapenv.BuildToolboxdEnv(os.Environ(), env)

	ln, err := seedimport.ActivationListener(os.Getenv, os.Getpid())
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
