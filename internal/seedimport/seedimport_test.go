package seedimport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	envs  [][]string
	run   func(ctx context.Context, argv []string, env []string) (Result, error)
}

func (r *fakeRunner) Run(ctx context.Context, argv []string, env []string) (Result, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), argv...))
	r.envs = append(r.envs, append([]string(nil), env...))
	run := r.run
	r.mu.Unlock()
	if run == nil {
		return Result{}, errors.New("unexpected command")
	}
	return run(ctx, argv, env)
}

func (r *fakeRunner) recorded() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.calls))
	copy(out, r.calls)
	return out
}

func (r *fakeRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func writeTestSeed(t *testing.T, overrides map[string]string) (string, int) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"oci/oci-layout": `{"imageLayoutVersion":"1.0.0"}`,
		"oci/index.json": `{"schemaVersion":2,"manifests":[]}`,
		"oci/blobs/sha256/" + strings.Repeat("a", 64): "blob-data",
		"manifest.json": `{"image":"localhost/ubuntu-toolbox:26.04"}`,
		"manifest.txt":  "image=localhost/ubuntu-toolbox:26.04\n",
	}
	for k, v := range overrides {
		files[k] = v
	}
	var names []string
	for rel := range files {
		names = append(names, rel)
	}
	sort.Strings(names)
	var sums strings.Builder
	for _, rel := range names {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(files[rel]), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(files[rel]))
		sums.WriteString(hex.EncodeToString(sum[:]) + "  " + rel + "\n")
	}
	if err := os.WriteFile(filepath.Join(dir, checksumFilename), []byte(sums.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, len(files)
}

func TestVerifyChecksums(t *testing.T) {
	seed, entries := writeTestSeed(t, nil)
	n, err := Verify(seed)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if n != entries {
		t.Fatalf("Verify count = %d, want %d", n, entries)
	}

	if err := os.WriteFile(filepath.Join(seed, "manifest.txt"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Verify(seed)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") || !strings.Contains(err.Error(), "manifest.txt") {
		t.Fatalf("Verify tampered error = %v", err)
	}
}

func TestVerifyRejectsBadLayout(t *testing.T) {
	t.Run("missing sums", func(t *testing.T) {
		_, err := Verify(t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "SHA256SUMS") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("malformed line", func(t *testing.T) {
		seed, _ := writeTestSeed(t, nil)
		if err := os.WriteFile(filepath.Join(seed, checksumFilename), []byte("not-a-line\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Verify(seed)
		if err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("path escape", func(t *testing.T) {
		seed, _ := writeTestSeed(t, nil)
		if err := os.WriteFile(filepath.Join(seed, checksumFilename), []byte(strings.Repeat("a", 64)+"  ../escape\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Verify(seed)
		if err == nil || !strings.Contains(err.Error(), "invalid path") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		seed, _ := writeTestSeed(t, nil)
		if err := os.Remove(filepath.Join(seed, "oci", "index.json")); err != nil {
			t.Fatal(err)
		}
		_, err := Verify(seed)
		if err == nil || !strings.Contains(err.Error(), "oci/index.json") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("unlisted oci file", func(t *testing.T) {
		seed, _ := writeTestSeed(t, nil)
		extra := filepath.Join(seed, "oci", "extra.json")
		if err := os.WriteFile(extra, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Verify(seed)
		if err == nil || !strings.Contains(err.Error(), "not listed") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("symlink in oci", func(t *testing.T) {
		seed, _ := writeTestSeed(t, nil)
		if err := os.Symlink("index.json", filepath.Join(seed, "oci", "link.json")); err != nil {
			t.Fatal(err)
		}
		_, err := Verify(seed)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("missing required file", func(t *testing.T) {
		seed, _ := writeTestSeed(t, nil)
		sums, err := os.ReadFile(filepath.Join(seed, checksumFilename))
		if err != nil {
			t.Fatal(err)
		}
		var kept []string
		for _, line := range strings.Split(strings.TrimSpace(string(sums)), "\n") {
			if !strings.Contains(line, "oci/index.json") {
				kept = append(kept, line)
			}
		}
		if err := os.WriteFile(filepath.Join(seed, checksumFilename), []byte(strings.Join(kept, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = Verify(seed)
		if err == nil || !strings.Contains(err.Error(), "required OCI file") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestEnsureSkipsWhenImageExistsWithoutSeedOrLock(t *testing.T) {
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		if strings.Join(argv, " ") != "podman image exists "+DefaultImage {
			t.Fatalf("unexpected command %q", argv)
		}
		return Result{ExitCode: 0}, nil
	}}
	missingSeed := filepath.Join(t.TempDir(), "not-mounted")
	lockDir := filepath.Join(t.TempDir(), "never-created")
	imp := &Importer{SeedDir: missingSeed, LockPath: filepath.Join(lockDir, "seed-import.lock")}
	out, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !out.Skipped || out.Imported {
		t.Fatalf("outcome = %+v", out)
	}
	if calls := runner.recorded(); len(calls) != 1 {
		t.Fatalf("calls = %q, want only image exists", calls)
	}
	if _, err := os.Stat(lockDir); !os.IsNotExist(err) {
		t.Fatalf("lock dir created despite skip: %v", err)
	}
}

func TestEnsureRechecksAfterLockAndSkipsWithoutSeed(t *testing.T) {
	var mu sync.Mutex
	existsCalls := 0
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		if len(argv) < 3 || argv[1] != "image" || argv[2] != "exists" {
			t.Fatalf("unexpected command %q", argv)
		}
		mu.Lock()
		existsCalls++
		n := existsCalls
		mu.Unlock()
		if n == 1 {
			return Result{ExitCode: 1}, nil
		}
		return Result{ExitCode: 0}, nil
	}}
	lockPath := filepath.Join(t.TempDir(), "seed-import.lock")
	imp := &Importer{SeedDir: filepath.Join(t.TempDir(), "missing"), LockPath: lockPath}
	out, err := imp.Ensure(context.Background(), runner, "podman", nil, "")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !out.Skipped || out.VerifiedFiles != 0 {
		t.Fatalf("outcome = %+v", out)
	}
	if calls := runner.recorded(); len(calls) != 2 {
		t.Fatalf("calls = %q, want precheck + locked recheck", calls)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
	if _, err := os.Stat(incompleteMarkerPath(lockPath)); !os.IsNotExist(err) {
		t.Fatalf("incomplete marker should not exist: %v", err)
	}
}

func TestEnsureImportsWithFixedOCIArgv(t *testing.T) {
	seed, entries := writeTestSeed(t, nil)
	var mu sync.Mutex
	imageExists := false
	var pullArgv []string
	var pullEnv []string
	var pullOCI string
	var pullTempDir string
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			if imageExists {
				return Result{ExitCode: 0}, nil
			}
			return Result{ExitCode: 1}, nil
		case len(argv) >= 2 && argv[1] == "pull":
			pullArgv = append([]string(nil), argv...)
			pullEnv = append([]string(nil), env...)
			if len(argv) != 3 || !strings.HasPrefix(argv[2], "oci:") || !strings.HasSuffix(argv[2], ":"+DefaultImage) {
				t.Fatalf("unexpected pull argv %q", argv)
			}
			pullOCI = strings.TrimSuffix(strings.TrimPrefix(argv[2], "oci:"), ":"+DefaultImage)
			pullTempDir = filepath.Dir(pullOCI)
			// The copy exists during pull and is outside the seed mount.
			if !strings.HasPrefix(filepath.Base(pullTempDir), tempDirPrefix) {
				t.Fatalf("temp dir %q lacks %q prefix", pullTempDir, tempDirPrefix)
			}
			if pullTempDir == seed || strings.HasPrefix(pullTempDir, seed+string(filepath.Separator)) {
				t.Fatalf("pull path %q is inside the seed", pullTempDir)
			}
			for _, rel := range []string{"oci/oci-layout", "oci/index.json", "oci/blobs/sha256/" + strings.Repeat("a", 64)} {
				if _, err := os.Stat(filepath.Join(pullTempDir, filepath.FromSlash(rel))); err != nil {
					t.Fatalf("temporary copy missing %s: %v", rel, err)
				}
			}
			if _, err := os.Stat(filepath.Join(pullTempDir, "manifest.txt")); !os.IsNotExist(err) {
				t.Fatalf("temporary copy unexpectedly includes non-OCI file: %v", err)
			}
			assertNoOpenSeedHandles(t, seed)
			imageExists = true
			return Result{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return Result{}, nil
		}
	}}
	lockDir := t.TempDir()
	lockPath := filepath.Join(lockDir, "seed-import.lock")
	imp := &Importer{SeedDir: seed, LockPath: lockPath}
	env := []string{"HOME=/home/test", "DISTROBOX_SNAP_APP=toolboxd"}
	out, err := imp.Ensure(context.Background(), runner, "podman-wrapper", env, DefaultImage)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !out.Imported || out.Skipped || out.VerifiedFiles != entries {
		t.Fatalf("outcome = %+v", out)
	}
	wantArgv := []string{"podman-wrapper", "pull", "oci:" + pullOCI + ":" + DefaultImage}
	if strings.Join(pullArgv, " ") != strings.Join(wantArgv, " ") {
		t.Fatalf("pull argv = %q, want %q", pullArgv, wantArgv)
	}
	if filepath.Dir(pullTempDir) != lockDir {
		t.Fatalf("pull temp dir %q is not beside lock %q", pullTempDir, lockPath)
	}
	if strings.Join(pullEnv, "\n") != strings.Join(env, "\n") {
		t.Fatalf("pull env = %q, want %q", pullEnv, env)
	}
	calls := runner.recorded()
	if len(calls) != 4 {
		t.Fatalf("calls = %q, want 4 (precheck, recheck, pull, postcheck)", calls)
	}
	if _, err := os.Stat(incompleteMarkerPath(lockPath)); !os.IsNotExist(err) {
		t.Fatalf("incomplete marker left behind: %v", err)
	}
	if _, err := os.Stat(pullTempDir); !os.IsNotExist(err) {
		t.Fatalf("temporary seed copy left behind: %v", err)
	}
	entriesDir, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entriesDir) != 1 || entriesDir[0].Name() != "seed-import.lock" {
		t.Fatalf("unexpected files in lock dir: %v", entriesDir)
	}
}

func assertNoOpenSeedHandles(t *testing.T, seed string) {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("/proc/self/fd unavailable")
	}
	prefix, err := filepath.Abs(seed)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err != nil {
			continue
		}
		if target == prefix || strings.HasPrefix(target, prefix+string(filepath.Separator)) {
			t.Fatalf("open file handle to seed remains: %s -> %s", fd.Name(), target)
		}
	}
}

func TestEnsureSkipsWhenContainerExistsWithoutSeedOrLock(t *testing.T) {
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		if strings.Join(argv, " ") != "podman container exists ubuntu" {
			t.Fatalf("unexpected command %q", argv)
		}
		return Result{ExitCode: 0}, nil
	}}
	missingSeed := filepath.Join(t.TempDir(), "not-mounted")
	lockDir := filepath.Join(t.TempDir(), "never-created")
	imp := &Importer{
		SeedDir:   missingSeed,
		LockPath:  filepath.Join(lockDir, "seed-import.lock"),
		Container: DefaultContainer,
	}
	out, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !out.Skipped || out.Imported {
		t.Fatalf("outcome = %+v", out)
	}
	if calls := runner.recorded(); len(calls) != 1 {
		t.Fatalf("calls = %q, want only container exists", calls)
	}
	if _, err := os.Stat(lockDir); !os.IsNotExist(err) {
		t.Fatalf("lock dir created despite skip: %v", err)
	}
}

func TestEnsureCleansStaleTempDirsAndTempOnError(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	lockDir := t.TempDir()
	lockPath := filepath.Join(lockDir, "seed-import.lock")
	stale := filepath.Join(lockDir, tempDirPrefix+"stale")
	if err := os.MkdirAll(filepath.Join(stale, "oci"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "oci", "junk"), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	var pullTemp string
	imageExists := false
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		switch {
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			if imageExists {
				return Result{ExitCode: 0}, nil
			}
			return Result{ExitCode: 1}, nil
		case len(argv) >= 2 && argv[1] == "pull":
			ref := strings.TrimSuffix(strings.TrimPrefix(argv[2], "oci:"), ":"+DefaultImage)
			pullTemp = filepath.Dir(ref)
			if _, err := os.Stat(stale); !os.IsNotExist(err) {
				t.Fatalf("stale temp dir was not removed: %v", err)
			}
			return Result{ExitCode: 1, Stderr: "injected failure"}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return Result{}, nil
		}
	}}
	imp := &Importer{SeedDir: seed, LockPath: lockPath}
	if _, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage); err == nil {
		t.Fatal("Ensure succeeded despite injected pull failure")
	}
	if _, err := os.Stat(pullTemp); !os.IsNotExist(err) {
		t.Fatalf("temporary copy left after pull failure: %v", err)
	}
	if _, err := os.Stat(incompleteMarkerPath(lockPath)); !os.IsNotExist(err) {
		t.Fatalf("incomplete marker left after cleanup: %v", err)
	}
}

func TestCopyOCIPayloadRechecksChecksum(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	verified, err := verifySeed(seed)
	if err != nil {
		t.Fatalf("verifySeed: %v", err)
	}
	blob := filepath.Join(seed, "oci", "blobs", "sha256", strings.Repeat("a", 64))
	if err := os.WriteFile(blob, []byte("tampered-after-verify"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	err = copyOCIPayload(verified, seed, dst)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch while copying") {
		t.Fatalf("copyOCIPayload error = %v, want checksum mismatch", err)
	}
}

func TestEnsureChecksumMismatchDoesNotImport(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	if err := os.WriteFile(filepath.Join(seed, "manifest.txt"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		if len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists" {
			return Result{ExitCode: 1}, nil
		}
		t.Fatalf("storage-mutating command called on bad checksum: %q", argv)
		return Result{}, nil
	}}
	lockPath := filepath.Join(t.TempDir(), "seed-import.lock")
	imp := &Importer{SeedDir: seed, LockPath: lockPath}
	_, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") || !strings.Contains(err.Error(), "manifest.txt") {
		t.Fatalf("Ensure error = %v", err)
	}
	for _, c := range runner.recorded() {
		if len(c) >= 2 && c[1] == "pull" || len(c) >= 2 && c[1] == "rmi" {
			t.Fatalf("unexpected storage command on checksum mismatch: %q", c)
		}
	}
	if _, err := os.Stat(incompleteMarkerPath(lockPath)); !os.IsNotExist(err) {
		t.Fatalf("incomplete marker should not exist after checksum failure: %v", err)
	}
}

func TestEnsurePullFailureCleansPartialTagAndRetries(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	var mu sync.Mutex
	imageExists := false
	pullCalls := 0
	rmiCalls := 0
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			if imageExists {
				return Result{ExitCode: 0}, nil
			}
			return Result{ExitCode: 1}, nil
		case len(argv) >= 2 && argv[1] == "pull":
			pullCalls++
			if pullCalls == 1 {
				imageExists = true // simulate a broken partial tag left by Podman
				return Result{ExitCode: 1, Stderr: "injected pull failure"}, nil
			}
			imageExists = true
			return Result{ExitCode: 0}, nil
		case len(argv) >= 3 && argv[1] == "rmi":
			rmiCalls++
			imageExists = false
			return Result{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return Result{}, nil
		}
	}}
	lockPath := filepath.Join(t.TempDir(), "seed-import.lock")
	imp := &Importer{SeedDir: seed, LockPath: lockPath}
	if _, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage); err == nil ||
		!strings.Contains(err.Error(), "injected pull failure") {
		t.Fatalf("first Ensure error = %v", err)
	}
	if _, err := os.Stat(incompleteMarkerPath(lockPath)); !os.IsNotExist(err) {
		t.Fatalf("incomplete marker left after successful cleanup: %v", err)
	}
	mu.Lock()
	if rmiCalls != 1 || pullCalls != 1 || imageExists {
		t.Fatalf("after failure: pull=%d rmi=%d exists=%v", pullCalls, rmiCalls, imageExists)
	}
	mu.Unlock()

	out, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
	if err != nil {
		t.Fatalf("retry Ensure: %v", err)
	}
	if !out.Imported {
		t.Fatalf("retry outcome = %+v", out)
	}
	mu.Lock()
	if pullCalls != 2 || rmiCalls != 1 {
		t.Fatalf("retry calls: pull=%d rmi=%d", pullCalls, rmiCalls)
	}
	mu.Unlock()
}

func TestEnsureCleanupFailureLeavesMarkerAndNextRunRecovers(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	var mu sync.Mutex
	imageExists := false
	pullCalls := 0
	rmiCalls := 0
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			if imageExists {
				return Result{ExitCode: 0}, nil
			}
			return Result{ExitCode: 1}, nil
		case len(argv) >= 2 && argv[1] == "pull":
			pullCalls++
			if pullCalls == 1 {
				imageExists = true // partial tag
				return Result{ExitCode: 1, Stderr: "first pull failed"}, nil
			}
			imageExists = true
			return Result{ExitCode: 0}, nil
		case len(argv) >= 3 && argv[1] == "rmi":
			rmiCalls++
			if rmiCalls == 1 {
				return Result{ExitCode: 1, Stderr: "rmi failed"}, nil
			}
			imageExists = false
			return Result{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return Result{}, nil
		}
	}}
	lockPath := filepath.Join(t.TempDir(), "seed-import.lock")
	imp := &Importer{SeedDir: seed, LockPath: lockPath}
	_, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
	if err == nil || !strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("Ensure error = %v, want cleanup failure", err)
	}
	if _, statErr := os.Stat(incompleteMarkerPath(lockPath)); statErr != nil {
		t.Fatalf("incomplete marker missing after failed cleanup: %v", statErr)
	}
	// A subsequent run must not skip the possibly broken tag: it sees the
	// marker, removes the tag, clears the marker and imports cleanly.
	out, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
	if err != nil {
		t.Fatalf("recovery Ensure: %v", err)
	}
	if !out.Imported {
		t.Fatalf("recovery outcome = %+v", out)
	}
	if _, statErr := os.Stat(incompleteMarkerPath(lockPath)); !os.IsNotExist(statErr) {
		t.Fatalf("incomplete marker left after recovery: %v", statErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if pullCalls != 2 || rmiCalls != 2 {
		t.Fatalf("pull=%d rmi=%d, want 2 and 2", pullCalls, rmiCalls)
	}
}

func TestEnsureRecoversMarkerWithMissingTag(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	lockPath := filepath.Join(t.TempDir(), "seed-import.lock")
	if err := os.WriteFile(incompleteMarkerPath(lockPath), []byte("incomplete\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	imageExists := false
	pullCalls := 0
	rmiCalls := 0
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			if imageExists {
				return Result{ExitCode: 0}, nil
			}
			return Result{ExitCode: 1}, nil
		case len(argv) >= 2 && argv[1] == "pull":
			pullCalls++
			imageExists = true
			return Result{ExitCode: 0}, nil
		case len(argv) >= 3 && argv[1] == "rmi":
			rmiCalls++
			imageExists = false
			return Result{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return Result{}, nil
		}
	}}
	imp := &Importer{SeedDir: seed, LockPath: lockPath}
	out, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !out.Imported || pullCalls != 1 || rmiCalls != 0 {
		t.Fatalf("outcome=%+v pull=%d rmi=%d", out, pullCalls, rmiCalls)
	}
	if _, err := os.Stat(incompleteMarkerPath(lockPath)); !os.IsNotExist(err) {
		t.Fatalf("marker left: %v", err)
	}
}

func TestEnsureCanceledPullReleasesLockAndRetries(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	lockPath := filepath.Join(t.TempDir(), "seed-import.lock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	imageExists := false
	pullCalls := 0
	var cleanupCtxErr error
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			if imageExists {
				return Result{ExitCode: 0}, nil
			}
			if ctx.Err() != nil {
				cleanupCtxErr = ctx.Err()
			}
			return Result{ExitCode: 1}, nil
		case len(argv) >= 2 && argv[1] == "pull":
			pullCalls++
			if pullCalls == 1 {
				cancel()
				return Result{}, ctx.Err()
			}
			imageExists = true
			return Result{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return Result{}, nil
		}
	}}
	imp := &Importer{SeedDir: seed, LockPath: lockPath}
	if _, err := imp.Ensure(ctx, runner, "podman", nil, DefaultImage); err == nil {
		t.Fatal("canceled Ensure succeeded")
	}
	if _, err := os.Stat(incompleteMarkerPath(lockPath)); !os.IsNotExist(err) {
		t.Fatalf("marker left after canceled pull cleanup: %v", err)
	}
	// A new context must be able to acquire the lock and complete the import.
	out, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
	if err != nil {
		t.Fatalf("retry Ensure: %v", err)
	}
	if !out.Imported || pullCalls != 2 {
		t.Fatalf("outcome=%+v pullCalls=%d", out, pullCalls)
	}
	mu.Lock()
	defer mu.Unlock()
	if cleanupCtxErr != nil {
		t.Fatalf("cleanup used a canceled context: %v", cleanupCtxErr)
	}
}

func TestEnsureRespectsFlock(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	lockPath := filepath.Join(t.TempDir(), "seed-import.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	precheckDone := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	imageExists := false
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			once.Do(func() { close(precheckDone) })
			if imageExists {
				return Result{ExitCode: 0}, nil
			}
			return Result{ExitCode: 1}, nil
		case len(argv) >= 2 && argv[1] == "pull":
			imageExists = true
			return Result{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return Result{}, nil
		}
	}}
	imp := &Importer{SeedDir: seed, LockPath: lockPath}
	done := make(chan error, 1)
	go func() {
		_, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
		done <- err
	}()
	select {
	case <-precheckDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Ensure did not reach precheck")
	}
	// Wait until the helper is likely blocked on the lock, then release.
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Ensure bypassed held flock: %v", err)
	default:
	}
	_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	_ = lockFile.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Ensure: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ensure did not finish after lock release")
	}
}

func TestEnsureConcurrentImportOnce(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	lockPath := filepath.Join(t.TempDir(), "seed-import.lock")
	pullStarted := make(chan struct{})
	releasePull := make(chan struct{})
	var pullOnce sync.Once
	var mu sync.Mutex
	imageExists := false
	pullCalls := 0
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		switch {
		case len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists":
			mu.Lock()
			exists := imageExists
			mu.Unlock()
			if exists {
				return Result{ExitCode: 0}, nil
			}
			return Result{ExitCode: 1}, nil
		case len(argv) >= 2 && argv[1] == "pull":
			mu.Lock()
			pullCalls++
			mu.Unlock()
			pullOnce.Do(func() { close(pullStarted) })
			<-releasePull
			mu.Lock()
			imageExists = true
			mu.Unlock()
			return Result{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return Result{}, nil
		}
	}}
	imp := &Importer{SeedDir: seed, LockPath: lockPath}
	type result struct {
		out Outcome
		err error
	}
	first := make(chan result, 1)
	go func() {
		out, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
		first <- result{out, err}
	}()
	select {
	case <-pullStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first import did not start pull")
	}
	second := make(chan result, 1)
	go func() {
		out, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage)
		second <- result{out, err}
	}()
	time.Sleep(100 * time.Millisecond)
	close(releasePull)
	r1 := <-first
	r2 := <-second
	if r1.err != nil || !r1.out.Imported {
		t.Fatalf("first = %+v, %v", r1.out, r1.err)
	}
	if r2.err != nil || !r2.out.Skipped || r2.out.Imported {
		t.Fatalf("second = %+v, %v", r2.out, r2.err)
	}
	mu.Lock()
	defer mu.Unlock()
	if pullCalls != 1 {
		t.Fatalf("pull calls = %d, want 1", pullCalls)
	}
}

func TestEnsureLeavesNoSeedFileHandles(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("/proc/self/fd unavailable")
	}
	seed, _ := writeTestSeed(t, nil)
	var mu sync.Mutex
	imageExists := false
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(argv) >= 3 && argv[1] == "image" && argv[2] == "exists" {
			if imageExists {
				return Result{ExitCode: 0}, nil
			}
			return Result{ExitCode: 1}, nil
		}
		if len(argv) >= 2 && argv[1] == "pull" {
			imageExists = true
			return Result{ExitCode: 0}, nil
		}
		t.Fatalf("unexpected command %q", argv)
		return Result{}, nil
	}}
	imp := &Importer{SeedDir: seed, LockPath: filepath.Join(t.TempDir(), "seed-import.lock")}
	if _, err := imp.Ensure(context.Background(), runner, "podman", nil, DefaultImage); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("cannot inspect /proc/self/fd")
	}
	prefix, err := filepath.Abs(seed)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err != nil {
			continue
		}
		if target == prefix || strings.HasPrefix(target, prefix+string(filepath.Separator)) {
			t.Fatalf("open file handle to seed remains: %s -> %s", fd.Name(), target)
		}
	}
}
