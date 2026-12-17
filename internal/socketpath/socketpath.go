// Package socketpath resolves the default toolboxd Unix socket path for
// toolbox-shell.
//
// In a strict client snap, XDG_RUNTIME_DIR points at the client snap's own
// private runtime directory (snap.<client>), not at the slot snap's runtime
// directory where toolboxd listens. The slot snap's executable lives at
// /snap/<slot-instance>/{current,<revision>}/bin/toolbox-shell, which lets the
// client derive /run/user/<uid>/snap.<slot-instance>/toolbox.sock without
// relying on slot-only environment variables such as SNAP or SNAP_NAME.
package socketpath

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	// snapInstanceRe matches a snap name with an optional parallel-instance
	// suffix, for example "distrobox" or "distrobox_foo".
	snapInstanceRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*(?:_[a-z0-9]+(?:-[a-z0-9]+)*)?$`)
	// revisionRe matches numeric store revisions and local xN revisions.
	revisionRe = regexp.MustCompile(`^(?:[0-9]+|x[0-9]+)$`)
)

// SlotInstanceFromExecutable returns the slot snap instance name if execPath
// has the form:
//
//	/snap/<slot-instance>/<revision>/bin/toolbox-shell
//	/snap/<slot-instance>/current/bin/toolbox-shell
//
// <slot-instance> may include a parallel-instance suffix (for example
// distrobox_foo); <revision> is a numeric revision or xN local revision.
// Paths outside /snap, with other executable names, or containing . or ..
// components are rejected.
func SlotInstanceFromExecutable(execPath string) (string, bool) {
	if execPath == "" || !strings.HasPrefix(execPath, "/") {
		return "", false
	}
	for _, part := range strings.Split(execPath, "/") {
		if part == "." || part == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(execPath)
	parts := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	if len(parts) != 5 {
		return "", false
	}
	if parts[0] != "snap" || parts[3] != "bin" || parts[4] != "toolbox-shell" {
		return "", false
	}
	slot := parts[1]
	if slot == "current" || !snapInstanceRe.MatchString(slot) {
		return "", false
	}
	rev := parts[2]
	if rev != "current" && !revisionRe.MatchString(rev) {
		return "", false
	}
	return slot, true
}

// SnapSocketPath returns the default socket path for a slot instance:
// /run/user/<uid>/snap.<slot-instance>/toolbox.sock.
func SnapSocketPath(slotInstance string, uid int) (string, bool) {
	if !snapInstanceRe.MatchString(slotInstance) || uid < 0 {
		return "", false
	}
	return fmt.Sprintf("/run/user/%d/snap.%s/toolbox.sock", uid, slotInstance), true
}

// SocketPathFromExecutable derives the slot socket path from execPath. It
// returns false when execPath is not a snap toolbox-shell executable path.
func SocketPathFromExecutable(execPath string, uid int) (string, bool) {
	slot, ok := SlotInstanceFromExecutable(execPath)
	if !ok {
		return "", false
	}
	return SnapSocketPath(slot, uid)
}

// Resolve returns the default socket path:
//  1. a slot-derived path from execPath (typically os.Executable());
//  2. a slot-derived path from argv0;
//  3. $XDG_RUNTIME_DIR/toolbox.sock if xdgRuntimeDir is non-empty;
//  4. an empty string.
//
// An explicit client -socket flag overrides this default. No SNAP* variables
// are consulted.
func Resolve(execPath, argv0, xdgRuntimeDir string, uid int) string {
	if p, ok := SocketPathFromExecutable(execPath, uid); ok {
		return p
	}
	if p, ok := SocketPathFromExecutable(argv0, uid); ok {
		return p
	}
	if xdgRuntimeDir != "" {
		return filepath.Join(xdgRuntimeDir, "toolbox.sock")
	}
	return ""
}
