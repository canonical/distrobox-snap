// Package snapenv resolves the snap runtime layout and prepares the
// writable user-side configuration used by the distrobox snap wrappers.
package snapenv

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/protocol"
)

const (
	// AppEnvVar carries the snap app name (for example "distrobox" or
	// "toolboxd") across the env-scrubbed distrobox wrapper boundary so
	// podman can select the matching crun AppArmor wrapper configuration.
	AppEnvVar = "DISTROBOX_SNAP_APP"

	// provisionSchema is bumped when generated config semantics change so
	// existing snap user data is refreshed on the next wrapper run.
	provisionSchema = "3"

	// DefaultToolboxImage is the fixed offline image seeded by
	// ubuntu-toolbox-seed and used for the default toolbox container.
	DefaultToolboxImage = "localhost/ubuntu-toolbox:26.04"

	// Container labels. manager/distrobox.version/distrobox.unshare_groups
	// keep upstream Distrobox list/rm compatibility. The snap labels record
	// the effective profile and schema for new containers.
	LabelManager             = "manager"
	LabelManagerDistrobox    = "distrobox"
	LabelDistroboxVersion    = "distrobox.version"
	LabelDistroboxVersionVal = "2"
	LabelUnshareGroups       = "distrobox.unshare_groups"
	LabelProfile             = "distrobox.snap.profile"
	LabelProfileSchema       = "distrobox.snap.profile.schema"
	ProfileSchemaVersion     = "2"
)

// Env describes the snap runtime paths for one user.
type Env struct {
	SnapName   string
	Instance   string
	Revision   string
	SnapRoot   string
	UserCommon string
	UserData   string
	RealHome   string
	RuntimeDir string
	App        string
}

// ConfigDir is the shared containers configuration directory.
func (e Env) ConfigDir() string {
	return filepath.Join(e.UserCommon, ".config", "containers")
}

// AppConfigDir is the per-app containers configuration directory. The
// runtime path differs per app because the crun AppArmor child profile is
// nested in the invoking app's profile.
func (e Env) AppConfigDir() string {
	return filepath.Join(e.ConfigDir(), "apps", e.App)
}

func (e Env) ContainersConfPath() string {
	return filepath.Join(e.AppConfigDir(), "containers.conf")
}

func (e Env) StorageConfPath() string {
	return filepath.Join(e.ConfigDir(), "storage.conf")
}

func (e Env) ScriptsDir() string {
	return filepath.Join(e.UserCommon, "distrobox-scripts")
}

func (e Env) BinDir() string {
	return filepath.Join(e.UserCommon, "bin")
}

func (e Env) IconsDir() string {
	return filepath.Join(e.SnapRoot, "share", "distrobox", "icons")
}

func (e Env) GraphRoot() string {
	return filepath.Join(e.UserCommon, ".local", "share", "containers", "storage")
}

// ProfileConfigPath is the versioned user toolbox profile configuration.
func (e Env) ProfileConfigPath() string {
	return filepath.Join(e.UserCommon, "config", "toolbox-profile.json")
}

// ContainersDir holds per-container profile snapshots (containers/<slug>).
func (e Env) ContainersDir() string {
	return filepath.Join(e.UserCommon, "containers")
}

// HomesDir holds private isolated container homes (homes/<slug>).
func (e Env) HomesDir() string {
	return filepath.Join(e.UserCommon, "homes")
}

// RuntimesDir holds per-container private runtime directories
// (runtime/<slug>), mounted at /run/user/<uid> inside isolated containers.
func (e Env) RuntimesDir() string {
	return filepath.Join(e.UserCommon, "runtime")
}

var slugRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)

// ValidSlug reports whether s is a safe lowercase path component.
func ValidSlug(s string) bool {
	return len(s) > 0 && len(s) <= 64 && slugRe.MatchString(s)
}

