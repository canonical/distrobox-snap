package isolated

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/canonical/distrobox-snap/internal/profile"
)

// ensureHostSharedDir creates the default profile's host ~/Shared directory
// if absent. Existing symlinks and non-directories are rejected.
func ensureHostSharedDir(realHome string) error {
	if realHome == "" || !filepath.IsAbs(realHome) {
		return fmt.Errorf("invalid real home %q", realHome)
	}
	path := filepath.Join(realHome, profile.DefaultSharedFolder)
	check := func() error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("host shared directory %s is not a real directory", path)
		}
		return nil
	}
	if err := check(); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Mkdir(path, 0o755); err != nil && !os.IsExist(err) {
		return fmt.Errorf("create host shared directory %s: %w", path, err)
	}
	if err := check(); err != nil {
		return fmt.Errorf("verify host shared directory %s: %w", path, err)
	}
	return nil
}

func sharesIncludeRelPath(shares []profile.ResolvedShare, rel string) bool {
	for _, s := range shares {
		if !s.Legacy && s.RelPath == rel {
			return true
		}
	}
	return false
}

func userDirsDirsContent(shared bool) []byte {
	download := "$HOME"
	if shared {
		download = "$HOME/" + profile.DefaultSharedFolder
	}
	return []byte(`XDG_DESKTOP_DIR="$HOME"
XDG_DOCUMENTS_DIR="$HOME"
XDG_DOWNLOAD_DIR="` + download + `"
XDG_MUSIC_DIR="$HOME"
XDG_PICTURES_DIR="$HOME"
XDG_PUBLICSHARE_DIR="$HOME"
XDG_TEMPLATES_DIR="$HOME"
XDG_VIDEOS_DIR="$HOME"
`)
}

func writePrivateFileIfAbsent(path string, data []byte) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(path)
		if werr != nil {
			return fmt.Errorf("write %s: %w", path, werr)
		}
		return fmt.Errorf("close %s: %w", path, cerr)
	}
	return nil
}

// initializeContainerHome seeds XDG user-directory config in a newly created
// private container home. It never creates the XDG directories themselves.
func initializeContainerHome(root string, shares []profile.ResolvedShare) error {
	if err := ensurePrivateSubdir(root, ".config"); err != nil {
		return fmt.Errorf("prepare container XDG config: %w", err)
	}
	configDir := filepath.Join(root, ".config")
	if err := writePrivateFileIfAbsent(filepath.Join(configDir, "user-dirs.conf"), []byte("enabled=False\n")); err != nil {
		return fmt.Errorf("seed user-dirs.conf: %w", err)
	}
	shared := sharesIncludeRelPath(shares, profile.DefaultSharedFolder)
	if err := writePrivateFileIfAbsent(filepath.Join(configDir, "user-dirs.dirs"), userDirsDirsContent(shared)); err != nil {
		return fmt.Errorf("seed user-dirs.dirs: %w", err)
	}
	return nil
}

// removeEmptyPrivateStub removes an empty directory at rel under root without
// following symlinks. Non-empty directories and non-directory paths are left
// untouched.
func removeEmptyPrivateStub(root, rel string) (bool, error) {
	if root == "" || !filepath.IsAbs(root) {
		return false, fmt.Errorf("invalid private home %q", root)
	}
	if rel == "" || filepath.IsAbs(rel) || strings.ContainsAny(rel, "\x00\r\n") {
		return false, fmt.Errorf("invalid private share stub %q", rel)
	}
	cur := root
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return false, fmt.Errorf("invalid private share stub %q", rel)
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return false, nil
		}
	}
	if err := os.Remove(cur); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) || os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// cleanupRemovedShareStubs removes empty private-home mountpoint stubs for
// shares that are no longer configured. Host paths are never touched.
func cleanupRemovedShareStubs(root string, oldShares, newShares []profile.ResolvedShare, loggerf func(string, ...any)) {
	newRel := make(map[string]bool, len(newShares))
	for _, s := range newShares {
		if !s.Legacy {
			newRel[s.RelPath] = true
		}
	}
	var removed []profile.ResolvedShare
	for _, s := range oldShares {
		if s.Legacy || s.RelPath == "" || newRel[s.RelPath] {
			continue
		}
		removed = append(removed, s)
	}
	sort.SliceStable(removed, func(i, j int) bool {
		di := strings.Count(removed[i].RelPath, "/")
		dj := strings.Count(removed[j].RelPath, "/")
		if di != dj {
			return di > dj
		}
		return removed[i].RelPath > removed[j].RelPath
	})
	for _, s := range removed {
		ok, err := removeEmptyPrivateStub(root, s.RelPath)
		if err != nil {
			if loggerf != nil {
				loggerf("warning: remove share stub %q: %v", s.RelPath, err)
			}
			continue
		}
		if ok && loggerf != nil {
			loggerf("removed empty private share stub %q", s.RelPath)
		}
	}
}
