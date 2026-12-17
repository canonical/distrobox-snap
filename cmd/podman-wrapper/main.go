// podman-wrapper gives the staged podman its library/helper paths and
// configuration, then execs the real podman binary.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/canonical/distrobox-snap/internal/snapenv"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "podman-wrapper:", err)
		os.Exit(1)
	}
}

func run() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	env, err := snapenv.Resolve(os.Getenv, exe)
	if err != nil {
		return err
	}
	if env.App == "" {
		env.App = os.Getenv(snapenv.AppEnvVar)
	}
	if env.App == "" {
		env.App = "distrobox"
	}
	if err := env.Validate(); err != nil {
		return err
	}
	if _, err := snapenv.Provision(env); err != nil {
		return fmt.Errorf("provision user configuration: %w", err)
	}
	target := env.RealPodmanPath()
	if _, err := os.Stat(target); err != nil {
		return fmt.Errorf("podman binary %s: %w", target, err)
	}
	childEnv := snapenv.BuildPodmanEnv(os.Environ(), env)
	argv := append([]string{filepath.Base(target)}, os.Args[1:]...)
	return syscall.Exec(target, argv, childEnv)
}