// SlugForContainer derives a collision-safe path component for a container
// name. The readable sanitized prefix is always followed by a hash of the
// exact container name so distinct names (including case/character variants)
// never collide.
func SlugForContainer(container string) (string, error) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, r := range strings.ToLower(container) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	base := strings.Trim(b.String(), "-")
	for strings.Contains(base, "--") {
		base = strings.ReplaceAll(base, "--", "-")
	}
	if base == "" {
		base = "container"
	}
	if len(base) > 40 {
		base = strings.TrimRight(base[:40], "-")
	}
	sum := sha256.Sum256([]byte(container))
	slug := base + "-" + hex.EncodeToString(sum[:6])
	if !ValidSlug(slug) {
		return "", fmt.Errorf("cannot derive valid slug for container %q", container)
	}
	return slug, nil
}

func (e Env) containerSlug(container string) (string, error) {
	return SlugForContainer(container)
}

// ContainerDir is the per-container snapshot directory. Container names are
// already path-safe (validated by protocol.ValidateContainerName: no slash,
// no spaces, not "." or ".."), so the exact name keeps snapshots readable
// for a future Settings UI and collision-free.
func (e Env) ContainerDir(container string) (string, error) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return "", err
	}
	return filepath.Join(e.ContainersDir(), container), nil
}

// ContainerProfilePath is the per-container profile snapshot path.
func (e Env) ContainerProfilePath(container string) (string, error) {
	dir, err := e.ContainerDir(container)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "profile.json"), nil
}

// ContainerLockPath is the stable per-container operation lock shared by
// create/reconcile and the D-Bus proxy scanner. It lives outside
// containers/<name> so snapshot directory cleanup never unlinks the locked
// inode; kernel flock semantics release stale locks when the holder exits.
func (e Env) ContainerLockPath(container string) (string, error) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return "", err
	}
	if e.UserCommon == "" || !filepath.IsAbs(e.UserCommon) || strings.ContainsAny(e.UserCommon, "\x00\r\n") {
		return "", fmt.Errorf("invalid user common path %q", e.UserCommon)
	}
	return filepath.Join(e.UserCommon, "locks", container+".lock"), nil
}

// ContainerHomePath is the private host home directory for an isolated
// container (mounted at /home/<user>).
func (e Env) ContainerHomePath(container string) (string, error) {
	slug, err := e.containerSlug(container)
	if err != nil {
		return "", err
	}
	return filepath.Join(e.HomesDir(), slug), nil
}

// ContainerRuntimePath is the private host runtime directory for an isolated
// container (mounted at /run/user/<uid>).
func (e Env) ContainerRuntimePath(container string) (string, error) {
	slug, err := e.containerSlug(container)
	if err != nil {
		return "", err
	}
	return filepath.Join(e.RuntimesDir(), slug), nil
}

// HostRuntimeDir is the real host user runtime directory derived from the
// uid (never the snap-private XDG_RUNTIME_DIR environment value).
func HostRuntimeDir(uid int) string {
	if uid < 0 {
		return ""
	}
	return filepath.Join("/run/user", strconv.Itoa(uid))
}

// DBusProxyBinaryPath is the staged Flatpak-style xdg-dbus-proxy binary.
func (e Env) DBusProxyBinaryPath() string {
	return filepath.Join(e.SnapRoot, "usr", "bin", "xdg-dbus-proxy")
}

// DBusProxyDirIn returns the per-container proxy directory under an explicit
// host runtime base: <base>/snap.<instance>/dbus-proxy/<container>.
func (e Env) DBusProxyDirIn(runtimeBase, container string) (string, error) {
	if err := protocol.ValidateContainerName(container); err != nil {
		return "", err
	}
	if !validComponent(e.Instance) {
		return "", fmt.Errorf("invalid snap instance name %q", e.Instance)
	}
	if runtimeBase == "" || !filepath.IsAbs(runtimeBase) || strings.ContainsAny(runtimeBase, "\r\n\x00") {
		return "", fmt.Errorf("invalid host runtime base %q", runtimeBase)
	}
	return filepath.Join(filepath.Clean(runtimeBase), "snap."+e.Instance, "dbus-proxy", container), nil
}

