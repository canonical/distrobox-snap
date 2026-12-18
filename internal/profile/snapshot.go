package profile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Runtime records the host-side feature decisions made when a sandbox
// container was created. It is needed by the direct podman exec path to
// rewrite session environment variables to container paths that actually
// exist in the container mounts.
type Runtime struct {
	UID            int    `json:"uid"`
	User           string `json:"user"`
	UserHome       string `json:"user_home"`
	HostHome       string `json:"host_home,omitempty"`
	WaylandDisplay string `json:"wayland_display,omitempty"`
	X11Display     string `json:"x11_display,omitempty"`
	PipeWire       bool   `json:"pipewire,omitempty"`
	Pulse          bool   `json:"pulse,omitempty"`
}

// Snapshot is the per-container effective profile stored under
// $SNAP_USER_COMMON/containers/<slug>/profile.json.
type Snapshot struct {
	Version    int             `json:"version"`
	Container  string          `json:"container"`
	Profile    string          `json:"profile"`
	Image      string          `json:"image,omitempty"`
	Sandbox    *SandboxProfile `json:"sandbox,omitempty"`
	Runtime    *Runtime        `json:"runtime,omitempty"`
	ConfigHash string          `json:"config_hash,omitempty"`
	// Legacy is set in memory only for v1 snapshots migrated by LoadSnapshot;
	// legacy containers are never automatically recreated.
	Legacy bool `json:"-"`
}

// NewSnapshot builds a schema v2 snapshot for a sandbox container.
func NewSnapshot(container, image, kind string, sandbox SandboxProfile, runtime Runtime, configHash string) Snapshot {
	sp := sandbox
	sp.Home.Shares = append([]Share(nil), sandbox.Home.Shares...)
	sp.ExtraVolumes = []VolumeMount{}
	sp.DBus.Allow = append([]string(nil), sandbox.DBus.Allow...)
	sp.DBus.Own = append([]string(nil), sandbox.DBus.Own...)
	normalizeSandbox(&sp)
	kind = NormalizeProfileName(kind)
	rt := runtime
	return Snapshot{
		Version:    Version,
		Container:  container,
		Profile:    kind,
		Image:      image,
		Sandbox:    &sp,
		Runtime:    &rt,
		ConfigHash: configHash,
	}
}

// NewIsolatedSnapshot is the legacy helper for a strict sandbox snapshot.
func NewIsolatedSnapshot(container, image string, isolated IsolatedProfile, runtime Runtime) Snapshot {
	return NewSnapshot(container, image, ProfileStrict, isolated, runtime, "")
}

type snapshotFileV2 struct {
	Version    int             `json:"version"`
	Container  string          `json:"container"`
	Profile    string          `json:"profile"`
	Image      string          `json:"image,omitempty"`
	Sandbox    *SandboxProfile `json:"sandbox,omitempty"`
	Isolated   *SandboxProfile `json:"isolated,omitempty"`
	Runtime    *Runtime        `json:"runtime,omitempty"`
	ConfigHash string          `json:"config_hash,omitempty"`
}

type v1Snapshot struct {
	Version   int                `json:"version"`
	Container string             `json:"container"`
	Profile   string             `json:"profile"`
	Image     string             `json:"image,omitempty"`
	Isolated  *v1IsolatedProfile `json:"isolated,omitempty"`
	Runtime   *Runtime           `json:"runtime,omitempty"`
}

func migrateV1SnapshotVolume(v VolumeMount, realHome string) (Share, error) {
	mode := ShareModeRW
	if v.ReadOnly {
		mode = ShareModeRO
	}
	share := Share{Source: v.Source, Mode: mode, Target: v.Target}
	if v.Target == "" {
		return share, nil
	}
	// Validate source and target syntactically; old validated targets may not
	// be path-preserving but are preserved for existing containers.
	plain := Share{Source: v.Source, Mode: mode}
	r, err := resolveShare(plain, realHome)
	if err != nil {
		return Share{}, err
	}
	expectedTarget := r.Target
	if v.Target != expectedTarget {
		share.Legacy = true
	}
	if _, err := resolveShare(share, realHome); err != nil {
		return Share{}, err
	}
	return share, nil
}

