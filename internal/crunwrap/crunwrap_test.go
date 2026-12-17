package crunwrap

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/canonical/distrobox-snap/internal/snapenv"
)

func TestResolveTarget(t *testing.T) {
	cases := []struct {
		argv0      string
		instance   string
		root       string
		app        string
		profile    string
		shouldFail bool
	}{
		{
			argv0: "/snap/distrobox/x1/bin/crun-wrapper-distrobox", instance: "distrobox",
			root: "/snap/distrobox/x1", app: "distrobox", profile: "snap.distrobox.distrobox//container",
		},
		{
			argv0: "/snap/distrobox/1234/bin/crun-wrapper-distrobox", instance: "distrobox",
			root: "/snap/distrobox/1234", app: "distrobox", profile: "snap.distrobox.distrobox//container",
		},
		{
			argv0: "/snap/distrobox_test/x1/bin/crun-wrapper-distrobox", instance: "distrobox_test",
			root: "/snap/distrobox_test/x1", app: "distrobox", profile: "snap.distrobox_test.distrobox//container",
		},
		{
			argv0: "/snap/distrobox/x1/bin/crun-wrapper-toolboxd", instance: "distrobox",
			root: "/snap/distrobox/x1", app: "toolboxd", profile: "snap.distrobox.toolboxd//container",
		},
		{argv0: "crun-wrapper-distrobox", shouldFail: true},
		{argv0: "/snap/distrobox/x1/bin/crun-wrapper", shouldFail: true},
		{argv0: "/snap/distrobox/x1/bin/crun-wrapper-BAD", shouldFail: true},
		{argv0: "/snap/distrobox/x1/bin/other-distrobox", shouldFail: true},
		{argv0: "/snap/../x1/bin/crun-wrapper-distrobox", shouldFail: true},
	}
	for _, tc := range cases {
		got, err := ResolveTarget(tc.argv0)
		if tc.shouldFail {
			if err == nil {
				t.Fatalf("ResolveTarget(%q) succeeded: %+v", tc.argv0, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ResolveTarget(%q): %v", tc.argv0, err)
		}
		if got.Instance != tc.instance || got.SnapRoot != tc.root || got.App != tc.app || got.Profile != tc.profile {
			t.Fatalf("ResolveTarget(%q) = %+v", tc.argv0, got)
		}
	}
}

func TestParseBundle(t *testing.T) {
	cases := []struct {
		args   []string
		want   string
		wantOK bool
	}{
		{[]string{"--root", "/run/x", "--bundle", "/run/b", "start", "id"}, "/run/b", true},
		{[]string{"--bundle=/run/b", "create", "id"}, "/run/b", true},
		{[]string{"-b", "/tmp/b", "create"}, "/tmp/b", true},
		{[]string{"delete", "--force", "id"}, "", false},
		{[]string{"--bundle"}, "", false},
	}
	for _, tc := range cases {
		got, ok := ParseBundle(tc.args)
		if got != tc.want || ok != tc.wantOK {
			t.Fatalf("ParseBundle(%v) = %q,%v want %q,%v", tc.args, got, ok, tc.want, tc.wantOK)
		}
	}
}

func writeBundleConfig(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readConfig(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func profileOf(t *testing.T, path string) any {
	t.Helper()
	cfg := readConfig(t, path)
	proc, ok := cfg["process"].(map[string]any)
	if !ok {
		t.Fatalf("process missing: %s", readFile(t, path))
	}
	return proc["apparmorProfile"]
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInjectConfigMissingProfile(t *testing.T) {
	path := writeBundleConfig(t, `{
  "ociVersion": "1.2.1",
  "process": {"args": ["/bin/sh"], "env": ["A=B"], "rlimits": [{"hard": 9007199254740993, "soft": 1024}]},
  "linux": {"namespace": 1}
}`)
	changed, err := InjectConfig(path, "snap.distrobox.distrobox//container")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected change")
	}
	if got := profileOf(t, path); got != "snap.distrobox.distrobox//container" {
		t.Fatalf("profile = %v", got)
	}
	// Other fields and large integers must survive unchanged.
	raw := readFile(t, path)
	if !strings.Contains(raw, "9007199254740993") {
		t.Fatalf("large integer not preserved: %s", raw)
	}
	cfg := readConfig(t, path)
	if cfg["ociVersion"] != "1.2.1" {
		t.Fatalf("top-level fields lost: %+v", cfg)
	}
	proc := cfg["process"].(map[string]any)
	if _, ok := proc["env"]; !ok {
		t.Fatalf("process fields lost: %+v", proc)
	}
	// Second injection is a no-op.
	changed, err = InjectConfig(path, "snap.distrobox.distrobox//container")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("expected no change when profile already set")
	}
}

func TestInjectConfigReplacesUnconfined(t *testing.T) {
	for _, existing := range []string{"unconfined", "docker-default", "container-default", ""} {
		path := writeBundleConfig(t, `{"process":{"apparmorProfile":"`+existing+`"}}`)
		changed, err := InjectConfig(path, "snap.distrobox.distrobox//container")
		if err != nil {
			t.Fatal(err)
		}
		if !changed {
			t.Fatalf("expected %q to be replaced", existing)
		}
		if got := profileOf(t, path); got != "snap.distrobox.distrobox//container" {
			t.Fatalf("profile = %v", got)
		}
	}
}

func TestInjectConfigReplacesStaleProfile(t *testing.T) {
	path := writeBundleConfig(t, `{"process":{"apparmorProfile":"snap.distrobox.toolboxd//container"}}`)
	changed, err := InjectConfig(path, "snap.distrobox.distrobox//container")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("stale profile should be replaced")
	}
	if got := profileOf(t, path); got != "snap.distrobox.distrobox//container" {
		t.Fatalf("profile = %v", got)
	}
}

func TestPrepareConfigOnlyWithBundle(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"process":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := PrepareConfig([]string{"delete", "--force", "id"}, "snap.distrobox.distrobox//container")
	if err != nil || changed {
		t.Fatalf("without --bundle changed=%v err=%v", changed, err)
	}
	if got := profileOf(t, cfgPath); got != nil {
		t.Fatalf("config unexpectedly modified: %v", got)
	}
	changed, err = PrepareConfig([]string{"create", "--bundle", dir, "id"}, "snap.distrobox.distrobox//container")
	if err != nil || !changed {
		t.Fatalf("with --bundle changed=%v err=%v", changed, err)
	}
	if got := profileOf(t, cfgPath); got != "snap.distrobox.distrobox//container" {
		t.Fatalf("profile = %v", got)
	}
}

func mapOf(env []string) map[string]string {
	m := map[string]string{}
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestBuildEnvSetsLibraryPath(t *testing.T) {
	root := t.TempDir()
	m := mapOf(BuildEnv([]string{"XDG_RUNTIME_DIR=/run/user/1000", "LD_PRELOAD=/bad"}, root))
	want := snapenv.SnapshotLibraryPath(root)
	if m["LD_LIBRARY_PATH"] != want {
		t.Fatalf("LD_LIBRARY_PATH = %q, want %q", m["LD_LIBRARY_PATH"], want)
	}
	if triplet := snapenv.LibraryTriplet(); triplet != "" {
		wantFirst := filepath.Join(root, "usr", "lib", triplet)
		if !strings.HasPrefix(m["LD_LIBRARY_PATH"], wantFirst+":") {
			t.Fatalf("LD_LIBRARY_PATH %q does not start with patched multiarch dir %q", m["LD_LIBRARY_PATH"], wantFirst)
		}
	}
	if _, ok := m["LD_PRELOAD"]; ok {
		t.Fatal("LD_PRELOAD not scrubbed")
	}
	if m["XDG_RUNTIME_DIR"] != "/run/user/1000" {
		t.Fatalf("XDG_RUNTIME_DIR lost: %+v", m)
	}
}
