// Package userfilter decides whether the current user manager belongs to a
// real desktop account. Snapd enables user-scope daemons globally, so the
// toolboxd service is invoked by root, the GDM greeter and the first-boot
// wizard user managers as well; only accounts in Ubuntu Core's extrausers
// database with a regular /home/<name> home directory may run the daemon.
package userfilter

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// DefaultAccountFile is Ubuntu Core's extrausers passwd database. Accounts
// created by first-boot provisioning and AccountsService live here, while
// GDM's dynamic greeter/wizard accounts are published only through systemd
// userdb and root/system accounts only through /etc/passwd.
const DefaultAccountFile = "/var/lib/extrausers/passwd"

var dynamicUserRe = regexp.MustCompile(`^(?:gdm-greeter|gnome-initial-setup)(?:-[0-9]+)?$`)

// Account is one parsed extrausers passwd entry.
type Account struct {
	Name  string
	UID   int
	GID   int
	Home  string
	Shell string
}

// LookupUID returns the extrausers account for uid, if present.
func LookupUID(path string, uid int) (Account, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return Account{}, false, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	// Passwd lines are short; keep a generous bound to avoid silently
	// skipping a valid entry on a scanner token limit.
	scanner.Buffer(make([]byte, 0, 4096), 64*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 7 {
			continue
		}
		entryUID, err := strconv.Atoi(fields[2])
		if err != nil || entryUID != uid {
			continue
		}
		entryGID, _ := strconv.Atoi(fields[3])
		return Account{
			Name:  fields[0],
			UID:   entryUID,
			GID:   entryGID,
			Home:  fields[5],
			Shell: fields[6],
		}, true, nil
	}
	if err := scanner.Err(); err != nil {
		return Account{}, false, err
	}
	return Account{}, false, nil
}

func disabledShell(shell string) bool {
	base := filepath.Base(strings.TrimSpace(shell))
	switch base {
	case "", ".", "/", "nologin", "false", "sync", "shutdown", "halt":
		return true
	}
	return false
}

// Check validates that uid is a real desktop user account. accountFile is
// the extrausers passwd database; realHome, when non-empty, is the
// snap-confined runtime's SNAP_REAL_HOME and must agree with the passwd home.
func Check(uid int, accountFile, realHome string) error {
	if uid == 0 {
		return errors.New("uid 0 (root) is not a desktop user")
	}
	if uid < 1000 || uid == 65534 {
		return fmt.Errorf("uid %d is not a regular desktop user", uid)
	}
	if accountFile == "" {
		return errors.New("no extrausers account database configured")
	}
	acct, ok, err := LookupUID(accountFile, uid)
	if err != nil {
		return fmt.Errorf("read extrausers account database %s: %w", accountFile, err)
	}
	if !ok {
		return fmt.Errorf("uid %d has no extrausers account", uid)
	}
	if acct.Name == "" || strings.ContainsAny(acct.Name, "/: \t\r\n") {
		return fmt.Errorf("uid %d has invalid account name %q", uid, acct.Name)
	}
	if dynamicUserRe.MatchString(acct.Name) {
		return fmt.Errorf("account %q is a GDM greeter or initial-setup user", acct.Name)
	}
	wantHome := "/home/" + acct.Name
	if acct.Home != wantHome {
		return fmt.Errorf("account %q home %q is not %q", acct.Name, acct.Home, wantHome)
	}
	if realHome != "" && realHome != acct.Home {
		return fmt.Errorf("runtime home %q does not match account %q home %q", realHome, acct.Name, acct.Home)
	}
	if disabledShell(acct.Shell) {
		return fmt.Errorf("account %q has disabled shell %q", acct.Name, acct.Shell)
	}
	return nil
}