func migrateSnapshotV1(raw v1Snapshot, realHome string) (Snapshot, error) {
	if raw.Profile == ProfileClassic {
		if raw.Isolated != nil {
			return Snapshot{}, errors.New("classic snapshot unexpectedly contains isolated profile")
		}
		if raw.Runtime != nil {
			if err := raw.Runtime.Validate(); err != nil {
				return Snapshot{}, err
			}
		}
		return Snapshot{
			Version:   Version,
			Container: raw.Container,
			Profile:   ProfileClassic,
			Image:     raw.Image,
			Runtime:   raw.Runtime,
			Legacy:    true,
		}, nil
	}
	if raw.Profile != ProfileIsolated && raw.Profile != ProfileStrict && raw.Profile != ProfileDefault {
		return Snapshot{}, fmt.Errorf("invalid snapshot profile %q", raw.Profile)
	}
	if raw.Isolated == nil {
		return Snapshot{}, errors.New("isolated snapshot is missing isolated profile")
	}
	if raw.Isolated.Home.Mode != HomeModeIsolated {
		return Snapshot{}, fmt.Errorf("v1 snapshot home mode %q is not supported in non-classic schema v2", raw.Isolated.Home.Mode)
	}
	kind := ProfileStrict
	if raw.Profile == ProfileDefault {
		kind = ProfileDefault
	}
	sp := SandboxProfile{
		Network: raw.Isolated.Network,
		ShmSize: DefaultShmSize,
		Home: HomeProfile{
			Mode:   HomeModeIsolated,
			Shares: []Share{},
		},
		Display:      raw.Isolated.Display,
		Audio:        raw.Isolated.Audio,
		Devices:      raw.Isolated.Devices,
		DBus:         raw.Isolated.DBus,
		SSHAgent:     SSHAgentProfile{Enabled: false},
		Privileged:   raw.Isolated.Privileged,
		ExtraVolumes: []VolumeMount{},
	}
	for _, v := range raw.Isolated.Home.Shares {
		share, err := migrateV1SnapshotVolume(v, realHome)
		if err != nil {
			return Snapshot{}, fmt.Errorf("migrate snapshot home share: %w", err)
		}
		sp.Home.Shares = append(sp.Home.Shares, share)
	}
	for _, v := range raw.Isolated.ExtraVolumes {
		share, err := migrateV1SnapshotVolume(v, realHome)
		if err != nil {
			return Snapshot{}, fmt.Errorf("migrate snapshot extra volume: %w", err)
		}
		share.Legacy = true
		sp.Home.Shares = append(sp.Home.Shares, share)
	}
	normalizeSandbox(&sp)
	if raw.Runtime == nil {
		return Snapshot{}, errors.New("isolated snapshot is missing runtime information")
	}
	if err := raw.Runtime.Validate(); err != nil {
		return Snapshot{}, err
	}
	s := Snapshot{
		Version:   Version,
		Container: raw.Container,
		Profile:   kind,
		Image:     raw.Image,
		Sandbox:   &sp,
		Runtime:   raw.Runtime,
		// Legacy v1 snapshots have no config hash so they are never
		// automatically recreated.
		ConfigHash: "",
		Legacy:     true,
	}
	if err := s.Validate(raw.Container, realHome); err != nil {
		return Snapshot{}, err
	}
	return s, nil
}

// LoadSnapshot reads and validates a container profile snapshot. Version 1
// snapshots (profile isolated, isolated block, runtime) are accepted and
// converted in memory to strict schema v2 without marking them for
// automatic recreation.
func LoadSnapshot(path, container, realHome string) (Snapshot, error) {
	if path == "" {
		return Snapshot{}, errors.New("snapshot path is empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Snapshot{}, err
	}
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return Snapshot{}, fmt.Errorf("parse profile snapshot %s: %w", path, err)
	}
	var s Snapshot
	switch header.Version {
	case 1:
		var raw v1Snapshot
		if err := decodeStrict(data, &raw); err != nil {
			return Snapshot{}, fmt.Errorf("parse profile snapshot %s: %w", path, err)
		}
		s, err = migrateSnapshotV1(raw, realHome)
		if err != nil {
			return Snapshot{}, fmt.Errorf("validate profile snapshot %s: %w", path, err)
		}
	case Version:
		var raw snapshotFileV2
		if err := decodeStrict(data, &raw); err != nil {
			return Snapshot{}, fmt.Errorf("parse profile snapshot %s: %w", path, err)
		}
		s = Snapshot{
			Version:    raw.Version,
			Container:  raw.Container,
			Profile:    raw.Profile,
			Image:      raw.Image,
			Sandbox:    raw.Sandbox,
			Runtime:    raw.Runtime,
			ConfigHash: raw.ConfigHash,
		}
		if s.Sandbox == nil && raw.Isolated != nil {
			s.Sandbox = raw.Isolated
		}
		if s.Profile == ProfileIsolated {
			s.Profile = ProfileStrict
			s.Legacy = true
		}
		if s.Sandbox != nil {
			for i := range s.Sandbox.Home.Shares {
				sh := &s.Sandbox.Home.Shares[i]
				if sh.Target == "" || sh.Legacy {
					continue
				}
				plain := *sh
				plain.Target = ""
				plain.Legacy = false
				if r, rerr := resolveShare(plain, realHome); rerr == nil && sh.Target != r.Target {
					// Persisted legacy v1 target on an otherwise v2
					// snapshot (the in-memory Legacy flag is not serialized).
					sh.Legacy = true
				}
			}
		}
		if err := s.Validate(container, realHome); err != nil {
			return Snapshot{}, fmt.Errorf("validate profile snapshot %s: %w", path, err)
		}
	default:
		return Snapshot{}, fmt.Errorf("unsupported snapshot version %d (want %d or legacy 1)", header.Version, Version)
	}
	if container != "" && s.Container != container {
		return Snapshot{}, fmt.Errorf("validate profile snapshot %s: snapshot container %q does not match %q", path, s.Container, container)
	}
	return s, nil
}

