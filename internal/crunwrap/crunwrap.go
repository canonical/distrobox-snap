// Package crunwrap implements the snap-side crun runtime wrapper. It
// injects the nested container AppArmor profile into OCI config.json and
// sets up the staged library path before execing the real crun binary.
package crunwrap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Target describes the resolved snap layout and AppArmor profile.
type Target struct {
	SnapRoot string
	Instance string
	App      string
	Profile  string
}

func validComponent(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_'
		if i == 0 && !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
		if !ok {
			return false
		}
	}
	return true
}

func validRevision(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.'
		if !ok {
			return false
		}
	}
	return true
}

func validApp(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
		if i == 0 && !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
		if !ok {
			return false
		}
	}
	return true
}

// ResolveTarget derives the snap instance and app name from the wrapper
// invocation path: /snap/<instance>/<rev>/bin/crun-wrapper-<app>.
// conmon scrubs the process environment before executing crun, so the
// argv[0] path is the reliable source of both values.
func ResolveTarget(argv0 string) (Target, error) {
	if argv0 == "" || !strings.HasPrefix(argv0, "/") {
		return Target{}, fmt.Errorf("crun wrapper argv[0] %q is not an absolute path", argv0)
	}
	clean := filepath.Clean(argv0)
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) != 5 || parts[0] != "snap" || parts[3] != "bin" {
		return Target{}, fmt.Errorf("crun wrapper path %q does not match /snap/<instance>/<rev>/bin/crun-wrapper-<app>", argv0)
	}
	instance, revision, base := parts[1], parts[2], parts[4]
	const prefix = "crun-wrapper-"
	if !strings.HasPrefix(base, prefix) {
		return Target{}, fmt.Errorf("crun wrapper name %q lacks %s<app> suffix", base, prefix)
	}
	app := strings.TrimPrefix(base, prefix)
	if !validComponent(instance) || !validRevision(revision) || !validApp(app) {
		return Target{}, fmt.Errorf("invalid snap wrapper path %q", argv0)
	}
	return Target{
		SnapRoot: "/" + strings.Join(parts[:3], "/"),
		Instance: instance,
		App:      app,
		Profile:  fmt.Sprintf("snap.%s.%s//container", instance, app),
	}, nil
}

// ParseBundle returns the --bundle directory argument from crun args, if any.
func ParseBundle(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--bundle" || arg == "-b" {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		}
		if strings.HasPrefix(arg, "--bundle=") {
			return strings.TrimPrefix(arg, "--bundle="), true
		}
		if strings.HasPrefix(arg, "-b=") {
			return strings.TrimPrefix(arg, "-b="), true
		}
	}
	return "", false
}

func decodeObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("missing object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, fmt.Errorf("not a JSON object")
	}
	return obj, nil
}

// InjectConfig sets bundle/config.json's process.apparmorProfile to the
// resolved snap container profile (missing, unconfined, or stale values
// are all replaced so a reused bundle cannot keep another app's/instance's
// profile). It preserves all other fields and numbers via json.RawMessage.
// Returns whether the file was changed.
func InjectConfig(configPath, profile string) (bool, error) {
	if profile == "" {
		return false, fmt.Errorf("empty AppArmor profile")
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return false, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return false, fmt.Errorf("parse %s: %w", configPath, err)
	}
	if top == nil {
		return false, fmt.Errorf("parse %s: not a JSON object", configPath)
	}
	processRaw, ok := top["process"]
	if !ok {
		return false, fmt.Errorf("%s has no process object", configPath)
	}
	process, err := decodeObject(processRaw)
	if err != nil {
		return false, fmt.Errorf("%s process: %w", configPath, err)
	}

	if raw, ok := process["apparmorProfile"]; ok {
		var current string
		if json.Unmarshal(raw, &current) == nil && current == profile {
			return false, nil
		}
	}
	encodedProfile, err := json.Marshal(profile)
	if err != nil {
		return false, err
	}
	process["apparmorProfile"] = encodedProfile
	encodedProcess, err := json.Marshal(process)
	if err != nil {
		return false, err
	}
	top["process"] = encodedProcess
	encodedTop, err := json.Marshal(top)
	if err != nil {
		return false, err
	}

	mode := os.FileMode(0o644)
	if info, err := os.Stat(configPath); err == nil {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(configPath), ".config.json.tmp-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(encodedTop); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpName, configPath); err != nil {
		return false, err
	}
	return true, nil
}

// PrepareConfig injects the profile into <bundle>/config.json when args
// contain a --bundle argument and the config file exists.
func PrepareConfig(args []string, profile string) (bool, error) {
	bundle, ok := ParseBundle(args)
	if !ok || bundle == "" {
		return false, nil
	}
	configPath := filepath.Join(bundle, "config.json")
	if _, err := os.Stat(configPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return InjectConfig(configPath, profile)
}

// BuildEnv prepares the environment for the real crun binary. conmon
// scrubs the environment it passes to the runtime, so the staged library
// and helper paths are injected here.
func BuildEnv(base []string, snapRoot string) []string {
	m := map[string]string{}
	for _, entry := range base {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	delete(m, "LD_PRELOAD")
	delete(m, "LD_AUDIT")
	triplet := ""
	// Keep this mapping in sync with internal/snapenv, without importing
	// the broader config package into this small runtime helper.
	// (The library path is derived from existing directories if unknown.)
	for _, candidate := range []string{"x86_64-linux-gnu", "aarch64-linux-gnu"} {
		if _, err := os.Stat(filepath.Join(snapRoot, "usr", "lib", candidate)); err == nil {
			triplet = candidate
			break
		}
	}
	libs := []string{}
	if triplet != "" {
		libs = append(libs, filepath.Join(snapRoot, "usr", "lib", triplet))
	}
	libs = append(libs, filepath.Join(snapRoot, "usr", "lib"), filepath.Join(snapRoot, "lib"))
	m["LD_LIBRARY_PATH"] = strings.Join(libs, ":")

	pathPrefix := strings.Join([]string{
		filepath.Join(snapRoot, "usr", "sbin"),
		filepath.Join(snapRoot, "usr", "bin"),
		filepath.Join(snapRoot, "sbin"),
		filepath.Join(snapRoot, "bin"),
	}, ":")
	if orig := m["PATH"]; orig != "" {
		m["PATH"] = pathPrefix + ":" + orig
	} else {
		m["PATH"] = pathPrefix + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}
