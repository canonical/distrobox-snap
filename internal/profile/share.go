package profile

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// ShareModeRO mounts a host directory read-only.
	ShareModeRO = "ro"
	// ShareModeRW mounts a host directory read-write.
	ShareModeRW = "rw"
)

// Share is one path-preserving directory share under the real home.
// Source may be relative to the real home ("Documents") or an absolute
// host path under the canonical real home ("/home/alice/Documents").
// The container target is derived as /home/<user>/<relpath>. Target is
// only set for validated legacy v1 migrations (or when it exactly matches
// the derived path-preserving target).
type Share struct {
	Source string `json:"source"`
	Mode   string `json:"mode"`
	Target string `json:"target,omitempty"`
	// Legacy marks a v1-migrated share whose explicit target was validated
	// by schema v1 but is not path-preserving under the v2 rule. It is only
	// set by migration (or in persisted migrated snapshots/configs) and its
	// target is still validated against the safe v1 target rules.
	Legacy bool `json:"legacy,omitempty"`
}

// ResolvedShare is a validated share with its canonical host source and
// derived container target.
type ResolvedShare struct {
	Source         string `json:"source"`
	Target         string `json:"target"`
	RelPath        string `json:"rel_path"`
	Mode           string `json:"mode"`
	ReadOnly       bool   `json:"read_only"`
	Exists         bool   `json:"exists"`
	ExplicitTarget bool   `json:"-"`
	Legacy         bool   `json:"-"`
}

func validShareMode(mode string) bool {
	return mode == ShareModeRO || mode == ShareModeRW
}

func containerUserHome(canonHome string) (string, error) {
	base := filepath.Base(canonHome)
	if base == "" || base == "." || base == "/" || base == ".." || !userNameRe.MatchString(base) {
		return "", fmt.Errorf("cannot derive container user home from real home %q", canonHome)
	}
	return "/home/" + base, nil
}

func splitRelPath(rel string) ([]string, error) {
	if rel == "" || filepath.IsAbs(rel) || containsNUL(rel) || containsDotDot(rel) {
		return nil, fmt.Errorf("invalid share path %q", rel)
	}
	if filepath.Clean(rel) != rel {
		return nil, fmt.Errorf("share path %q is not clean", rel)
	}
	if rel == "." {
		return nil, fmt.Errorf("share path %q must be a subdirectory of home", rel)
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("invalid share path %q", rel)
		}
		if strings.HasPrefix(part, ".") {
			return nil, fmt.Errorf("share path %q is a hidden/sensitive path", rel)
		}
	}
	switch parts[0] {
	case "snap", "bin":
		return nil, fmt.Errorf("share path %q is a sensitive path", rel)
	}
	return parts, nil
}

// pathUnderHome computes rel from canonHome to p after verifying p is
// lexically under canonHome and is not canonHome itself.
func pathUnderHome(canonHome, p string) (string, error) {
	rel, err := filepath.Rel(canonHome, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q is not under real home %q", p, canonHome)
	}
	return filepath.ToSlash(rel), nil
}