// DBusProxyDir is the per-container host proxy directory under
// /run/user/<uid>/snap.<instance>/dbus-proxy/<container>.
func (e Env) DBusProxyDir(uid int, container string) (string, error) {
	base := HostRuntimeDir(uid)
	if base == "" {
		return "", fmt.Errorf("invalid uid %d", uid)
	}
	return e.DBusProxyDirIn(base, container)
}

// DBusProxySocketPathIn returns the proxy socket path (dir/bus).
func (e Env) DBusProxySocketPathIn(runtimeBase, container string) (string, error) {
	dir, err := e.DBusProxyDirIn(runtimeBase, container)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "bus"), nil
}

// DBusProxySocketPath returns the proxy socket path under the real host
// runtime directory for uid.
func (e Env) DBusProxySocketPath(uid int, container string) (string, error) {
	dir, err := e.DBusProxyDir(uid, container)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "bus"), nil
}

// DBusContainerProxyDir is the directory bind-mount target inside the
// container. The directory (not a single socket file) is mounted so a
// recreated socket stays visible across proxy restarts.
func DBusContainerProxyDir(uid int) string {
	return fmt.Sprintf("/run/user/%d/toolbox-dbus", uid)
}

// DBusContainerBusAddress is the container's DBUS_SESSION_BUS_ADDRESS.
func DBusContainerBusAddress(uid int) string {
	return "unix:path=" + DBusContainerProxyDir(uid) + "/bus"
}

// HostSessionBusAddress is the host session bus address used by the proxy.
func HostSessionBusAddress(uid int) string {
	return "unix:path=" + filepath.Join(HostRuntimeDir(uid), "bus")
}

// BaseLabels returns the labels required for upstream Distrobox list/rm
// recognition.
func BaseLabels() map[string]string {
	return map[string]string{
		LabelManager:          LabelManagerDistrobox,
		LabelDistroboxVersion: LabelDistroboxVersionVal,
		LabelUnshareGroups:    "0",
	}
}

// LabelsForProfile returns all labels for a newly created container of the
// given effective profile. The legacy "isolated" name is normalized to
// "strict" for new containers.
func LabelsForProfile(kind string) (map[string]string, error) {
	kind = profile.NormalizeProfileName(kind)
	if !profile.ValidProfileName(kind) {
		return nil, fmt.Errorf("invalid profile %q", kind)
	}
	labels := BaseLabels()
	labels[LabelProfile] = kind
	labels[LabelProfileSchema] = ProfileSchemaVersion
	return labels, nil
}

// LabelArgsForProfile returns deterministic podman --label arguments for a
// container of the given profile.
func LabelArgsForProfile(kind string) ([]string, error) {
	labels, err := LabelsForProfile(kind)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	args := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		args = append(args, "--label", k+"="+labels[k])
	}
	return args, nil
}

func (e Env) RunRoot() string {
	return filepath.Join(e.UserCommon, "runroot")
}

// SeedDir is the read-only content interface mount for the offline seed.
func (e Env) SeedDir() string {
	return filepath.Join(e.SnapRoot, "seed")
}

// SeedImportLockPath is the per-user flock serializing seed imports.
func (e Env) SeedImportLockPath() string {
	return filepath.Join(e.UserCommon, "seed-import.lock")
}

// SeedImportSocketName is the socket-activated seed-import service socket
// basename in the snap-private user runtime directory.
const SeedImportSocketName = "seed-import.sock"

// SeedImportSocketPath is the same-snap user runtime socket path for the
// socket-activated seed-import service.
func (e Env) SeedImportSocketPath() string {
	if e.RuntimeDir == "" {
		return ""
	}
	return filepath.Join(e.RuntimeDir, SeedImportSocketName)
}

func (e Env) DistroboxPath() string {
	return "/snap/bin/" + e.Instance
}

func (e Env) CrunWrapperPath() string {
	return filepath.Join(e.SnapRoot, "bin", "crun-wrapper-"+e.App)
}

func (e Env) RealPodmanPath() string {
	return filepath.Join(e.SnapRoot, "usr", "bin", "podman")
}

func (e Env) RealCrunPath() string {
	return filepath.Join(e.SnapRoot, "usr", "bin", "crun")
}

