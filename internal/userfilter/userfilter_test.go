package userfilter

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testPasswd(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "passwd")
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckAcceptsRealDesktopUser(t *testing.T) {
	file := testPasswd(t, "alice:x:1000:1000:Alice:/home/alice:/bin/bash")
	if err := Check(1000, file, "/home/alice"); err != nil {
		t.Fatalf("Check rejected real desktop user: %v", err)
	}
	if err := Check(1000, file, ""); err != nil {
		t.Fatalf("Check with unset runtime home: %v", err)
	}
}

func TestCheckRejectsUnwantedUsers(t *testing.T) {
	file := testPasswd(t,
		"root:x:0:0:root:/root:/bin/bash",
		"daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin",
		"gdm-greeter:x:60578:200:GDM Greeter:/home/gdm-greeter:/bin/bash",
		"gnome-initial-setup-2:x:60579:996:Initial Setup:/home/gnome-initial-setup-2:/bin/bash",
		"wizard:x:60580:996:Initial Setup:/run/gdm3/home/gnome-initial-setup:/bin/bash",
		"nologinuser:x:1001:1001:Nologin:/home/nologinuser:/usr/sbin/nologin",
		"otherhome:x:1002:1002:Other:/var/lib/otherhome:/bin/bash",
		"alice:x:1000:1000:Alice:/home/alice:/bin/bash",
	)
	cases := []struct {
		name     string
		uid      int
		realHome string
		want     string
	}{
		{"root", 0, "/root", "root"},
		{"missing root account still rejected", 0, "", "root"},
		{"system uid", 1, "/usr/sbin", "not a regular desktop user"},
		{"dynamic uid absent from extrausers", 60600, "/run/gdm3/home/gdm-greeter-3", "no extrausers account"},
		{"greeter name", 60578, "", "GDM greeter"},
		{"wizard name with suffix", 60579, "", "initial-setup"},
		{"wizard dynamic home", 60580, "/run/gdm3/home/gnome-initial-setup", "is not"},
		{"disabled shell", 1001, "/home/nologinuser", "disabled shell"},
		{"non-home home", 1002, "/var/lib/otherhome", "is not"},
		{"runtime home mismatch", 1000, "/run/gdm3/home/gnome-initial-setup", "does not match"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Check(tc.uid, file, tc.realHome)
			if err == nil {
				t.Fatal("Check accepted unwanted user")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestCheckRejectsMissingAccountFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	if err := Check(1000, path, "/home/alice"); err == nil {
		t.Fatal("Check accepted missing account database")
	}
	if err := Check(1000, "", "/home/alice"); err == nil {
		t.Fatal("Check accepted empty account database path")
	}
}

func TestLookupUIDIgnoresMalformedLines(t *testing.T) {
	file := testPasswd(t,
		"# comment",
		"short:line",
		"broken:x:notanumber:1000:Bad:/home/broken:/bin/bash",
		"alice:x:1000:1000:Alice:/home/alice:/bin/bash",
	)
	acct, ok, err := LookupUID(file, 1000)
	if err != nil || !ok {
		t.Fatalf("LookupUID = (%+v, %v, %v)", acct, ok, err)
	}
	if acct.Name != "alice" || acct.Home != "/home/alice" || acct.Shell != "/bin/bash" || acct.GID != 1000 {
		t.Fatalf("unexpected account: %+v", acct)
	}
	if _, ok, err := LookupUID(file, 4242); err != nil || ok {
		t.Fatalf("LookupUID absent = (%v, %v)", ok, err)
	}
}
