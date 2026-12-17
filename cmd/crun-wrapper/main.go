// crun-wrapper injects the nested snap container AppArmor profile into the
// OCI config and execs the real crun binary with the staged library path.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/canonical/distrobox-snap/internal/crunwrap"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "crun-wrapper:", err)
		os.Exit(1)
	}
}

func run() error {
	target, err := crunwrap.ResolveTarget(os.Args[0])
	if err != nil {
		return err
	}
	if _, err := crunwrap.PrepareConfig(os.Args[1:], target.Profile); err != nil {
		return fmt.Errorf("inject AppArmor profile: %w", err)
	}
	crun := filepath.Join(target.SnapRoot, "usr", "bin", "crun")
	if _, err := os.Stat(crun); err != nil {
		return fmt.Errorf("crun binary %s: %w", crun, err)
	}
	env := crunwrap.BuildEnv(os.Environ(), target.SnapRoot)
	argv := append([]string{crun}, os.Args[1:]...)
	return syscall.Exec(crun, argv, env)
}
