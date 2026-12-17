package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/canonical/distrobox-snap/internal/protocol"
)

// BuildChildEnv builds the child environment from the daemon's base
// environment and the validated client environment.
//
// SNAP* and LD_* variables are always scrubbed from the base environment,
// including variables that might have been inherited when the daemon was
// started. Client variables are restricted to the protocol allowlist. The
// result is sorted by key for determinism.
func BuildChildEnv(base []string, client []protocol.EnvVar) ([]string, error) {
	env := make(map[string]string)
	for _, entry := range base {
		i := strings.IndexByte(entry, '=')
		if i <= 0 {
			continue
		}
		key, val := entry[:i], entry[i+1:]
		if strings.IndexByte(key, 0) >= 0 || strings.IndexByte(val, 0) >= 0 {
			continue
		}
		if strings.HasPrefix(key, "SNAP") || strings.HasPrefix(key, "LD_") {
			continue
		}
		env[key] = val
	}
	for _, e := range client {
		if err := protocol.ValidateEnvKey(e.Key); err != nil {
			return nil, fmt.Errorf("client environment: %w", err)
		}
		if err := protocol.ValidateEnvValue(e.Value); err != nil {
			return nil, fmt.Errorf("client environment %s: %w", e.Key, err)
		}
		env[e.Key] = e.Value
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out, nil
}
