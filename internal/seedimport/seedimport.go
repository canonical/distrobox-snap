// Package seedimport imports the offline Ubuntu toolbox seed image from the
// read-only ubuntu-toolbox-seed content mount into the user's writable
// Podman storage.
package seedimport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/protocol"
)

const (
	// DefaultImage is the tagged OCI image provided by the seed payload.
	DefaultImage = "localhost/ubuntu-toolbox:26.04"
	// DefaultContainer is the fixed default container auto-created by toolboxd.
	DefaultContainer = "ubuntu"

	checksumFilename = "SHA256SUMS"
	ociSubdir        = "oci"
	cleanupTimeout   = 30 * time.Second
	incompleteSuffix = ".incomplete"
	tempDirPrefix    = ".seed-import-"
)

// Result is the outcome of one helper command.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner runs fixed-argv helper commands. It is injectable for tests; a nil
// Runner uses os/exec (via Ensure).
type Runner interface {
	Run(ctx context.Context, argv []string, env []string) (Result, error)
}

// RunnerFunc adapts a function to Runner.
type RunnerFunc func(ctx context.Context, argv []string, env []string) (Result, error)

func (f RunnerFunc) Run(ctx context.Context, argv []string, env []string) (Result, error) {
	return f(ctx, argv, env)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, argv []string, env []string) (Result, error) {
	if len(argv) == 0 || argv[0] == "" {
		return Result{}, errors.New("empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		return res, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return res, ctxErr
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	return res, err
}

// Outcome reports what Ensure did.
type Outcome struct {
	// Skipped is true when the image or container was already present locally.
	Skipped bool
	// Imported is true when this call imported the image from the seed.
	Imported bool
	// VerifiedFiles is the number of SHA256SUMS entries verified before an
	// import attempt.
	VerifiedFiles int
}

// Importer imports the offline image from SeedDir under LockPath.
type Importer struct {
	// SeedDir is the read-only seed mount (for example $SNAP/seed).
	SeedDir string
	// LockPath is the per-user flock file serializing imports (for example
	// $SNAP_USER_COMMON/seed-import.lock). Temporary OCI copies are created
	// beside it in its parent directory.
	LockPath string
	// Container, when non-empty, is checked first and skipped without
	// touching the seed or lock when that container already exists.
	Container string
}

// Ensure imports the offline toolbox image if it is not already present.
//
// Ordering:
//  1. If Container is configured and already exists, skip immediately
//     without accessing the seed or acquiring the seed lock.
//  2. If no incomplete-import marker exists, check local image existence and
//     skip immediately when present, without accessing the seed or acquiring
//     the seed lock (removed seed is safe).
//  3. Acquire the per-user flock and recheck container/marker/image (another
//     process may have imported or created while waiting).
//  4. If a previous process died mid-import, remove only the possibly partial
//     tag recorded by our marker and clear the marker before retrying.
//  5. Verify every SHA256SUMS entry and the OCI layout before modifying
//     container storage.
//  6. Copy the verified OCI payload into a private temporary directory under
//     the lock directory while rechecking each file's SHA-256, and close all
//     seed file handles before invoking Podman.
//  7. Record a transient in-progress marker, import with the fixed local OCI
//     transport pull command using the temporary copy, verify the tagged image
//     exists, remove the temporary copy and remove the marker.
//
// There is no success marker file: local Podman image presence is the only
// source of truth. On a failed pull, only a tag confirmed absent before the
// attempt is removed (via rmi -f); the marker stays only if cleanup failed so
// a later run retries recovery instead of accepting a broken partial image.
// The OS releases the flock if the process dies.
func (i *Importer) Ensure(ctx context.Context, runner Runner, podman string, env []string, image string) (Outcome, error) {
	if runner == nil {
		runner = execRunner{}
	}
	if podman == "" {
		podman = "podman"
	}
	if image == "" {
		image = DefaultImage
	}
	if err := validateImageReference(image); err != nil {
		return Outcome{}, err
	}
	if strings.ContainsAny(podman, "\x00\r\n") {
		return Outcome{}, fmt.Errorf("invalid podman executable %q", podman)
	}
	container := ""
	if i != nil {
		container = i.Container
	}
	if container != "" {
		if err := protocol.ValidateContainerName(container); err != nil {
			return Outcome{}, err
		}
	}

	if container != "" {
		exists, err := containerExists(ctx, runner, podman, env, container)
		if err != nil {
			return Outcome{}, err
		}
		if exists {
			return Outcome{Skipped: true}, nil
		}
	}

	var markerPresent bool
	if i != nil && i.LockPath != "" {
		var err error
		markerPresent, err = fileExists(incompleteMarkerPath(i.LockPath))
		if err != nil {
			return Outcome{}, err
		}
	}
	if !markerPresent {
		exists, err := imageExists(ctx, runner, podman, env, image)
		if err != nil {
			return Outcome{}, err
		}
		if exists {
			return Outcome{Skipped: true}, nil
		}
	}

	if i == nil {
		return Outcome{}, errors.New("seed importer is nil")
	}
	if i.SeedDir == "" {
		return Outcome{}, fmt.Errorf("offline image %q is missing and the seed directory is not configured", image)
	}
	if i.LockPath == "" {
		return Outcome{}, fmt.Errorf("offline image %q is missing and the seed import lock path is not configured", image)
	}

	lock, err := acquireLock(i.LockPath)
	if err != nil {
		return Outcome{}, fmt.Errorf("lock seed import: %w", err)
	}
	defer lock.Close()

	if container != "" {
		exists, err := containerExists(ctx, runner, podman, env, container)
		if err != nil {
			return Outcome{}, err
		}
		if exists {
			return Outcome{Skipped: true}, nil
		}
	}

	markerPresent, err = fileExists(incompleteMarkerPath(i.LockPath))
	if err != nil {
		return Outcome{}, err
	}
	if markerPresent {
		if err := i.recoverPartialImport(runner, podman, env, image); err != nil {
			return Outcome{}, fmt.Errorf("recover incomplete seed import: %w", err)
		}
	} else {
		exists, err := imageExists(ctx, runner, podman, env, image)
		if err != nil {
			return Outcome{}, err
		}
		if exists {
			return Outcome{Skipped: true}, nil
		}
	}

	// Verify checksums and layout before copying or modifying container
	// storage. This does not start Podman and leaves no files open to the
	// seed.
	verified, err := verifySeed(i.SeedDir)
	if err != nil {
		return Outcome{}, fmt.Errorf("verify offline seed %s: %w", i.SeedDir, err)
	}
	if err := ctx.Err(); err != nil {
		return Outcome{VerifiedFiles: verified.count}, err
	}

	tempBase := filepath.Dir(i.LockPath)
	if err := cleanupStaleTempDirs(tempBase); err != nil {
		return Outcome{VerifiedFiles: verified.count}, fmt.Errorf("clean stale seed import temporary directories: %w", err)
	}
	tempDir, err := os.MkdirTemp(tempBase, tempDirPrefix)
	if err != nil {
		return Outcome{VerifiedFiles: verified.count}, fmt.Errorf("create seed import temporary directory: %w", err)
	}
	tempRemoved := false
	removeTemp := func() error {
		if tempRemoved {
			return nil
		}
		if err := os.RemoveAll(tempDir); err != nil {
			return fmt.Errorf("remove temporary seed copy: %w", err)
		}
		tempRemoved = true
		return nil
	}
	defer func() { _ = removeTemp() }()

	if err := copyOCIPayload(verified, i.SeedDir, tempDir); err != nil {
		tempErr := removeTemp()
		return Outcome{VerifiedFiles: verified.count}, combineErrors(
			fmt.Errorf("copy verified offline seed %s: %w", i.SeedDir, err),
			tempErr,
		)
	}
	if err := ctx.Err(); err != nil {
		tempErr := removeTemp()
		return Outcome{VerifiedFiles: verified.count}, combineErrors(err, tempErr)
	}

	markerPath := incompleteMarkerPath(i.LockPath)
	if err := writeIncompleteMarker(markerPath, image); err != nil {
		tempErr := removeTemp()
		return Outcome{VerifiedFiles: verified.count}, combineErrors(fmt.Errorf("write seed import marker: %w", err), tempErr)
	}
	clearMarker := func() error {
		if err := os.Remove(markerPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("clear incomplete marker: %w", err)
		}
		return nil
	}

	ociRef := "oci:" + filepath.Join(tempDir, ociSubdir) + ":" + image
	res, err := runner.Run(ctx, []string{podman, "pull", ociRef}, env)
	if err != nil {
		cleanupErr := cleanupPartialImage(runner, podman, env, image)
		var markerErr error
		if cleanupErr == nil {
			markerErr = clearMarker()
		}
		tempErr := removeTemp()
		return Outcome{VerifiedFiles: verified.count}, importError(image, ociRef,
			fmt.Errorf("pull failed: %w", err), combineErrors(cleanupErr, markerErr, tempErr))
	}
	if res.ExitCode != 0 {
		cleanupErr := cleanupPartialImage(runner, podman, env, image)
		var markerErr error
		if cleanupErr == nil {
			markerErr = clearMarker()
		}
		tempErr := removeTemp()
		cause := fmt.Errorf("pull failed: exit %d: %s", res.ExitCode, commandOutput(res))
		return Outcome{VerifiedFiles: verified.count}, importError(image, ociRef, cause, combineErrors(cleanupErr, markerErr, tempErr))
	}

	// Post-import check: Podman must expose the requested tag. Use a fresh
	// context if the caller's context was cancelled just after a successful
	// pull so shutdown does not turn a completed import into a failure.
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	exists, err := imageExists(checkCtx, runner, podman, env, image)
	if err != nil {
		tempErr := removeTemp()
		return Outcome{VerifiedFiles: verified.count}, combineErrors(fmt.Errorf("check imported image %q: %w", image, err), tempErr)
	}
	if !exists {
		cleanupErr := cleanupPartialImage(runner, podman, env, image)
		var markerErr error
		if cleanupErr == nil {
			markerErr = clearMarker()
		}
		tempErr := removeTemp()
		cause := fmt.Errorf("pull succeeded but image %q is not present locally", image)
		return Outcome{VerifiedFiles: verified.count}, importError(image, ociRef, cause, combineErrors(cleanupErr, markerErr, tempErr))
	}
	if err := clearMarker(); err != nil {
		tempErr := removeTemp()
		return Outcome{VerifiedFiles: verified.count}, combineErrors(fmt.Errorf("imported seed image %q: %w", image, err), tempErr)
	}
	tempErr := removeTemp()
	if tempErr != nil {
		return Outcome{VerifiedFiles: verified.count}, fmt.Errorf("imported seed image %q but failed to clean temporary seed copy: %w", image, tempErr)
	}
	return Outcome{Imported: true, VerifiedFiles: verified.count}, nil
}

func validateImageReference(image string) error {
	if strings.ContainsAny(image, " \t\x00\r\n") || strings.HasPrefix(image, "-") {
		return fmt.Errorf("invalid image reference %q", image)
	}
	return nil
}

func incompleteMarkerPath(lockPath string) string {
	return lockPath + incompleteSuffix
}

func fileExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func writeIncompleteMarker(path, image string) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return os.WriteFile(path, []byte("incomplete "+image+"\n"), 0o600)
}

// recoverPartialImport clears a tag that could only have been created by an
// earlier interrupted import (the marker is written only after image
// absence was confirmed under the lock). It then removes the marker.
func (i *Importer) recoverPartialImport(runner Runner, podman string, env []string, image string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	exists, err := imageExists(ctx, runner, podman, env, image)
	if err != nil {
		return fmt.Errorf("check partial image: %w", err)
	}
	if exists {
		res, err := runner.Run(ctx, []string{podman, "rmi", "-f", image}, env)
		if err != nil {
			return fmt.Errorf("remove incomplete image %q: %w", image, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("remove incomplete image %q: podman rmi exit %d: %s", image, res.ExitCode, commandOutput(res))
		}
	}
	if err := os.Remove(incompleteMarkerPath(i.LockPath)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove incomplete marker: %w", err)
	}
	return nil
}

func combineErrors(parts ...error) error {
	var msgs []string
	for _, err := range parts {
		if err != nil {
			msgs = append(msgs, err.Error())
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	return errors.New(strings.Join(msgs, "; "))
}

func containerExists(ctx context.Context, runner Runner, podman string, env []string, container string) (bool, error) {
	res, err := runner.Run(ctx, []string{podman, "container", "exists", container}, env)
	if err != nil {
		return false, fmt.Errorf("check local container %q: %w", container, err)
	}
	switch res.ExitCode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		return false, fmt.Errorf("check local container %q: podman exit %d: %s", container, res.ExitCode, commandOutput(res))
	}
}

func imageExists(ctx context.Context, runner Runner, podman string, env []string, image string) (bool, error) {
	res, err := runner.Run(ctx, []string{podman, "image", "exists", image}, env)
	if err != nil {
		return false, fmt.Errorf("check local image %q: %w", image, err)
	}
	switch res.ExitCode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		return false, fmt.Errorf("check local image %q: podman exit %d: %s", image, res.ExitCode, commandOutput(res))
	}
}

func cleanupPartialImage(runner Runner, podman string, env []string, image string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	exists, err := imageExists(ctx, runner, podman, env, image)
	if err != nil {
		return fmt.Errorf("check partial image: %w", err)
	}
	if !exists {
		return nil
	}
	res, err := runner.Run(ctx, []string{podman, "rmi", "-f", image}, env)
	if err != nil {
		return fmt.Errorf("remove partial image %q: %w", image, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("remove partial image %q: podman rmi exit %d: %s", image, res.ExitCode, commandOutput(res))
	}
	return nil
}

func importError(image, ociRef string, cause, cleanupErr error) error {
	if cleanupErr != nil {
		return fmt.Errorf("import seed image %q from %s: %v; cleanup: %v", image, ociRef, cause, cleanupErr)
	}
	return fmt.Errorf("import seed image %q from %s: %w", image, ociRef, cause)
}

func commandOutput(res Result) string {
	text := strings.TrimSpace(res.Stderr)
	if text == "" {
		text = strings.TrimSpace(res.Stdout)
	}
	if text == "" {
		return "(no output)"
	}
	text = strings.Join(strings.Fields(text), " ")
	const max = 300
	if len(text) > max {
		text = text[:max] + "..."
	}
	return text
}

type verifiedSeed struct {
	count     int
	checksums map[string]string
}

// Verify checks every file listed in <seedDir>/SHA256SUMS, enforces that the
// OCI layout files and all files under oci/ are listed and regular, and
// returns the number of verified entries. All file handles are closed before
// returning.
func Verify(seedDir string) (int, error) {
	verified, err := verifySeed(seedDir)
	if err != nil {
		return 0, err
	}
	return verified.count, nil
}

func verifySeed(seedDir string) (*verifiedSeed, error) {
	if seedDir == "" {
		return nil, errors.New("empty seed directory")
	}
	seedRoot := filepath.Clean(seedDir)
	data, err := os.ReadFile(filepath.Join(seedRoot, checksumFilename))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", checksumFilename, err)
	}

	checksums := make(map[string]string)
	lines := strings.Split(string(data), "\n")
	count := 0
	for lineNo, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("%s line %d malformed: %q", checksumFilename, lineNo+1, line)
		}
		want := strings.ToLower(fields[0])
		if !isSHA256Hex(want) {
			return nil, fmt.Errorf("%s line %d: invalid SHA-256 %q", checksumFilename, lineNo+1, fields[0])
		}
		rel := strings.TrimPrefix(fields[1], "*")
		rel = filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
		if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, 0) {
			return nil, fmt.Errorf("%s line %d: invalid path %q", checksumFilename, lineNo+1, fields[1])
		}
		if _, exists := checksums[rel]; exists {
			return nil, fmt.Errorf("%s: duplicate entry for %q", checksumFilename, rel)
		}
		checksums[rel] = want

		full := filepath.Join(seedRoot, filepath.FromSlash(rel))
		relCheck, err := filepath.Rel(seedRoot, full)
		if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("%s: path %q escapes seed root", checksumFilename, rel)
		}
		info, err := os.Lstat(full)
		if err != nil {
			return nil, fmt.Errorf("seed file %s: %w", rel, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("seed file %s is not a regular file", rel)
		}
		got, err := sha256File(full)
		if err != nil {
			return nil, fmt.Errorf("hash seed file %s: %w", rel, err)
		}
		if got != want {
			return nil, fmt.Errorf("seed checksum mismatch for %s: expected %s, got %s", rel, want, got)
		}
		count++
	}
	if count == 0 {
		return nil, fmt.Errorf("%s has no entries", checksumFilename)
	}
	for _, required := range []string{"oci/index.json", "oci/oci-layout"} {
		if _, ok := checksums[required]; !ok {
			return nil, fmt.Errorf("%s does not list required OCI file %q", checksumFilename, required)
		}
	}

	ociRoot := filepath.Join(seedRoot, ociSubdir)
	info, err := os.Stat(ociRoot)
	if err != nil {
		return nil, fmt.Errorf("seed %s directory: %w", ociSubdir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("seed %s is not a directory", ociSubdir)
	}
	blobs := 0
	err = filepath.WalkDir(ociRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			rel, _ := filepath.Rel(seedRoot, path)
			return fmt.Errorf("seed file %s is a symlink", filepath.ToSlash(rel))
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			rel, _ := filepath.Rel(seedRoot, path)
			return fmt.Errorf("seed entry %s is not a regular file", filepath.ToSlash(rel))
		}
		rel, err := filepath.Rel(seedRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if _, ok := checksums[rel]; !ok {
			return fmt.Errorf("seed file %s is not listed in %s", rel, checksumFilename)
		}
		const blobPrefix = "oci/blobs/sha256/"
		if strings.HasPrefix(rel, blobPrefix) && len(rel) > len(blobPrefix) {
			blobs++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if blobs == 0 {
		return nil, fmt.Errorf("seed OCI layout has no blobs listed in %s", checksumFilename)
	}
	return &verifiedSeed{count: count, checksums: checksums}, nil
}

func cleanupStaleTempDirs(base string) error {
	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), tempDirPrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(base, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// copyOCIPayload copies the verified OCI layout files into dstRoot under
// oci/, re-hashing every copied file and closing each file before moving on.
// It copies only files under oci/; no seed handle remains open on return.
func copyOCIPayload(seed *verifiedSeed, seedRoot, dstRoot string) error {
	if seed == nil {
		return errors.New("nil verified seed")
	}
	var rels []string
	prefix := ociSubdir + "/"
	for rel := range seed.checksums {
		if strings.HasPrefix(rel, prefix) {
			rels = append(rels, rel)
		}
	}
	if len(rels) == 0 {
		return errors.New("verified seed has no OCI payload files")
	}
	sort.Strings(rels)
	for _, rel := range rels {
		src := filepath.Join(seedRoot, filepath.FromSlash(rel))
		dst := filepath.Join(dstRoot, filepath.FromSlash(rel))
		if err := copyVerifiedFile(src, dst, rel, seed.checksums[rel]); err != nil {
			return err
		}
	}
	return nil
}

func copyVerifiedFile(srcPath, dstPath, rel, want string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open seed file %s: %w", rel, err)
	}
	info, err := src.Stat()
	if err != nil {
		_ = src.Close()
		return fmt.Errorf("stat seed file %s: %w", rel, err)
	}
	if !info.Mode().IsRegular() {
		_ = src.Close()
		return fmt.Errorf("seed file %s is not a regular file", rel)
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		_ = src.Close()
		return fmt.Errorf("create temporary seed directory for %s: %w", rel, err)
	}
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = src.Close()
		return fmt.Errorf("create temporary seed file %s: %w", rel, err)
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(dst, h), src)
	srcCloseErr := src.Close()
	dstCloseErr := dst.Close()
	if copyErr != nil {
		return fmt.Errorf("copy seed file %s: %w", rel, copyErr)
	}
	if srcCloseErr != nil {
		return fmt.Errorf("close seed file %s: %w", rel, srcCloseErr)
	}
	if dstCloseErr != nil {
		return fmt.Errorf("close temporary seed file %s: %w", rel, dstCloseErr)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fmt.Errorf("seed checksum mismatch while copying %s: expected %s, got %s", rel, want, got)
	}
	return nil
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, f)
	closeErr := f.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type fileLock struct {
	f *os.File
}

func (l *fileLock) Close() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}

func acquireLock(path string) (*fileLock, error) {
	if path == "" {
		return nil, errors.New("empty lock path")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &fileLock{f: f}, nil
}
