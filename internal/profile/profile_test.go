package profile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultIsHardenedIsolated(t *testing.T) {
	p := Default()
	if p.Version != Version || p.DefaultProfile != ProfileIsolated {
		t.Fatalf("default profile = %+v", p)
	}
	if p.Classic.Preset != ProfileClassic {
		t.Fatalf("classic preset = %q", p.Classic.Preset)
	}
	ip := p.Isolated
	if ip.Network != NetworkPasta {
		t.Errorf("network = %q, want pasta", ip.Network)
	}
	if ip.Home.Mode != HomeModeIsolated || len(ip.Home.Shares) != 0 {
		t.Errorf("home = %+v", ip.Home)
	}
	if !ip.Display.Wayland || ip.Display.X11 {
		t.Errorf("display = %+v, want wayland only", ip.Display)
	}
	if !ip.Audio.PipeWire || !ip.Audio.Pulse {
		t.Errorf("audio = %+v, want pipewire+pulse", ip.Audio)
	}
	if !ip.Devices.GPU || ip.Devices.Controllers || ip.Devices.Hidraw || ip.Devices.Input || ip.Devices.USB || ip.Devices.ALSA {
		t.Errorf("devices = %+v", ip.Devices)
	}
	if ip.DBus.Mode != DBusModeProxy {
		t.Errorf("dbus mode = %q, want proxy", ip.DBus.Mode)
	}
	wantTalk := []string{
		"org.freedesktop.Notifications",
		"org.gtk.Notifications",
		"org.freedesktop.ScreenSaver",
		"org.gnome.ScreenSaver",
		"org.kde.StatusNotifierWatcher",
		"org.mpris.MediaPlayer2.*",
	}
	if strings.Join(ip.DBus.Allow, ",") != strings.Join(wantTalk, ",") {
		t.Errorf("dbus talk defaults = %v, want %v", ip.DBus.Allow, wantTalk)
	}
	if len(ip.DBus.Own) != 0 {
		t.Errorf("dbus own defaults = %v, want empty", ip.DBus.Own)
	}
	if ip.Privileged {
		t.Error("isolated profile must not default to privileged")
	}
	if len(ip.ExtraVolumes) != 0 {
		t.Errorf("extra_volumes = %+v", ip.ExtraVolumes)
	}
}

