package snapmeta

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var hunkRe = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)

// reconstructFile builds a minimal pre-image file from unified diff context
// and removed lines, filling gaps between hunks with placeholder lines so the
// patch can be applied in a test without vendoring the upstream tree.
func reconstructFileFromPatch(patchText string) map[string][]string {
	files := map[string][]string{}
	lines := make(map[string]map[int]string)
	maxLine := map[string]int{}
	var current string
	var oldLine, oldCount int
	var remainingOld int
	inHunk := false
	for _, raw := range strings.Split(patchText, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if strings.HasPrefix(line, "--- ") {
			path := strings.TrimPrefix(line, "--- a/")
			if path != line && path != "/dev/null" {
				current = path
				if lines[current] == nil {
					lines[current] = map[int]string{}
				}
			}
			inHunk = false
			continue
		}
		if strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "index ") {
			inHunk = false
			continue
		}
		if m := hunkRe.FindStringSubmatch(line); m != nil {
			if current == "" {
				continue
			}
			oldLine, _ = strconv.Atoi(m[1])
			oldCount = 1
			if m[2] != "" {
				oldCount, _ = strconv.Atoi(m[2])
			}
			remainingOld = oldCount
			inHunk = true
			continue
		}
		if !inHunk || current == "" {
			continue
		}
		if strings.HasPrefix(line, `\ No newline`) {
			continue
		}
		if remainingOld <= 0 {
			continue
		}
		if strings.HasPrefix(line, " ") {
			lines[current][oldLine] = line[1:]
			if oldLine > maxLine[current] {
				maxLine[current] = oldLine
			}
			oldLine++
			remainingOld--
		} else if strings.HasPrefix(line, "-") {
			lines[current][oldLine] = line[1:]
			if oldLine > maxLine[current] {
				maxLine[current] = oldLine
			}
			oldLine++
			remainingOld--
		} else if strings.HasPrefix(line, "+") {
			// added line: not part of old image
		}
	}
	for path := range lines {
		n := maxLine[path]
		out := make([]string, n)
		for i := 1; i <= n; i++ {
			if v, ok := lines[path][i]; ok {
				out[i-1] = v
			} else {
				out[i-1] = "filler"
			}
		}
		files[path] = out
	}
	return files
}