// resolveShare validates one share and resolves its canonical host source
// and path-preserving container target. Missing host directories are valid
// (Exists is false); existing non-directories and symlink escapes fail.
func resolveShare(share Share, realHome string) (ResolvedShare, error) {
	var out ResolvedShare
	if !validShareMode(share.Mode) {
		return out, fmt.Errorf("invalid share mode %q (want ro or rw)", share.Mode)
	}
	if share.Source == "" || containsNUL(share.Source) {
		return out, fmt.Errorf("invalid share source %q", share.Source)
	}
	if strings.HasPrefix(share.Source, "~") {
		return out, fmt.Errorf("invalid share source %q (use a path relative to home or an absolute path under real home)", share.Source)
	}
	canonHome, err := canonicalRealHome(realHome)
	if err != nil {
		return out, err
	}
	userHome, err := containerUserHome(canonHome)
	if err != nil {
		return out, err
	}
	var rel string
	if filepath.IsAbs(share.Source) {
		if containsDotDot(share.Source) {
			return out, fmt.Errorf("invalid share source %q (contains ..)", share.Source)
		}
		if filepath.Clean(share.Source) != share.Source {
			return out, fmt.Errorf("share source %q is not clean", share.Source)
		}
		var found bool
		// Accept forms rooted at the canonical real home as well as the
		// caller-supplied (possibly non-canonical) real home path.
		for _, base := range []string{canonHome, filepath.Clean(realHome)} {
			if base == "" || !filepath.IsAbs(base) {
				continue
			}
			if r, rerr := pathUnderHome(base, share.Source); rerr == nil {
				rel = r
				found = true
				break
			}
		}
		if !found {
			return out, fmt.Errorf("share source %q is not under real home %q", share.Source, realHome)
		}
	} else {
		if containsDotDot(share.Source) {
			return out, fmt.Errorf("invalid share source %q (contains ..)", share.Source)
		}
		if filepath.Clean(share.Source) != share.Source {
			return out, fmt.Errorf("share source %q is not clean", share.Source)
		}
		rel = filepath.ToSlash(share.Source)
	}
	parts, err := splitRelPath(rel)
	if err != nil {
		return out, err
	}

	// Walk the path from the canonical real home. Existing components are
	// resolved one at a time so a symlink anywhere in the path cannot escape
	// the real home; missing trailing components are handled syntactically.
	cur := canonHome
	canonicalRel := ""
	exists := false
	for i, part := range parts {
		next := filepath.Join(cur, part)
		info, lerr := os.Lstat(next)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				// Remainder is missing; join lexically under the resolved
				// existing ancestor.
				for _, rest := range parts[i:] {
					cur = filepath.Join(cur, rest)
				}
				r, rerr := pathUnderHome(canonHome, cur)
				if rerr != nil {
					return out, rerr
				}
				if isSensitiveRel(r) {
					return out, fmt.Errorf("share source %q is a sensitive path", share.Source)
				}
				canonicalRel = r
				exists = false
				break
			}
			return out, fmt.Errorf("stat share source %q: %w", share.Source, lerr)
		}
		target := next
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, rerr := filepath.EvalSymlinks(next)
			if rerr != nil {
				return out, fmt.Errorf("resolve share source %q: %w", share.Source, rerr)
			}
			target = resolved
		}
		r, rerr := pathUnderHome(canonHome, target)
		if rerr != nil {
			return out, fmt.Errorf("share source %q resolves outside real home %q", share.Source, realHome)
		}
		if isSensitiveRel(r) {
			return out, fmt.Errorf("share source %q resolves to a sensitive path", share.Source)
		}
		sinfo, serr := os.Stat(target)
		if serr != nil {
			return out, fmt.Errorf("stat share source %q: %w", share.Source, serr)
		}
		if !sinfo.IsDir() {
			return out, fmt.Errorf("share source %q is not a directory", share.Source)
		}
		cur = target
		canonicalRel = r
		if i == len(parts)-1 {
			exists = true
		}
	}
	if canonicalRel == "" {
		return out, fmt.Errorf("invalid share source %q", share.Source)
	}
	if _, err := splitRelPath(canonicalRel); err != nil {
		return out, err
	}
	expectedTarget := userHome + "/" + canonicalRel
	target := expectedTarget
	explicit := share.Target != ""
	if explicit {
		if err := validTarget(share.Target); err != nil {
			return out, err
		}
		if share.Legacy {
			target = share.Target
		} else {
			if share.Target != expectedTarget {
				return out, fmt.Errorf("share target %q does not preserve the home path (want %q)", share.Target, expectedTarget)
			}
			target = share.Target
		}
	}
	mode := share.Mode
	out = ResolvedShare{
		Source:         cur,
		Target:         target,
		RelPath:        canonicalRel,
		Mode:           mode,
		ReadOnly:       mode == ShareModeRO,
		Exists:         exists,
		ExplicitTarget: explicit,
		Legacy:         share.Legacy && target != expectedTarget,
	}
	return out, nil
}

