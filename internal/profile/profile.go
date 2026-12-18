// Package profile defines the versioned toolbox profile schema and the
// per-container profile snapshot. Schema v2 has three profiles: default
// (isolated dotfiles plus visible home folders shared read-write by default),
// strict (isolated dotfiles, no automatic host folders), and classic
// (upstream Distrobox opt-in with explicitly flagged reduced isolation).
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
	Version = 2

	// ProfileDefault is the new default profile: isolated dotfiles plus
	// configured visible host folders.
	ProfileDefault = "default"
	// ProfileStrict is the isolated profile with zero automatic shares.
	ProfileStrict = "strict"
	// ProfileClassic opts into the existing full host-sharing behavior.
	ProfileClassic = "classic"
	// ProfileIsolated is the legacy v1 name, accepted as a compatibility
	// alias for strict in --profile and legacy labels/snapshots.
	ProfileIsolated = "isolated"

	NetworkPasta = "pasta"
	NetworkHost  = "host"

	HomeModeIsolated = "isolated"
	HomeModeHost     = "host"

	DBusModeProxy = "proxy"
	DBusModeNone  = "none"

	// IsolationReduced is the explicit classic profile metadata flag.
	IsolationReduced = "reduced"

	// DefaultShmSize is the default container /dev/shm size.
	DefaultShmSize = "512m"

	maxVolumes     = 32
	maxDBusAllow   = 64
	maxDBusNameLen = 255
	maxShmSizeLen  = 32
)

var (
	dbusNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(\.[A-Za-z_][A-Za-z0-9_-]*)+$`)
	userNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,63}$`)
	shmSizeRe   = regexp.MustCompile(`^[1-9][0-9]*(?:[bB]|[kKmMgG](?:[iI]?[bB])?)$`)
	profileList = []string{ProfileDefault, ProfileStrict, ProfileClassic}
)

// IsSandboxProfile reports whether kind names a non-classic sandbox profile
// (including the legacy v1 isolated name).
func IsSandboxProfile(kind string) bool {
	switch kind {
	case ProfileDefault, ProfileStrict, ProfileIsolated:
		return true
	default:
		return false
	}
}

// NormalizeProfileName maps the legacy isolated alias to strict.
func NormalizeProfileName(kind string) string {
	if kind == ProfileIsolated {
		return ProfileStrict
	}
	return kind
}

// ValidProfileName reports whether kind is a canonical profile name.
func ValidProfileName(kind string) bool {
	for _, p := range profileList {
		if kind == p {
			return true
		}
	}
	return false
}

// defaultDBusTalkAllowlist is the default filtered-proxy talk policy for
// sandbox containers (Flatpak-style --talk rules; --own is opt-in).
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
// bus access is never allowed in sandbox mode.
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

// ValidateShmSize validates a podman --shm-size value: a positive integer
// with a supported unit suffix (for example 512m).
func ValidateShmSize(size string) error {
	if size == "" || len(size) > maxShmSizeLen || !shmSizeRe.MatchString(size) {
		return fmt.Errorf("invalid shm_size %q (want a positive size with unit, e.g. \"512m\")", size)
	}
	return nil
}

// Profile is the user toolbox profile configuration stored under
// $SNAP_USER_COMMON/config/toolbox-profile.json.
type Profile struct {
	Version        int            `json:"version"`
	DefaultProfile string         `json:"default_profile"`
	Default        SandboxProfile `json:"default"`
	Strict         SandboxProfile `json:"strict"`
	Classic        ClassicProfile `json:"classic"`
}

// ClassicProfile is the classic profile preset. It intentionally has no
// sandbox isolation knobs: classic uses the upstream Distrobox create/enter
// path with full host sharing. Isolation explicitly records the reduced
// isolation caveat for Settings UIs and migrations.
type ClassicProfile struct {
	Preset    string `json:"preset"`
	Isolation string `json:"isolation"`
}

