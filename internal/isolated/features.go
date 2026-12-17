// Package isolated implements the hardened isolated toolbox profile:
// validated feature resolution, direct Podman create arguments and direct
// Podman exec session preparation.
package isolated

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/canonical/distrobox-snap/internal/profile"
)

// Host describes the host view used to resolve feature mounts and devices.
// Root is "/" in production and a temporary root in tests; all returned paths
// are logical host paths independent of Root.
type Host struct {
	Root       string
	UID        int
	Home       string
	SessionEnv map[string]string
}

// NewHost builds a Host from an environment slice (last value wins).
func NewHost(root string, uid int, home string, environ []string) Host {
	if root == "" {
		root = "/"
	}
	root = filepath.Clean(root)
	return Host{
		Root:       root,
		UID:        uid,
		Home:       filepath.Clean(home),
		SessionEnv: EnvMap(environ),
	}
}

// EnvMap converts KEY=VALUE entries into a map.
func EnvMap(environ []string) map[string]string {
	m := make(map[string]string, len(environ))
	for _, entry := range environ {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}

func (h Host) root() string {
	if h.Root == "" {
		return "/"
	}
	return h.Root
}

func (h Host) path(logical string) string {
	root := h.root()
	if root == "/" {
		return logical
	}
	return filepath.Join(root, strings.TrimPrefix(logical, "/"))
}

func (h Host) logical(actual string) (string, error) {
	root := h.root()
	if root == "/" {
		return actual, nil
	}
	rel, err := filepath.Rel(root, actual)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q is outside host root %q", actual, root)
	}
	return "/" + filepath.ToSlash(rel), nil
}

func (h Host) runtimeRoot() string {
	return fmt.Sprintf("/run/user/%d", h.UID)
}

// Mount is one validated bind mount.
type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
}

// Features is the resolved feature set for one isolated container.
type Features struct {
	Mounts         []Mount
	Devices        []string
	Placeholders   []string
	WaylandDisplay string
	X11Display     string
	PipeWire       bool
	Pulse          bool
}

var (
	renderNodeRe = regexp.MustCompile(`^renderD[0-9]+$`)
	joystickRe   = regexp.MustCompile(`^js[0-9]+$`)
	hidrawRe     = regexp.MustCompile(`^hidraw[0-9]+$`)
	waylandRe    = regexp.MustCompile(`^wayland-[0-9A-Za-z._-]+$`)
	displayNumRe = regexp.MustCompile(`^[0-9]+$`)
)

func isUnixSocket(actual string) bool {
	info, err := os.Lstat(actual)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSocket != 0
}

func (h Host) isSafeDeviceNode(actual string) bool {
	info, err := os.Lstat(actual)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
		return false
	}
	if info.Mode()&os.ModeCharDevice != 0 {
		return true
	}
	// Fake host trees in tests use regular files as stand-ins for device
	// nodes; the real host root only accepts character devices.
	return h.root() != "/" && info.Mode().IsRegular()
}

func (h Host) runtimeChild(name string) string {
	return h.runtimeRoot() + "/" + name
}

func addSocketMount(f *Features, h Host, logicalSource, containerName string, placeholders map[string]bool) error {
	actual := h.path(logicalSource)
	if !isUnixSocket(actual) {
		return nil
	}
	if _, err := h.logical(actual); err != nil {
		return err
	}
	target := h.runtimeChild(containerName)
	f.Mounts = append(f.Mounts, Mount{Source: logicalSource, Target: target})
	placeholders[containerName] = true
	return nil
}