func (e Env) DistroboxBinaryPath() string {
	return filepath.Join(e.SnapRoot, "bin", "distrobox")
}

// DistroboxWrapperPath is the snap's distrobox wrapper binary. Running it
// through this path (rather than the bare upstream binary on PATH) ensures
// the wrapper provisions configuration and constructs the scrubbed
// Distrobox/Podman environment.
func (e Env) DistroboxWrapperPath() string {
	return filepath.Join(e.SnapRoot, "bin", "distrobox-wrapper")
}

// PodmanWrapperPath is the snap's podman wrapper binary, installed as
// $SNAP/bin/podman for the CLI app and direct helper checks.
func (e Env) PodmanWrapperPath() string {
	return filepath.Join(e.SnapRoot, "bin", "podman")
}

func (e Env) SeccompProfilePath() string {
	return filepath.Join(e.SnapRoot, "usr", "share", "containers", "seccomp.json")
}

func (e Env) SignaturePolicyPath() string {
	return filepath.Join(e.SnapRoot, "etc", "containers", "policy.json")
}

func (e Env) RegistriesConfPath() string {
	return filepath.Join(e.SnapRoot, "etc", "containers", "registries.conf")
}

func validComponent(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for i, r := range name {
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

func validRevision(rev string) bool {
	if rev == "" || rev == "." || rev == ".." {
		return false
	}
	for _, r := range rev {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.'
		if !ok {
			return false
		}
	}
	return true
}

func validApp(app string) bool {
	if app == "" {
		return false
	}
	for i, r := range app {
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

// Validate checks that the environment is complete and safe to embed in
// generated configuration files.
func (e Env) Validate() error {
	if !validComponent(e.Instance) {
		return fmt.Errorf("invalid snap instance name %q", e.Instance)
	}
	if !validRevision(e.Revision) {
		return fmt.Errorf("invalid snap revision %q", e.Revision)
	}
	if !validComponent(e.SnapName) {
		return fmt.Errorf("invalid snap name %q", e.SnapName)
	}
	if !validApp(e.App) {
		return fmt.Errorf("invalid snap app name %q", e.App)
	}
	paths := map[string]string{
		"SnapRoot":   e.SnapRoot,
		"UserCommon": e.UserCommon,
		"RealHome":   e.RealHome,
	}
	for name, value := range paths {
		if value == "" || !filepath.IsAbs(value) || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("invalid %s path %q", name, value)
		}
	}
	if e.UserData != "" && (!filepath.IsAbs(e.UserData) || strings.ContainsAny(e.UserData, "\r\n")) {
		return fmt.Errorf("invalid UserData path %q", e.UserData)
	}
	if e.RuntimeDir != "" && (!filepath.IsAbs(e.RuntimeDir) || strings.ContainsAny(e.RuntimeDir, "\r\n")) {
		return fmt.Errorf("invalid RuntimeDir path %q", e.RuntimeDir)
	}
	return nil
}

// parseSnapRoot extracts /snap/<instance>/<rev> from a path.
func parseSnapRoot(path string) (root, instance, revision string, ok bool) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return "", "", "", false
	}
	clean := filepath.Clean(path)
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) < 3 || parts[0] != "snap" {
		return "", "", "", false
	}
	if !validComponent(parts[1]) || !validRevision(parts[2]) {
		return "", "", "", false
	}
	return "/" + strings.Join(parts[:3], "/"), parts[1], parts[2], true
}