func targetDepth(target string) int {
	clean := filepath.Clean(target)
	if clean == "/" || clean == "." {
		return 0
	}
	return len(strings.Split(strings.TrimPrefix(clean, "/"), "/"))
}

// ResolveShares validates all shares, rejects duplicate sources or targets,
// and returns them in deterministic parent-before-child order (target depth
// then target path) so a nested/more specific mount is applied last.
func ResolveShares(realHome string, shares []Share) ([]ResolvedShare, error) {
	resolved := make([]ResolvedShare, 0, len(shares))
	seenSources := map[string]bool{}
	seenTargets := map[string]bool{}
	for i, s := range shares {
		r, err := resolveShare(s, realHome)
		if err != nil {
			return nil, fmt.Errorf("share[%d]: %w", i, err)
		}
		if seenSources[r.Source] {
			return nil, fmt.Errorf("share[%d]: duplicate share source %q", i, r.Source)
		}
		seenSources[r.Source] = true
		if seenTargets[r.Target] {
			return nil, fmt.Errorf("share[%d]: duplicate share target %q", i, r.Target)
		}
		seenTargets[r.Target] = true
		resolved = append(resolved, r)
	}
	sort.SliceStable(resolved, func(i, j int) bool {
		di, dj := targetDepth(resolved[i].Target), targetDepth(resolved[j].Target)
		if di != dj {
			return di < dj
		}
		if resolved[i].Target != resolved[j].Target {
			return resolved[i].Target < resolved[j].Target
		}
		return resolved[i].Source < resolved[j].Source
	})
	return resolved, nil
}

// ValidateShareSyntax checks share fields that do not require resolving the
// real home on disk. It is used when validation is called without a real
// home (for example a classic-only configuration path).
func ValidateShareSyntax(shares []Share) error {
	for i, s := range shares {
		if !validShareMode(s.Mode) {
			return fmt.Errorf("share[%d]: invalid share mode %q (want ro or rw)", i, s.Mode)
		}
		if s.Source == "" || containsNUL(s.Source) || containsDotDot(s.Source) || strings.HasPrefix(s.Source, "~") {
			return fmt.Errorf("share[%d]: invalid share source %q", i, s.Source)
		}
		if filepath.Clean(s.Source) != s.Source {
			return fmt.Errorf("share[%d]: share source %q is not clean", i, s.Source)
		}
		if !filepath.IsAbs(s.Source) {
			if _, err := splitRelPath(filepath.ToSlash(s.Source)); err != nil {
				return fmt.Errorf("share[%d]: %w", i, err)
			}
		}
	}
	return nil
}

// DefaultHomeShares returns the default profile's visible home folders in
// deterministic order (relative to the real home, read-write).
func DefaultHomeShares() []Share {
	folders := []string{
		"Desktop",
		"Documents",
		"Downloads",
		"Music",
		"Pictures",
		"Public",
		"Templates",
		"Videos",
	}
	shares := make([]Share, 0, len(folders))
	for _, folder := range folders {
		shares = append(shares, Share{Source: folder, Mode: ShareModeRW})
	}
	return shares
}

// Canonicalize replaces share sources with canonical host paths while
// preserving deterministic order and legacy v1 target metadata.
func CanonicalizeShares(realHome string, shares []Share) ([]Share, error) {
	resolved, err := ResolveShares(realHome, shares)
	if err != nil {
		return nil, err
	}
	out := make([]Share, 0, len(resolved))
	for _, r := range resolved {
		s := Share{Source: r.Source, Mode: r.Mode}
		if r.ExplicitTarget {
			s.Target = r.Target
			s.Legacy = r.Legacy
		}
		out = append(out, s)
	}
	return out, nil
}
