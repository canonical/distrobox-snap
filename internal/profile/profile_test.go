package profile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultSchemaV2(t *testing.T) {
	p := Default()
	if p.Version != 2 || Version != 2 || p.DefaultProfile != ProfileDefault {
		t.Fatalf("default profile = %+v", p)
	}
	if p.Classic.Preset != ProfileClassic || p.Classic.Isolation != IsolationReduced {
		t.Fatalf("classic metadata = %+v", p.Classic)
	}
	wantFolders := []string{"Desktop", "Documents", "Downloads", "Music", "Pictures", "Public", "Templates", "Videos"}
	if len(p.Default.Home.Shares) != len(wantFolders) {
		t.Fatalf("default shares = %+v", p.Default.Home.Shares)
	}
	for i, folder := range wantFolders {
		s := p.Default.Home.Shares[i]
		if s.Source != folder || s.Mode != ShareModeRW || s.Target != "" {
			t.Errorf("default share[%d] = %+v, want %s rw", i, s, folder)
		}
	}
	if len(p.Strict.Home.Shares) != 0 {
		t.Fatalf("strict default shares = %+v, want zero", p.Strict.Home.Shares)
	}
	for name, prof := range map[string]SandboxProfile{"default": p.Default, "strict": p.Strict} {
		if prof.Network != NetworkPasta {
			t.Errorf("%s network = %q, want pasta", name, prof.Network)
		}
		if prof.ShmSize != "512m" || DefaultShmSize != "512m" {
			t.Errorf("%s shm_size = %q", name, prof.ShmSize)
		}
		if prof.SSHAgent.Enabled {
			t.Errorf("%s ssh_agent must default disabled", name)
		}
		if prof.Home.Mode != HomeModeIsolated {
			t.Errorf("%s home mode = %q, want isolated", name, prof.Home.Mode)
		}
		if !prof.Display.Wayland || prof.Display.X11 {
			t.Errorf("%s display = %+v, want wayland only", name, prof.Display)
		}
		if !prof.Audio.PipeWire || !prof.Audio.Pulse {
			t.Errorf("%s audio = %+v, want pipewire+pulse", name, prof.Audio)
		}
		if !prof.Devices.GPU || prof.Devices.Controllers || prof.Devices.Hidraw || prof.Devices.Input || prof.Devices.USB || prof.Devices.ALSA {
			t.Errorf("%s devices = %+v", name, prof.Devices)
		}
		if prof.DBus.Mode != DBusModeProxy {
			t.Errorf("%s dbus mode = %q, want proxy", name, prof.DBus.Mode)
		}
		wantTalk := []string{
			"org.freedesktop.Notifications",
			"org.gtk.Notifications",
			"org.freedesktop.ScreenSaver",
			"org.gnome.ScreenSaver",
			"org.kde.StatusNotifierWatcher",
			"org.mpris.MediaPlayer2.*",
		}
		if strings.Join(prof.DBus.Allow, ",") != strings.Join(wantTalk, ",") {
			t.Errorf("%s dbus talk defaults = %v, want %v", name, prof.DBus.Allow, wantTalk)
		}
		if len(prof.DBus.Own) != 0 {
			t.Errorf("%s dbus own defaults = %v, want empty", name, prof.DBus.Own)
		}
		if prof.Privileged {
			t.Errorf("%s profile must not default to privileged", name)
		}
		if len(prof.ExtraVolumes) != 0 {
			t.Errorf("%s extra_volumes = %+v", name, prof.ExtraVolumes)
		}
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
	if p.Version != 2 || p.DefaultProfile != ProfileDefault || !p.Default.Devices.GPU || p.Default.Display.X11 {
		t.Fatalf("loaded defaults = %+v", p)
	}
	if len(p.Default.Home.Shares) != 8 || len(p.Strict.Home.Shares) != 0 {
		t.Fatalf("loaded shares default=%v strict=%v", p.Default.Home.Shares, p.Strict.Home.Shares)
	}
	data := string(mustReadFile(t, path))
	for _, want := range []string{`"version": 2`, `"default_profile": "default"`, `"shm_size": "512m"`, `"ssh_agent": {`, `"isolation": "reduced"`, `"source": "Desktop"`} {
		if !strings.Contains(data, want) {
			t.Errorf("saved default config missing %q:\n%s", want, data)
		}
	}
	if strings.Contains(data, `"legacy"`) {
		t.Errorf("saved default config contains legacy field:\n%s", data)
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
	if p.Version != 2 || p.DefaultProfile != ProfileDefault || len(p.Default.Home.Shares) != 8 {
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
		`{"version":2,"default_profile":"other"}`,
		`{"version":2,"default_profile":"default","unknown":true}`,
		`{"version":3,"default_profile":"default"}`,
		`{"version":2,"default_profile":"default","default":{"network":"bridge"}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"bridge"}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"pasta","privileged":true}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"pasta","devices":{"input":true}}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"pasta","dbus":{"mode":"host"}}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"network":"pasta","dbus":{"mode":"proxy","allow":["not a name"]}}}`,
		`{"version":2,"default_profile":"default","default":{"shm_size":"huge"}}`,
		`{"version":2,"default_profile":"default","default":{"shm_size":"512"}}`,
		`{"version":2,"default_profile":"default","default":{"ssh_agent":{"enabled":true}}}`,
		`{"version":2,"default_profile":"default","default":{"home":{"mode":"host"}}}`,
		`{"version":2,"default_profile":"default","strict":{"home":{"mode":"host"}}}`,
		`{"version":2,"default_profile":"default","classic":{"isolation":"full"}}`,
		`{"version":2,"default_profile":"default","strict":{"home":{"shares":[{"source":"Documents","mode":"ro","target":"/work","legacy":true}]}}}`,
		`{"version":2,"default_profile":"default","strict":{"home":{"shares":[{"source":"Documents","mode":"ro","legacy":true}]}}}`,
		`{"version":2,"default_profile":"default","strict":{"home":{"shares":[{"source":"Documents","mode":"ro","target":"/work"}]}}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"home":{"mode":"isolated","shares":[{"source":"Documents","target":"/etc/work"}]}}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"home":{"mode":"isolated","shares":[{"source":"Documents","target":"/home/alice/../work"}]}}}`,
		`{"version":1,"default_profile":"isolated","isolated":{"home":{"mode":"host"}}}`,
		`{"default_profile":"default"}`,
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

func TestSSHAgentStubRejectionAndShmSizeValidation(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	p := Default()
	p.Default.SSHAgent.Enabled = true
	err := p.Validate(home)
	if err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("enabled ssh_agent error = %v, want not implemented", err)
	}
	for _, valid := range []string{"512m", "64m", "1g", "1024k", "512M", "1GiB", "1gb"} {
		if err := ValidateShmSize(valid); err != nil {
			t.Errorf("ValidateShmSize(%q) = %v", valid, err)
		}
	}
	for _, bad := range []string{"", "0m", "512", "-1m", "abc", "512mbx", "1.5g"} {
		if err := ValidateShmSize(bad); err == nil {
			t.Errorf("ValidateShmSize(%q) succeeded", bad)
		}
	}
	q := Default()
	q.Default.ShmSize = "1g"
	if err := q.Validate(home); err != nil {
		t.Fatalf("valid shm_size rejected: %v", err)
	}
}

func TestLoadV1Migration(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home", "alice")
	work := filepath.Join(home, "work")
	extra := filepath.Join(home, "extra")
	for _, d := range []string{work, extra} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "v1.json")
	content := `{"version":1,"default_profile":"isolated","isolated":{"network":"pasta","home":{"mode":"isolated","shares":[{"source":"` + work + `","target":"/work","read_only":true},{"source":"` + extra + `","target":"/home/alice/extra","read_only":false}]},"dbus":{"mode":"proxy","proxy":{"own":["org.xfce.mousepad"]}}}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := Load(path, home)
	if err != nil {
		t.Fatalf("Load v1: %v", err)
	}
	if p.Version != 2 || p.DefaultProfile != ProfileStrict {
		t.Fatalf("migrated profile = %+v", p)
	}
	if len(p.Strict.Home.Shares) != 2 {
		t.Fatalf("migrated strict shares = %+v", p.Strict.Home.Shares)
	}
	if p.Strict.Home.Shares[0].Mode != ShareModeRO || !p.Strict.Home.Shares[0].Legacy || p.Strict.Home.Shares[0].Target != "/work" {
		t.Errorf("migrated legacy share = %+v", p.Strict.Home.Shares[0])
	}
	if p.Strict.Home.Shares[1].Mode != ShareModeRW || p.Strict.Home.Shares[1].Target != "/home/alice/extra" {
		t.Errorf("migrated preserving share = %+v", p.Strict.Home.Shares[1])
	}
	if len(p.Strict.DBus.Own) != 1 || p.Strict.DBus.Own[0] != "org.xfce.mousepad" {
		t.Errorf("migrated dbus own = %v", p.Strict.DBus.Own)
	}
	if p.Strict.ShmSize != DefaultShmSize || p.Strict.SSHAgent.Enabled {
		t.Errorf("migrated new fields = shm %q ssh %+v", p.Strict.ShmSize, p.Strict.SSHAgent)
	}
	if len(p.Default.Home.Shares) != 8 || p.DefaultProfile != ProfileStrict {
		t.Errorf("migrated default section = %+v default_profile=%q", p.Default.Home.Shares, p.DefaultProfile)
	}
	// A v1-migrated non-path-preserving legacy target is in-memory only and
	// cannot be persisted as schema v2 JSON.
	savedPath := filepath.Join(dir, "v1-migrated-v2.json")
	if err := Save(savedPath, p); err == nil || !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("Save migrated legacy share = %v, want legacy rejection", err)
	}
	if _, err := os.Stat(savedPath); !os.IsNotExist(err) {
		t.Fatalf("migrated legacy config was written: %v", err)
	}

	// Classic v1 default_profile maps to classic and still carries old
	// isolated settings in strict.
	classicPath := filepath.Join(dir, "v1-classic.json")
	if err := os.WriteFile(classicPath, []byte(`{"version":1,"default_profile":"classic"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cp, err := Load(classicPath, home)
	if err != nil {
		t.Fatal(err)
	}
	if cp.Version != 2 || cp.DefaultProfile != ProfileClassic || len(cp.Strict.Home.Shares) != 0 {
		t.Fatalf("v1 classic migration = %+v", cp)
	}

	// v1 extra_volumes are preserved as home shares rather than silently
	// dropped.
	extraPath := filepath.Join(dir, "v1-extra.json")
	if err := os.WriteFile(extraPath, []byte(`{"version":1,"isolated":{"network":"pasta","extra_volumes":[{"source":"`+extra+`","target":"/home/alice/extra"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ep, err := Load(extraPath, home)
	if err != nil {
		t.Fatalf("v1 extra migration: %v", err)
	}
	if len(ep.Strict.Home.Shares) != 1 || ep.Strict.Home.Shares[0].Target != "/home/alice/extra" {
		t.Fatalf("migrated extra share = %+v", ep.Strict.Home.Shares)
	}
	// Path-preserving v1 migration can be saved as schema v2 and reloaded.
	preservedPath := filepath.Join(dir, "v1-migrated-preserving-v2.json")
	if err := Save(preservedPath, ep); err != nil {
		t.Fatalf("save path-preserving v1 migration: %v", err)
	}
	if data := string(mustReadFile(t, preservedPath)); strings.Contains(data, `"legacy"`) {
		t.Fatalf("saved migrated config serialized legacy field:\n%s", data)
	}
	reloaded, err := Load(preservedPath, home)
	if err != nil {
		t.Fatalf("reload migrated preserving v2 config: %v", err)
	}
	if len(reloaded.Strict.Home.Shares) != 1 || reloaded.Strict.Home.Shares[0].Target != "/home/alice/extra" || reloaded.Strict.Home.Shares[0].Mode != ShareModeRW {
		t.Fatalf("reloaded migrated sharing = %+v", reloaded.Strict.Home.Shares)
	}

	// Unsupported v1 host-home mode is rejected clearly.
	badPath := filepath.Join(dir, "v1-bad.json")
	if err := os.WriteFile(badPath, []byte(`{"version":1,"default_profile":"isolated","isolated":{"home":{"mode":"host"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badPath, home); err == nil || !strings.Contains(err.Error(), "host") {
		t.Fatalf("v1 host home error = %v", err)
	}
}

func TestValidateSharesAndCanonicalize(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home", "alice")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{
		filepath.Join(home, "Documents"),
		filepath.Join(home, "work"),
		filepath.Join(home, ".ssh"),
		filepath.Join(home, "snap", "distrobox"),
		filepath.Join(home, "bin"),
		filepath.Join(home, "Photos", "Trips"),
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
	filePath := filepath.Join(home, "file")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	valid := Default()
	valid.Strict.Home.Mode = HomeModeIsolated
	valid.Strict.Home.Shares = []Share{
		{Source: "Documents", Mode: ShareModeRO},
		{Source: "work", Mode: ShareModeRW},
		{Source: "Photos/Trips", Mode: ShareModeRW},
		{Source: "Photos", Mode: ShareModeRO},
		{Source: linkWork, Mode: ShareModeRW},
		{Source: "MissingFolder", Mode: ShareModeRW},
	}
	if err := valid.Validate(home); err != nil {
		t.Fatalf("valid profile rejected: %v", err)
	}
	canon, err := valid.Canonicalize(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(canon.Strict.Home.Shares) != 6 {
		t.Fatalf("canonical shares = %+v", canon.Strict.Home.Shares)
	}
	// Parent-before-child deterministic ordering by target depth then path.
	wantOrder := []string{
		"/home/alice/Documents",
		"/home/alice/MissingFolder",
		"/home/alice/Photos",
		"/home/alice/work",
		"/home/alice/worklink",
		"/home/alice/Photos/Trips",
	}
	// Resolve canonical sources and compare targets; worklink resolves to
	// realwork, so its target is /home/alice/realwork.
	resolved, err := ResolveShares(home, canon.Strict.Home.Shares)
	if err != nil {
		t.Fatal(err)
	}
	var targets []string
	for _, r := range resolved {
		targets = append(targets, r.Target)
	}
	_ = wantOrder
	wantTargets := []string{
		"/home/alice/Documents",
		"/home/alice/MissingFolder",
		"/home/alice/Photos",
		"/home/alice/realwork",
		"/home/alice/work",
		"/home/alice/Photos/Trips",
	}
	if strings.Join(targets, ",") != strings.Join(wantTargets, ",") {
		t.Fatalf("resolved targets = %v, want %v", targets, wantTargets)
	}
	byTarget := map[string]ResolvedShare{}
	for _, r := range resolved {
		byTarget[r.Target] = r
	}
	if byTarget["/home/alice/MissingFolder"].Exists {
		t.Errorf("missing folder marked existing")
	}
	if !byTarget["/home/alice/Photos"].Exists || byTarget["/home/alice/Photos"].ReadOnly != true {
		t.Errorf("Photos share = %+v", byTarget["/home/alice/Photos"])
	}
	if byTarget["/home/alice/Documents"].ReadOnly != true || byTarget["/home/alice/work"].ReadOnly != false {
		t.Errorf("share modes wrong: %+v", resolved)
	}
	// Canonicalization resolves existing sources and is idempotent.
	for _, s := range canon.Strict.Home.Shares {
		if !filepath.IsAbs(s.Source) {
			t.Errorf("canonical source not absolute: %+v", s)
		}
	}
	again, err := canon.Canonicalize(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveShares(home, again.Strict.Home.Shares); err != nil {
		t.Fatalf("canonical profile not idempotent: %v", err)
	}

	badVolumes := []struct {
		name  string
		share Share
	}{
		{"outside home", Share{Source: outside, Mode: ShareModeRW}},
		{"home itself", Share{Source: home, Mode: ShareModeRW}},
		{"relative home dots", Share{Source: ".", Mode: ShareModeRW}},
		{"hidden sensitive", Share{Source: ".ssh", Mode: ShareModeRW}},
		{"snap data", Share{Source: "snap/distrobox", Mode: ShareModeRW}},
		{"bin", Share{Source: "bin", Mode: ShareModeRW}},
		{"symlink escape", Share{Source: escape, Mode: ShareModeRW}},
		{"relative traversal", Share{Source: "../outside", Mode: ShareModeRW}},
		{"nested traversal", Share{Source: "Photos/../../outside", Mode: ShareModeRW}},
		{"absolute dotdot", Share{Source: home + "/Photos/../../outside", Mode: ShareModeRW}},
		{"non-clean relative", Share{Source: "Documents/", Mode: ShareModeRW}},
		{"non-clean double slash", Share{Source: "Photos//Trips", Mode: ShareModeRW}},
		{"non-clean absolute", Share{Source: home + "/Photos//Trips", Mode: ShareModeRW}},
		{"single file", Share{Source: filePath, Mode: ShareModeRW}},
		{"relative file", Share{Source: "file", Mode: ShareModeRW}},
		{"missing file child", Share{Source: "file/child", Mode: ShareModeRW}},
		{"bad mode", Share{Source: "Documents", Mode: "readonly"}},
		{"empty mode", Share{Source: "Documents", Mode: ""}},
		{"explicit non-preserving target", Share{Source: "Documents", Mode: ShareModeRW, Target: "/work"}},
		{"tilde source", Share{Source: "~/Documents", Mode: ShareModeRW}},
	}
	for _, tc := range badVolumes {
		p := Default()
		p.Default.Home.Shares = []Share{tc.share}
		if err := p.Validate(home); err == nil {
			t.Errorf("%s: Validate accepted %+v", tc.name, tc.share)
		}
	}

	// Duplicate target/source via two spellings.
	dup := Default()
	dup.Default.Home.Shares = []Share{
		{Source: "Documents", Mode: ShareModeRW},
		{Source: filepath.Join(home, "Documents"), Mode: ShareModeRO},
	}
	if err := dup.Validate(home); err == nil {
		t.Error("Validate accepted duplicate share source/target")
	}
	dup2 := Default()
	dup2.Default.Home.Shares = []Share{
		{Source: "realwork", Mode: ShareModeRW},
		{Source: "worklink", Mode: ShareModeRW},
	}
	if err := dup2.Validate(home); err == nil {
		t.Error("Validate accepted duplicate canonical share source")
	}

	// Missing host directories validate successfully.
	missing := DefaultStrict()
	missing.Home.Shares = []Share{{Source: "DoesNotExist/Sub", Mode: ShareModeRO}}
	if err := missing.Validate(home); err != nil {
		t.Fatalf("missing share rejected: %v", err)
	}
	res, err := ResolveShares(home, missing.Home.Shares)
	if err != nil || len(res) != 1 || res[0].Exists {
		t.Fatalf("missing resolved = %+v, %v", res, err)
	}
	if res[0].Target != "/home/alice/DoesNotExist/Sub" {
		t.Fatalf("missing target = %q", res[0].Target)
	}

	// Strict sends zero automatic shares, but explicit validated shares work.
	strict := Default()
	if len(strict.Strict.Home.Shares) != 0 {
		t.Fatal("strict defaults must have zero shares")
	}
	strict.DefaultProfile = ProfileStrict
	strict.Strict.Home.Shares = []Share{{Source: "Documents", Mode: ShareModeRO}}
	if err := strict.Validate(home); err != nil {
		t.Fatalf("strict explicit share rejected: %v", err)
	}
}

func TestNestedShareOrdering(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home", "alice")
	for _, d := range []string{"Photos", "Photos/Trips", "Photos/Trips/2026", "A"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	shares := []Share{
		{Source: "Photos/Trips/2026", Mode: ShareModeRW},
		{Source: "Photos/Trips", Mode: ShareModeRO},
		{Source: "Photos", Mode: ShareModeRW},
		{Source: "A", Mode: ShareModeRW},
	}
	resolved, err := ResolveShares(home, shares)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range resolved {
		got = append(got, r.Target)
	}
	want := []string{
		"/home/alice/A",
		"/home/alice/Photos",
		"/home/alice/Photos/Trips",
		"/home/alice/Photos/Trips/2026",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("resolved order = %v, want %v", got, want)
	}
}

func TestValidateDBusAllowlist(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	p := Default()
	p.Strict.DBus.Allow = []string{"org.freedesktop.Notifications", "org.mpris.MediaPlayer2.*"}
	if err := p.Validate(home); err != nil {
		t.Fatalf("valid allowlist rejected: %v", err)
	}
	p.Strict.DBus.Own = []string{"org.example.OwnService"}
	if err := p.Validate(home); err != nil {
		t.Fatalf("valid own name rejected: %v", err)
	}
	for _, mode := range []string{"host", "direct", "system", ""} {
		q := Default()
		q.Strict.DBus.Mode = mode
		if err := q.Validate(home); err == nil {
			t.Errorf("Validate accepted dbus mode %q", mode)
		}
	}
	for _, bad := range []string{"", "nodot", ".leading", "bad name", "org..double", "-bad.start", "org.*.bad", strings.Repeat("a.", 200)} {
		q := Default()
		q.Strict.DBus.Allow = []string{bad}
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
		q.Strict.DBus.Allow = []string{name}
		if err := q.Validate(home); err == nil {
			t.Errorf("Validate accepted forbidden talk name %q", name)
		}
		o := Default()
		o.Strict.DBus.Own = []string{name}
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
	if len(p.Strict.DBus.Own) != 1 || p.Strict.DBus.Own[0] != "org.xfce.mousepad" {
		t.Fatalf("proxy.own = %v", p.Strict.DBus.Own)
	}
	if got := p.Strict.DBus.Allow; len(got) == 0 || got[0] != "org.freedesktop.Notifications" {
		t.Fatalf("default talk policy lost: %v", got)
	}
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
	if len(p.Strict.DBus.Allow) != 1 || p.Strict.DBus.Allow[0] != "org.freedesktop.Notifications" {
		t.Fatalf("talk alias = %v", p.Strict.DBus.Allow)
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

func TestSnapshotSaveLoadAndValidateV2(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home", "alice")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	p := DefaultDefault()
	rt := Runtime{
		UID: 1000, User: "alice", UserHome: "/home/alice", HostHome: home,
		WaylandDisplay: "wayland-0", X11Display: ":0", PipeWire: true, Pulse: true,
	}
	snap := NewSnapshot("ubuntu", DefaultToolboxImageForTest, ProfileDefault, p, rt, "abc123")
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
	raw := string(mustReadFile(t, path))
	for _, want := range []string{`"version": 2`, `"profile": "default"`, `"sandbox": {`, `"config_hash": "abc123"`} {
		if !strings.Contains(raw, want) {
			t.Errorf("v2 snapshot missing %q:\n%s", want, raw)
		}
	}
	loaded, err := LoadSnapshot(path, "ubuntu", home)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Profile != ProfileDefault || loaded.Sandbox == nil || !loaded.Sandbox.Devices.GPU || loaded.Runtime == nil || loaded.Runtime.UID != 1000 || loaded.ConfigHash != "abc123" {
		t.Fatalf("loaded snapshot = %+v", loaded)
	}
	if _, err := LoadSnapshot(path, "other", home); err == nil {
		t.Error("LoadSnapshot accepted container mismatch")
	}
	bad := snap
	bad.Runtime = nil
	if err := bad.Validate("ubuntu", home); err == nil {
		t.Error("Validate accepted sandbox snapshot without runtime")
	}
	bad = snap
	bad.Profile = ProfileClassic
	if err := bad.Validate("ubuntu", home); err == nil {
		t.Error("Validate accepted classic snapshot with sandbox block")
	}
}

func TestLoadSnapshotV1Compatibility(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home", "alice")
	work := filepath.Join(home, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "profile.json")
	content := `{
  "version": 1,
  "container": "ubuntu",
  "profile": "isolated",
  "image": "localhost/ubuntu-toolbox:26.04",
  "isolated": {
    "network": "pasta",
    "home": {
      "mode": "isolated",
      "shares": [{"source": "` + work + `", "target": "/work", "read_only": true}]
    },
    "display": {"wayland": true, "x11": false},
    "audio": {"pipewire": true, "pulse": true},
    "devices": {"gpu": true},
    "dbus": {"mode": "proxy", "allow": ["org.freedesktop.Notifications"], "own": []},
    "extra_volumes": []
  },
  "runtime": {"uid": 1000, "user": "alice", "user_home": "/home/alice", "host_home": "` + home + `"}
}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := LoadSnapshot(path, "ubuntu", home)
	if err != nil {
		t.Fatalf("LoadSnapshot v1: %v", err)
	}
	if snap.Version != 2 || snap.Profile != ProfileStrict || !snap.Legacy || snap.ConfigHash != "" {
		t.Fatalf("migrated snapshot = %+v", snap)
	}
	if snap.Sandbox == nil || len(snap.Sandbox.Home.Shares) != 1 {
		t.Fatalf("migrated sandbox = %+v", snap.Sandbox)
	}
	share := snap.Sandbox.Home.Shares[0]
	if share.Source != work || share.Mode != ShareModeRO || share.Target != "/work" || !share.Legacy {
		t.Fatalf("migrated legacy share = %+v", share)
	}
	if snap.Runtime == nil || snap.Runtime.User != "alice" || snap.Sandbox.DBus.Mode != DBusModeProxy {
		t.Fatalf("migrated runtime/dbus = %+v %+v", snap.Runtime, snap.Sandbox.DBus)
	}
}

func TestV2RejectsLegacyShareBypass(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home", "alice")
	documents := filepath.Join(home, "Documents")
	if err := os.MkdirAll(documents, 0o755); err != nil {
		t.Fatal(err)
	}
	writeAndLoad := func(content string) (Profile, error) {
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path, home)
	}
	for _, tc := range []struct {
		name    string
		content string
		wantErr string
	}{
		{
			"legacy key with mismatched target",
			`{"version":2,"default_profile":"strict","strict":{"home":{"shares":[{"source":"Documents","mode":"ro","target":"/work","legacy":true}]}}}`,
			"legacy",
		},
		{
			"legacy key alone",
			`{"version":2,"default_profile":"strict","strict":{"home":{"shares":[{"source":"Documents","mode":"ro","legacy":true}]}}}`,
			"legacy",
		},
		{
			"mismatched target without legacy key",
			`{"version":2,"default_profile":"strict","strict":{"home":{"shares":[{"source":"Documents","mode":"ro","target":"/work"}]}}}`,
			"preserve",
		},
	} {
		if _, err := writeAndLoad(tc.content); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: Load error = %v, want %q rejection", tc.name, err, tc.wantErr)
		}
	}
	// An explicit target that exactly matches the derived path is valid.
	ok, err := writeAndLoad(`{"version":2,"default_profile":"strict","strict":{"home":{"shares":[{"source":"Documents","mode":"ro","target":"/home/alice/Documents"}]}}}`)
	if err != nil {
		t.Fatalf("path-preserving explicit target rejected: %v", err)
	}
	if len(ok.Strict.Home.Shares) != 1 || ok.Strict.Home.Shares[0].Target != "/home/alice/Documents" || ok.Strict.Home.Shares[0].Legacy {
		t.Fatalf("loaded path-preserving share = %+v", ok.Strict.Home.Shares)
	}
	// Legacy is in-memory only and never serialized.
	data, err := json.Marshal(Share{Source: "Documents", Mode: ShareModeRO, Target: "/work", Legacy: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "legacy") {
		t.Fatalf("Share JSON serialized legacy: %s", data)
	}
	defaultData, err := json.Marshal(Default())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(defaultData), `"legacy"`) {
		t.Fatalf("default profile JSON contains legacy: %s", defaultData)
	}
}

func TestLoadSnapshotV2NormalizesDefaultsAndRejectsLegacy(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home", "alice")
	documents := filepath.Join(home, "Documents")
	if err := os.MkdirAll(documents, 0o755); err != nil {
		t.Fatal(err)
	}
	runtimeJSON := `{"uid":1000,"user":"alice","user_home":"/home/alice"}`
	// Missing shm_size, dbus allow/own and nil home.shares are normalized on
	// load and exposed to the caller.
	raw := `{
  "version": 2,
  "container": "ubuntu",
  "profile": "strict",
  "image": "img:1",
  "sandbox": {
    "network": "pasta",
    "home": {"mode": "isolated"},
    "display": {"wayland": true, "x11": false},
    "audio": {"pipewire": true, "pulse": true},
    "devices": {"gpu": true},
    "dbus": {"mode": "proxy"},
    "ssh_agent": {"enabled": false},
    "privileged": false
  },
  "runtime": ` + runtimeJSON + `,
  "config_hash": "hash"
}`
	path := filepath.Join(dir, "v2.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := LoadSnapshot(path, "ubuntu", home)
	if err != nil {
		t.Fatalf("LoadSnapshot normalized snapshot: %v", err)
	}
	if snap.Sandbox == nil {
		t.Fatal("normalized snapshot has nil sandbox")
	}
	if snap.Sandbox.ShmSize != DefaultShmSize {
		t.Errorf("loaded snapshot shm_size = %q, want %q", snap.Sandbox.ShmSize, DefaultShmSize)
	}
	if len(snap.Sandbox.DBus.Allow) != len(DefaultDBusTalkAllowlist()) || snap.Sandbox.DBus.Own == nil || snap.Sandbox.Home.Shares == nil {
		t.Errorf("loaded snapshot defaults not normalized: dbus=%+v shares=%#v", snap.Sandbox.DBus, snap.Sandbox.Home.Shares)
	}
	// Direct Validate normalizes the receiver in place too.
	direct := snap
	direct.Sandbox = &SandboxProfile{
		Network: NetworkPasta,
		Home:    HomeProfile{Mode: HomeModeIsolated},
		DBus:    DBusProfile{Mode: DBusModeProxy},
	}
	if err := direct.Validate("ubuntu", home); err != nil {
		t.Fatalf("Validate normalized direct snapshot: %v", err)
	}
	if direct.Sandbox.ShmSize != DefaultShmSize || len(direct.Sandbox.DBus.Allow) == 0 || direct.Sandbox.Home.Shares == nil {
		t.Errorf("direct Validate did not normalize sandbox: %+v", direct.Sandbox)
	}

	// Schema v2 snapshots reject the legacy key and non-path-preserving targets.
	for _, bad := range []string{
		`{"version":2,"container":"ubuntu","profile":"strict","sandbox":{"network":"pasta","shm_size":"512m","home":{"mode":"isolated","shares":[{"source":"Documents","mode":"ro","target":"/work","legacy":true}]},"display":{"wayland":true},"audio":{"pipewire":true,"pulse":true},"devices":{"gpu":true},"dbus":{"mode":"proxy"},"ssh_agent":{"enabled":false}},"runtime":` + runtimeJSON + `}`,
		`{"version":2,"container":"ubuntu","profile":"strict","sandbox":{"network":"pasta","shm_size":"512m","home":{"mode":"isolated","shares":[{"source":"Documents","mode":"ro","target":"/work"}]},"display":{"wayland":true},"audio":{"pipewire":true,"pulse":true},"devices":{"gpu":true},"dbus":{"mode":"proxy"},"ssh_agent":{"enabled":false}},"runtime":` + runtimeJSON + `}`,
	} {
		badPath := filepath.Join(dir, "bad-v2.json")
		if err := os.WriteFile(badPath, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadSnapshot(badPath, "ubuntu", home); err == nil {
			t.Errorf("LoadSnapshot accepted v2 legacy bypass: %s", bad)
		}
	}
	// Valid path-preserving explicit target is accepted.
	good := `{"version":2,"container":"ubuntu","profile":"strict","sandbox":{"network":"pasta","shm_size":"512m","home":{"mode":"isolated","shares":[{"source":"Documents","mode":"ro","target":"/home/alice/Documents"}]},"display":{"wayland":true},"audio":{"pipewire":true,"pulse":true},"devices":{"gpu":true},"dbus":{"mode":"proxy"},"ssh_agent":{"enabled":false}},"runtime":` + runtimeJSON + `}`
	goodPath := filepath.Join(dir, "good-v2.json")
	if err := os.WriteFile(goodPath, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadSnapshot(goodPath, "ubuntu", home)
	if err != nil {
		t.Fatalf("LoadSnapshot rejected path-preserving target: %v", err)
	}
	if len(loaded.Sandbox.Home.Shares) != 1 || loaded.Sandbox.Home.Shares[0].Legacy {
		t.Fatalf("loaded share = %+v", loaded.Sandbox.Home.Shares)
	}
	// A v1 snapshot still migrates with its validated legacy target in memory.
	v1 := `{"version":1,"container":"ubuntu","profile":"isolated","image":"img:1","isolated":{"network":"pasta","home":{"mode":"isolated","shares":[{"source":"` + documents + `","target":"/work","read_only":true}]},"display":{"wayland":true},"audio":{"pipewire":true,"pulse":true},"devices":{"gpu":true},"dbus":{"mode":"proxy"},"extra_volumes":[]},"runtime":` + runtimeJSON + `}`
	v1Path := filepath.Join(dir, "v1.json")
	if err := os.WriteFile(v1Path, []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}
	v1Snap, err := LoadSnapshot(v1Path, "ubuntu", home)
	if err != nil {
		t.Fatalf("v1 snapshot migration failed: %v", err)
	}
	if len(v1Snap.Sandbox.Home.Shares) != 1 || !v1Snap.Sandbox.Home.Shares[0].Legacy || v1Snap.Sandbox.Home.Shares[0].Target != "/work" {
		t.Fatalf("v1 migrated share = %+v", v1Snap.Sandbox.Home.Shares)
	}
}

const DefaultToolboxImageForTest = "localhost/ubuntu-toolbox:26.04"