// Resolve derives the snap environment from environment variables and,
// when snap variables are absent (for example after scrub or under
// conmon), from the executable path.
func Resolve(getenv func(string) string, executable string) (Env, error) {
	root := ""
	instance := ""
	revision := ""

	if snap := getenv("SNAP"); snap != "" {
		if r, i, rev, ok := parseSnapRoot(snap); ok && r == filepath.Clean(snap) {
			root, instance, revision = r, i, rev
		}
	}
	if root == "" && executable != "" {
		if r, i, rev, ok := parseSnapRoot(executable); ok {
			root, instance, revision = r, i, rev
		}
	}
	if root == "" {
		return Env{}, fmt.Errorf("cannot resolve snap root from SNAP or executable %q", executable)
	}

	snapName := getenv("SNAP_NAME")
	if snapName == "" {
		if idx := strings.IndexByte(instance, '_'); idx > 0 {
			snapName = instance[:idx]
		} else {
			snapName = instance
		}
	}

	realHome := getenv("SNAP_REAL_HOME")
	if realHome == "" {
		realHome = getenv("HOME")
	}
	if realHome == "" {
		return Env{}, fmt.Errorf("cannot resolve real home directory")
	}

	userCommon := getenv("SNAP_USER_COMMON")
	if userCommon == "" {
		userCommon = filepath.Join(realHome, "snap", instance, "common")
	}
	userData := getenv("SNAP_USER_DATA")
	if userData == "" {
		userData = filepath.Join(realHome, "snap", instance, revision)
	}

	app := getenv(AppEnvVar)
	if app == "" {
		// snapd exports SNAP_APP_NAME for the launched app; older callers
		// and tests use SNAP_COMMAND_NAME.
		app = getenv("SNAP_APP_NAME")
	}
	if app == "" {
		app = getenv("SNAP_COMMAND_NAME")
	}

	env := Env{
		SnapName:   snapName,
		Instance:   instance,
		Revision:   revision,
		SnapRoot:   root,
		UserCommon: userCommon,
		UserData:   userData,
		RealHome:   realHome,
		RuntimeDir: getenv("XDG_RUNTIME_DIR"),
		App:        app,
	}
	return env, nil
}

// LibraryTriplet returns the Debian multiarch triplet for the build arch.
func LibraryTriplet() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64-linux-gnu"
	case "arm64":
		return "aarch64-linux-gnu"
	default:
		return ""
	}
}

// SnapshotLibraryPath returns the staged library search path for a snap
// root.  The multiarch directory comes first so the snap's patched
// libsubid.so.5 (and other staged libs) wins over base/archive copies.
func SnapshotLibraryPath(snapRoot string) string {
	triplet := LibraryTriplet()
	parts := []string{}
	if triplet != "" {
		parts = append(parts,
			filepath.Join(snapRoot, "usr", "lib", triplet),
			filepath.Join(snapRoot, "lib", triplet),
		)
	}
	parts = append(parts,
		filepath.Join(snapRoot, "usr", "lib"),
		filepath.Join(snapRoot, "lib"),
	)
	return strings.Join(parts, ":")
}

func RenderContainersConf(e Env) string {
	helperDirs := []string{
		filepath.Join(e.SnapRoot, "usr", "lib", "podman"),
		filepath.Join(e.SnapRoot, "usr", "libexec", "podman"),
		filepath.Join(e.SnapRoot, "usr", "bin"),
	}
	quotedHelpers := make([]string, 0, len(helperDirs))
	for _, d := range helperDirs {
		quotedHelpers = append(quotedHelpers, strconv.Quote(d))
	}
	return fmt.Sprintf(`# Generated by the distrobox snap wrapper; regenerated on refresh.
[containers]
keyring = false
seccomp_profile = %s

[engine]
helper_binaries_dir = [%s]
conmon_path = [%s]
runtime = "crun"
signature_policy = %s
default_rootless_network_cmd = "pasta"
rootless_networking = "pasta"
lock_type = "file"
cgroup_manager = "cgroupfs"

[engine.runtimes]
crun = [%s]
`,
		strconv.Quote(e.SeccompProfilePath()),
		strings.Join(quotedHelpers, ", "),
		strconv.Quote(filepath.Join(e.SnapRoot, "usr", "bin", "conmon")),
		strconv.Quote(e.SignaturePolicyPath()),
		strconv.Quote(e.CrunWrapperPath()),
	)
}

func RenderStorageConf(e Env) string {
	return fmt.Sprintf(`# Generated by the distrobox snap wrapper; regenerated on refresh.
[storage]
driver = "overlay"
runroot = %s
graphroot = %s

[storage.options.overlay]
skip_mount_home = "true"
`,
		strconv.Quote(e.RunRoot()),
		strconv.Quote(e.GraphRoot()),
	)
}

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}

