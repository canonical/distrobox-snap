package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/seedimport"
	"github.com/canonical/distrobox-snap/internal/server"
)

type recordedCall struct {
	argv []string
	env  []string
}

type fakeRunner struct {
	mu    sync.Mutex
	calls []recordedCall
	run   func(ctx context.Context, argv []string, env []string) (server.RunResult, error)
}

func (r *fakeRunner) Run(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{argv: append([]string(nil), argv...), env: append([]string(nil), env...)})
	r.mu.Unlock()
	if r.run == nil {
		return server.RunResult{}, errors.New("unexpected command")
	}
	return r.run(ctx, argv, env)
}

func (r *fakeRunner) recorded() []recordedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedCall, len(r.calls))
	copy(out, r.calls)
	return out
}

func mapOf(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestDistroboxBackendAutoCreatesMissingContainerOffline(t *testing.T) {
	env := []string{"HOME=/home/alice", "DISTROBOX_SNAP_APP=toolboxd"}
	var runner fakeRunner
	runner.run = func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		switch strings.Join(argv, " ") {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 1}, nil
		case "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 0}, nil
		case "distrobox-wrapper create --name ubuntu --image localhost/ubuntu-toolbox:26.04 --yes":
			return server.RunResult{ExitCode: 0, Stdout: "created"}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}
	b := &server.DistroboxBackend{
		Binary:       "distrobox-wrapper",
		PodmanBinary: "podman",
		Env:          env,
		LockPath:     filepath.Join(t.TempDir(), "create.lock"),
		Runner:       &runner,
	}
	cmd, err := b.Command("ubuntu")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if got, want := cmd.Args, []string{"distrobox-wrapper", "enter", "ubuntu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("command args = %q, want %q", got, want)
	}
	if !reflect.DeepEqual(cmd.Env, env) {
		t.Fatalf("command env = %q, want %q", cmd.Env, env)
	}
	if len(cmd.Args) > 1 && cmd.Args[1] != "enter" {
		t.Fatalf("backend accepted unexpected argv: %q", cmd.Args)
	}

	calls := runner.recorded()
	if len(calls) != 3 {
		t.Fatalf("calls = %#v, want 3", calls)
	}
	if got, want := calls[2].argv, []string{"distrobox-wrapper", "create", "--name", "ubuntu", "--image", "localhost/ubuntu-toolbox:26.04", "--yes"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("create argv = %q, want %q", got, want)
	}
	for _, call := range calls {
		if !reflect.DeepEqual(call.env, env) {
			t.Fatalf("%q env = %q, want %q", call.argv, call.env, env)
		}
	}
}