func TestEnsureConfigCreatesDefaultAndLoads(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config", "toolbox-profile.json")
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	changed, err := EnsureConfig(path)
	if err != nil || !changed {
		t.Fatalf("EnsureConfig = %v, %v", changed, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("profile config mode = %o, want 0600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".profile.tmp-") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
	changed, err = EnsureConfig(path)
	if err != nil || changed {
		t.Fatalf("second EnsureConfig = %v, %v; want false,nil", changed, err)
	}
	p, err := Load(path, home)
	if err != nil {
		t.Fatal(err)
	}
	if p.DefaultProfile != ProfileIsolated || !p.Isolated.Devices.GPU || p.Isolated.Display.X11 {
		t.Fatalf("loaded defaults = %+v", p)
	}
}

func TestLoadMissingReturnsDefaults(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := Load(filepath.Join(dir, "missing.json"), home)
	if err != nil {
		t.Fatal(err)
	}
	if p.DefaultProfile != ProfileIsolated {
		t.Fatalf("missing config default = %+v", p)
	}
}

func TestLoadRejectsUnknownAndInvalid(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []string{
		`{"version":1,"default_profile":"isolated","unknown":true}`,
		`{"version":2,"default_profile":"isolated"}`,
		`{"version":1,"default_profile":"other"}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"bridge"}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"pasta","privileged":true}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"pasta","devices":{"input":true}}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"pasta","dbus":{"mode":"host"}}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"pasta","dbus":{"mode":"proxy","allow":["not a name"]}}}`,
	}
	for i, content := range cases {
		path := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path, home); err == nil {
			t.Errorf("case %d: Load accepted invalid config %s", i, content)
		}
	}
}

func TestValidateVolumesAndCanonicalize(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home", "alice")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{
		filepath.Join(home, "work"),
		filepath.Join(home, ".ssh"),
		filepath.Join(home, "snap", "distrobox"),
		outside,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realWork := filepath.Join(home, "realwork")
	if err := os.MkdirAll(realWork, 0o755); err != nil {
		t.Fatal(err)
	}
	linkWork := filepath.Join(home, "worklink")
	if err := os.Symlink("realwork", linkWork); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(home, "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}

	valid := Default()
	valid.Isolated.Home.Shares = []VolumeMount{{Source: filepath.Join(home, "work"), Target: "/work", ReadOnly: true}}
	valid.Isolated.ExtraVolumes = []VolumeMount{{Source: linkWork, Target: "/mnt/link"}}
	if err := valid.Validate(home); err != nil {
		t.Fatalf("valid profile rejected: %v", err)
	}
	canon, err := valid.Canonicalize(home)
	if err != nil {
		t.Fatal(err)
	}
	if canon.Isolated.Home.Shares[0].Source != filepath.Join(home, "work") {
		t.Errorf("canonical share source = %q", canon.Isolated.Home.Shares[0].Source)
	}
	if canon.Isolated.ExtraVolumes[0].Source != realWork {
		t.Errorf("canonical extra source = %q, want %q", canon.Isolated.ExtraVolumes[0].Source, realWork)
	}

	badVolumes := []struct {
		name string
		vol  VolumeMount
	}{
		{"outside home", VolumeMount{Source: outside, Target: "/work"}},
		{"home itself", VolumeMount{Source: home, Target: "/work"}},
		{"hidden sensitive", VolumeMount{Source: filepath.Join(home, ".ssh"), Target: "/work"}},
		{"snap data", VolumeMount{Source: filepath.Join(home, "snap", "distrobox"), Target: "/work"}},
		{"symlink escape", VolumeMount{Source: escape, Target: "/work"}},
		{"relative source", VolumeMount{Source: "work", Target: "/work"}},
		{"relative target", VolumeMount{Source: filepath.Join(home, "work"), Target: "work"}},
		{"dotdot target", VolumeMount{Source: filepath.Join(home, "work"), Target: "/work/../etc"}},
		{"root target", VolumeMount{Source: filepath.Join(home, "work"), Target: "/"}},
		{"run host target", VolumeMount{Source: filepath.Join(home, "work"), Target: "/run/host"}},
		{"dev target", VolumeMount{Source: filepath.Join(home, "work"), Target: "/dev/x"}},
		{"home target", VolumeMount{Source: filepath.Join(home, "work"), Target: "/home/alice"}},
		{"missing source", VolumeMount{Source: filepath.Join(home, "missing"), Target: "/work"}},
		{"file source", VolumeMount{Source: filepath.Join(home, "work", "file"), Target: "/work"}},
	}
	// Make the file source case have an actual file.
	if err := os.WriteFile(filepath.Join(home, "work", "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range badVolumes {
		p := Default()
		p.Isolated.Home.Shares = []VolumeMount{tc.vol}
		if err := p.Validate(home); err == nil {
			t.Errorf("%s: Validate accepted %+v", tc.name, tc.vol)
		}
	}

	dup := Default()
	dup.Isolated.Home.Shares = []VolumeMount{
		{Source: filepath.Join(home, "work"), Target: "/work"},
		{Source: linkWork, Target: "/work"},
	}
	if err := dup.Validate(home); err == nil {
		t.Error("Validate accepted duplicate target")
	}
	dup2 := Default()
	dup2.Isolated.Home.Shares = []VolumeMount{{Source: linkWork, Target: "/a"}}
	dup2.Isolated.ExtraVolumes = []VolumeMount{{Source: realWork, Target: "/b"}}
	if err := dup2.Validate(home); err == nil {
		t.Error("Validate accepted duplicate canonical source")
	}
}

func TestValidateDBusAllowlist(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	p := Default()
	p.Isolated.DBus.Allow = []string{"org.freedesktop.Notifications", "org.mpris.MediaPlayer2.*"}
	if err := p.Validate(home); err != nil {
		t.Fatalf("valid allowlist rejected: %v", err)
	}
	p.Isolated.DBus.Own = []string{"org.example.OwnService"}
	if err := p.Validate(home); err != nil {
		t.Fatalf("valid own name rejected: %v", err)
	}
	for _, mode := range []string{"host", "direct", "system", ""} {
		q := Default()
		q.Isolated.DBus.Mode = mode
		if err := q.Validate(home); err == nil {
			t.Errorf("Validate accepted dbus mode %q", mode)
		}
	}
	for _, bad := range []string{"", "nodot", ".leading", "bad name", "org..double", "-bad.start", "org.*.bad", strings.Repeat("a.", 200)} {
		q := Default()
		q.Isolated.DBus.Allow = []string{bad}
		if err := q.Validate(home); err == nil {
			t.Errorf("Validate accepted dbus name %q", bad)
		}
	}
	forbidden := []string{
		"org.freedesktop.systemd1",
		"org.freedesktop.systemd1.Manager",
		"org.freedesktop.DBus",
		"org.freedesktop.DBus.UpdateActivationEnvironment",
		"org.freedesktop.secrets",
		"org.freedesktop.Secret.Service",
		"org.gnome.keyring",
		"org.freedesktop.Flatpak",
		"org.freedesktop.Flatpak.*",
		"org.freedesktop.portal.Desktop",
		"org.freedesktop.portal.*",
		"org.freedesktop.*",
		"ca.desrt.dconf",
		"org.a11y.Bus",
		"org.a11y.*",
		"org.freedesktop.atspi",
		"org.atspi",
		"org.gnome.Shell",
		"org.gnome.Shell.Extensions",
		"org.gnome.SessionManager",
		"com.canonical.Unity",
		"io.snapcraft.Launcher",
		"org.freedesktop.PolicyKit1",
		"org.freedesktop.login1",
	}
	for _, name := range forbidden {
		q := Default()
		q.Isolated.DBus.Allow = []string{name}
		if err := q.Validate(home); err == nil {
			t.Errorf("Validate accepted forbidden talk name %q", name)
		}
		o := Default()
		o.Isolated.DBus.Own = []string{name}
		if err := o.Validate(home); err == nil {
			t.Errorf("Validate accepted forbidden own name %q", name)
		}
	}
}

func TestDBusProfileOptInOwnAllowlist(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "profile.json")
	content := `{"version":1,"default_profile":"isolated","isolated":{"dbus":{"mode":"proxy","proxy":{"own":["org.xfce.mousepad"]}}}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := Load(path, home)
	if err != nil {
		t.Fatalf("Load dbus.proxy.own: %v", err)
	}
	if len(p.Isolated.DBus.Own) != 1 || p.Isolated.DBus.Own[0] != "org.xfce.mousepad" {
		t.Fatalf("proxy.own = %v", p.Isolated.DBus.Own)
	}
	if got := p.Isolated.DBus.Allow; len(got) == 0 || got[0] != "org.freedesktop.Notifications" {
		t.Fatalf("default talk policy lost: %v", got)
	}
	// Forbidden own names are rejected.
	bad := filepath.Join(dir, "bad.json")
	for _, name := range []string{"org.freedesktop.systemd1", "org.freedesktop.secrets", "org.freedesktop.portal.Desktop", "ca.desrt.dconf", "org.a11y.atspi.Registry", "org.gnome.Shell"} {
		content := `{"version":1,"isolated":{"dbus":{"mode":"proxy","proxy":{"own":["` + name + `"]}}}}`
		if err := os.WriteFile(bad, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(bad, home); err == nil {
			t.Errorf("Load accepted forbidden dbus.proxy.own %q", name)
		}
	}
	// Conflicting top-level and nested own lists are rejected.
	conflict := filepath.Join(dir, "conflict.json")
	if err := os.WriteFile(conflict, []byte(`{"version":1,"isolated":{"dbus":{"own":["org.xfce.mousepad"],"proxy":{"own":["org.xfce.mousepad"]}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(conflict, home); err == nil {
		t.Fatal("Load accepted duplicate top-level and proxy.own")
	}
}

func TestDBusProfileTalkAliasAndSerialization(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "profile.json")
	content := `{"version":1,"default_profile":"isolated","isolated":{"dbus":{"mode":"proxy","talk":["org.freedesktop.Notifications"],"own":[]}}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := Load(path, home)
	if err != nil {
		t.Fatalf("Load talk alias: %v", err)
	}
	if len(p.Isolated.DBus.Allow) != 1 || p.Isolated.DBus.Allow[0] != "org.freedesktop.Notifications" {
		t.Fatalf("talk alias = %v", p.Isolated.DBus.Allow)
	}
	if strings.Contains(string(mustReadFile(t, path)), `"own"`) == false {
		t.Fatal("test fixture lost own key")
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"version":1,"isolated":{"dbus":{"mode":"proxy","talk":[],"allow":[]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad, home); err == nil {
		t.Fatal("Load accepted both talk and allow")
	}
	out := filepath.Join(dir, "saved.json")
	if err := Save(out, Default()); err != nil {
		t.Fatal(err)
	}
	saved := string(mustReadFile(t, out))
	for _, want := range []string{`"allow": [`, `"org.freedesktop.Notifications"`, `"org.mpris.MediaPlayer2.*"`, `"own": []`} {
		if !strings.Contains(saved, want) {
			t.Errorf("saved default profile missing %q:\n%s", want, saved)
		}
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSnapshotSaveLoadAndValidate(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home", "alice")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	p := Default()
	rt := Runtime{
		UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: home,
		WaylandDisplay: "wayland-0", X11Display: ":0", PipeWire: true, Pulse: true,
	}
	snap := NewIsolatedSnapshot("ubuntu", DefaultToolboxImageForTest, p.Isolated, rt)
	path := filepath.Join(dir, "containers", "slug", "profile.json")
	if err := SaveSnapshot(path, snap); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot mode = %o, want 0600", info.Mode().Perm())
	}
	loaded, err := LoadSnapshot(path, "ubuntu", home)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Profile != ProfileIsolated || loaded.Isolated == nil || !loaded.Isolated.Devices.GPU || loaded.Runtime == nil || loaded.Runtime.UID != 1000 {
		t.Fatalf("loaded snapshot = %+v", loaded)
	}
	if _, err := LoadSnapshot(path, "other", home); err == nil {
		t.Error("LoadSnapshot accepted container mismatch")
	}
	bad := snap
	bad.Runtime = nil
	if err := bad.Validate("ubuntu", home); err == nil {
		t.Error("Validate accepted isolated snapshot without runtime")
	}
	bad = snap
	bad.Profile = ProfileClassic
	if err := bad.Validate("ubuntu", home); err == nil {
		t.Error("Validate accepted classic snapshot with isolated block")
	}
}

const DefaultToolboxImageForTest = "localhost/ubuntu-toolbox:26.04"