// SaveSnapshot atomically writes a snapshot (mode 0600).
func SaveSnapshot(path string, s Snapshot) error {
	if path == "" {
		return errors.New("snapshot path is empty")
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomic(path, data, 0o600)
}

// Validate checks snapshot structure and the embedded sandbox profile.
func (s Snapshot) Validate(container, realHome string) error {
	if s.Version != Version {
		return fmt.Errorf("unsupported snapshot version %d (want %d)", s.Version, Version)
	}
	if container != "" && s.Container != container {
		return fmt.Errorf("snapshot container %q does not match %q", s.Container, container)
	}
	if s.Container == "" || strings.ContainsAny(s.Container, "/\x00\r\n") {
		return fmt.Errorf("invalid snapshot container %q", s.Container)
	}
	switch s.Profile {
	case ProfileDefault, ProfileStrict, ProfileIsolated:
		if s.Sandbox == nil {
			return errors.New("sandbox snapshot is missing sandbox profile")
		}
		sp := *s.Sandbox
		sp.Home.Shares = append([]Share(nil), s.Sandbox.Home.Shares...)
		sp.ExtraVolumes = append([]VolumeMount(nil), s.Sandbox.ExtraVolumes...)
		sp.DBus.Allow = append([]string(nil), s.Sandbox.DBus.Allow...)
		sp.DBus.Own = append([]string(nil), s.Sandbox.DBus.Own...)
		normalizeSandbox(&sp)
		if err := sp.Validate(realHome); err != nil {
			return err
		}
		if s.Runtime == nil {
			return errors.New("sandbox snapshot is missing runtime information")
		}
		if err := s.Runtime.Validate(); err != nil {
			return err
		}
	case ProfileClassic:
		if s.Sandbox != nil {
			return errors.New("classic snapshot unexpectedly contains sandbox profile")
		}
		if s.Runtime != nil {
			if err := s.Runtime.Validate(); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("invalid snapshot profile %q", s.Profile)
	}
	return nil
}

// Validate checks runtime metadata.
func (r Runtime) Validate() error {
	if r.UID < 0 {
		return fmt.Errorf("invalid runtime uid %d", r.UID)
	}
	if r.User == "" || strings.ContainsAny(r.User, "/: \t\x00\r\n") {
		return fmt.Errorf("invalid runtime user %q", r.User)
	}
	if !filepath.IsAbs(r.UserHome) || filepath.Clean(r.UserHome) != r.UserHome || containsNUL(r.UserHome) {
		return fmt.Errorf("invalid runtime user home %q", r.UserHome)
	}
	if r.WaylandDisplay != "" && (strings.ContainsAny(r.WaylandDisplay, "/\x00\r\n") || strings.Contains(r.WaylandDisplay, "..")) {
		return fmt.Errorf("invalid runtime wayland display %q", r.WaylandDisplay)
	}
	if r.X11Display != "" && (strings.ContainsAny(r.X11Display, " \t\x00\r\n") || !strings.Contains(r.X11Display, ":")) {
		return fmt.Errorf("invalid runtime x11 display %q", r.X11Display)
	}
	return nil
}
