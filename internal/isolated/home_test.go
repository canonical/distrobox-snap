package isolated

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/canonical/distrobox-snap/internal/profile"
)

func minimalHomeTestProfile(defaultProfile bool) profile.SandboxProfile {
	var p profile.SandboxProfile
	if defaultProfile {
		p = profile.DefaultDefault()
	} else {
		p = profile.DefaultStrict()
	}
	p.Devices.GPU = false
	p.Devices.Controllers = false
	p.Devices.Hidraw = false
	p.Devices.USB = false
	p.Devices.ALSA = false
	p.Display.Wayland = false
	p.Display.X11 = false
	p.Audio.PipeWire = false
	p.Audio.Pulse = false
	p.DBus.Mode = profile.DBusModeNone
	return p
}

func nonHiddenTopLevel(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	return names
}

func assertXDGFiles(t *testing.T, privateHome string, download string) {
	t.Helper()
	conf := filepath.Join(privateHome, ".config", "user-dirs.conf")
	data, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "enabled=False\n" {
		t.Errorf("user-dirs.conf = %q", data)
	}
	dirs := filepath.Join(privateHome, ".config", "user-dirs.dirs")
	data, err = os.ReadFile(dirs)
	if err != nil {
		t.Fatal(err)
	}
	want := `XDG_DESKTOP_DIR="$HOME"
XDG_DOCUMENTS_DIR="$HOME"
XDG_DOWNLOAD_DIR="` + download + `"
XDG_MUSIC_DIR="$HOME"
XDG_PICTURES_DIR="$HOME"
XDG_PUBLICSHARE_DIR="$HOME"
XDG_TEMPLATES_DIR="$HOME"
XDG_VIDEOS_DIR="$HOME"
`
	if string(data) != want {
		t.Errorf("user-dirs.dirs = %q, want %q", data, want)
	}
}

func TestCreatorDefaultFreshHomeOnlySharedAndXDG(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	if err := os.MkdirAll(filepath.Join(env.RealHome, "Documents"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := minimalHomeTestProfile(true)
	runner := &recordingRunner{}
	c := &Creator{
		Env: env, Podman: "/snap/distrobox/x1/bin/podman", BaseEnv: []string{"DISTROBOX_SNAP_APP=distrobox"},
		Runner: runner, UID: 1000, GID: 1000, HostRoot: filepath.Join(root, "host"),
	}
	if err := c.CreateWithEffectiveProfile(context.Background(), CreateOptions{Container: "ubuntu", Image: "img:1"}, profile.ProfileDefault, p); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("runner calls = %d", len(runner.calls))
	}
	joined := strings.Join(runner.calls[0].argv, " ")
	shared := filepath.Join(env.RealHome, "Shared")
	if !strings.Contains(joined, "--volume "+shared+":/home/alice/Shared:rprivate") {
		t.Errorf("default argv missing Shared mount: %s", joined)
	}
	for _, forbidden := range []string{"Documents", "Downloads", "Desktop", "Music", "Pictures", "Public", "Templates", "Videos"} {
		if strings.Contains(joined, ":/home/alice/"+forbidden) {
			t.Errorf("default argv mounted %s: %s", forbidden, joined)
		}
	}
	info, err := os.Lstat(shared)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("host Shared = %v, %v", info, err)
	}
	privateHome, _ := env.ContainerHomePath("ubuntu")
	if top := strings.Join(nonHiddenTopLevel(t, privateHome), ","); top != "Shared" {
		t.Errorf("private home top-level entries = %q, want Shared only", top)
	}
	if info, err := os.Lstat(filepath.Join(privateHome, "Shared")); err != nil || !info.IsDir() {
		t.Errorf("Shared stub = %v, %v", info, err)
	}
	assertXDGFiles(t, privateHome, "$HOME/Shared")
}

func TestCreatorStrictFreshHomeEmptyAndNoHostShared(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	p := minimalHomeTestProfile(false)
	runner := &recordingRunner{}
	c := &Creator{
		Env: env, Podman: "/snap/distrobox/x1/bin/podman", BaseEnv: []string{"DISTROBOX_SNAP_APP=distrobox"},
		Runner: runner, UID: 1000, GID: 1000, HostRoot: filepath.Join(root, "host"),
	}
	if err := c.CreateWithEffectiveProfile(context.Background(), CreateOptions{Container: "ubuntu", Image: "img:1"}, profile.ProfileStrict, p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(env.RealHome, "Shared")); !os.IsNotExist(err) {
		t.Errorf("strict create created host Shared: %v", err)
	}
	privateHome, _ := env.ContainerHomePath("ubuntu")
	if top := nonHiddenTopLevel(t, privateHome); len(top) != 0 {
		t.Errorf("strict private home top-level entries = %v, want none", top)
	}
	if _, err := os.Lstat(filepath.Join(privateHome, "Shared")); !os.IsNotExist(err) {
		t.Errorf("strict private home has Shared stub: %v", err)
	}
	assertXDGFiles(t, privateHome, "$HOME")
	if entries, err := os.ReadDir(privateHome); err != nil || len(entries) != 1 || entries[0].Name() != ".config" {
		t.Errorf("strict private home contents = %v, %v; want only .config", entries, err)
	}
}