func envSlice(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

// scrubLoaderEnv removes loader injection and snap-specific variables.
func scrubLoaderEnv(m map[string]string) {
	for k := range m {
		if k == "SNAP" || strings.HasPrefix(k, "SNAP_") || strings.HasPrefix(k, "LD_") {
			delete(m, k)
		}
	}
}

func applyDistroboxEnv(m map[string]string, e Env) {
	origPath := m["PATH"]
	path := filepath.Join(e.BinDir()) + ":" + filepath.Join(e.SnapRoot, "bin")
	if origPath != "" {
		path += ":" + origPath
	} else {
		path += ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}

	m["HOME"] = e.RealHome
	m["PATH"] = path
	m["DISTROBOX_PATH"] = e.DistroboxPath()
	m["DBX_SCRIPTS_DIR"] = e.ScriptsDir()
	m["DBX_LOCAL_ICON_DIR"] = e.IconsDir()
	m["DBX_CONTAINER_MANAGER"] = "podman"
	m[AppEnvVar] = e.App
	m["XDG_CONFIG_HOME"] = filepath.Join(e.UserCommon, ".config")
	m["XDG_DATA_HOME"] = filepath.Join(e.UserCommon, ".local", "share")
	m["XDG_CACHE_HOME"] = filepath.Join(e.UserCommon, ".cache")
	m["XDG_STATE_HOME"] = filepath.Join(e.UserCommon, ".local", "state")
	m["CONTAINERS_CONF"] = e.ContainersConfPath()
	m["CONTAINERS_STORAGE_CONF"] = e.StorageConfPath()
	m["CONTAINERS_REGISTRIES_CONF"] = e.RegistriesConfPath()
}

// BuildDistroboxEnv constructs the environment for the upstream distrobox
// binary: snap/loader variables are scrubbed, real HOME is restored, and
// stable paths are provided for generated entries, helper scripts and
// containers configuration.
func BuildDistroboxEnv(base []string, e Env) []string {
	m := envMap(base)
	scrubLoaderEnv(m)
	applyDistroboxEnv(m, e)
	return envSlice(m)
}

// BuildToolboxdEnv constructs the fixed environment toolboxd uses for its
// distrobox/podman wrapper commands. In addition to the CLI wrapper
// environment it discards daemon-inherited DBX_* and CONTAINERS_* overrides
// so a user manager's environment cannot redirect auto-creation to another
// image, enable pulling, or change the container manager. DBX_NON_INTERACTIVE
// keeps any fallback distrobox prompt from blocking the PTY.
func BuildToolboxdEnv(base []string, e Env) []string {
	m := envMap(base)
	scrubLoaderEnv(m)
	for k := range m {
		if strings.HasPrefix(k, "DBX_") || strings.HasPrefix(k, "CONTAINERS_") {
			delete(m, k)
		}
	}
	applyDistroboxEnv(m, e)
	m["DBX_NON_INTERACTIVE"] = "1"
	return envSlice(m)
}

// BuildIsolatedPodmanEnv constructs a minimal snap podman environment for
// isolated containers: only the variables the snap wrappers and Podman need
// are kept from base, so daemon/session secrets (SSH agent, D-Bus, systemd
// manager variables, arbitrary user env) never reach podman's process
// environment. SNAP_REAL_HOME/SNAP_USER_COMMON (and SNAP_USER_DATA) are
// preserved/restored so the podman wrapper resolves the same real user
// paths instead of falling back to HOME=SNAP_USER_COMMON and nesting
// UserCommon. The wrapper then adds staged libraries, helper paths and the
// snap-owned HOME/config paths.
func BuildIsolatedPodmanEnv(base []string, e Env) []string {
	keepExact := map[string]bool{
		"PATH": true, "USER": true, "LOGNAME": true, "TMPDIR": true,
		"XDG_RUNTIME_DIR": true, "DISTROBOX_SNAP_APP": true,
		"CONTAINERS_CONF": true, "CONTAINERS_STORAGE_CONF": true,
		"CONTAINERS_REGISTRIES_CONF": true,
		"XDG_CONFIG_HOME":            true, "XDG_DATA_HOME": true,
		"XDG_CACHE_HOME": true, "XDG_STATE_HOME": true,
		"TERM": true, "LANG": true,
		"SNAP_REAL_HOME": true, "SNAP_USER_COMMON": true, "SNAP_USER_DATA": true,
	}
	filtered := make(map[string]string)
	for k, v := range envMap(base) {
		if keepExact[k] || strings.HasPrefix(k, "LC_") {
			filtered[k] = v
		}
	}
	return BuildPodmanEnv(envSlice(filtered), e)
}

// BuildPodmanEnv constructs the environment for the staged podman binary,
// giving it the staged shared libraries and helper paths without leaking
// loader variables into user containers.
func BuildPodmanEnv(base []string, e Env) []string {
	m := envMap(base)
	delete(m, "LD_PRELOAD")
	delete(m, "LD_AUDIT")
	// Rootless podman can re-exec the snap podman wrapper; keep the real
	// user paths visible so the wrapper never falls back to deriving
	// realHome from HOME (which is set to SNAP_USER_COMMON below and would
	// nest snap/distrobox/common inside itself).
	m["SNAP_REAL_HOME"] = e.RealHome
	m["SNAP_USER_COMMON"] = e.UserCommon
	if e.UserData != "" {
		m["SNAP_USER_DATA"] = e.UserData
	}

	prefix := strings.Join([]string{
		e.BinDir(),
		filepath.Join(e.SnapRoot, "bin"),
		filepath.Join(e.SnapRoot, "usr", "sbin"),
		filepath.Join(e.SnapRoot, "usr", "bin"),
		filepath.Join(e.SnapRoot, "sbin"),
		filepath.Join(e.SnapRoot, "usr", "libexec", "podman"),
	}, ":")
	if orig := m["PATH"]; orig != "" {
		m["PATH"] = prefix + ":" + orig
	} else {
		m["PATH"] = prefix + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	m["LD_LIBRARY_PATH"] = SnapshotLibraryPath(e.SnapRoot)
	// Podman 5.7 containers/image looks for
	// $HOME/.config/containers/policy.json (ignoring XDG_CONFIG_HOME).
	// SNAP_USER_COMMON/.config/containers/policy.json is the snap-owned
	// symlink to the packaged policy, so run Podman with that HOME instead
	// of touching hidden files in the real user home. Distrobox itself
	// still receives the real HOME for container bind/home semantics.
	m["HOME"] = e.UserCommon
	m[AppEnvVar] = e.App
	m["CONTAINERS_CONF"] = e.ContainersConfPath()
	m["CONTAINERS_STORAGE_CONF"] = e.StorageConfPath()
	m["CONTAINERS_REGISTRIES_CONF"] = e.RegistriesConfPath()
	return envSlice(m)
}

func writeFileIfChanged(path string, data []byte, mode os.FileMode) (bool, error) {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		if info, statErr := os.Stat(path); statErr == nil && info.Mode().Perm() == mode.Perm() {
			return false, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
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
	if err := os.Rename(tmpName, path); err != nil {
		return false, err
	}
	return true, nil
}

func ensureSymlink(path, target string) (bool, error) {
	if existing, err := os.Readlink(path); err == nil && existing == target {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	_ = os.Remove(path)
	if err := os.Symlink(target, path); err != nil {
		return false, err
	}
	return true, nil
}

func stampMatches(path, want string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return string(data) == want
}

var helperScripts = []string{"distrobox-init", "distrobox-export", "distrobox-host-exec"}

// hostfsUidmapDir holds the host's file-capped newuidmap/newgidmap
// binaries. Symlinks in the snap user dir expose them without setuid
// copies inside the snap.
const hostfsUidmapDir = "/var/lib/snapd/hostfs/usr/bin"

func provisionScripts(e Env) (bool, error) {
	changed := false
	for _, name := range helperScripts {
		src := filepath.Join(e.SnapRoot, "bin", name)
		data, err := os.ReadFile(src)
		if err != nil {
			return false, fmt.Errorf("read helper script %s: %w", src, err)
		}
		dst := filepath.Join(e.ScriptsDir(), name)
		didChange, err := writeFileIfChanged(dst, data, 0o755)
		if err != nil {
			return false, fmt.Errorf("write helper script %s: %w", dst, err)
		}
		if didChange {
			changed = true
		}
	}
	return changed, nil
}

// Provision creates the writable user-side configuration, helper script
// copies and symlinks. It regenerates files when the snap revision or
// root changes, and rewrites anything missing.
func Provision(e Env) (bool, error) {
	if err := e.Validate(); err != nil {
		return false, err
	}
	changed := false
	dirs := []string{
		e.BinDir(),
		e.ConfigDir(),
		e.AppConfigDir(),
		e.ScriptsDir(),
		filepath.Join(e.UserCommon, ".cache"),
		filepath.Join(e.UserCommon, ".local", "share"),
		filepath.Join(e.UserCommon, ".local", "state"),
		e.RunRoot(),
		e.GraphRoot(),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return changed, fmt.Errorf("create %s: %w", dir, err)
		}
	}

	revisionStamp := fmt.Sprintf("schema=%s\nrevision=%s\nroot=%s\n", provisionSchema, e.Revision, e.SnapRoot)
	sharedStamp := revisionStamp
	sharedStampPath := filepath.Join(e.UserCommon, ".snap-provision.stamp")
	sharedOK := stampMatches(sharedStampPath, sharedStamp)
	if sharedOK {
		for _, path := range []string{
			e.StorageConfPath(),
			filepath.Join(e.ConfigDir(), "policy.json"),
			filepath.Join(e.ConfigDir(), "registries.conf"),
			filepath.Join(e.BinDir(), "newuidmap"),
			filepath.Join(e.BinDir(), "newgidmap"),
		} {
			if _, err := os.Lstat(path); err != nil {
				sharedOK = false
			}
		}
		for _, name := range helperScripts {
			if _, err := os.Stat(filepath.Join(e.ScriptsDir(), name)); err != nil {
				sharedOK = false
			}
		}
	}
	if !sharedOK {
		if _, err := writeFileIfChanged(e.StorageConfPath(), []byte(RenderStorageConf(e)), 0o644); err != nil {
			return changed, err
		}
		if _, err := ensureSymlink(filepath.Join(e.ConfigDir(), "policy.json"), e.SignaturePolicyPath()); err != nil {
			return changed, err
		}
		if _, err := ensureSymlink(filepath.Join(e.ConfigDir(), "registries.conf"), e.RegistriesConfPath()); err != nil {
			return changed, err
		}
		for _, helper := range []string{"newuidmap", "newgidmap"} {
			if _, err := ensureSymlink(
				filepath.Join(e.BinDir(), helper),
				filepath.Join(hostfsUidmapDir, helper),
			); err != nil {
				return changed, err
			}
		}
		if _, err := provisionScripts(e); err != nil {
			return changed, err
		}
		changed = true
		if _, err := writeFileIfChanged(sharedStampPath, []byte(sharedStamp), 0o644); err != nil {
			return changed, err
		}
	}

	appStamp := revisionStamp + "app=" + e.App + "\n"
	appStampPath := filepath.Join(e.AppConfigDir(), ".snap-provision.stamp")
	appOK := stampMatches(appStampPath, appStamp)
	if appOK {
		if _, err := os.Stat(e.ContainersConfPath()); err != nil {
			appOK = false
		}
	}
	if !appOK {
		if _, err := writeFileIfChanged(e.ContainersConfPath(), []byte(RenderContainersConf(e)), 0o644); err != nil {
			return changed, err
		}
		if _, err := writeFileIfChanged(appStampPath, []byte(appStamp), 0o644); err != nil {
			return changed, err
		}
		changed = true
	}
	profileChanged, err := profile.EnsureConfig(e.ProfileConfigPath())
	if err != nil {
		return changed, fmt.Errorf("ensure default profile config: %w", err)
	}
	if profileChanged {
		changed = true
	}
	return changed, nil
}
