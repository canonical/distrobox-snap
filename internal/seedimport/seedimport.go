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
	"strings"
	"syscall"
	"time"
)

const (
	// DefaultImage is the tagged OCI image provided by the seed payload.
	DefaultImage = "localhost/ubuntu-toolbox:26.04"

	checksumFilename = "SHA256SUMS"
	ociSubdir        = "oci"
	cleanupTimeout   = 30 * time.Second
	incompleteSuffix = ".incomplete"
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
	// Skipped is true when the image was already present locally.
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
	// $SNAP_USER_COMMON/seed-import.lock).
	LockPath string
}

// Ensure imports the offline toolbox image if it is not already present.
//
// Ordering:
//  1. If no incomplete-import marker exists, check local image existence and
//     skip immediately when present, without accessing the seed or acquiring
//     the seed lock (removed seed is safe).
//  2. Acquire the per-user flock and recheck the marker/image (another process
//     may have imported while waiting).
//  3. If a previous process died mid-import, remove only the possibly partial
//     tag recorded by our marker and clear the marker before retrying.
//  4. Verify every SHA256SUMS entry and the OCI layout before modifying
//     container storage.
//  5. Record a transient in-progress marker, import with the fixed local OCI
//     transport pull command, then verify the tagged image exists and remove
//     the marker.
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
	if strings.ContainsAny(podman, "\x00\r\n") {
		return Outcome{}, fmt.Errorf("invalid podman executable %q", podman)
	}
	if strings.ContainsAny(image, " \t\x00\r\n") || strings.HasPrefix(image, "-") {
		return Outcome{}, fmt.Errorf("invalid image reference %q", image)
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

	// Verify checksums and layout before modifying container storage. This
	// does not start Podman and leaves no files open to the seed.
	verified, err := Verify(i.SeedDir)
	if err != nil {
		return Outcome{}, fmt.Errorf("verify offline seed %s: %w", i.SeedDir, err)
	}
	if err := ctx.Err(); err != nil {
		return Outcome{VerifiedFiles: verified}, err
	}

	markerPath := incompleteMarkerPath(i.LockPath)
	if err := writeIncompleteMarker(markerPath, image); err != nil {
		return Outcome{VerifiedFiles: verified}, fmt.Errorf("write seed import marker: %w", err)
	}
	clearMarker := func() error {
		if err := os.Remove(markerPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}

	ociRef := "oci:" + filepath.Join(filepath.Clean(i.SeedDir), ociSubdir) + ":" + image
	res, err := runner.Run(ctx, []string{podman, "pull", ociRef}, env)
	if err != nil {
		cleanupErr := cleanupPartialImage(runner, podman, env, image)
		var markerErr error
		if cleanupErr == nil {
			markerErr = clearMarker()
		}
		return Outcome{VerifiedFiles: verified}, importError(image, ociRef, fmt.Errorf("pull failed: %w", err), combineCleanupErrors(cleanupErr, markerErr))
	}
	if res.ExitCode != 0 {
		cleanupErr := cleanupPartialImage(runner, podman, env, image)
		var markerErr error
		if cleanupErr == nil {
			markerErr = clearMarker()
		}
		cause := fmt.Errorf("pull failed: exit %d: %s", res.ExitCode, commandOutput(res))
		return Outcome{VerifiedFiles: verified}, importError(image, ociRef, cause, combineCleanupErrors(cleanupErr, markerErr))
	}

	// Post-import check: Podman must expose the requested tag. Use a fresh
	// context if the caller's context was cancelled just after a successful
	// pull so shutdown does not turn a completed import into a failure.
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	exists, err := imageExists(checkCtx, runner, podman, env, image)
	if err != nil {
		return Outcome{VerifiedFiles: verified}, fmt.Errorf("check imported image %q: %w", image, err)
	}
	if !exists {
		cleanupErr := cleanupPartialImage(runner, podman, env, image)
		var markerErr error
		if cleanupErr == nil {
			markerErr = clearMarker()
		}
		cause := fmt.Errorf("pull succeeded but image %q is not present locally", image)
		return Outcome{VerifiedFiles: verified}, importError(image, ociRef, cause, combineCleanupErrors(cleanupErr, markerErr))
	}
	if err := clearMarker(); err != nil {
		return Outcome{VerifiedFiles: verified}, fmt.Errorf("imported seed image %q but failed to clear incomplete marker: %w", image, err)
	}
	return Outcome{Imported: true, VerifiedFiles: verified}, nil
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

func combineCleanupErrors(cleanupErr, markerErr error) error {
	switch {
	case cleanupErr != nil && markerErr != nil:
		return fmt.Errorf("%v; clear marker: %w", cleanupErr, markerErr)
	case cleanupErr != nil:
		return cleanupErr
	case markerErr != nil:
		return fmt.Errorf("clear incomplete marker: %w", markerErr)
	default:
		return nil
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

// Verify checks every file listed in <seedDir>/SHA256SUMS, enforces that the
// OCI layout files and all files under oci/ are listed and regular, and
// returns the number of verified entries. All file handles are closed before
// returning.
func Verify(seedDir string) (int, error) {
	if seedDir == "" {
		return 0, errors.New("empty seed directory")
	}
	seedRoot := filepath.Clean(seedDir)
	data, err := os.ReadFile(filepath.Join(seedRoot, checksumFilename))
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", checksumFilename, err)
	}

	listed := make(map[string]bool)
	lines := strings.Split(string(data), "\n")
	count := 0
	for lineNo, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return 0, fmt.Errorf("%s line %d malformed: %q", checksumFilename, lineNo+1, line)
		}
		want := strings.ToLower(fields[0])
		if !isSHA256Hex(want) {
			return 0, fmt.Errorf("%s line %d: invalid SHA-256 %q", checksumFilename, lineNo+1, fields[0])
		}
		rel := strings.TrimPrefix(fields[1], "*")
		rel = filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
		if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, 0) {
			return 0, fmt.Errorf("%s line %d: invalid path %q", checksumFilename, lineNo+1, fields[1])
		}
		if listed[rel] {
			return 0, fmt.Errorf("%s: duplicate entry for %q", checksumFilename, rel)
		}
		listed[rel] = true

		full := filepath.Join(seedRoot, filepath.FromSlash(rel))
		relCheck, err := filepath.Rel(seedRoot, full)
		if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
			return 0, fmt.Errorf("%s: path %q escapes seed root", checksumFilename, rel)
		}
		info, err := os.Lstat(full)
		if err != nil {
			return 0, fmt.Errorf("seed file %s: %w", rel, err)
		}
		if !info.Mode().IsRegular() {
			return 0, fmt.Errorf("seed file %s is not a regular file", rel)
		}
		got, err := sha256File(full)
		if err != nil {
			return 0, fmt.Errorf("hash seed file %s: %w", rel, err)
		}
		if got != want {
			return 0, fmt.Errorf("seed checksum mismatch for %s: expected %s, got %s", rel, want, got)
		}
		count++
	}
	if count == 0 {
		return 0, fmt.Errorf("%s has no entries", checksumFilename)
	}
	for _, required := range []string{"oci/index.json", "oci/oci-layout"} {
		if !listed[required] {
			return 0, fmt.Errorf("%s does not list required OCI file %q", checksumFilename, required)
		}
	}

	ociRoot := filepath.Join(seedRoot, ociSubdir)
	info, err := os.Stat(ociRoot)
	if err != nil {
		return 0, fmt.Errorf("seed %s directory: %w", ociSubdir, err)
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("seed %s is not a directory", ociSubdir)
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
		if !listed[rel] {
			return fmt.Errorf("seed file %s is not listed in %s", rel, checksumFilename)
		}
		const blobPrefix = "oci/blobs/sha256/"
		if strings.HasPrefix(rel, blobPrefix) && len(rel) > len(blobPrefix) {
			blobs++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if blobs == 0 {
		return 0, fmt.Errorf("seed OCI layout has no blobs listed in %s", checksumFilename)
	}
	return count, nil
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
