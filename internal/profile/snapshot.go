package profile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Runtime records the host-side feature decisions made when an isolated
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
	Version   int              `json:"version"`
	Container string           `json:"container"`
	Profile   string           `json:"profile"`
	Image     string           `json:"image,omitempty"`
	Isolated  *IsolatedProfile `json:"isolated,omitempty"`
	Runtime   *Runtime         `json:"runtime,omitempty"`
}

// NewIsolatedSnapshot builds a snapshot for an isolated container.
func NewIsolatedSnapshot(container, image string, isolated IsolatedProfile, runtime Runtime) Snapshot {
	iso := isolated
	iso.Home.Shares = append([]VolumeMount(nil), isolated.Home.Shares...)
	iso.ExtraVolumes = append([]VolumeMount(nil), isolated.ExtraVolumes...)
	iso.DBus.Allow = append([]string(nil), isolated.DBus.Allow...)
	normalizeProfile(&iso)
	rt := runtime
	return Snapshot{
		Version:   Version,
		Container: container,
		Profile:   ProfileIsolated,
		Image:     image,
		Isolated:  &iso,
		Runtime:   &rt,
	}
}

func normalizeProfile(ip *IsolatedProfile) {
	if ip.Home.Shares == nil {
		ip.Home.Shares = []VolumeMount{}
	}
	if ip.ExtraVolumes == nil {
		ip.ExtraVolumes = []VolumeMount{}
	}
	if ip.DBus.Allow == nil {
		ip.DBus.Allow = DefaultDBusTalkAllowlist()
	}
	if ip.DBus.Own == nil {
		ip.DBus.Own = []string{}
	}
}

// LoadSnapshot reads and validates a container profile snapshot. The caller
// supplies the expected container name and real home for validation.
func LoadSnapshot(path, container, realHome string) (Snapshot, error) {
	if path == "" {
		return Snapshot{}, errors.New("snapshot path is empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Snapshot{}, err
	}
	var s Snapshot
	if err := decodeStrict(data, &s); err != nil {
		return Snapshot{}, fmt.Errorf("parse profile snapshot %s: %w", path, err)
	}
	if err := s.Validate(container, realHome); err != nil {
		return Snapshot{}, fmt.Errorf("validate profile snapshot %s: %w", path, err)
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

// Validate checks snapshot structure and the embedded isolated profile.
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
	case ProfileIsolated:
		if s.Isolated == nil {
			return errors.New("isolated snapshot is missing isolated profile")
		}
		normalizeProfile(s.Isolated)
		if err := s.Isolated.Validate(realHome); err != nil {
			return err
		}
		if s.Runtime == nil {
			return errors.New("isolated snapshot is missing runtime information")
		}
		if err := s.Runtime.Validate(); err != nil {
			return err
		}
	case ProfileClassic:
		if s.Isolated != nil {
			return errors.New("classic snapshot unexpectedly contains isolated profile")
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
		return fmt.Errorf("invalid runtime X11 display %q", r.X11Display)
	}
	return nil
}