func resolveWayland(f *Features, h Host, placeholders map[string]bool) error {
	val := strings.TrimSpace(h.SessionEnv["WAYLAND_DISPLAY"])
	if val == "" {
		return nil
	}
	if strings.ContainsAny(val, "\x00\r\n") {
		return errors.New("invalid WAYLAND_DISPLAY")
	}
	var candidates []string
	addLogical := func(p string) {
		if p == "" || !filepath.IsAbs(p) || strings.Contains(p, "..") {
			return
		}
		p = filepath.Clean(p)
		for _, c := range candidates {
			if c == p {
				return
			}
		}
		candidates = append(candidates, p)
	}
	if filepath.IsAbs(val) {
		addLogical(val)
	} else {
		if xdg := h.SessionEnv["XDG_RUNTIME_DIR"]; filepath.IsAbs(xdg) && !strings.Contains(xdg, "..") {
			addLogical(filepath.Join(filepath.Clean(xdg), val))
		}
		addLogical(filepath.Join(h.runtimeRoot(), val))
	}
	for _, candidate := range candidates {
		actual := h.path(candidate)
		if _, err := os.Lstat(actual); err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(actual)
		if err != nil {
			continue
		}
		logical, err := h.logical(resolved)
		if err != nil {
			return fmt.Errorf("WAYLAND_DISPLAY %q escapes host root", candidate)
		}
		// Only accept sockets inside this user's runtime directory.
		prefix := h.runtimeRoot() + "/"
		if !strings.HasPrefix(logical, prefix) {
			return fmt.Errorf("WAYLAND_DISPLAY %q resolves outside %s", candidate, h.runtimeRoot())
		}
		if !isUnixSocket(resolved) {
			continue
		}
		base := filepath.Base(logical)
		if !waylandRe.MatchString(base) || strings.Contains(base, "..") {
			return fmt.Errorf("invalid resolved wayland socket name %q", base)
		}
		f.Mounts = append(f.Mounts, Mount{
			Source: logical,
			Target: h.runtimeChild(base),
		})
		placeholders[base] = true
		f.WaylandDisplay = base
		return nil
	}
	return nil
}

func parseX11Display(value string) (int, string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, "", false
	}
	value = strings.TrimPrefix(value, "unix:")
	if !strings.HasPrefix(value, ":") {
		return 0, "", false
	}
	value = strings.TrimPrefix(value, ":")
	if idx := strings.IndexByte(value, '.'); idx >= 0 {
		value = value[:idx]
	}
	if !displayNumRe.MatchString(value) {
		return 0, "", false
	}
	n := 0
	if len(value) > 3 {
		return 0, "", false
	}
	for _, r := range value {
		n = n*10 + int(r-'0')
	}
	if n < 0 || n > 255 {
		return 0, "", false
	}
	return n, fmt.Sprintf(":%d", n), true
}

func resolveX11(f *Features, h Host) error {
	num, display, ok := parseX11Display(h.SessionEnv["DISPLAY"])
	if !ok {
		return nil
	}
	logical := fmt.Sprintf("/tmp/.X11-unix/X%d", num)
	actual := h.path(logical)
	if !isUnixSocket(actual) {
		return nil
	}
	f.Mounts = append(f.Mounts, Mount{Source: logical, Target: logical})
	f.X11Display = display
	return nil
}

func resolveDevices(f *Features, h Host, dev profile.DevicesProfile) error {
	if dev.Input {
		return errors.New("raw /dev/input exposure is not allowed")
	}
	var devices []string
	seen := map[string]bool{}
	add := func(logical string) {
		if !seen[logical] {
			seen[logical] = true
			devices = append(devices, logical)
		}
	}
	if dev.GPU {
		dirLogical := "/dev/dri"
		actualDir := h.path(dirLogical)
		if info, err := os.Lstat(actualDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			entries, err := os.ReadDir(actualDir)
			if err != nil {
				return fmt.Errorf("read %s: %w", dirLogical, err)
			}
			for _, entry := range entries {
				name := entry.Name()
				if !renderNodeRe.MatchString(name) {
					continue
				}
				if h.isSafeDeviceNode(filepath.Join(actualDir, name)) {
					add(dirLogical + "/" + name)
				}
			}
		}
	}
	if dev.Controllers {
		dirLogical := "/dev/input"
		actualDir := h.path(dirLogical)
		if info, err := os.Lstat(actualDir); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			entries, err := os.ReadDir(actualDir)
			if err != nil {
				return fmt.Errorf("read %s: %w", dirLogical, err)
			}
			for _, entry := range entries {
				name := entry.Name()
				if !joystickRe.MatchString(name) {
					continue
				}
				if h.isSafeDeviceNode(filepath.Join(actualDir, name)) {
					add(dirLogical + "/" + name)
				}
			}
		}
	}
	if dev.Hidraw {
		dirLogical := "/dev"
		actualDir := h.path(dirLogical)
		if entries, err := os.ReadDir(actualDir); err == nil {
			for _, entry := range entries {
				name := entry.Name()
				if !hidrawRe.MatchString(name) {
					continue
				}
				if h.isSafeDeviceNode(filepath.Join(actualDir, name)) {
					add(dirLogical + "/" + name)
				}
			}
		}
	}
	if dev.USB {
		logical := "/dev/bus/usb"
		actual := h.path(logical)
		if info, err := os.Lstat(actual); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			add(logical)
		}
	}
	if dev.ALSA {
		logical := "/dev/snd"
		actual := h.path(logical)
		if info, err := os.Lstat(actual); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			add(logical)
		}
	}
	sort.Strings(devices)
	f.Devices = devices
	return nil
}

