// distrobox-wrapper prepares the snap user configuration, scrubs the
// environment, intercepts isolated-profile create, and execs the upstream
// distrobox binary for classic containers and all other commands.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/snapenv"
	"github.com/canonical/distrobox-snap/internal/wrapper"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "distrobox-wrapper:", err)
		os.Exit(1)
	}
}

func execUpstream(env snapenv.Env, args []string) error {
	target := env.DistroboxBinaryPath()
	if _, err := os.Stat(target); err != nil {
		return fmt.Errorf("distrobox binary %s: %w", target, err)
	}
	childEnv := snapenv.BuildDistroboxEnv(os.Environ(), env)
	argv := append([]string{filepath.Base(target)}, args...)
	return syscall.Exec(target, argv, childEnv)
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
		env.App = "distrobox"
	}
	if err := env.Validate(); err != nil {
		return err
	}
	if _, err := snapenv.Provision(env); err != nil {
		return fmt.Errorf("provision user configuration: %w", err)
	}

	args := os.Args[1:]
	if len(args) > 0 && args[0] == "create" {
		cfg, err := profile.Load(env.ProfileConfigPath(), env.RealHome)
		if err != nil {
			return err
		}
		plan, err := wrapper.PlanCreate(args[1:], cfg)
		if err != nil {
			return err
		}
		if plan.Help {
			fmt.Print(wrapper.CreateHelpText())
			return nil
		}
		if profile.IsSandboxProfile(plan.Profile) {
			return wrapper.RunIsolatedCreate(context.Background(), env, os.Environ(), *plan.Isolated, nil)
		}
		return execUpstream(env, append([]string{"create"}, plan.Classic...))
	}
	if len(args) > 0 && args[0] == "enter" {
		if name, ok := wrapper.EnterTarget(args[1:], wrapper.DefaultCreateName); ok {
			if err := wrapper.ReconcileForEnter(context.Background(), env, os.Environ(), name, nil); err != nil {
				return err
			}
			if err := wrapper.WaitForDBusProxy(context.Background(), env, name, "", 5*time.Second); err != nil {
				return err
			}
		}
		return execUpstream(env, args)
	}
	return execUpstream(env, args)
}
