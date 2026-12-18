package isolated

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/canonical/distrobox-snap/internal/profile"
)

// ReconcileAction describes what must be done to apply an effective profile
// change to an existing container.
type ReconcileAction string

const (
	// ReconcileNone leaves the existing container untouched.
	ReconcileNone ReconcileAction = "none"
	// ReconcileRecreate removes and recreates the container with the same
	// name/image, preserving the private home directory.
	ReconcileRecreate ReconcileAction = "recreate"
)

// ReconcilePlan is the deterministic reconciliation decision for one
// existing sandbox container. Podman cannot change container mounts or
// --shm-size on an existing container; changes therefore require recreating
// it from the same image with the private home preserved.
type ReconcilePlan struct {
	Action    ReconcileAction
	Reason    string
	Kind      string
	OldHash   string
	NewHash   string
	Sandbox   profile.SandboxProfile
	Shares    []profile.ResolvedShare
	Image     string
	Container string
	Legacy    bool
}

type fingerprintShare struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Mode   string `json:"mode"`
	Exists bool   `json:"exists"`
}

type configFingerprint struct {
	Version    int                     `json:"version"`
	Kind       string                  `json:"kind"`
	Network    string                  `json:"network"`
	ShmSize    string                  `json:"shm_size"`
	HomeMode   string                  `json:"home_mode"`
	Display    profile.DisplayProfile  `json:"display"`
	Audio      profile.AudioProfile    `json:"audio"`
	Devices    profile.DevicesProfile  `json:"devices"`
	DBus       profile.DBusProfile     `json:"dbus"`
	SSHAgent   profile.SSHAgentProfile `json:"ssh_agent"`
	Privileged bool                    `json:"privileged"`
	Shares     []fingerprintShare      `json:"shares"`
}

// ComputeConfigHash returns a deterministic hash of the container-creation
// relevant effective sandbox profile and its resolved share state (including
// whether each configured host directory currently exists). Missing
// directories appearing/disappearing, per-folder ro/rw changes, share
// additions/removals and other create-time config changes all change the
// hash; an identical configuration does not.
func ComputeConfigHash(realHome, kind string, sp profile.SandboxProfile) (string, error) {
	kind = profile.NormalizeProfileName(kind)
	if kind != profile.ProfileDefault && kind != profile.ProfileStrict {
		return "", fmt.Errorf("config hash: invalid sandbox profile %q", kind)
	}
	canonical, err := profile.CanonicalizeSandbox(sp, realHome)
	if err != nil {
		return "", err
	}
	resolved, err := profile.ResolveShares(realHome, canonical.Home.Shares)
	if err != nil {
		return "", err
	}
	fp := configFingerprint{
		Version:    1,
		Kind:       kind,
		Network:    canonical.Network,
		ShmSize:    canonical.ShmSize,
		HomeMode:   canonical.Home.Mode,
		Display:    canonical.Display,
		Audio:      canonical.Audio,
		Devices:    canonical.Devices,
		DBus:       canonical.DBus,
		SSHAgent:   canonical.SSHAgent,
		Privileged: canonical.Privileged,
		Shares:     make([]fingerprintShare, 0, len(resolved)),
	}
	for _, r := range resolved {
		fp.Shares = append(fp.Shares, fingerprintShare{
			Source: r.Source,
			Target: r.Target,
			Mode:   r.Mode,
			Exists: r.Exists,
		})
	}
	data, err := json.Marshal(fp)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// PlanReconcile decides whether an existing sandbox container must be
// recreated to apply the desired schema v2 profile configuration. Legacy v1
// snapshots, snapshots without a config hash, classic containers and
// unchanged configurations are never recreated.
func PlanReconcile(snap profile.Snapshot, desiredKind string, desired profile.SandboxProfile, realHome string) (ReconcilePlan, error) {
	desiredKind = profile.NormalizeProfileName(desiredKind)
	plan := ReconcilePlan{
		Action:    ReconcileNone,
		Kind:      desiredKind,
		OldHash:   snap.ConfigHash,
		Container: snap.Container,
		Image:     snap.Image,
		Legacy:    snap.Legacy || snap.ConfigHash == "",
	}
	if desiredKind == profile.ProfileClassic || snap.Profile == profile.ProfileClassic {
		plan.Reason = "classic containers use the upstream path and are never auto-recreated"
		return plan, nil
	}
	if desiredKind != profile.ProfileDefault && desiredKind != profile.ProfileStrict {
		return plan, fmt.Errorf("invalid sandbox profile %q", desiredKind)
	}
	if snap.Legacy || snap.ConfigHash == "" {
		plan.Reason = "legacy v1 snapshot without config hash is never auto-recreated"
		return plan, nil
	}
	oldKind := profile.NormalizeProfileName(snap.Profile)
	if oldKind != desiredKind {
		plan.Reason = fmt.Sprintf("snapshot profile %q differs from desired %q; not auto-recreating", snap.Profile, desiredKind)
		return plan, nil
	}
	canonical, err := profile.CanonicalizeSandbox(desired, realHome)
	if err != nil {
		return plan, err
	}
	plan.Sandbox = canonical
	resolved, err := profile.ResolveShares(realHome, canonical.Home.Shares)
	if err != nil {
		return plan, err
	}
	plan.Shares = resolved
	newHash, err := ComputeConfigHash(realHome, desiredKind, canonical)
	if err != nil {
		return plan, err
	}
	plan.NewHash = newHash
	if newHash == snap.ConfigHash {
		plan.Reason = "configuration unchanged"
		return plan, nil
	}
	plan.Action = ReconcileRecreate
	plan.Reason = "share or container configuration changed"
	return plan, nil
}
