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
		ImageStore: filepath.Join(root, "imagestore"),
	}
}

func createPopulatedImageStore(t *testing.T, path string) {
	t.Helper()
	imagesDir := filepath.Join(path, "overlay-images")
	layersDir := filepath.Join(path, "overlay-layers")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layersDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imagesDir, "images.json"), []byte("[]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layersDir, "layers.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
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
		`force_mask = "shared"`,
		`mount_program = "/snap/distrobox/current/usr/bin/fuse-overlayfs"`,
		`runroot = "` + env.RunRoot() + `"`,
		`graphroot = "` + env.GraphRoot() + `"`,
	} {
		if !strings.Contains(ss, want) {
			t.Fatalf("storage.conf missing %q:\n%s", want, ss)
		}
	}
	if strings.Contains(ss, "additionalimagestores") {
		t.Fatalf("storage.conf listed a missing image store:\n%s", ss)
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

func TestStorageConfFuseOverlayfsPathAndConditionalImageStore(t *testing.T) {
	env := testEnv(t, "distrobox")
	conf := RenderStorageConf(env)
	for _, want := range []string{
		`driver = "overlay"`,
		`mount_program = "/snap/distrobox/current/usr/bin/fuse-overlayfs"`,
		`skip_mount_home = "true"`,
		`force_mask = "shared"`,
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("storage.conf missing %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "additionalimagestores") {
		t.Fatalf("missing store was included:\n%s", conf)
	}

	// Empty directory is not a populated store.
	empty := env.ImageStore
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	conf = RenderStorageConf(env)
	if strings.Contains(conf, "additionalimagestores") {
		t.Fatalf("empty store directory was included:\n%s", conf)
	}

	// A populated store adds additionalimagestores under [storage.options].
	createPopulatedImageStore(t, env.ImageStore)
	conf = RenderStorageConf(env)
	for _, want := range []string{
		"[storage.options]",
		`additionalimagestores = ["` + env.ImageStore + `"]`,
		`mount_program = "/snap/distrobox/current/usr/bin/fuse-overlayfs"`,
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("storage.conf with store missing %q:\n%s", want, conf)
		}
	}
	if strings.Index(conf, "[storage.options]") > strings.Index(conf, "[storage.options.overlay]") {
		t.Fatalf("TOML table order wrong:\n%s", conf)
	}

	// Parallel instances use their own stable current symlink.
	parallel := env
	parallel.Instance = "distrobox_test"
	if got, want := parallel.FuseOverlayfsPath(), "/snap/distrobox_test/current/usr/bin/fuse-overlayfs"; got != want {
		t.Fatalf("parallel FuseOverlayfsPath = %q, want %q", got, want)
	}
}

func TestProvisionRegeneratesWhenImageStoreAppearsAndDisappears(t *testing.T) {
	env := testEnv(t, "distrobox")
	if _, err := Provision(env); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(env.StorageConfPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(before), "additionalimagestores") {
		t.Fatalf("unexpected store in initial config:\n%s", before)
	}

	createPopulatedImageStore(t, env.ImageStore)
	changed, err := Provision(env)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected provisioning change when image store appears")
	}
	withStore, err := os.ReadFile(env.StorageConfPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(withStore), `additionalimagestores = ["`+env.ImageStore+`"]`) {
		t.Fatalf("image store not added:\n%s", withStore)
	}
	if changed, err = Provision(env); err != nil || changed {
		t.Fatalf("expected no-op after store provisioning: changed=%v err=%v", changed, err)
	}

	if err := os.RemoveAll(env.ImageStore); err != nil {
		t.Fatal(err)
	}
	changed, err = Provision(env)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected provisioning change when image store disappears")
	}
	after, err := os.ReadFile(env.StorageConfPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(after), "additionalimagestores") {
		t.Fatalf("image store not removed:\n%s", after)
	}
	// Stable fuse-overlayfs path and overlay options remain.
	for _, want := range []string{
		`mount_program = "/snap/distrobox/current/usr/bin/fuse-overlayfs"`,
		`force_mask = "shared"`,
		`skip_mount_home = "true"`,
	} {
		if !strings.Contains(string(after), want) {
			t.Fatalf("storage.conf lost %q:\n%s", want, after)
		}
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
		`mount_program = "/snap/distrobox/current/usr/bin/fuse-overlayfs"`,
		`force_mask = "shared"`,
		`skip_mount_home = "true"`,
	} {
		if !strings.Contains(string(storage), want) {
			t.Fatalf("storage.conf lost %q after revision change:\n%s", want, storage)
		}
	}
	if strings.Contains(string(storage), oldRoot) {
		t.Fatalf("storage.conf leaked revisioned path after revision change:\n%s", storage)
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
