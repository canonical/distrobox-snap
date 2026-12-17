package socketpath_test

import (
	"testing"

	"github.com/canonical/distrobox-snap/internal/socketpath"
)

func TestSlotInstanceFromExecutable(t *testing.T) {
	valid := []struct {
		path string
		slot string
	}{
		{"/snap/distrobox/42/bin/toolbox-shell", "distrobox"},
		{"/snap/distrobox/current/bin/toolbox-shell", "distrobox"},
		{"/snap/distrobox/x1/bin/toolbox-shell", "distrobox"},
		{"/snap/distrobox_foo/42/bin/toolbox-shell", "distrobox_foo"},
		{"/snap/distrobox_foo/current/bin/toolbox-shell", "distrobox_foo"},
		{"/snap/distrobox_foo/123/bin/toolbox-shell", "distrobox_foo"},
		{"/snap/my-snap/7/bin/toolbox-shell", "my-snap"},
		{"/snap/my-snap_foo-bar/7/bin/toolbox-shell", "my-snap_foo-bar"},
		{"/snap/distrobox//42/bin/toolbox-shell", "distrobox"},
	}
	for _, tc := range valid {
		got, ok := socketpath.SlotInstanceFromExecutable(tc.path)
		if !ok || got != tc.slot {
			t.Errorf("SlotInstanceFromExecutable(%q) = (%q, %v), want (%q, true)", tc.path, got, ok, tc.slot)
		}
	}

	invalid := []string{
		"",
		"toolbox-shell",
		"snap/distrobox/42/bin/toolbox-shell",
		"/usr/bin/toolbox-shell",
		"/snap/bin/toolbox-shell",
		"/snap/distrobox/bin/toolbox-shell",
		"/snap/distrobox/42/usr/bin/toolbox-shell",
		"/snap/distrobox/42/bin/toolbox-shell/extra",
		"/snap/distrobox/42/bin/other",
		"/snap/distrobox/latest/bin/toolbox-shell",
		"/snap/distrobox/-1/bin/toolbox-shell",
		"/snap/Distrobox/42/bin/toolbox-shell",
		"/snap/distrobox_/42/bin/toolbox-shell",
		"/snap/_foo/42/bin/toolbox-shell",
		"/snap/distrobox_a_b/42/bin/toolbox-shell",
		"/snap/-bad/42/bin/toolbox-shell",
		"/snap/bad-/42/bin/toolbox-shell",
		"/snap/../distrobox/42/bin/toolbox-shell",
		"/snap/distrobox/./42/bin/toolbox-shell",
		"/snap/distrobox/42/../42/bin/toolbox-shell",
		"/snap/current/42/bin/toolbox-shell",
	}
	for _, p := range invalid {
		if got, ok := socketpath.SlotInstanceFromExecutable(p); ok {
			t.Errorf("SlotInstanceFromExecutable(%q) = %q, true; want rejected", p, got)
		}
	}
}

func TestSnapSocketPath(t *testing.T) {
	got, ok := socketpath.SnapSocketPath("distrobox_foo", 1000)
	want := "/run/user/1000/snap.distrobox_foo/toolbox.sock"
	if !ok || got != want {
		t.Fatalf("SnapSocketPath = (%q, %v), want (%q, true)", got, ok, want)
	}
	for _, tc := range []struct {
		slot string
		uid  int
	}{
		{"", 1000},
		{"Bad", 1000},
		{"distrobox", -1},
	} {
		if got, ok := socketpath.SnapSocketPath(tc.slot, tc.uid); ok {
			t.Errorf("SnapSocketPath(%q, %d) = %q, true; want rejected", tc.slot, tc.uid, got)
		}
	}
}

func TestResolve(t *testing.T) {
	const uid = 1000
	const xdg = "/run/user/1000/snap.client"
	cases := []struct {
		name     string
		execPath string
		argv0    string
		xdg      string
		want     string
	}{
		{
			name:     "snap executable wins over argv and xdg",
			execPath: "/snap/distrobox/42/bin/toolbox-shell",
			argv0:    "/snap/other/1/bin/toolbox-shell",
			xdg:      xdg,
			want:     "/run/user/1000/snap.distrobox/toolbox.sock",
		},
		{
			name:     "snap current path",
			execPath: "/snap/distrobox/current/bin/toolbox-shell",
			argv0:    "toolbox-shell",
			xdg:      xdg,
			want:     "/run/user/1000/snap.distrobox/toolbox.sock",
		},
		{
			name:     "parallel instance",
			execPath: "/snap/distrobox_foo/current/bin/toolbox-shell",
			xdg:      xdg,
			want:     "/run/user/1000/snap.distrobox_foo/toolbox.sock",
		},
		{
			name:     "argv fallback when executable is not snap path",
			execPath: "/home/user/toolbox-shell",
			argv0:    "/snap/distrobox/42/bin/toolbox-shell",
			xdg:      xdg,
			want:     "/run/user/1000/snap.distrobox/toolbox.sock",
		},
		{
			name:     "non-snap falls back to xdg runtime dir",
			execPath: "/usr/local/bin/toolbox-shell",
			argv0:    "/usr/local/bin/toolbox-shell",
			xdg:      xdg,
			want:     "/run/user/1000/snap.client/toolbox.sock",
		},
		{
			name:     "nothing available",
			execPath: "/usr/local/bin/toolbox-shell",
			argv0:    "toolbox-shell",
			xdg:      "",
			want:     "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := socketpath.Resolve(tc.execPath, tc.argv0, tc.xdg, uid)
			if got != tc.want {
				t.Fatalf("Resolve = %q, want %q", got, tc.want)
			}
		})
	}
}
