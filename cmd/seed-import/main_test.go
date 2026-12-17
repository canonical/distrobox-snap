package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/canonical/distrobox-snap/internal/snapenv"
)

func writePasswd(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "passwd")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunFiltersNonDesktopUsersBeforeProvisionOrActivation(t *testing.T) {
	passwd := writePasswd(t,
		"root:x:0:0:root:/root:/bin/bash",
		"system:x:1:1:System:/usr/sbin:/usr/sbin/nologin",
		"gdm-greeter:x:60578:200:GDM Greeter:/home/gdm-greeter:/bin/bash",
		"gnome-initial-setup-2:x:60579:996:Initial Setup:/home/gnome-initial-setup-2:/bin/bash",
		"wizard:x:60580:996:Initial Setup:/run/gdm3/home/gnome-initial-setup:/bin/bash",
		"nologinuser:x:1001:1001:Nologin:/home/nologinuser:/usr/sbin/nologin",
		"alice:x:1000:1000:Alice:/home/alice:/bin/bash",
	)
	cases := []struct {
		name     string
		uid      int
		realHome string
	}{
		{"root", 0, "/root"},
		{"system uid", 1, "/usr/sbin"},
		{"missing extrausers account", 1002, "/home/other"},
		{"greeter", 60578, "/home/gdm-greeter"},
		{"wizard suffix", 60579, "/home/gnome-initial-setup-2"},
		{"wizard non-home", 60580, "/run/gdm3/home/gnome-initial-setup"},
		{"disabled shell", 1001, "/home/nologinuser"},
		{"runtime home mismatch", 1000, "/run/gdm3/home/gnome-initial-setup"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provisioned := false
			activated := false
			a := app{
				getenv: func(key string) string {
					switch key {
					case "SNAP":
						return "/snap/distrobox/x1"
					case "SNAP_REAL_HOME":
						return tc.realHome
					}
					return ""
				},
				getuid:     func() int { return tc.uid },
				executable: func() (string, error) { return "/snap/distrobox/x1/bin/seed-import", nil },
				provision: func(env snapenv.Env) (bool, error) {
					provisioned = true
					return false, nil
				},
				activationListener: func(func(string) string, int) (net.Listener, error) {
					activated = true
					return nil, errors.New("unexpected activation")
				},
			}
			if err := a.run([]string{"-account-file", passwd}); err != nil {
				t.Fatalf("run for filtered uid %d returned error %v, want clean exit 0", tc.uid, err)
			}
			if provisioned {
				t.Fatal("provisioning ran for non-desktop user")
			}
			if activated {
				t.Fatal("socket activation was used for non-desktop user")
			}
		})
	}
}

func TestRunRejectsMissingAccountDatabaseCleanly(t *testing.T) {
	provisioned := false
	activated := false
	a := app{
		getenv:     func(string) string { return "" },
		getuid:     func() int { return 1000 },
		executable: func() (string, error) { return "/snap/distrobox/x1/bin/seed-import", nil },
		provision: func(snapenv.Env) (bool, error) {
			provisioned = true
			return false, nil
		},
		activationListener: func(func(string) string, int) (net.Listener, error) {
			activated = true
			return nil, errors.New("unexpected activation")
		},
	}
	if err := a.run([]string{"-account-file", filepath.Join(t.TempDir(), "missing")}); err != nil {
		t.Fatalf("run = %v, want clean exit 0", err)
	}
	if provisioned || activated {
		t.Fatalf("side effects for missing account database: provisioned=%v activated=%v", provisioned, activated)
	}
}

func TestRunDesktopUserContinuesToProvisionAndActivate(t *testing.T) {
	passwd := writePasswd(t, "alice:x:1000:1000:Alice:/home/alice:/bin/bash")
	provisioned := false
	activated := false
	sentinel := errors.New("activation stub")
	a := app{
		getenv: func(key string) string {
			switch key {
			case "SNAP":
				return "/snap/distrobox/x1"
			case "SNAP_REAL_HOME":
				return "/home/alice"
			}
			return ""
		},
		getuid:     func() int { return 1000 },
		executable: func() (string, error) { return "/snap/distrobox/x1/bin/seed-import", nil },
		provision: func(env snapenv.Env) (bool, error) {
			provisioned = true
			if env.App != "seed-import" {
				t.Fatalf("provision app = %q, want seed-import", env.App)
			}
			return false, nil
		},
		activationListener: func(func(string) string, int) (net.Listener, error) {
			activated = true
			return nil, sentinel
		},
	}
	err := a.run([]string{"-account-file", passwd})
	if !errors.Is(err, sentinel) {
		t.Fatalf("run error = %v, want activation stub", err)
	}
	if !provisioned {
		t.Fatal("desktop user did not reach provisioning")
	}
	if !activated {
		t.Fatal("desktop user did not reach socket activation")
	}
}

func TestParseArgsRejectsPositionalAndEmptyAccountFile(t *testing.T) {
	if _, err := parseArgs([]string{"extra"}); err == nil {
		t.Fatal("parseArgs accepted positional argument")
	}
	if _, err := parseArgs([]string{"-account-file", ""}); err == nil {
		t.Fatal("parseArgs accepted empty account file")
	}
	path, err := parseArgs([]string{"-account-file", "/tmp/accounts"})
	if err != nil || path != "/tmp/accounts" {
		t.Fatalf("parseArgs = (%q, %v), want /tmp/accounts", path, err)
	}
}