func TestDistroboxSnapPatchAppliesAndGuardsIsolatedProfile(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", ".."))
	patchPath, err := filepath.Abs(filepath.Join(root, "snap", "patches", "distrobox-v2-snap.patch"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(patchPath)
	if err != nil {
		t.Fatal(err)
	}
	patchText := string(data)
	// Static patch sanity before applying.
	for _, want := range []string{
		"diff --git a/internal/inside-distrobox/assets/distrobox-init b/internal/inside-distrobox/assets/distrobox-init",
		"diff --git a/internal/inside-distrobox/assets/distrobox-export b/internal/inside-distrobox/assets/distrobox-export",
		"FilterIsolatedEnvVars",
		"ProfileLabelKey",
		"/run/.distrobox.isolated",
		"application export is disabled in the isolated profile",
		`Defaults env_keep += "DEBIAN_FRONTEND"`,
		`Defaults env_keep += "APT_LISTCHANGES_FRONTEND"`,
		"DEBIAN_FRONTEND=noninteractive",
		"APT_LISTCHANGES_FRONTEND=none",
	} {
		if !strings.Contains(patchText, want) {
			t.Fatalf("distrobox patch missing expected content %q", want)
		}
	}
	files := reconstructFileFromPatch(patchText)
	if len(files) < 6 {
		t.Fatalf("parsed patch files = %v", len(files))
	}
	tmp := t.TempDir()
	for path, lines := range files {
		full := filepath.Join(tmp, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		content := strings.Join(lines, "\n") + "\n"
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	patchBin, err := exec.LookPath("patch")
	if err != nil {
		t.Skip("patch utility not installed")
	}
	cmd := exec.Command(patchBin, "-p1", "--batch", "--forward", "-i", patchPath)
	cmd.Dir = tmp
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("patch -p1 failed: %v\n%s", err, out)
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(tmp, filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	initScript := read("internal/inside-distrobox/assets/distrobox-init")
	for _, want := range []string{
		"isolated=0",
		`[ -e /run/.distrobox.isolated ] && isolated=1`,
		`if [ "${isolated}" -eq 0 ] && [ -d /run/host ]; then`,
		`if [ ! -e /run/.distrobox.isolated ]; then`,
		`HOST_WATCH=""`,
		`Defaults env_keep += "DEBIAN_FRONTEND"`,
		`Defaults env_keep += "APT_LISTCHANGES_FRONTEND"`,
		`permit nopass setenv { DEBIAN_FRONTEND APT_LISTCHANGES_FRONTEND }`,
		`if [ -f /run/.toolboxenv ] && [ ! -e /run/.distrobox.isolated ]; then`,
	} {
		if !strings.Contains(initScript, want) {
			t.Errorf("patched distrobox-init missing %q", want)
		}
	}
	const promptMarker = "if [ -f /run/.toolboxenv ] && [ ! -e /run/.distrobox.isolated ]; then\n"
	if start := strings.Index(initScript, promptMarker); start < 0 {
		t.Errorf("patched distrobox-init missing isolated-guarded PS1 prompt block")
	} else {
		bodyStart := start + len(promptMarker)
		const blockEndMarker = "\nfi\n"
		if end := strings.Index(initScript[bodyStart:], blockEndMarker); end < 0 {
			t.Errorf("patched distrobox-init PS1 prompt block is unterminated")
		} else {
			block := initScript[bodyStart : bodyStart+end]
			for _, want := range []string{
				`export PS1="📦[\u@\$CONTAINER_ID \W]\$ "`,
				`export PS1="📦[%n@\$CONTAINER_ID]%~%# "`,
			} {
				if !strings.Contains(block, want) {
					t.Errorf("patched distrobox-init classic PS1 block missing %q", want)
				}
			}
			// With the isolation guard taken, no PS1 override (and no
			// package emoji prompt) remains for isolated containers.
			outside := initScript[:start] + initScript[bodyStart+end+len(blockEndMarker):]
			for _, line := range strings.Split(outside, "\n") {
				if strings.Contains(line, "PS1") {
					t.Errorf("patched distrobox-init PS1 override outside isolated guard: %q", line)
				}
			}
		}
	}
	const skelCondition = `if { [ -n "${DISTROBOX_HOST_HOME-}" ] || [ "${isolated}" -eq 1 ]; } && [ -d "/etc/skel" ]; then`
	if start := strings.Index(initScript, skelCondition); start < 0 {
		t.Errorf("patched distrobox-init missing isolated /etc/skel seeding condition")
	} else {
		const skelEndMarker = "\tdone\nfi\n"
		if end := strings.Index(initScript[start:], skelEndMarker); end < 0 {
			t.Errorf("patched distrobox-init /etc/skel seeding loop is unterminated")
		} else {
			block := initScript[start : start+end+len(skelEndMarker)]
			for _, want := range []string{
				`skel_files="$(find /etc/skel/ -type f || :)"`,
				`for skel_file in ${skel_files}; do`,
				`[ ! -f "${container_user_home}/${file_path_for_home:+"${file_path_for_home}"/}${base_file_name}" ]`,
				`[ ! -L "${container_user_home}/${file_path_for_home:+"${file_path_for_home}"/}${base_file_name}" ]`,
				`cp "${skel_file}" "${container_user_home}/${file_path_for_home:+"${file_path_for_home}"/}${base_file_name}"`,
				`chown "${container_user_uid}":"${container_user_gid}" "${container_user_home}/${file_path_for_home:+"${file_path_for_home}"/}${base_file_name}"`,
			} {
				if !strings.Contains(block, want) {
					t.Errorf("patched distrobox-init isolated skel seeding missing %q", want)
				}
			}
			for _, hardcoded := range []string{".bashrc", ".profile", ".bash_logout"} {
				if strings.Contains(block, hardcoded) {
					t.Errorf("patched distrobox-init isolated skel seeding hardcodes %q", hardcoded)
				}
			}
		}
	}
	// devpts setup must remain in isolated mode (context is part of the
	// devpts hunk).
	for _, want := range []string{
		"mount -t devpts devpts",
		"mount --make-rshared /",
	} {
		if !strings.Contains(patchText, want) {
			t.Errorf("distrobox patch missing preserved logic %q", want)
		}
	}
	if idx := strings.Index(initScript, "DBUS_SESSION_BUS_ADDRESS:-"); idx < 0 {
		t.Errorf("patched distrobox-init lost DBUS_SESSION_BUS_ADDRESS profile line")
	} else {
		windowStart := idx - 300
		if windowStart < 0 {
			windowStart = 0
		}
		if !strings.Contains(initScript[windowStart:idx], "/run/.distrobox.isolated") {
			t.Errorf("patched distrobox-init DBUS default is not guarded for isolated mode")
		}
	}
	exportScript := read("internal/inside-distrobox/assets/distrobox-export")
	for _, want := range []string{
		`[ -e /run/.distrobox.isolated ] && isolated=1`,
		"application export is disabled in the isolated profile",
		"not allowed in the isolated profile",
		"/run/host/*",
		"*/.config/autostart",
		"*/.local/share/applications",
	} {
		if !strings.Contains(exportScript, want) {
			t.Errorf("patched distrobox-export missing %q", want)
		}
	}
	cm := read("pkg/containermanager/containermanager.go")
	for _, want := range []string{
		"func FilterIsolatedEnvVars() []string",
		"ProfileLabelKey",
		`ProfileDefault  = "default"`,
		`ProfileStrict   = "strict"`,
		`ProfileIsolated = "isolated"`,
	} {
		if !strings.Contains(cm, want) {
			t.Errorf("patched containermanager missing %q", want)
		}
	}
	podman := read("pkg/containermanager/providers/podman.go")
	for _, want := range []string{
		"FilterIsolatedEnvVars",
		"containerConfig.Labels[containermanager.ProfileLabelKey]",
		"containermanager.ProfileDefault",
		"containermanager.ProfileStrict",
		"containermanager.ProfileIsolated",
	} {
		if !strings.Contains(podman, want) {
			t.Errorf("patched podman provider missing %q", want)
		}
	}
	for _, want := range []string{
		`"DEBIAN_FRONTEND=noninteractive"`,
		`"APT_LISTCHANGES_FRONTEND=none"`,
	} {
		if !strings.Contains(podman, want) {
			t.Errorf("patched podman provider missing classic apt env %q", want)
		}
	}
	// The reconstructed pre-image intentionally contains only patch hunk
	// context, so it is not a complete shell script to syntax-check here.
	// Real application and shell syntax are checked by snapcraft pack against
	// the pinned upstream tree; if an upstream checkout is available, verify
	// the real patch application too.
	if upstream := os.Getenv("DISTROBOX_UPSTREAM_SRC"); upstream != "" {
		check := exec.Command("patch", "-p1", "--batch", "--dry-run", "-i", patchPath)
		check.Dir = upstream
		if out, err := check.CombinedOutput(); err != nil {
			t.Fatalf("patch dry-run against %s failed: %v\n%s", upstream, err, out)
		}
	}
}