func writeBackendSeed(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"oci/oci-layout": `{"imageLayoutVersion":"1.0.0"}`,
		"oci/index.json": `{"schemaVersion":2,"manifests":[]}`,
		"oci/blobs/sha256/" + strings.Repeat("b", 64): "blob",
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
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDistroboxBackendImportsSeedBeforeCreate(t *testing.T) {
	seedDir := writeBackendSeed(t)
	createLock := filepath.Join(t.TempDir(), "toolboxd-create.lock")
	var mu sync.Mutex
	imageExists := false
	created := false
	lockHeldDuringPull := false
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		mu.Lock()
		defer mu.Unlock()
		cmd := strings.Join(argv, " ")
		switch {
		case cmd == "podman container exists ubuntu":
			if created {
				return server.RunResult{ExitCode: 0}, nil
			}
			return server.RunResult{ExitCode: 1}, nil
		case cmd == "podman image exists localhost/ubuntu-toolbox:26.04":
			if imageExists {
				return server.RunResult{ExitCode: 0}, nil
			}
			return server.RunResult{ExitCode: 1}, nil
		case cmd == "podman pull oci:"+filepath.Join(seedDir, "oci")+":localhost/ubuntu-toolbox:26.04":
			f, err := os.OpenFile(createLock, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatalf("open create lock during pull: %v", err)
			}
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			lockHeldDuringPull = errors.Is(err, syscall.EWOULDBLOCK)
			_ = f.Close()
			imageExists = true
			return server.RunResult{ExitCode: 0}, nil
		case cmd == "distrobox-wrapper create --name ubuntu --image localhost/ubuntu-toolbox:26.04 --yes":
			created = true
			return server.RunResult{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	b := &server.DistroboxBackend{
		Binary:       "distrobox-wrapper",
		PodmanBinary: "podman",
		Env:          []string{"HOME=/home/alice", "DISTROBOX_SNAP_APP=toolboxd"},
		LockPath:     createLock,
		SeedImporter: &seedimport.Importer{
			SeedDir:  seedDir,
			LockPath: filepath.Join(t.TempDir(), "seed-import.lock"),
		},
		Runner: runner,
	}
	cmd, err := b.Command("ubuntu")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if got, want := cmd.Args, []string{"distrobox-wrapper", "enter", "ubuntu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("command args = %q, want %q", got, want)
	}
	if !lockHeldDuringPull {
		t.Fatal("existing toolboxd create lock was not held during seed import")
	}
	calls := runner.recorded()
	var cmds []string
	for _, c := range calls {
		cmds = append(cmds, strings.Join(c.argv, " "))
	}
	pullIdx, createIdx := -1, -1
	for i, c := range cmds {
		if strings.HasPrefix(c, "podman pull oci:") {
			pullIdx = i
		}
		if strings.HasPrefix(c, "distrobox-wrapper create ") {
			createIdx = i
		}
	}
	if pullIdx < 0 || createIdx < 0 || pullIdx > createIdx {
		t.Fatalf("expected seed pull before distrobox create: %q", cmds)
	}
}

func TestDistroboxBackendSeedImportFailureStopsCreate(t *testing.T) {
	seedDir := writeBackendSeed(t)
	if err := os.WriteFile(filepath.Join(seedDir, "oci", "unlisted"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		cmd := strings.Join(argv, " ")
		switch cmd {
		case "podman container exists ubuntu", "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 1}, nil
		default:
			t.Fatalf("unexpected command %q (must not pull/create on seed failure)", argv)
			return server.RunResult{}, nil
		}
	}}
	b := &server.DistroboxBackend{
		PodmanBinary: "podman",
		LockPath:     filepath.Join(t.TempDir(), "create.lock"),
		SeedImporter: &seedimport.Importer{
			SeedDir:  seedDir,
			LockPath: filepath.Join(t.TempDir(), "seed-import.lock"),
		},
		Runner: runner,
	}
	if _, err := b.Command("ubuntu"); err == nil || !strings.Contains(err.Error(), "prepare offline toolbox image") {
		t.Fatalf("Command error = %v, want seed verification failure", err)
	}
}

func TestDistroboxBackendExistingImageSkipsSeedImportWithoutSeed(t *testing.T) {
	var mu sync.Mutex
	created := false
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		mu.Lock()
		defer mu.Unlock()
		cmd := strings.Join(argv, " ")
		switch cmd {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 1}, nil
		case "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 0}, nil
		case "distrobox create --name ubuntu --image localhost/ubuntu-toolbox:26.04 --yes":
			created = true
			return server.RunResult{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q (seed must not be touched when image exists)", argv)
			return server.RunResult{}, nil
		}
	}}
	b := &server.DistroboxBackend{
		PodmanBinary: "podman",
		SeedImporter: &seedimport.Importer{
			SeedDir:  filepath.Join(t.TempDir(), "removed-seed"),
			LockPath: filepath.Join(t.TempDir(), "seed-import.lock"),
		},
		Runner: runner,
	}
	if _, err := b.Command("ubuntu"); err != nil {
		t.Fatalf("Command with existing image and removed seed: %v", err)
	}
	if !created {
		t.Fatal("container was not created from existing image")
	}
}

func TestDistroboxBackendExistingContainerSkipsCreate(t *testing.T) {
	runner := fakeRunner{run: func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		if strings.Join(argv, " ") != "podman container exists ubuntu" {
			t.Fatalf("unexpected command %q", argv)
		}
		return server.RunResult{ExitCode: 0}, nil
	}}
	b := &server.DistroboxBackend{PodmanBinary: "podman", Runner: &runner}
	if _, err := b.Command("ubuntu"); err != nil {
		t.Fatalf("Command: %v", err)
	}
	if calls := runner.recorded(); len(calls) != 1 {
		t.Fatalf("calls = %#v, want only container existence check", calls)
	}
}