func TestEnsureHostSharedDirRejectsUnsafePaths(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "Shared")); err != nil {
		t.Fatal(err)
	}
	if err := ensureHostSharedDir(home); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("ensureHostSharedDir symlink error = %v", err)
	}
	if err := os.Remove(filepath.Join(home, "Shared")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "Shared"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureHostSharedDir(home); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("ensureHostSharedDir file error = %v", err)
	}
}

func TestInitializeContainerHomeRejectsSymlinks(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, ".config")); err != nil {
		t.Fatal(err)
	}
	if err := initializeContainerHome(home, nil); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("initializeContainerHome symlink .config error = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "user-dirs.conf")); !os.IsNotExist(err) {
		t.Fatalf("initializeContainerHome wrote through .config symlink: %v", err)
	}

	if err := os.Remove(filepath.Join(home, ".config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, ".config"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(home, ".config", "user-dirs.conf")); err != nil {
		t.Fatal(err)
	}
	if err := initializeContainerHome(home, nil); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("initializeContainerHome symlink file error = %v", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
		t.Fatalf("initializeContainerHome modified symlink target: %q, %v", data, err)
	}
}

func TestCleanupRemovedShareStubsOnRecreate(t *testing.T) {
	root := shortTempDir(t)
	env := testCreateEnv(t, root)
	for _, rel := range []string{"Documents", "Photos", "Photos/Trips"} {
		if err := os.MkdirAll(filepath.Join(env.RealHome, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(env.RealHome, "Documents", "host-marker"), []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldP := minimalHomeTestProfile(false)
	oldP.Home.Shares = []profile.Share{
		{Source: "Documents", Mode: profile.ShareModeRW},
		{Source: "Photos", Mode: profile.ShareModeRW},
		{Source: "Photos/Trips", Mode: profile.ShareModeRW},
		{Source: "Missing/Sub", Mode: profile.ShareModeRW},
	}
	runner := &recordingRunner{}
	c := &Creator{
		Env: env, Podman: "/snap/distrobox/x1/bin/podman", BaseEnv: []string{"DISTROBOX_SNAP_APP=distrobox"},
		Runner: runner, UID: 1000, GID: 1000, HostRoot: filepath.Join(root, "host"),
	}
	if err := c.CreateWithEffectiveProfile(context.Background(), CreateOptions{Container: "ubuntu", Image: "img:1"}, profile.ProfileDefault, oldP); err != nil {
		t.Fatal(err)
	}
	privateHome, _ := env.ContainerHomePath("ubuntu")
	if err := os.WriteFile(filepath.Join(privateHome, "Documents", "private-marker"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privateHome, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	newP := minimalHomeTestProfile(true)
	second := &recordingRunner{}
	c.Runner = second
	if err := c.CreateWithEffectiveProfile(context.Background(), CreateOptions{Container: "ubuntu", Image: "img:1"}, profile.ProfileDefault, newP); err != nil {
		t.Fatal(err)
	}
	if len(second.calls) != 1 {
		t.Fatalf("recreate calls = %d", len(second.calls))
	}
	for _, gone := range []string{"Photos/Trips", "Photos", "Missing/Sub"} {
		if _, err := os.Lstat(filepath.Join(privateHome, gone)); !os.IsNotExist(err) {
			t.Errorf("empty removed stub %s still exists: %v", gone, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(privateHome, "Documents", "private-marker")); err != nil || string(data) != "private" {
		t.Errorf("non-empty removed stub was damaged: %q, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(env.RealHome, "Documents", "host-marker")); err != nil || string(data) != "host" {
		t.Errorf("host Documents modified: %q, %v", data, err)
	}
	for _, dir := range []string{"Photos", "Photos/Trips"} {
		if info, err := os.Lstat(filepath.Join(env.RealHome, dir)); err != nil || !info.IsDir() {
			t.Errorf("host directory %s modified: %v, %v", dir, info, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(privateHome, "keep.txt")); err != nil || string(data) != "keep" {
		t.Errorf("private home file not preserved: %q, %v", data, err)
	}
	if info, err := os.Lstat(filepath.Join(privateHome, "Shared")); err != nil || !info.IsDir() {
		t.Errorf("new Shared stub missing: %v, %v", info, err)
	}
	// Existing home XDG files are not rewritten on recreate.
	assertXDGFiles(t, privateHome, "$HOME")
}

func TestRemoveEmptyPrivateStubNeverFollowsSymlink(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "marker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "Linked")); err != nil {
		t.Fatal(err)
	}
	if removed, err := removeEmptyPrivateStub(home, "Linked"); err != nil || removed {
		t.Fatalf("symlink stub remove = %v, %v; want false,nil", removed, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "marker")); err != nil {
		t.Fatalf("outside directory modified: %v", err)
	}
	if err := os.Mkdir(filepath.Join(home, "Empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	if removed, err := removeEmptyPrivateStub(home, "Empty"); err != nil || !removed {
		t.Fatalf("empty stub remove = %v, %v; want true,nil", removed, err)
	}
	if err := os.Mkdir(filepath.Join(home, "Full"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "Full", "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := removeEmptyPrivateStub(home, "Full"); err != nil || removed {
		t.Fatalf("non-empty stub remove = %v, %v; want false,nil", removed, err)
	}
}