// SandboxProfile is the hardened non-classic profile configuration.
type SandboxProfile struct {
	Network      string          `json:"network"`
	ShmSize      string          `json:"shm_size"`
	Home         HomeProfile     `json:"home"`
	Display      DisplayProfile  `json:"display"`
	Audio        AudioProfile    `json:"audio"`
	Devices      DevicesProfile  `json:"devices"`
	DBus         DBusProfile     `json:"dbus"`
	SSHAgent     SSHAgentProfile `json:"ssh_agent"`
	Privileged   bool            `json:"privileged"`
	ExtraVolumes []VolumeMount   `json:"extra_volumes,omitempty"`
}

// IsolatedProfile is retained as an alias for the v2 sandbox profile.
type IsolatedProfile = SandboxProfile

// HomeProfile controls the container home directory and directory shares.
type HomeProfile struct {
	Mode   string  `json:"mode"`
	Shares []Share `json:"shares"`
}

// VolumeMount is the legacy v1 volume entry, kept for v1 migration and
// legacy snapshot compatibility. New v2 profiles use HomeProfile.Shares.
type VolumeMount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
}

// SSHAgentProfile is a schema stub for a future mediated SSH agent proxy.
// Enabling it is rejected until a proxy exists; the host agent socket is
// never mounted.
type SSHAgentProfile struct {
	Enabled bool `json:"enabled"`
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

// DBusProfile is the filtered D-Bus proxy policy for sandbox containers.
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

// Default returns the built-in schema v2 defaults with the "default"
// profile selected.
func Default() Profile {
	return Profile{
		Version:        Version,
		DefaultProfile: ProfileDefault,
		Default:        DefaultDefault(),
		Strict:         DefaultStrict(),
		Classic: ClassicProfile{
			Preset:    ProfileClassic,
			Isolation: IsolationReduced,
		},
	}
}

// DefaultStrict returns the strict sandbox profile defaults: isolated
// dotfiles with zero automatic host folder shares.
func DefaultStrict() SandboxProfile {
	return SandboxProfile{
		Network: NetworkPasta,
		ShmSize: DefaultShmSize,
		Home: HomeProfile{
			Mode:   HomeModeIsolated,
			Shares: []Share{},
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
		SSHAgent:     SSHAgentProfile{Enabled: false},
		Privileged:   false,
		ExtraVolumes: []VolumeMount{},
	}
}

// DefaultDefault returns the default sandbox profile defaults: isolated
// dotfiles plus the visible host home folders mounted read-write at
// matching /home/<user>/<Folder> paths.
func DefaultDefault() SandboxProfile {
	p := DefaultStrict()
	p.Home.Shares = DefaultHomeShares()
	return p
}

// DefaultIsolated returns the legacy isolated profile defaults (now strict).
func DefaultIsolated() SandboxProfile {
	return DefaultStrict()
}

// SandboxFor returns the configured sandbox profile for kind.
func (p Profile) SandboxFor(kind string) (SandboxProfile, error) {
	switch kind {
	case ProfileDefault:
		return p.Default, nil
	case ProfileStrict, ProfileIsolated:
		return p.Strict, nil
	default:
		return SandboxProfile{}, fmt.Errorf("invalid sandbox profile %q (want default or strict)", kind)
	}
}

func normalizeSandbox(sp *SandboxProfile) {
	if sp.Home.Shares == nil {
		sp.Home.Shares = []Share{}
	}
	if sp.ExtraVolumes == nil {
		sp.ExtraVolumes = []VolumeMount{}
	}
	if sp.DBus.Allow == nil {
		sp.DBus.Allow = DefaultDBusTalkAllowlist()
	}
	if sp.DBus.Own == nil {
		sp.DBus.Own = []string{}
	}
	if sp.ShmSize == "" {
		sp.ShmSize = DefaultShmSize
	}
}

func normalize(p *Profile) {
	normalizeSandbox(&p.Default)
	normalizeSandbox(&p.Strict)
	if p.Classic.Preset == "" {
		p.Classic.Preset = ProfileClassic
	}
	if p.Classic.Isolation == "" {
		p.Classic.Isolation = IsolationReduced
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

// v1 schema structures used only for in-memory migration.
type v1Profile struct {
	Version        int               `json:"version"`
	DefaultProfile string            `json:"default_profile"`
	Isolated       v1IsolatedProfile `json:"isolated"`
	Classic        v1ClassicProfile  `json:"classic"`
}

type v1ClassicProfile struct {
	Preset string `json:"preset"`
}

type v1IsolatedProfile struct {
	Network      string         `json:"network"`
	Home         v1HomeProfile  `json:"home"`
	Display      DisplayProfile `json:"display"`
	Audio        AudioProfile   `json:"audio"`
	Devices      DevicesProfile `json:"devices"`
	DBus         DBusProfile    `json:"dbus"`
	Privileged   bool           `json:"privileged"`
	ExtraVolumes []VolumeMount  `json:"extra_volumes"`
}

type v1HomeProfile struct {
	Mode   string        `json:"mode"`
	Shares []VolumeMount `json:"shares"`
}

func v1DefaultIsolated() v1IsolatedProfile {
	return v1IsolatedProfile{
		Network: NetworkPasta,
		Home: v1HomeProfile{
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

func migrateV1Volume(v VolumeMount, realHome string, label string) (Share, error) {
	mode := ShareModeRW
	if v.ReadOnly {
		mode = ShareModeRO
	}
	share := Share{Source: v.Source, Mode: mode, Target: v.Target}
	// Resolve without the explicit target to find the canonical
	// path-preserving target.
	plain := Share{Source: v.Source, Mode: mode}
	plainResolved, err := resolveShare(plain, realHome)
	if err != nil {
		return Share{}, fmt.Errorf("migrate v1 %s: %w", label, err)
	}
	if v.Target == "" || v.Target == plainResolved.Target {
		return Share{Source: v.Source, Mode: mode, Target: v.Target}, nil
	}
	// A v1 target that passed v1 validation but is not path-preserving is
	// preserved as an explicit legacy target instead of silently changing or
	// exposing it. Its source is still validated as a home directory.
	share.Legacy = true
	if _, err := resolveShare(share, realHome); err != nil {
		return Share{}, fmt.Errorf("migrate v1 %s: %w", label, err)
	}
	return share, nil
}

func migrateV1(data []byte, realHome string) (Profile, error) {
	v1 := v1Profile{
		Version:        1,
		DefaultProfile: ProfileIsolated,
		Isolated:       v1DefaultIsolated(),
		Classic:        v1ClassicProfile{Preset: ProfileClassic},
	}
	if err := decodeStrict(data, &v1); err != nil {
		return Profile{}, err
	}
	var defaultProfile string
	switch v1.DefaultProfile {
	case "", ProfileIsolated:
		defaultProfile = ProfileStrict
	case ProfileClassic:
		defaultProfile = ProfileClassic
	default:
		return Profile{}, fmt.Errorf("invalid v1 default_profile %q (want isolated or classic)", v1.DefaultProfile)
	}
	if v1.Isolated.Home.Mode != HomeModeIsolated {
		return Profile{}, fmt.Errorf("v1 home mode %q is not supported in non-classic schema v2 (use isolated or select classic)", v1.Isolated.Home.Mode)
	}
	sp := SandboxProfile{
		Network: v1.Isolated.Network,
		ShmSize: DefaultShmSize,
		Home: HomeProfile{
			Mode:   HomeModeIsolated,
			Shares: []Share{},
		},
		Display:      v1.Isolated.Display,
		Audio:        v1.Isolated.Audio,
		Devices:      v1.Isolated.Devices,
		DBus:         v1.Isolated.DBus,
		SSHAgent:     SSHAgentProfile{Enabled: false},
		Privileged:   v1.Isolated.Privileged,
		ExtraVolumes: []VolumeMount{},
	}
	for i, v := range v1.Isolated.Home.Shares {
		share, err := migrateV1Volume(v, realHome, fmt.Sprintf("home.shares[%d]", i))
		if err != nil {
			return Profile{}, err
		}
		sp.Home.Shares = append(sp.Home.Shares, share)
	}
	for i, v := range v1.Isolated.ExtraVolumes {
		share, err := migrateV1Volume(v, realHome, fmt.Sprintf("extra_volumes[%d]", i))
		if err != nil {
			return Profile{}, err
		}
		sp.Home.Shares = append(sp.Home.Shares, share)
	}
	p := Default()
	p.DefaultProfile = defaultProfile
	p.Strict = sp
	normalize(&p)
	if err := p.Validate(realHome); err != nil {
		return Profile{}, err
	}
	return p, nil
}

// Load reads and validates a profile configuration. A missing file returns
// the built-in schema v2 defaults. Version 1 configs are migrated in memory
// (old isolated -> strict, old default_profile isolated -> strict) without
// rewriting the file.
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
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return Profile{}, fmt.Errorf("parse profile config %s: %w", path, err)
	}
	versionRaw, ok := raw["version"]
	if !ok {
		return Profile{}, fmt.Errorf("parse profile config %s: missing schema version", path)
	}
	var version int
	if err := json.Unmarshal(versionRaw, &version); err != nil {
		return Profile{}, fmt.Errorf("parse profile config %s: invalid schema version: %w", path, err)
	}
	switch version {
	case 1:
		p, err = migrateV1(data, realHome)
		if err != nil {
			return Profile{}, fmt.Errorf("migrate profile config %s: %w", path, err)
		}
		return p, nil
	case Version:
		p = Default()
		if err := decodeStrict(data, &p); err != nil {
			return Profile{}, fmt.Errorf("parse profile config %s: %w", path, err)
		}
		normalize(&p)
		if err := p.Validate(realHome); err != nil {
			return Profile{}, fmt.Errorf("validate profile config %s: %w", path, err)
		}
		return p, nil
	default:
		return Profile{}, fmt.Errorf("unsupported profile schema version %d (want %d or legacy 1)", version, Version)
	}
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

func rejectLegacyShares(shares []Share, label string) error {
	for i, s := range shares {
		if s.Legacy {
			return fmt.Errorf("%s[%d]: legacy v1 share target %q cannot be serialized in schema v2", label, i, s.Target)
		}
	}
	return nil
}

// Save atomically writes a profile configuration (mode 0600). Schema v2
// cannot persist v1-migrated non-path-preserving shares.
func Save(path string, p Profile) error {
	if err := rejectLegacyShares(p.Default.Home.Shares, "default.home.shares"); err != nil {
		return err
	}
	if err := rejectLegacyShares(p.Strict.Home.Shares, "strict.home.shares"); err != nil {
		return err
	}
	normalize(&p)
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
	case ProfileDefault, ProfileStrict, ProfileClassic:
	default:
		return fmt.Errorf("invalid default_profile %q (want default, strict or classic)", p.DefaultProfile)
	}
	switch p.Classic.Preset {
	case "", ProfileClassic:
	default:
		return fmt.Errorf("invalid classic preset %q", p.Classic.Preset)
	}
	switch p.Classic.Isolation {
	case "", IsolationReduced:
	default:
		return fmt.Errorf("invalid classic isolation %q (want %q)", p.Classic.Isolation, IsolationReduced)
	}
	if err := p.Default.Validate(realHome); err != nil {
		return fmt.Errorf("default profile: %w", err)
	}
	if err := p.Strict.Validate(realHome); err != nil {
		return fmt.Errorf("strict profile: %w", err)
	}
	return nil
}

// Validate checks a sandbox profile's fields and share paths.
func (sp SandboxProfile) Validate(realHome string) error {
	switch sp.Network {
	case NetworkPasta, NetworkHost:
	default:
		return fmt.Errorf("invalid network %q (want pasta or host)", sp.Network)
	}
	if err := ValidateShmSize(sp.ShmSize); err != nil {
		return err
	}
	if sp.Home.Mode != HomeModeIsolated {
		if sp.Home.Mode == HomeModeHost {
			return errors.New("home mode \"host\" is not allowed in non-classic profiles; use classic for full host sharing")
		}
		return fmt.Errorf("invalid home mode %q (want isolated)", sp.Home.Mode)
	}
	if sp.SSHAgent.Enabled {
		return errors.New("ssh_agent.enabled is not implemented yet (no SSH agent proxy; the host SSH agent is never mounted)")
	}
	if sp.Privileged {
		return errors.New("privileged mode is not allowed in sandbox profiles")
	}
	if sp.Devices.Input {
		return errors.New("raw input devices are not allowed in sandbox profiles")
	}
	switch sp.DBus.Mode {
	case DBusModeProxy, DBusModeNone:
	default:
		return fmt.Errorf("invalid dbus mode %q (want proxy or none)", sp.DBus.Mode)
	}
	if len(sp.DBus.Allow) > maxDBusAllow {
		return fmt.Errorf("dbus allowlist has %d entries (max %d)", len(sp.DBus.Allow), maxDBusAllow)
	}
	if len(sp.DBus.Own) > maxDBusAllow {
		return fmt.Errorf("dbus own list has %d entries (max %d)", len(sp.DBus.Own), maxDBusAllow)
	}
	seenDBus := map[string]bool{}
	for _, name := range sp.DBus.Allow {
		if err := validateDBusPolicyName(name); err != nil {
			return fmt.Errorf("dbus allowlist: %w", err)
		}
		if seenDBus[name] {
			return fmt.Errorf("duplicate dbus allowlist name %q", name)
		}
		seenDBus[name] = true
	}
	seenOwn := map[string]bool{}
	for _, name := range sp.DBus.Own {
		if err := validateDBusPolicyName(name); err != nil {
			return fmt.Errorf("dbus own list: %w", err)
		}
		if seenOwn[name] {
			return fmt.Errorf("duplicate dbus own name %q", name)
		}
		seenOwn[name] = true
	}
	if len(sp.ExtraVolumes) > 0 {
		return errors.New("extra_volumes is not supported in schema v2; add directory shares to home.shares")
	}
	if len(sp.Home.Shares) > maxVolumes {
		return fmt.Errorf("too many home shares (%d, max %d)", len(sp.Home.Shares), maxVolumes)
	}
	if realHome == "" {
		if err := ValidateShareSyntax(sp.Home.Shares); err != nil {
			return fmt.Errorf("home.shares: %w", err)
		}
		return nil
	}
	if _, err := ResolveShares(realHome, sp.Home.Shares); err != nil {
		return fmt.Errorf("home.shares: %w", err)
	}
	return nil
}

// CanonicalizeSandbox returns a copy of sp with every share source resolved
// to its canonical path after validation, deterministically ordered.
func CanonicalizeSandbox(sp SandboxProfile, realHome string) (SandboxProfile, error) {
	if err := sp.Validate(realHome); err != nil {
		return SandboxProfile{}, err
	}
	out := sp
	out.DBus.Allow = append([]string(nil), sp.DBus.Allow...)
	out.DBus.Own = append([]string(nil), sp.DBus.Own...)
	shares, err := CanonicalizeShares(realHome, sp.Home.Shares)
	if err != nil {
		return SandboxProfile{}, err
	}
	out.Home.Shares = shares
	out.ExtraVolumes = []VolumeMount{}
	normalizeSandbox(&out)
	return out, nil
}

// Canonicalize returns a copy of the profile with every share source
// resolved to its canonical path after validation.
func (p Profile) Canonicalize(realHome string) (Profile, error) {
	if err := p.Validate(realHome); err != nil {
		return Profile{}, err
	}
	out := p
	out.Classic = p.Classic
	var err error
	if out.Default, err = CanonicalizeSandbox(p.Default, realHome); err != nil {
		return Profile{}, fmt.Errorf("default profile: %w", err)
	}
	if out.Strict, err = CanonicalizeSandbox(p.Strict, realHome); err != nil {
		return Profile{}, fmt.Errorf("strict profile: %w", err)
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
	case "snap", "bin":
		return true
	}
	return false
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