func TestDistroboxBackendMissingImageFailsWithoutPull(t *testing.T) {
	var runner fakeRunner
	runner.run = func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		switch strings.Join(argv, " ") {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 1}, nil
		case "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 1, Stderr: "no such image"}, nil
		default:
			t.Fatalf("unexpected command %q (must not create or pull)", argv)
			return server.RunResult{}, nil
		}
	}
	b := &server.DistroboxBackend{PodmanBinary: "podman", Runner: &runner}
	if _, err := b.Command("ubuntu"); err == nil {
		t.Fatal("Command succeeded with missing offline image")
	} else if !strings.Contains(err.Error(), "refusing to pull") {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls := runner.recorded(); len(calls) != 2 {
		t.Fatalf("calls = %#v, want only the two podman checks", calls)
	}
}

func TestDistroboxBackendCreateFailureUnlocks(t *testing.T) {
	var runner fakeRunner
	runner.run = func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		switch strings.Join(argv, " ") {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 1}, nil
		case "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 0}, nil
		default:
			return server.RunResult{ExitCode: 1, Stderr: "create failed"}, nil
		}
	}
	lock := filepath.Join(t.TempDir(), "create.lock")
	b := &server.DistroboxBackend{PodmanBinary: "podman", LockPath: lock, Runner: &runner}
	if _, err := b.Command("ubuntu"); err == nil || !strings.Contains(err.Error(), "create failed") {
		t.Fatalf("Command error = %v, want create failure", err)
	}
	// The lock must have been released: a second Command proceeds instead of
	// deadlocking and returns the same create failure.
	done := make(chan error, 1)
	go func() {
		_, err := b.Command("ubuntu")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("second Command unexpectedly succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Command deadlocked after failed create (lock not released)")
	}
}

func TestDistroboxBackendCheckBlocksBeforeAnyCommand(t *testing.T) {
	var runner fakeRunner
	b := &server.DistroboxBackend{
		Runner: &runner,
		Check: func() error {
			return errors.New("dynamic greeter user")
		},
	}
	if _, err := b.Command("ubuntu"); err == nil || !strings.Contains(err.Error(), "dynamic greeter user") {
		t.Fatalf("Command error = %v", err)
	}
	if calls := runner.recorded(); len(calls) != 0 {
		t.Fatalf("backend ran helper commands despite failed user check: %#v", calls)
	}
}

func TestDistroboxBackendConcurrentAutoCreateOnce(t *testing.T) {
	var runner fakeRunner
	var mu sync.Mutex
	created := false
	createCalls := 0
	runner.run = func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		mu.Lock()
		defer mu.Unlock()
		switch strings.Join(argv, " ") {
		case "podman container exists ubuntu":
			if created {
				return server.RunResult{ExitCode: 0}, nil
			}
			return server.RunResult{ExitCode: 1}, nil
		case "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 0}, nil
		case "distrobox create --name ubuntu --image localhost/ubuntu-toolbox:26.04 --yes":
			createCalls++
			time.Sleep(100 * time.Millisecond)
			created = true
			return server.RunResult{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}
	lock := filepath.Join(t.TempDir(), "nested", "create.lock")
	b := &server.DistroboxBackend{
		PodmanBinary: "podman",
		LockPath:     lock,
		Runner:       &runner,
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := b.Command("ubuntu"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Command: %v", err)
	}
	mu.Lock()
	got := createCalls
	mu.Unlock()
	if got != 1 {
		t.Fatalf("create invoked %d times, want 1", got)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
}

func TestDistroboxBackendRejectsInvalidContainer(t *testing.T) {
	var runner fakeRunner
	b := &server.DistroboxBackend{Runner: &runner}
	if _, err := b.Command("bad;name"); err == nil {
		t.Fatal("Command accepted invalid container")
	}
	if calls := runner.recorded(); len(calls) != 0 {
		t.Fatalf("runner called for invalid container: %#v", calls)
	}
}
