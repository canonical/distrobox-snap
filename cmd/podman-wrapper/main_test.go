package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/canonical/distrobox-snap/internal/snapenv"
)

func TestResolveEnvFromIsolatedPodmanEnvironmentKeepsRealPaths(t *testing.T) {
	root := t.TempDir()
	realHome := filepath.Join(root, "home", "alice")
	userCommon := filepath.Join(realHome, "snap", "distrobox", "common")
	userData := filepath.Join(realHome, "snap", "distrobox", "x1")
	env := snapenv.Env{
		SnapName: "distrobox", Instance: "distrobox", Revision: "x1",
		SnapRoot: filepath.Join(root, "snaproot"), UserCommon: userCommon,
		UserData: userData, RealHome: realHome, App: "toolboxd",
	}
	base := []string{
		"HOME=" + userCommon,
		"PATH=/usr/bin:/bin",
		"DISTROBOX_SNAP_APP=toolboxd",
		"SNAP_USER_COMMON=" + userCommon,
		"SNAP_REAL_HOME=" + realHome,
		"SNAP_USER_DATA=" + userData,
	}
	for _, tc := range []struct {
		name string
		out  []string
	}{
		{"isolated", snapenv.BuildIsolatedPodmanEnv(base, env)},
		{"classic", snapenv.BuildPodmanEnv(snapenv.BuildDistroboxEnv(base, env), env)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := map[string]string{}
			for _, e := range tc.out {
				if k, v, ok := strings.Cut(e, "="); ok {
					m[k] = v
				}
			}
			resolved, err := resolveEnv(func(k string) string { return m[k] }, "/snap/distrobox/x1/bin/podman")
			if err != nil {
				t.Fatal(err)
			}
			if resolved.RealHome != realHome || resolved.UserCommon != userCommon {
				t.Fatalf("resolved real paths = %q %q, want %q %q", resolved.RealHome, resolved.UserCommon, realHome, userCommon)
			}
			if resolved.GraphRoot() != env.GraphRoot() {
				t.Fatalf("graphroot = %q, want %q", resolved.GraphRoot(), env.GraphRoot())
			}
			if resolved.StorageConfPath() != env.StorageConfPath() {
				t.Fatalf("storage.conf = %q, want %q", resolved.StorageConfPath(), env.StorageConfPath())
			}
			if resolved.ProfileConfigPath() != env.ProfileConfigPath() {
				t.Fatalf("profile config = %q, want %q", resolved.ProfileConfigPath(), env.ProfileConfigPath())
			}
			if strings.Contains(resolved.GraphRoot(), filepath.Join(userCommon, "snap", "distrobox", "common")) {
				t.Fatalf("graphroot nested through UserCommon: %q", resolved.GraphRoot())
			}
		})
	}
}
