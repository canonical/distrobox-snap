// Package profile defines the versioned toolbox profile schema and the
// per-container profile snapshot. The default profile is the hardened
// "isolated" profile; "classic" preserves the existing upstream Distrobox
// host-sharing behavior.
package profile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// Version is the current toolbox profile schema version.
	Version = 1

	// ProfileIsolated is the hardened default profile.
	ProfileIsolated = "isolated"
	// ProfileClassic opts into the existing full host-sharing behavior.
	ProfileClassic = "classic"

	NetworkPasta = "pasta"
	NetworkHost  = "host"

	HomeModeIsolated = "isolated"
	HomeModeHost     = "host"

	DBusModeProxy = "proxy"
	DBusModeNone  = "none"

	maxVolumes     = 32
	maxDBusAllow   = 64
	maxDBusNameLen = 255
)

var (
	dbusNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(\.[A-Za-z_][A-Za-z0-9_-]*)+$`)
)

// defaultDBusTalkAllowlist is the default filtered-proxy talk policy for
// isolated containers (Flatpak-style --talk rules; --own is opt-in).
var defaultDBusTalkAllowlist = []string{
	"org.freedesktop.Notifications",
	"org.gtk.Notifications",
	"org.freedesktop.ScreenSaver",
	"org.gnome.ScreenSaver",
	"org.kde.StatusNotifierWatcher",
	"org.mpris.MediaPlayer2.*",
}

// forbiddenDBusNames are denied even if present in a user profile. These
// names cover risky session-bus services and system-bus services; raw host
// bus access is never allowed in isolated mode.
var forbiddenDBusNames = []string{
	"org.freedesktop.DBus",
	"org.freedesktop.systemd1",
	"org.freedesktop.secrets",
	"org.freedesktop.Secret.Service",
	"org.gnome.keyring",
	"org.freedesktop.Flatpak",
	"org.freedesktop.portal",
	"ca.desrt.dconf",
	"org.a11y",
	"org.freedesktop.a11y",
	"org.freedesktop.atspi",
	"org.atspi",
	"org.gnome.Shell",
	"org.gnome.SessionManager",
	"com.canonical",
	"io.snapcraft",
	// Common system-bus services must never be reachable from the filtered
	// session-bus proxy.
	"org.freedesktop.PolicyKit1",
	"org.freedesktop.login1",
	"org.freedesktop.UDisks2",
	"org.freedesktop.NetworkManager",
	"org.freedesktop.ModemManager1",
}

// DefaultDBusTalkAllowlist returns a copy of the default --talk allowlist.
func DefaultDBusTalkAllowlist() []string {
	return append([]string(nil), defaultDBusTalkAllowlist...)
}

// ValidateDBusPolicyName validates one --talk/--own policy name and rejects
// forbidden host session/system bus services.
func ValidateDBusPolicyName(name string) error {
	return validateDBusPolicyName(name)
}

func validateDBusPolicyName(name string) error {
	if len(name) == 0 || len(name) > maxDBusNameLen {
		return fmt.Errorf("invalid dbus name %q", name)
	}
	base := name
	wildcard := strings.HasSuffix(base, ".*")
	if wildcard {
		base = strings.TrimSuffix(base, ".*")
	}
	if strings.Contains(name, "*") && !wildcard {
		return fmt.Errorf("invalid dbus wildcard name %q", name)
	}
	if !dbusNameRe.MatchString(base) {
		return fmt.Errorf("invalid dbus name %q", name)
	}
	if strings.Contains(name, "UpdateActivationEnvironment") {
		return fmt.Errorf("forbidden dbus name %q", name)
	}
	for _, forbidden := range forbiddenDBusNames {
		if base == forbidden || strings.HasPrefix(base, forbidden+".") || strings.HasPrefix(forbidden, base+".") {
			return fmt.Errorf("forbidden dbus name %q (denied by policy)", name)
		}
	}
	return nil
}

// Profile is the user toolbox profile configuration stored under
// $SNAP_USER_COMMON/config/toolbox-profile.json.
type Profile struct {
	Version        int             `json:"version"`
	DefaultProfile string          `json:"default_profile"`
	Isolated       IsolatedProfile `json:"isolated"`
	Classic        ClassicProfile  `json:"classic"`
}

// ClassicProfile is the classic profile preset. It intentionally has no
// isolation knobs: classic uses the upstream Distrobox create/enter path
// with full host sharing.
type ClassicProfile struct {
	Preset string `json:"preset"`
}

// IsolatedProfile is the hardened default profile configuration.
type IsolatedProfile struct {
	Network      string         `json:"network"`
	Home         HomeProfile    `json:"home"`
	Display      DisplayProfile `json:"display"`
	Audio        AudioProfile   `json:"audio"`
	Devices      DevicesProfile `json:"devices"`
	DBus         DBusProfile    `json:"dbus"`
	Privileged   bool           `json:"privileged"`
	ExtraVolumes []VolumeMount  `json:"extra_volumes"`
}

// HomeProfile controls the container home directory and explicit shares.
type HomeProfile struct {
	Mode   string        `json:"mode"`
	Shares []VolumeMount `json:"shares"`
}

// VolumeMount is one host folder bind-mounted into the container.
type VolumeMount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
}

// DisplayProfile controls graphical socket forwarding.
type DisplayProfile struct {
	Wayland bool `json:"wayland"`
	X11     bool `json:"x11"`
}

// AudioProfile controls audio socket forwarding.
type AudioProfile struct {
	PipeWire bool `json:"pipewire"`
	Pulse    bool `json:"pulse"`
}

// DevicesProfile controls device exposure.
type DevicesProfile struct {
	GPU         bool `json:"gpu"`
	Controllers bool `json:"controllers"`
	Hidraw      bool `json:"hidraw"`
	Input       bool `json:"input"`
	USB         bool `json:"usb"`
	ALSA        bool `json:"alsa"`
}

// DBusProfile is the filtered D-Bus proxy policy for isolated containers.
// Allow is the --talk allowlist passed to xdg-dbus-proxy; Own is the opt-in
// --own allowlist (empty by default, no --own emitted unless configured).
// The proxy always connects only to the host session bus; system bus or
// direct host-bus modes are not supported.
type DBusProfile struct {
	Mode  string   `json:"mode"`
	Allow []string `json:"allow"`
	Own   []string `json:"own"`
}

// UnmarshalJSON accepts the canonical "allow"/"own" keys, the "talk" alias
// from Flatpak-style terminology, and the nested "proxy" object form
// (dbus.proxy.own / dbus.proxy.talk), and rejects unknown keys. Omitted
// fields keep the prefilled default values.
func (d *DBusProfile) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key := range raw {
		switch key {
		case "mode", "allow", "talk", "own", "proxy":
		default:
			return fmt.Errorf("unknown dbus profile field %q", key)
		}
	}
	if rawMode, ok := raw["mode"]; ok {
		if err := json.Unmarshal(rawMode, &d.Mode); err != nil {
			return err
		}
	}
	allowRaw, hasAllow := raw["allow"]
	talkRaw, hasTalk := raw["talk"]
	ownRaw, hasOwn := raw["own"]
	var nestedAllow, nestedTalk, nestedOwn json.RawMessage
	hasNestedAllow, hasNestedTalk, hasNestedOwn := false, false, false
	if rawProxy, ok := raw["proxy"]; ok {
		var proxyMap map[string]json.RawMessage
		if err := json.Unmarshal(rawProxy, &proxyMap); err != nil {
			return fmt.Errorf("dbus proxy policy must be an object: %w", err)
		}
		for key := range proxyMap {
			switch key {
			case "allow", "talk", "own":
			default:
				return fmt.Errorf("unknown dbus proxy policy field %q", key)
			}
		}
		nestedAllow, hasNestedAllow = proxyMap["allow"]
		nestedTalk, hasNestedTalk = proxyMap["talk"]
		nestedOwn, hasNestedOwn = proxyMap["own"]
	}
	if hasAllow && hasTalk {
		return errors.New("dbus profile cannot set both allow and talk")
	}
	if (hasAllow || hasTalk) && (hasNestedAllow || hasNestedTalk) {
		return errors.New("dbus profile cannot set both top-level and proxy talk policy")
	}
	if hasNestedAllow && hasNestedTalk {
		return errors.New("dbus proxy policy cannot set both allow and talk")
	}
	if hasOwn && hasNestedOwn {
		return errors.New("dbus profile cannot set both top-level and proxy own policy")
	}
	if hasAllow {
		if err := json.Unmarshal(allowRaw, &d.Allow); err != nil {
			return err
		}
	} else if hasTalk {
		if err := json.Unmarshal(talkRaw, &d.Allow); err != nil {
			return err
		}
	} else if hasNestedAllow {
		if err := json.Unmarshal(nestedAllow, &d.Allow); err != nil {
			return err
		}
	} else if hasNestedTalk {
		if err := json.Unmarshal(nestedTalk, &d.Allow); err != nil {
			return err
		}
	}
	if hasOwn {
		if err := json.Unmarshal(ownRaw, &d.Own); err != nil {
			return err
		}
	} else if hasNestedOwn {
		if err := json.Unmarshal(nestedOwn, &d.Own); err != nil {
			return err
		}
	}
	return nil
}

// Default returns the built-in defaults with the hardened profile as default.
func Default() Profile {
	return Profile{
		Version:        Version,
		DefaultProfile: ProfileIsolated,
		Isolated:       DefaultIsolated(),
		Classic: ClassicProfile{
			Preset: ProfileClassic,
		},
	}
}

// DefaultIsolated returns the isolated profile defaults.
func DefaultIsolated() IsolatedProfile {
	return IsolatedProfile{
		Network: NetworkPasta,
		Home: HomeProfile{
			Mode:   HomeModeIsolated,
			Shares: []VolumeMount{},
		},
		Display: DisplayProfile{
			Wayland: true,
			X11:     false,
		},
		Audio: AudioProfile{
			PipeWire: true,
			Pulse:    true,
		},
		Devices: DevicesProfile{
			GPU: true,
		},
		DBus: DBusProfile{
			Mode:  DBusModeProxy,
			Allow: DefaultDBusTalkAllowlist(),
			Own:   []string{},
		},
		Privileged:   false,
		ExtraVolumes: []VolumeMount{},
	}
}

func normalize(p *Profile) {
	if p.Isolated.Home.Shares == nil {
		p.Isolated.Home.Shares = []VolumeMount{}
	}
	if p.Isolated.ExtraVolumes == nil {
		p.Isolated.ExtraVolumes = []VolumeMount{}
	}
	if p.Isolated.DBus.Allow == nil {
		p.Isolated.DBus.Allow = DefaultDBusTalkAllowlist()
	}
	if p.Isolated.DBus.Own == nil {
		p.Isolated.DBus.Own = []string{}
	}
}

func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return errors.New("unexpected trailing JSON data")
	} else if !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// Load reads and validates a profile configuration. A missing file returns
// the built-in defaults.
func Load(path, realHome string) (Profile, error) {
	p := Default()
	if path == "" {
		return p, errors.New("profile config path is empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return p, nil
		}
		return p, fmt.Errorf("read profile config %s: %w", path, err)
	}
	p = Default()
	if err := decodeStrict(data, &p); err != nil {
		return Profile{}, fmt.Errorf("parse profile config %s: %w", path, err)
	}
	normalize(&p)
	if err := p.Validate(realHome); err != nil {
		return Profile{}, fmt.Errorf("validate profile config %s: %w", path, err)
	}
	return p, nil
}

// EnsureConfig writes the default profile configuration if it does not exist.
// Existing files are never overwritten.
func EnsureConfig(path string) (bool, error) {
	if path == "" {
		return false, errors.New("profile config path is empty")
	}
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := Save(path, Default()); err != nil {
		return false, err
	}
	return true, nil
}

// Save atomically writes a profile configuration (mode 0600).
func Save(path string, p Profile) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomic(path, data, 0o600)
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".profile.tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return nil
}

// Validate checks the profile schema, paths and security constraints.
func (p Profile) Validate(realHome string) error {
	if p.Version != Version {
		return fmt.Errorf("unsupported profile schema version %d (want %d)", p.Version, Version)
	}
	switch p.DefaultProfile {
	case ProfileIsolated, ProfileClassic:
	default:
		return fmt.Errorf("invalid default_profile %q (want isolated or classic)", p.DefaultProfile)
	}
	if p.Classic.Preset != "" && p.Classic.Preset != ProfileClassic {
		return fmt.Errorf("invalid classic preset %q", p.Classic.Preset)
	}
	return p.Isolated.Validate(realHome)
}

// Validate checks isolated profile fields and volume paths.
func (ip IsolatedProfile) Validate(realHome string) error {
	switch ip.Network {
	case NetworkPasta, NetworkHost:
	default:
		return fmt.Errorf("invalid network %q (want pasta or host)", ip.Network)
	}
	switch ip.Home.Mode {
	case HomeModeIsolated, HomeModeHost:
	default:
		return fmt.Errorf("invalid home mode %q (want isolated or host)", ip.Home.Mode)
	}
	if ip.Privileged {
		return errors.New("privileged mode is not allowed in the isolated profile")
	}
	if ip.Devices.Input {
		return errors.New("raw input devices are not allowed in the isolated profile")
	}
	switch ip.DBus.Mode {
	case DBusModeProxy, DBusModeNone:
	default:
		return fmt.Errorf("invalid dbus mode %q (want proxy or none)", ip.DBus.Mode)
	}
	if len(ip.DBus.Allow) > maxDBusAllow {
		return fmt.Errorf("dbus allowlist has %d entries (max %d)", len(ip.DBus.Allow), maxDBusAllow)
	}
	if len(ip.DBus.Own) > maxDBusAllow {
		return fmt.Errorf("dbus own list has %d entries (max %d)", len(ip.DBus.Own), maxDBusAllow)
	}
	seenDBus := map[string]bool{}
	for _, name := range ip.DBus.Allow {
		if err := validateDBusPolicyName(name); err != nil {
			return fmt.Errorf("dbus allowlist: %w", err)
		}
		if seenDBus[name] {
			return fmt.Errorf("duplicate dbus allowlist name %q", name)
		}
		seenDBus[name] = true
	}
	seenOwn := map[string]bool{}
	for _, name := range ip.DBus.Own {
		if err := validateDBusPolicyName(name); err != nil {
			return fmt.Errorf("dbus own list: %w", err)
		}
		if seenOwn[name] {
			return fmt.Errorf("duplicate dbus own name %q", name)
		}
		seenOwn[name] = true
	}
	if len(ip.Home.Shares) > maxVolumes {
		return fmt.Errorf("too many home shares (%d, max %d)", len(ip.Home.Shares), maxVolumes)
	}
	if len(ip.ExtraVolumes) > maxVolumes {
		return fmt.Errorf("too many extra volumes (%d, max %d)", len(ip.ExtraVolumes), maxVolumes)
	}
	seenTargets := map[string]bool{}
	seenSources := map[string]bool{}
	validateList := func(list []VolumeMount, label string) error {
		for i, v := range list {
			canon, err := validateVolume(v, realHome)
			if err != nil {
				return fmt.Errorf("%s[%d]: %w", label, i, err)
			}
			if seenTargets[v.Target] {
				return fmt.Errorf("%s[%d]: duplicate target %q", label, i, v.Target)
			}
			seenTargets[v.Target] = true
			if seenSources[canon] {
				return fmt.Errorf("%s[%d]: duplicate source %q", label, i, v.Source)
			}
			seenSources[canon] = true
		}
		return nil
	}
	if err := validateList(ip.Home.Shares, "home.shares"); err != nil {
		return err
	}
	if err := validateList(ip.ExtraVolumes, "extra_volumes"); err != nil {
		return err
	}
	return nil
}

// Canonicalize returns a copy of the profile with every volume source
// resolved to its canonical path after validation.
func (p Profile) Canonicalize(realHome string) (Profile, error) {
	if err := p.Validate(realHome); err != nil {
		return Profile{}, err
	}
	out := p
	out.Isolated.Home.Shares = append([]VolumeMount(nil), p.Isolated.Home.Shares...)
	out.Isolated.ExtraVolumes = append([]VolumeMount(nil), p.Isolated.ExtraVolumes...)
	resolve := func(list []VolumeMount) ([]VolumeMount, error) {
		res := make([]VolumeMount, 0, len(list))
		for _, v := range list {
			canon, err := canonicalSource(v.Source, realHome)
			if err != nil {
				return nil, err
			}
			v.Source = canon
			res = append(res, v)
		}
		return res, nil
	}
	var err error
	if out.Isolated.Home.Shares, err = resolve(out.Isolated.Home.Shares); err != nil {
		return Profile{}, err
	}
	if out.Isolated.ExtraVolumes, err = resolve(out.Isolated.ExtraVolumes); err != nil {
		return Profile{}, err
	}
	normalize(&out)
	return out, nil
}

func containsDotDot(path string) bool {
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func canonicalRealHome(realHome string) (string, error) {
	if realHome == "" || !filepath.IsAbs(realHome) || containsNUL(realHome) {
		return "", fmt.Errorf("invalid real home path %q", realHome)
	}
	canon, err := filepath.EvalSymlinks(realHome)
	if err != nil {
		return "", fmt.Errorf("resolve real home %q: %w", realHome, err)
	}
	if !filepath.IsAbs(canon) {
		return "", fmt.Errorf("resolved real home %q is not absolute", canon)
	}
	return filepath.Clean(canon), nil
}

func containsNUL(s string) bool {
	return strings.IndexByte(s, 0) >= 0 || strings.ContainsAny(s, "\r\n")
}

func isSensitiveRel(rel string) bool {
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if strings.HasPrefix(part, ".") {
			return true
		}
	}
	switch parts[0] {
	case "snap":
		return true
	}
	return false
}

func canonicalSource(source, realHome string) (string, error) {
	if source == "" || containsNUL(source) || !filepath.IsAbs(source) || containsDotDot(source) {
		return "", fmt.Errorf("invalid source path %q", source)
	}
	if filepath.Clean(source) != source {
		return "", fmt.Errorf("source path %q is not clean", source)
	}
	home, err := canonicalRealHome(realHome)
	if err != nil {
		return "", err
	}
	canon, err := filepath.EvalSymlinks(source)
	if err != nil {
		return "", fmt.Errorf("resolve source %q: %w", source, err)
	}
	canon = filepath.Clean(canon)
	rel, err := filepath.Rel(home, canon)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("source %q is not under real home %q", source, realHome)
	}
	if isSensitiveRel(rel) {
		return "", fmt.Errorf("source %q is a sensitive path", source)
	}
	info, err := os.Stat(canon)
	if err != nil {
		return "", fmt.Errorf("stat source %q: %w", source, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("source %q is not a directory", source)
	}
	return canon, nil
}

func validTarget(target string) error {
	if target == "" || containsNUL(target) || !filepath.IsAbs(target) || containsDotDot(target) {
		return fmt.Errorf("invalid target path %q", target)
	}
	if filepath.Clean(target) != target || target == "/" {
		return fmt.Errorf("invalid target path %q", target)
	}
	for _, reserved := range []string{
		"/run/host", "/run/user", "/run", "/proc", "/sys", "/dev",
		"/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64",
		"/boot", "/var", "/tmp", "/root",
	} {
		if target == reserved || strings.HasPrefix(target, reserved+"/") {
			return fmt.Errorf("target path %q is reserved", target)
		}
	}
	// Reject /home and a top-level home directory target (for example
	// /home/alice) so a share cannot shadow the container home; subfolders
	// under a user home are allowed.
	if target == "/home" {
		return fmt.Errorf("target path %q is reserved", target)
	}
	if strings.HasPrefix(target, "/home/") {
		rest := strings.TrimPrefix(target, "/home/")
		if rest != "" && !strings.Contains(rest, "/") {
			return fmt.Errorf("target path %q is reserved", target)
		}
	}
	return nil
}

func validateVolume(v VolumeMount, realHome string) (string, error) {
	canon, err := canonicalSource(v.Source, realHome)
	if err != nil {
		return "", err
	}
	if err := validTarget(v.Target); err != nil {
		return "", err
	}
	return canon, nil
}
