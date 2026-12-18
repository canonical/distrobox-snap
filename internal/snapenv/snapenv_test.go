package snapenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testEnv(t *testing.T, app string) Env {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	common := filepath.Join(home, "snap", "distrobox", "common")
	snapRoot := filepath.Join(root, "snaproot")
	for _, dir := range []string{
		filepath.Join(snapRoot, "bin"),
		filepath.Join(snapRoot, "etc", "containers"),
		filepath.Join(snapRoot, "usr", "share", "containers"),
		filepath.Join(snapRoot, "share", "distrobox", "icons"),
		filepath.Join(common, ".config"),
		home,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"distrobox-init", "distrobox-export", "distrobox-host-exec"} {
		if err := os.WriteFile(filepath.Join(snapRoot, "bin", name), []byte("#!/bin/sh\n# "+name+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		filepath.Join(snapRoot, "etc", "containers", "policy.json"),
		filepath.Join(snapRoot, "etc", "containers", "registries.conf"),
		filepath.Join(snapRoot, "usr", "share", "containers", "seccomp.json"),
	} {
		if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Env{
		SnapName:   "distrobox",
		Instance:   "distrobox",
		Revision:   "x1",
		SnapRoot:   snapRoot,
		UserCommon: common,
		UserData:   filepath.Join(home, "snap", "distrobox", "x1"),
		RealHome:   home,
		RuntimeDir: "/run/user/1000/snap.distrobox",
		App:        app,
	}
}

func TestResolveFromSnapEnv(t *testing.T) {
	vals := map[string]string{
		"SNAP":               "/snap/distrobox/x1",
		"SNAP_NAME":          "distrobox",
		"SNAP_INSTANCE_NAME": "distrobox",
		"SNAP_REVISION":      "x1",
		"SNAP_USER_COMMON":   "/home/u/snap/distrobox/common",
		"SNAP_USER_DATA":     "/home/u/snap/distrobox/x1",
		"SNAP_REAL_HOME":     "/home/u",
		"XDG_RUNTIME_DIR":    "/run/user/1000/snap.distrobox",
		"SNAP_COMMAND_NAME":  "distrobox",
	}
	env, err := Resolve(func(k string) string { return vals[k] }, "/snap/distrobox/x1/bin/distrobox-wrapper")
	if err != nil {
		t.Fatal(err)
	}
	if env.Instance != "distrobox" || env.Revision != "x1" || env.SnapRoot != "/snap/distrobox/x1" {
		t.Fatalf("unexpected root resolution: %+v", env)
	}
	if env.App != "distrobox" || env.RealHome != "/home/u" || env.UserCommon != "/home/u/snap/distrobox/common" {
		t.Fatalf("unexpected env resolution: %+v", env)
	}
}

func TestResolveFromExecutableWithoutSnapEnv(t *testing.T) {
	vals := map[string]string{
		"HOME": "/home/u",
	}
	env, err := Resolve(func(k string) string { return vals[k] }, "/snap/distrobox/x7/bin/podman")
	if err != nil {
		t.Fatal(err)
	}
	if env.SnapRoot != "/snap/distrobox/x7" || env.Revision != "x7" {
		t.Fatalf("unexpected root: %+v", env)
	}
	if env.UserCommon != "/home/u/snap/distrobox/common" {
		t.Fatalf("unexpected common dir: %q", env.UserCommon)
	}
	if env.UserData != "/home/u/snap/distrobox/x7" {
		t.Fatalf("unexpected data dir: %q", env.UserData)
	}
}

func TestResolveParallelInstance(t *testing.T) {
	vals := map[string]string{
		"SNAP":      "/snap/distrobox_test/42",
		"HOME":      "/home/u",
		"SNAP_NAME": "distrobox",
	}
	env, err := Resolve(func(k string) string { return vals[k] }, "/snap/distrobox_test/42/bin/distrobox-wrapper")
	if err != nil {
		t.Fatal(err)
	}
	if env.Instance != "distrobox_test" || env.SnapRoot != "/snap/distrobox_test/42" {
		t.Fatalf("unexpected instance: %+v", env)
	}
	if env.DistroboxPath() != "/snap/bin/distrobox_test" {
		t.Fatalf("unexpected stable path: %q", env.DistroboxPath())
	}
}

func TestResolveRejectsBadPaths(t *testing.T) {
	for _, sample := range []string{"", "relative", "/snap/distrobox", "/snap/../x1", "/snap/distrobox/../x"} {
		vals := map[string]string{"SNAP": sample, "HOME": "/home/u"}
		if _, err := Resolve(func(k string) string { return vals[k] }, sample); err == nil {
			t.Fatalf("expected error for %q", sample)
		}
	}
}

func TestProvisionGeneratesValidatedConfig(t *testing.T) {
	env := testEnv(t, "distrobox")
	changed, err := Provision(env)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected initial provisioning to change files")
	}

	containers, err := os.ReadFile(env.ContainersConfPath())
	if err != nil {
		t.Fatal(err)
	}
	s := string(containers)
	for _, want := range []string{
		`keyring = false`,
		`runtime = "crun"`,
		`default_rootless_network_cmd = "pasta"`,
		`rootless_networking = "pasta"`,
		`lock_type = "file"`,
		`cgroup_manager = "cgroupfs"`,
		`conmon_path = ["` + filepath.Join(env.SnapRoot, "usr", "bin", "conmon") + `"]`,
		`crun = ["` + filepath.Join(env.SnapRoot, "bin", "crun-wrapper-distrobox") + `"]`,
		`seccomp_profile = "` + env.SeccompProfilePath() + `"`,
		`signature_policy = "` + env.SignaturePolicyPath() + `"`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("containers.conf missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "cgroup_manager = \"systemd\"") {
		t.Fatal("containers.conf must not request systemd cgroup manager")
	}

	storage, err := os.ReadFile(env.StorageConfPath())
	if err != nil {
		t.Fatal(err)
	}
	ss := string(storage)
	for _, want := range []string{
		`driver = "overlay"`,
		`skip_mount_home = "true"`,
		`runroot = "` + env.RunRoot() + `"`,
		`graphroot = "` + env.GraphRoot() + `"`,
	} {
		if !strings.Contains(ss, want) {
			t.Fatalf("storage.conf missing %q:\n%s", want, ss)
		}
	}
	for _, unwanted := range []string{"mount_program", "force_mask", "additionalimagestores", "fuse-overlayfs"} {
		if strings.Contains(ss, unwanted) {
			t.Fatalf("storage.conf unexpectedly contains %q:\n%s", unwanted, ss)
		}
	}
	if !strings.HasPrefix(env.GraphRoot(), env.UserCommon) {
		t.Fatalf("graphroot %q not under snap user common data", env.GraphRoot())
	}

	for _, name := range helperScripts {
		path := filepath.Join(env.ScriptsDir(), name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("helper script %s missing: %v", name, err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("helper script %s mode %o", name, info.Mode().Perm())
		}
	}
	if target, err := os.Readlink(filepath.Join(env.ConfigDir(), "policy.json")); err != nil || target != env.SignaturePolicyPath() {
		t.Fatalf("policy symlink: %q %v", target, err)
	}
	if target, err := os.Readlink(filepath.Join(env.ConfigDir(), "registries.conf")); err != nil || target != env.RegistriesConfPath() {
		t.Fatalf("registries symlink: %q %v", target, err)
	}
	for _, helper := range []string{"newuidmap", "newgidmap"} {
		target, err := os.Readlink(filepath.Join(env.BinDir(), helper))
		if err != nil {
			t.Fatalf("%s symlink: %v", helper, err)
		}
		want := filepath.Join(hostfsUidmapDir, helper)
		if target != want {
			t.Fatalf("%s symlink = %q, want %q", helper, target, want)
		}
	}

	// Second call is a no-op.
	changed, err = Provision(env)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("expected second provision to be a no-op")
	}
}

func TestProvisionRegeneratesOnRevisionChange(t *testing.T) {
	env := testEnv(t, "distrobox")
	if _, err := Provision(env); err != nil {
		t.Fatal(err)
	}
	oldRoot := env.SnapRoot
	oldConf, err := os.ReadFile(env.ContainersConfPath())
	if err != nil {
		t.Fatal(err)
	}

	// New revision root; update helper script content too.
	newRoot := filepath.Join(filepath.Dir(oldRoot), "snaproot2")
	if err := os.MkdirAll(filepath.Join(newRoot, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range helperScripts {
		if err := os.WriteFile(filepath.Join(newRoot, "bin", name), []byte("#!/bin/sh\n# new "+name+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env.Revision = "x2"
	env.SnapRoot = newRoot
	// Recreate symlink targets for new root.
	for _, path := range []string{
		filepath.Join(newRoot, "etc", "containers", "policy.json"),
		filepath.Join(newRoot, "etc", "containers", "registries.conf"),
		filepath.Join(newRoot, "usr", "share", "containers", "seccomp.json"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	changed, err := Provision(env)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected revision change to regenerate config")
	}
	newConf, err := os.ReadFile(env.ContainersConfPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(newConf) == string(oldConf) {
		t.Fatal("containers.conf did not change for new revision")
	}
	if !strings.Contains(string(newConf), filepath.Join(newRoot, "bin", "crun-wrapper-distrobox")) {
		t.Fatalf("containers.conf still points at old revision:\n%s", newConf)
	}
	script, err := os.ReadFile(filepath.Join(env.ScriptsDir(), "distrobox-init"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "new distrobox-init") {
		t.Fatalf("helper script not refreshed: %q", script)
	}
	// Stable locations must not change across revisions.
	if env.DistroboxPath() != "/snap/bin/distrobox" || env.GraphRoot() == "" ||
		!strings.HasPrefix(env.ScriptsDir(), env.UserCommon) {
		t.Fatalf("stable paths moved: %+v", env)
	}
	storage, err := os.ReadFile(env.StorageConfPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`driver = "overlay"`,
		`skip_mount_home = "true"`,
		`runroot = "` + env.RunRoot() + `"`,
		`graphroot = "` + env.GraphRoot() + `"`,
	} {
		if !strings.Contains(string(storage), want) {
			t.Fatalf("storage.conf lost %q after revision change:\n%s", want, storage)
		}
	}
	for _, unwanted := range []string{"mount_program", "force_mask", "additionalimagestores", "fuse-overlayfs"} {
		if strings.Contains(string(storage), unwanted) {
			t.Fatalf("storage.conf contains %q after revision change:\n%s", unwanted, storage)
		}
	}
	// Patched libsubid path remains multiarch-first for the new revision.
	if triplet := LibraryTriplet(); triplet != "" {
		wantPrefix := filepath.Join(newRoot, "usr", "lib", triplet) + ":"
		if !strings.HasPrefix(SnapshotLibraryPath(newRoot), wantPrefix) {
			t.Fatalf("SnapshotLibraryPath(%q) = %q", newRoot, SnapshotLibraryPath(newRoot))
		}
	}
}

func TestProvisionSeparatesAppConfigs(t *testing.T) {
	env := testEnv(t, "distrobox")
	if _, err := Provision(env); err != nil {
		t.Fatal(err)
	}
	other := env
	other.App = "toolboxd"
	if _, err := Provision(other); err != nil {
		t.Fatal(err)
	}
	d, err := os.ReadFile(env.ContainersConfPath())
	if err != nil {
		t.Fatal(err)
	}
	o, err := os.ReadFile(other.ContainersConfPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(d), "crun-wrapper-distrobox") {
		t.Fatalf("distrobox runtime wrong: %s", d)
	}
	if !strings.Contains(string(o), "crun-wrapper-toolboxd") {
		t.Fatalf("toolboxd runtime wrong: %s", o)
	}
	if env.ContainersConfPath() == other.ContainersConfPath() {
		t.Fatal("app configs must not share a path")
	}
}

func TestIsolatedPodmanEnvResolvesExactRealUserPaths(t *testing.T) {
	env := testEnv(t, "toolboxd")
	// Simulate the isolated create path where HOME was already rewritten and
	// snap variables were scrubbed by BuildChildEnv.
	base := []string{
		"HOME=" + filepath.Join(env.RealHome, "snap", "distrobox", "common"),
		"PATH=/usr/bin:/bin",
		"DISTROBOX_SNAP_APP=toolboxd",
		"SSH_AUTH_SOCK=/secret",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
	}
	for _, tc := range []struct {
		name string
		out  []string
	}{
		{"isolated", BuildIsolatedPodmanEnv(base, env)},
		{"classic", BuildPodmanEnv(BuildDistroboxEnv(base, env), env)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mapFromSlice(tc.out)
			if m["HOME"] != env.UserCommon {
				t.Fatalf("podman HOME = %q, want %q", m["HOME"], env.UserCommon)
			}
			if m["SNAP_REAL_HOME"] != env.RealHome || m["SNAP_USER_COMMON"] != env.UserCommon {
				t.Fatalf("real path vars = %q %q", m["SNAP_REAL_HOME"], m["SNAP_USER_COMMON"])
			}
			resolved, err := Resolve(func(k string) string { return m[k] }, "/snap/distrobox/x1/bin/podman")
			if err != nil {
				t.Fatal(err)
			}
			if resolved.RealHome != env.RealHome {
				t.Fatalf("wrapper realHome = %q, want %q", resolved.RealHome, env.RealHome)
			}
			if resolved.UserCommon != env.UserCommon {
				t.Fatalf("wrapper userCommon = %q, want %q", resolved.UserCommon, env.UserCommon)
			}
			if resolved.UserData != env.UserData {
				t.Fatalf("wrapper userData = %q, want %q", resolved.UserData, env.UserData)
			}
			if resolved.GraphRoot() != env.GraphRoot() {
				t.Fatalf("wrapper graphroot = %q, want %q", resolved.GraphRoot(), env.GraphRoot())
			}
			if strings.Contains(resolved.GraphRoot(), filepath.Join(env.UserCommon, "snap", "distrobox", "common")) {
				t.Fatalf("nested graphroot: %q", resolved.GraphRoot())
			}
			if resolved.StorageConfPath() != env.StorageConfPath() {
				t.Fatalf("wrapper storage.conf = %q, want %q", resolved.StorageConfPath(), env.StorageConfPath())
			}
			if resolved.ContainersConfPath() != env.ContainersConfPath() {
				t.Fatalf("wrapper containers.conf = %q, want %q", resolved.ContainersConfPath(), env.ContainersConfPath())
			}
			if resolved.ProfileConfigPath() != env.ProfileConfigPath() {
				t.Fatalf("wrapper profile = %q, want %q", resolved.ProfileConfigPath(), env.ProfileConfigPath())
			}
		})
	}
}

func mapFromSlice(env []string) map[string]string {
	m := map[string]string{}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestBuildDistroboxEnvScrubsAndSetsStablePaths(t *testing.T) {
	env := testEnv(t, "distrobox")
	base := []string{
		"HOME=/home/u/snap/distrobox/x1",
		"PATH=/snap/distrobox/x1/bin:/usr/bin:/bin",
		"LD_LIBRARY_PATH=/snap/distrobox/x1/usr/lib",
		"LD_PRELOAD=/evil.so",
		"SNAP=/snap/distrobox/x1",
		"SNAP_INSTANCE_NAME=distrobox",
		"SNAP_REVISION=x1",
		"SNAP_LIBRARY_PATH=/snap/distrobox/x1/lib",
		"TERM=xterm-256color",
		"LANG=C.UTF-8",
		"USER=alice",
		"XDG_RUNTIME_DIR=/run/user/1000/snap.distrobox",
	}
	m := mapFromSlice(BuildDistroboxEnv(base, env))
	for _, gone := range []string{"LD_LIBRARY_PATH", "LD_PRELOAD", "SNAP", "SNAP_INSTANCE_NAME", "SNAP_REVISION", "SNAP_LIBRARY_PATH"} {
		if _, ok := m[gone]; ok {
			t.Fatalf("%s was not scrubbed: %q", gone, m[gone])
		}
	}
	if m["HOME"] != env.RealHome {
		t.Fatalf("HOME = %q, want %q", m["HOME"], env.RealHome)
	}
	if m["DISTROBOX_PATH"] != "/snap/bin/distrobox" {
		t.Fatalf("DISTROBOX_PATH = %q", m["DISTROBOX_PATH"])
	}
	if m["DBX_SCRIPTS_DIR"] != env.ScriptsDir() {
		t.Fatalf("DBX_SCRIPTS_DIR = %q", m["DBX_SCRIPTS_DIR"])
	}
	if m["DBX_LOCAL_ICON_DIR"] != env.IconsDir() {
		t.Fatalf("DBX_LOCAL_ICON_DIR = %q", m["DBX_LOCAL_ICON_DIR"])
	}
	if m["XDG_CONFIG_HOME"] != filepath.Join(env.UserCommon, ".config") {
		t.Fatalf("XDG_CONFIG_HOME = %q", m["XDG_CONFIG_HOME"])
	}
	if m["XDG_DATA_HOME"] != filepath.Join(env.UserCommon, ".local", "share") {
		t.Fatalf("XDG_DATA_HOME = %q", m["XDG_DATA_HOME"])
	}
	if m["CONTAINERS_CONF"] != env.ContainersConfPath() {
		t.Fatalf("CONTAINERS_CONF = %q", m["CONTAINERS_CONF"])
	}
	if m["TERM"] != "xterm-256color" || m["LANG"] != "C.UTF-8" || m["USER"] != "alice" {
		t.Fatalf("user environment was not preserved: %+v", m)
	}
	if !strings.HasPrefix(m["PATH"], env.BinDir()+":"+filepath.Join(env.SnapRoot, "bin")+":") {
		t.Fatalf("PATH does not start with snap user bin + snap bin: %q", m["PATH"])
	}
	if m[AppEnvVar] != "distrobox" {
		t.Fatalf("%s = %q", AppEnvVar, m[AppEnvVar])
	}
	// Stable DISTROBOX_PATH must not contain the revisioned snap root.
	if strings.Contains(m["DISTROBOX_PATH"], env.SnapRoot) {
		t.Fatalf("DISTROBOX_PATH is revisioned: %q", m["DISTROBOX_PATH"])
	}
}

func TestSnapshotLibraryPathPutsPatchedLibsubidFirst(t *testing.T) {
	root := "/snap/distrobox/x1"
	triplet := LibraryTriplet()
	if triplet == "" {
		t.Skip("no multiarch triplet for this architecture")
	}
	parts := strings.Split(SnapshotLibraryPath(root), ":")
	wantFirst := filepath.Join(root, "usr", "lib", triplet)
	if len(parts) == 0 || parts[0] != wantFirst {
		t.Fatalf("LD_LIBRARY_PATH order = %v, want first %q", parts, wantFirst)
	}
	// The patched multiarch libsubid must be found before the generic dirs
	// and before any base/host system library directory.
	for i, p := range parts {
		if p == filepath.Join(root, "usr", "lib") || p == filepath.Join(root, "lib") {
			if i < 1 {
				t.Fatalf("generic dir %q before multiarch staged dir: %v", p, parts)
			}
		}
	}
}

func TestBuildEnvPreservesSessionDisplayVars(t *testing.T) {
	env := testEnv(t, "toolboxd")
	sessionVars := map[string]string{
		"DISPLAY":              ":0",
		"WAYLAND_DISPLAY":      "/run/user/1000/snap.ubuntu-desktop-session/wayland-0",
		"XAUTHORITY":           "/run/user/1000/snap.ubuntu-desktop-session/.mutter-Xwaylandauth.ABC123",
		"XDG_SESSION_TYPE":     "wayland",
		"XDG_CURRENT_DESKTOP":  "ubuntu:GNOME",
		"XDG_SESSION_DESKTOP":  "ubuntu",
		"PULSE_SERVER":         "unix:/run/user/1000/pulse/native",
		"PIPEWIRE_RUNTIME_DIR": "/run/user/1000",
	}
	base := []string{
		"HOME=" + env.RealHome,
		"PATH=/usr/bin:/bin",
		"LD_PRELOAD=/evil.so",
		"SNAP_NAME=distrobox",
	}
	for k, v := range sessionVars {
		base = append(base, k+"="+v)
	}
	for name, built := range map[string][]string{
		"distrobox": BuildDistroboxEnv(base, env),
		"toolboxd":  BuildToolboxdEnv(base, env),
		"podman":    BuildPodmanEnv(base, env),
	} {
		got := mapFromSlice(built)
		for k, want := range sessionVars {
			if got[k] != want {
				t.Errorf("%s env %s = %q, want %q", name, k, got[k], want)
			}
		}
	}
}

func TestBuildPodmanEnvSetsStagedLibraries(t *testing.T) {
	env := testEnv(t, "distrobox")
	base := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + env.RealHome,
		"LD_PRELOAD=/evil.so",
		"LD_LIBRARY_PATH=/bad",
		"LD_AUDIT=/evil-audit.so",
		"DISTROBOX_SNAP_APP=distrobox",
		"CONTAINERS_CONF=/old",
	}
	m := mapFromSlice(BuildPodmanEnv(base, env))
	if m["LD_LIBRARY_PATH"] == "/bad" || !strings.Contains(m["LD_LIBRARY_PATH"], filepath.Join(env.SnapRoot, "usr", "lib")) {
		t.Fatalf("LD_LIBRARY_PATH = %q", m["LD_LIBRARY_PATH"])
	}
	if triplet := LibraryTriplet(); triplet != "" {
		wantFirst := filepath.Join(env.SnapRoot, "usr", "lib", triplet)
		if !strings.HasPrefix(m["LD_LIBRARY_PATH"], wantFirst+":") {
			t.Fatalf("LD_LIBRARY_PATH %q does not start with patched multiarch dir %q", m["LD_LIBRARY_PATH"], wantFirst)
		}
	}
	if _, ok := m["LD_PRELOAD"]; ok {
		t.Fatal("LD_PRELOAD was not scrubbed")
	}
	if _, ok := m["LD_AUDIT"]; ok {
		t.Fatal("LD_AUDIT was not scrubbed")
	}
	if m["CONTAINERS_CONF"] != env.ContainersConfPath() || m["CONTAINERS_STORAGE_CONF"] != env.StorageConfPath() {
		t.Fatalf("containers config env not set: %+v", m)
	}
	for _, want := range []string{
		env.BinDir(),
		filepath.Join(env.SnapRoot, "bin"),
		filepath.Join(env.SnapRoot, "usr", "sbin"),
		filepath.Join(env.SnapRoot, "usr", "bin"),
		filepath.Join(env.SnapRoot, "usr", "libexec", "podman"),
	} {
		if !strings.Contains(m["PATH"], want) {
			t.Fatalf("PATH %q missing %q", m["PATH"], want)
		}
	}
}

func TestPodmanHomePointsAtSnapPolicyFile(t *testing.T) {
	env := testEnv(t, "distrobox")
	if _, err := Provision(env); err != nil {
		t.Fatal(err)
	}
	base := []string{
		"HOME=" + env.RealHome,
		"PATH=/usr/bin:/bin",
	}
	pm := mapFromSlice(BuildPodmanEnv(base, env))
	if pm["HOME"] != env.UserCommon {
		t.Fatalf("podman HOME = %q, want snap user common %q", pm["HOME"], env.UserCommon)
	}
	policyPath := filepath.Join(pm["HOME"], ".config", "containers", "policy.json")
	target, err := os.Readlink(policyPath)
	if err != nil {
		t.Fatalf("policy symlink %s: %v", policyPath, err)
	}
	if target != env.SignaturePolicyPath() {
		t.Fatalf("policy symlink target = %q, want %q", target, env.SignaturePolicyPath())
	}
	if _, err := os.Stat(filepath.Join(env.RealHome, ".config", "containers", "policy.json")); !os.IsNotExist(err) {
		t.Fatalf("real home policy path should not be created: %v", err)
	}
	// Distrobox itself keeps the real home for container bind/home semantics.
	dm := mapFromSlice(BuildDistroboxEnv(base, env))
	if dm["HOME"] != env.RealHome {
		t.Fatalf("distrobox HOME = %q, want real home %q", dm["HOME"], env.RealHome)
	}
	tm := mapFromSlice(BuildToolboxdEnv(base, env))
	if tm["HOME"] != env.RealHome {
		t.Fatalf("toolboxd HOME = %q, want real home %q", tm["HOME"], env.RealHome)
	}
}

func TestRenderConfigQuotesPaths(t *testing.T) {
	env := testEnv(t, "distrobox")
	env.SnapRoot = filepath.Join(filepath.Dir(env.SnapRoot), `weird "dir"`)
	// Paths embedded in TOML must be quoted/escaped safely.
	conf := RenderContainersConf(env)
	if !strings.Contains(conf, `\"dir\"`) {
		t.Fatalf("paths were not quoted/escaped:\n%s", conf)
	}
}

func TestResolveAppFromSnapAppName(t *testing.T) {
	vals := map[string]string{
		"SNAP":           "/snap/distrobox/x1",
		"SNAP_REAL_HOME": "/home/u",
		"SNAP_APP_NAME":  "toolboxd",
	}
	env, err := Resolve(func(k string) string { return vals[k] }, "/snap/distrobox/x1/bin/toolboxd")
	if err != nil {
		t.Fatal(err)
	}
	if env.App != "toolboxd" {
		t.Fatalf("App = %q, want toolboxd", env.App)
	}
}

func TestSeedPaths(t *testing.T) {
	env := testEnv(t, "toolboxd")
	if got, want := env.SeedDir(), filepath.Join(env.SnapRoot, "seed"); got != want {
		t.Fatalf("SeedDir = %q, want %q", got, want)
	}
	if got, want := env.SeedImportLockPath(), filepath.Join(env.UserCommon, "seed-import.lock"); got != want {
		t.Fatalf("SeedImportLockPath = %q, want %q", got, want)
	}
	if got, want := env.SeedImportSocketPath(), filepath.Join(env.RuntimeDir, "seed-import.sock"); got != want {
		t.Fatalf("SeedImportSocketPath = %q, want %q", got, want)
	}
	noRuntime := env
	noRuntime.RuntimeDir = ""
	if got := noRuntime.SeedImportSocketPath(); got != "" {
		t.Fatalf("SeedImportSocketPath without runtime dir = %q, want empty", got)
	}
}

func TestWrapperPaths(t *testing.T) {
	env := testEnv(t, "toolboxd")
	if got, want := env.DistroboxWrapperPath(), filepath.Join(env.SnapRoot, "bin", "distrobox-wrapper"); got != want {
		t.Fatalf("DistroboxWrapperPath = %q, want %q", got, want)
	}
	if got, want := env.PodmanWrapperPath(), filepath.Join(env.SnapRoot, "bin", "podman"); got != want {
		t.Fatalf("PodmanWrapperPath = %q, want %q", got, want)
	}
}

func TestBuildToolboxdEnvSanitizesOverrides(t *testing.T) {
	env := testEnv(t, "toolboxd")
	base := []string{
		"HOME=" + env.UserData,
		"PATH=/usr/bin:/bin",
		"SNAP=/snap/distrobox/x1",
		"SNAP_REAL_HOME=/home/u",
		"LD_LIBRARY_PATH=/evil",
		"LD_PRELOAD=/evil.so",
		"DBX_CONTAINER_MANAGER=docker",
		"DBX_CONTAINER_IMAGE=evil:latest",
		"DBX_CONTAINER_ALWAYS_PULL=1",
		"DBX_NON_INTERACTIVE=false",
		"DBX_SCRIPTS_DIR=/evil/scripts",
		"DBX_LOCAL_ICON_DIR=/evil/icons",
		"CONTAINERS_CONF=/evil/containers.conf",
		"CONTAINERS_STORAGE_CONF=/evil/storage.conf",
		"TERM=xterm-256color",
	}
	m := mapFromSlice(BuildToolboxdEnv(base, env))
	for _, gone := range []string{"SNAP", "SNAP_REAL_HOME", "LD_LIBRARY_PATH", "LD_PRELOAD", "DBX_CONTAINER_IMAGE", "DBX_CONTAINER_ALWAYS_PULL"} {
		if _, ok := m[gone]; ok {
			t.Fatalf("%s was not scrubbed: %q", gone, m[gone])
		}
	}
	if m["HOME"] != env.RealHome {
		t.Fatalf("HOME = %q, want %q", m["HOME"], env.RealHome)
	}
	if m["XDG_CONFIG_HOME"] != filepath.Join(env.UserCommon, ".config") {
		t.Fatalf("XDG_CONFIG_HOME = %q", m["XDG_CONFIG_HOME"])
	}
	if m["CONTAINERS_CONF"] != env.ContainersConfPath() ||
		m["CONTAINERS_STORAGE_CONF"] != env.StorageConfPath() ||
		m["CONTAINERS_REGISTRIES_CONF"] != env.RegistriesConfPath() {
		t.Fatalf("containers config env not fixed: %+v", m)
	}
	if m["DBX_CONTAINER_MANAGER"] != "podman" {
		t.Fatalf("DBX_CONTAINER_MANAGER = %q", m["DBX_CONTAINER_MANAGER"])
	}
	if m["DBX_NON_INTERACTIVE"] != "1" {
		t.Fatalf("DBX_NON_INTERACTIVE = %q", m["DBX_NON_INTERACTIVE"])
	}
	if m["DBX_SCRIPTS_DIR"] != env.ScriptsDir() || m["DBX_LOCAL_ICON_DIR"] != env.IconsDir() {
		t.Fatalf("DBX paths = %q %q", m["DBX_SCRIPTS_DIR"], m["DBX_LOCAL_ICON_DIR"])
	}
	if m[AppEnvVar] != "toolboxd" {
		t.Fatalf("%s = %q", AppEnvVar, m[AppEnvVar])
	}
	if !strings.HasPrefix(m["PATH"], env.BinDir()+":"+filepath.Join(env.SnapRoot, "bin")+":") {
		t.Fatalf("PATH = %q", m["PATH"])
	}
	if m["TERM"] != "xterm-256color" {
		t.Fatalf("TERM = %q", m["TERM"])
	}
}

func TestProfilePathsSlugsAndLabels(t *testing.T) {
	env := testEnv(t, "toolboxd")
	if got, want := env.ProfileConfigPath(), filepath.Join(env.UserCommon, "config", "toolbox-profile.json"); got != want {
		t.Fatalf("ProfileConfigPath = %q, want %q", got, want)
	}
	slug1, err := SlugForContainer("ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	slug2, err := SlugForContainer("Ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if !ValidSlug(slug1) || !ValidSlug(slug2) || slug1 == slug2 {
		t.Fatalf("slugs not safe/collision-safe: %q %q", slug1, slug2)
	}
	if strings.ContainsAny(slug1, " ._") {
		t.Fatalf("slug contains unsafe characters: %q", slug1)
	}
	if strings.Contains(slug1, "..") || strings.HasPrefix(slug1, "-") || strings.HasSuffix(slug1, "-") {
		t.Fatalf("unsafe slug %q", slug1)
	}
	for _, bad := range []string{"", "Upper", "with space", "a/b", "../x", "-lead", "trail-", strings.Repeat("a", 65)} {
		if ValidSlug(bad) {
			t.Errorf("ValidSlug accepted %q", bad)
		}
	}
	if _, err := SlugForContainer("bad;name"); err == nil {
		t.Error("SlugForContainer accepted invalid container name")
	}
	dir, err := env.ContainerDir("ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(env.ContainersDir(), "ubuntu"); dir != want {
		t.Fatalf("ContainerDir = %q, want exact-name %q", dir, want)
	}
	if p, _ := env.ContainerProfilePath("ubuntu"); p != filepath.Join(dir, "profile.json") {
		t.Fatalf("ContainerProfilePath = %q", p)
	}
	if h, _ := env.ContainerHomePath("ubuntu"); h != filepath.Join(env.HomesDir(), slug1) {
		t.Fatalf("ContainerHomePath = %q", h)
	}
	if r, _ := env.ContainerRuntimePath("ubuntu"); r != filepath.Join(env.RuntimesDir(), slug1) {
		t.Fatalf("ContainerRuntimePath = %q", r)
	}

	for _, kind := range []string{"default", "strict", "classic"} {
		labels, err := LabelsForProfile(kind)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"manager":                       "distrobox",
			"distrobox.version":             "2",
			"distrobox.unshare_groups":      "0",
			"distrobox.snap.profile":        kind,
			"distrobox.snap.profile.schema": "2",
		}
		for k, v := range want {
			if labels[k] != v {
				t.Errorf("%s label %s = %q, want %q", kind, k, labels[k], v)
			}
		}
		args, err := LabelArgsForProfile(kind)
		if err != nil {
			t.Fatal(err)
		}
		again, _ := LabelArgsForProfile(kind)
		if strings.Join(args, "\x00") != strings.Join(again, "\x00") {
			t.Fatalf("LabelArgsForProfile not deterministic: %v vs %v", args, again)
		}
		joined := strings.Join(args, " ")
		for _, wantArg := range []string{
			"--label manager=distrobox",
			"--label distrobox.version=2",
			"--label distrobox.unshare_groups=0",
			"--label distrobox.snap.profile=" + kind,
			"--label distrobox.snap.profile.schema=2",
		} {
			if !strings.Contains(joined, wantArg) {
				t.Errorf("label args %q missing %q", joined, wantArg)
			}
		}
	}
	// Legacy isolated normalizes to strict for new containers.
	if labels, err := LabelsForProfile("isolated"); err != nil || labels["distrobox.snap.profile"] != "strict" || labels["distrobox.snap.profile.schema"] != "2" {
		t.Errorf("legacy isolated labels = %v, %v", labels, err)
	}
	if _, err := LabelsForProfile("bogus"); err == nil {
		t.Error("LabelsForProfile accepted invalid profile")
	}
}

func TestProvisionEnsuresDefaultProfileConfig(t *testing.T) {
	env := testEnv(t, "toolboxd")
	if _, err := Provision(env); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(env.ProfileConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"version": 2`, `"default_profile": "default"`, `"network": "pasta"`, `"mode": "proxy"`, `"shm_size": "512m"`, `"ssh_agent": {`, `"source": "Desktop"`, `"isolation": "reduced"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("default profile missing %q:\n%s", want, data)
		}
	}
	// Custom profile must never be overwritten by provisioning or refresh.
	custom := []byte(`{"version":1,"default_profile":"classic"}`)
	if err := os.WriteFile(env.ProfileConfigPath(), custom, 0o600); err != nil {
		t.Fatal(err)
	}
	env.Revision = "x9"
	env.SnapRoot = filepath.Join(filepath.Dir(env.SnapRoot), "snaproot9")
	if err := os.MkdirAll(filepath.Join(env.SnapRoot, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range helperScripts {
		if err := os.WriteFile(filepath.Join(env.SnapRoot, "bin", name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		filepath.Join(env.SnapRoot, "etc", "containers", "policy.json"),
		filepath.Join(env.SnapRoot, "etc", "containers", "registries.conf"),
		filepath.Join(env.SnapRoot, "usr", "share", "containers", "seccomp.json"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Provision(env); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(env.ProfileConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(custom) {
		t.Fatalf("provision overwrote custom profile: %s", after)
	}
}

func TestBuildIsolatedPodmanEnvRemovesSecrets(t *testing.T) {
	env := testEnv(t, "toolboxd")
	base := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + env.RealHome,
		"USER=alice",
		"XDG_RUNTIME_DIR=/run/user/1000/snap.distrobox",
		"DISTROBOX_SNAP_APP=toolboxd",
		"CONTAINERS_CONF=/old",
		"LD_PRELOAD=/evil.so",
		"LD_LIBRARY_PATH=/bad",
		"SNAP=/snap/distrobox/x1",
		"SNAP_REAL_HOME=/home/alice",
		"SSH_AUTH_SOCK=/run/user/1000/openssh_agent",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
		"SYSTEMD_EXEC_PID=1",
		"XDG_ACTIVATION_TOKEN=secret",
		"ARBITRARY_SECRET=value",
		"TERM=xterm",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
	}
	m := mapFromSlice(BuildIsolatedPodmanEnv(base, env))
	for _, gone := range []string{
		"SSH_AUTH_SOCK", "DBUS_SESSION_BUS_ADDRESS", "SYSTEMD_EXEC_PID",
		"XDG_ACTIVATION_TOKEN", "ARBITRARY_SECRET", "SNAP",
		"LD_PRELOAD",
	} {
		if _, ok := m[gone]; ok {
			t.Errorf("%s leaked into isolated podman env: %q", gone, m[gone])
		}
	}
	if m["HOME"] != env.UserCommon {
		t.Errorf("HOME = %q, want podman wrapper HOME %q", m["HOME"], env.UserCommon)
	}
	if m["DISTROBOX_SNAP_APP"] != "toolboxd" {
		t.Errorf("DISTROBOX_SNAP_APP = %q", m["DISTROBOX_SNAP_APP"])
	}
	if m["XDG_RUNTIME_DIR"] != "/run/user/1000/snap.distrobox" {
		t.Errorf("XDG_RUNTIME_DIR = %q", m["XDG_RUNTIME_DIR"])
	}
	if m["SNAP_REAL_HOME"] != env.RealHome || m["SNAP_USER_COMMON"] != env.UserCommon || m["SNAP_USER_DATA"] != env.UserData {
		t.Errorf("real snap user paths not preserved: %+v", m)
	}
	if m["CONTAINERS_CONF"] != env.ContainersConfPath() {
		t.Errorf("CONTAINERS_CONF = %q", m["CONTAINERS_CONF"])
	}
	if m["LD_LIBRARY_PATH"] != SnapshotLibraryPath(env.SnapRoot) {
		t.Errorf("LD_LIBRARY_PATH = %q, want staged %q", m["LD_LIBRARY_PATH"], SnapshotLibraryPath(env.SnapRoot))
	}
	if m["TERM"] != "xterm" || m["LANG"] != "C.UTF-8" || m["LC_ALL"] != "C.UTF-8" {
		t.Errorf("safe base variables lost: %+v", m)
	}
}

func TestDBusProxyPathsAndBinary(t *testing.T) {
	env := testEnv(t, "toolboxd")
	if got, want := env.DBusProxyBinaryPath(), filepath.Join(env.SnapRoot, "usr", "bin", "xdg-dbus-proxy"); got != want {
		t.Fatalf("DBusProxyBinaryPath = %q, want %q", got, want)
	}
	if got, want := HostRuntimeDir(1000), "/run/user/1000"; got != want {
		t.Fatalf("HostRuntimeDir = %q, want %q", got, want)
	}
	if got := HostRuntimeDir(-1); got != "" {
		t.Fatalf("HostRuntimeDir(-1) = %q", got)
	}
	if got, want := HostSessionBusAddress(1000), "unix:path=/run/user/1000/bus"; got != want {
		t.Fatalf("HostSessionBusAddress = %q, want %q", got, want)
	}
	if got, want := DBusContainerProxyDir(1000), "/run/user/1000/toolbox-dbus"; got != want {
		t.Fatalf("DBusContainerProxyDir = %q, want %q", got, want)
	}
	if got, want := DBusContainerBusAddress(1000), "unix:path=/run/user/1000/toolbox-dbus/bus"; got != want {
		t.Fatalf("DBusContainerBusAddress = %q, want %q", got, want)
	}
	dir, err := env.DBusProxyDir(1000, "ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if want := "/run/user/1000/snap.distrobox/dbus-proxy/ubuntu"; dir != want {
		t.Fatalf("DBusProxyDir = %q, want %q", dir, want)
	}
	sock, err := env.DBusProxySocketPath(1000, "ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if want := dir + "/bus"; sock != want {
		t.Fatalf("DBusProxySocketPath = %q, want %q", sock, want)
	}
	if dirIn, err := env.DBusProxyDirIn("/tmp/rt", "ubuntu"); err != nil || dirIn != "/tmp/rt/snap.distrobox/dbus-proxy/ubuntu" {
		t.Fatalf("DBusProxyDirIn = %q, %v", dirIn, err)
	}
	for _, bad := range []string{"bad;name", "a/b", "..", ""} {
		if _, err := env.DBusProxyDir(1000, bad); err == nil {
			t.Errorf("DBusProxyDir accepted container %q", bad)
		}
	}
	if _, err := env.DBusProxyDir(-1, "ubuntu"); err == nil {
		t.Error("DBusProxyDir accepted negative uid")
	}
	if _, err := env.DBusProxyDirIn("relative", "ubuntu"); err == nil {
		t.Error("DBusProxyDirIn accepted relative base")
	}
	badInstance := env
	badInstance.Instance = "bad name"
	if _, err := badInstance.DBusProxyDirIn("/tmp/rt", "ubuntu"); err == nil {
		t.Error("DBusProxyDirIn accepted invalid instance")
	}
}
