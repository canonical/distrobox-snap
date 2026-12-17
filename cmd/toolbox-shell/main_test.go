package main

import "testing"

func TestDefaultSocketPathFor(t *testing.T) {
	cases := []struct {
		name     string
		execPath string
		argv0    string
		xdg      string
		uid      int
		want     string
	}{
		{
			name:     "slot snap revision path",
			execPath: "/snap/distrobox/42/bin/toolbox-shell",
			argv0:    "/snap/distrobox/42/bin/toolbox-shell",
			xdg:      "/run/user/1000/snap.client",
			uid:      1000,
			want:     "/run/user/1000/snap.distrobox/toolbox.sock",
		},
		{
			name:     "slot snap current path",
			execPath: "/snap/distrobox/current/bin/toolbox-shell",
			xdg:      "/run/user/1000/snap.client",
			uid:      1000,
			want:     "/run/user/1000/snap.distrobox/toolbox.sock",
		},
		{
			name:     "parallel instance path",
			execPath: "/snap/distrobox_foo/current/bin/toolbox-shell",
			xdg:      "/run/user/1000/snap.client",
			uid:      1000,
			want:     "/run/user/1000/snap.distrobox_foo/toolbox.sock",
		},
		{
			name:     "non-snap fallback to xdg",
			execPath: "/usr/local/bin/toolbox-shell",
			argv0:    "toolbox-shell",
			xdg:      "/run/user/1000/runtime",
			uid:      1000,
			want:     "/run/user/1000/runtime/toolbox.sock",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := defaultSocketPathFor(tc.execPath, tc.argv0, tc.xdg, tc.uid); got != tc.want {
				t.Fatalf("defaultSocketPathFor = %q, want %q", got, tc.want)
			}
		})
	}
}