// ResolveFeatures resolves the host feature sockets and devices allowed by
// the isolated profile. Missing optional sockets/devices are skipped.
func ResolveFeatures(p profile.IsolatedProfile, h Host) (Features, error) {
	var f Features
	if h.UID < 0 {
		return f, fmt.Errorf("invalid uid %d", h.UID)
	}
	placeholders := map[string]bool{}
	if p.Audio.PipeWire {
		if err := addSocketMount(&f, h, h.runtimeChild("pipewire-0"), "pipewire-0", placeholders); err != nil {
			return Features{}, err
		}
		f.PipeWire = isUnixSocket(h.path(h.runtimeChild("pipewire-0")))
	}
	if p.Audio.Pulse {
		if err := addSocketMount(&f, h, h.runtimeChild("pulse/native"), "pulse/native", placeholders); err != nil {
			return Features{}, err
		}
		f.Pulse = isUnixSocket(h.path(h.runtimeChild("pulse/native")))
	}
	if p.Display.Wayland {
		if err := resolveWayland(&f, h, placeholders); err != nil {
			return Features{}, err
		}
	}
	if p.Display.X11 {
		if err := resolveX11(&f, h); err != nil {
			return Features{}, err
		}
	}
	if err := resolveDevices(&f, h, p.Devices); err != nil {
		return Features{}, err
	}
	for name := range placeholders {
		f.Placeholders = append(f.Placeholders, name)
	}
	sort.Strings(f.Placeholders)
	return f, nil
}

// XAuthLogicalPath chooses the host X authority file to copy. Explicit
// session XAUTHORITY wins; otherwise the standard runtime and home files are
// tried. The result must resolve inside the user runtime directory or home.
func XAuthLogicalPath(h Host) (string, error) {
	candidates := []string{}
	if v := strings.TrimSpace(h.SessionEnv["XAUTHORITY"]); v != "" {
		if !filepath.IsAbs(v) || strings.Contains(v, "..") || strings.ContainsAny(v, "\x00\r\n") {
			return "", fmt.Errorf("invalid XAUTHORITY path %q", v)
		}
		candidates = append(candidates, filepath.Clean(v))
	}
	candidates = append(candidates,
		h.runtimeRoot()+"/.Xauthority",
		filepath.Join(h.Home, ".Xauthority"),
	)
	runtimePrefix := h.runtimeRoot() + "/"
	homePrefix := filepath.Clean(h.Home)
	for _, candidate := range candidates {
		actual := h.path(candidate)
		info, err := os.Stat(actual)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("XAUTHORITY %q is not a regular file", candidate)
		}
		resolved, err := filepath.EvalSymlinks(actual)
		if err != nil {
			return "", err
		}
		logical, err := h.logical(resolved)
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(logical, runtimePrefix) &&
			logical != filepath.Join(homePrefix, ".Xauthority") &&
			!strings.HasPrefix(logical, homePrefix+"/") {
			return "", fmt.Errorf("XAUTHORITY %q resolves outside allowed runtime/home paths", candidate)
		}
		return candidate, nil
	}
	return "", nil
}

// CopyXAuth copies the host X authority data into the container-private
// runtime directory as "Xauthority". It never binds the host file.
func CopyXAuth(h Host, runtimeHostDir string) (bool, error) {
	logical, err := XAuthLogicalPath(h)
	if err != nil || logical == "" {
		return false, err
	}
	actual := h.path(logical)
	f, err := os.Open(actual)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	const maxXAuth = 64 * 1024
	data, err := io.ReadAll(io.LimitReader(f, maxXAuth+1))
	if err != nil {
		return false, err
	}
	if len(data) > maxXAuth {
		return false, errors.New("XAUTHORITY file is too large")
	}
	if err := os.MkdirAll(runtimeHostDir, 0o700); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(runtimeHostDir, ".xauth.tmp-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpName, filepath.Join(runtimeHostDir, "Xauthority")); err != nil {
		return false, err
	}
	return true, nil
}
