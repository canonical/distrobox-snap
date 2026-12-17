package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/canonical/distrobox-snap/internal/profile"
	"github.com/canonical/distrobox-snap/internal/protocol"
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

func classicProfileConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "toolbox-profile.json")
	cfg := profile.Default()
	cfg.DefaultProfile = profile.ProfileClassic
	if err := profile.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	return path
}

func inspectLabelsResult(labels map[string]string) server.RunResult {
	if labels == nil {
		labels = map[string]string{}
	}
	data, err := json.Marshal([]map[string]any{
		{"Config": map[string]any{"Labels": labels}},
	})
	if err != nil {
		panic(err)
	}
	return server.RunResult{Stdout: string(data)}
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
		Binary:            "distrobox-wrapper",
		PodmanBinary:      "podman",
		Env:               env,
		ProfileConfigPath: classicProfileConfig(t),
		LockPath:          filepath.Join(t.TempDir(), "create.lock"),
		Runner:            &runner,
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
	if cmd.Dir != "/home/alice" {
		t.Fatalf("command dir = %q, want validated HOME /home/alice", cmd.Dir)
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

func TestDistroboxBackendChildEnvIncludesSessionDisplayVars(t *testing.T) {
	var runner fakeRunner
	runner.run = func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		switch strings.Join(argv, " ") {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 0}, nil
		case "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(nil), nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}
	clientEnv := []protocol.EnvVar{
		{Key: "TERM", Value: "xterm-256color"},
		{Key: "DISPLAY", Value: ":0"},
		{Key: "WAYLAND_DISPLAY", Value: "/run/user/1000/snap.ubuntu-desktop-session/wayland-0"},
		{Key: "XAUTHORITY", Value: "/run/user/1000/snap.ubuntu-desktop-session/.mutter-Xwaylandauth.ABC123"},
		{Key: "XDG_SESSION_TYPE", Value: "wayland"},
		{Key: "XDG_CURRENT_DESKTOP", Value: "ubuntu:GNOME"},
		{Key: "XDG_SESSION_DESKTOP", Value: "ubuntu"},
		{Key: "PULSE_SERVER", Value: "unix:/run/user/1000/pulse/native"},
		{Key: "PIPEWIRE_RUNTIME_DIR", Value: "/run/user/1000"},
	}
	childEnv, err := server.BuildChildEnv([]string{"HOME=/home/alice", "PATH=/usr/bin:/bin"}, clientEnv)
	if err != nil {
		t.Fatalf("BuildChildEnv: %v", err)
	}
	b := &server.DistroboxBackend{
		Binary:       "distrobox-wrapper",
		PodmanBinary: "podman",
		Env:          []string{"HOME=/home/alice"},
		Runner:       &runner,
	}
	cmd, err := b.CommandWithEnv("ubuntu", childEnv)
	if err != nil {
		t.Fatalf("CommandWithEnv: %v", err)
	}
	got := mapOf(cmd.Env)
	for _, e := range clientEnv {
		if got[e.Key] != e.Value {
			t.Errorf("child env %s = %q, want %q", e.Key, got[e.Key], e.Value)
		}
	}
	for _, absent := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if _, ok := got[absent]; ok {
			t.Errorf("child env unexpectedly contains %s", absent)
		}
	}
}

func TestDistroboxBackendSessionWorkDirUsesValidatedHome(t *testing.T) {
	var runner fakeRunner
	runner.run = func(ctx context.Context, argv []string, commandEnv []string) (server.RunResult, error) {
		switch strings.Join(argv, " ") {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 0}, nil
		case "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(nil), nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}
	b := &server.DistroboxBackend{
		Binary:       "distrobox-wrapper",
		PodmanBinary: "podman",
		Env:          []string{"HOME=/home/other", "DISTROBOX_SNAP_APP=toolboxd"},
		WorkDir:      "/home/alice",
		Runner:       &runner,
	}
	cmd, err := b.CommandWithEnv("ubuntu", []string{"HOME=/home/client", "TERM=xterm"})
	if err != nil {
		t.Fatalf("CommandWithEnv: %v", err)
	}
	if cmd.Dir != "/home/alice" {
		t.Fatalf("command dir = %q, want explicit validated WorkDir /home/alice", cmd.Dir)
	}
	if got, want := cmd.Args, []string{"distrobox-wrapper", "enter", "ubuntu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("command args = %q, want %q", got, want)
	}
}

func TestDistroboxBackendRejectsInvalidSessionWorkDir(t *testing.T) {
	var runner fakeRunner
	b := &server.DistroboxBackend{
		PodmanBinary: "podman",
		WorkDir:      "relative/home",
		Runner:       &runner,
	}
	if _, err := b.Command("ubuntu"); err == nil || !strings.Contains(err.Error(), "invalid session working directory") {
		t.Fatalf("Command error = %v, want invalid session working directory", err)
	}
	if calls := runner.recorded(); len(calls) != 0 {
		t.Fatalf("runner called despite invalid workdir: %#v", calls)
	}
}

type seedCall struct {
	image     string
	container string
}

type fakeSeedEnsurer struct {
	mu     sync.Mutex
	calls  []seedCall
	ensure func(ctx context.Context, image, container string) error
}

func (f *fakeSeedEnsurer) Ensure(ctx context.Context, image, container string) error {
	f.mu.Lock()
	f.calls = append(f.calls, seedCall{image: image, container: container})
	ensure := f.ensure
	f.mu.Unlock()
	if ensure != nil {
		return ensure(ctx, image, container)
	}
	return nil
}

func (f *fakeSeedEnsurer) recorded() []seedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]seedCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func TestDistroboxBackendImportsSeedBeforeCreate(t *testing.T) {
	createLock := filepath.Join(t.TempDir(), "toolboxd-create.lock")
	var mu sync.Mutex
	imageExists := false
	created := false
	lockHeldDuringImport := false
	var sequence []string
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		mu.Lock()
		defer mu.Unlock()
		cmd := strings.Join(argv, " ")
		sequence = append(sequence, cmd)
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
		case cmd == "distrobox-wrapper create --name ubuntu --image localhost/ubuntu-toolbox:26.04 --yes":
			created = true
			return server.RunResult{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	ensurer := &fakeSeedEnsurer{ensure: func(ctx context.Context, image, container string) error {
		if image != server.DefaultToolboxImage || container != "ubuntu" {
			t.Fatalf("Ensure(%q, %q), want fixed default scope", image, container)
		}
		f, err := os.OpenFile(createLock, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatalf("open create lock during seed import: %v", err)
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		lockHeldDuringImport = errors.Is(err, syscall.EWOULDBLOCK)
		_ = f.Close()
		mu.Lock()
		sequence = append(sequence, "seed-import")
		imageExists = true
		mu.Unlock()
		return nil
	}}
	b := &server.DistroboxBackend{
		Binary:            "distrobox-wrapper",
		PodmanBinary:      "podman",
		Env:               []string{"HOME=/home/alice", "DISTROBOX_SNAP_APP=toolboxd"},
		ProfileConfigPath: classicProfileConfig(t),
		LockPath:          createLock,
		SeedImporter:      ensurer,
		Runner:            runner,
	}
	cmd, err := b.Command("ubuntu")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if got, want := cmd.Args, []string{"distrobox-wrapper", "enter", "ubuntu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("command args = %q, want %q", got, want)
	}
	if !lockHeldDuringImport {
		t.Fatal("existing toolboxd create lock was not held during seed-import call")
	}
	if calls := ensurer.recorded(); len(calls) != 1 || calls[0].image != server.DefaultToolboxImage || calls[0].container != "ubuntu" {
		t.Fatalf("seed-import calls = %+v, want one fixed-scope call", calls)
	}
	mu.Lock()
	gotSequence := append([]string(nil), sequence...)
	mu.Unlock()
	var callOrder []string
	for _, event := range gotSequence {
		if event == "podman container exists ubuntu" {
			callOrder = append(callOrder, "container")
		} else if event == "seed-import" {
			callOrder = append(callOrder, "seed")
		} else if event == "podman image exists localhost/ubuntu-toolbox:26.04" {
			callOrder = append(callOrder, "image")
		} else if strings.HasPrefix(event, "distrobox-wrapper create ") {
			callOrder = append(callOrder, "create")
		}
	}
	wantOrder := []string{"container", "seed", "image", "create"}
	if !reflect.DeepEqual(callOrder, wantOrder) {
		t.Fatalf("call order = %v, want %v (all calls: %v)", callOrder, wantOrder, gotSequence)
	}
}

func TestDistroboxBackendSeedImportFailureStopsCreate(t *testing.T) {
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		cmd := strings.Join(argv, " ")
		if cmd != "podman container exists ubuntu" {
			t.Fatalf("unexpected command %q (must not check image/create on seed failure)", argv)
		}
		return server.RunResult{ExitCode: 1}, nil
	}}
	ensurer := &fakeSeedEnsurer{ensure: func(ctx context.Context, image, container string) error {
		return errors.New("seed verify failed")
	}}
	b := &server.DistroboxBackend{
		PodmanBinary: "podman",
		LockPath:     filepath.Join(t.TempDir(), "create.lock"),
		SeedImporter: ensurer,
		Runner:       runner,
	}
	if _, err := b.Command("ubuntu"); err == nil || !strings.Contains(err.Error(), "prepare offline toolbox image") || !strings.Contains(err.Error(), "seed verify failed") {
		t.Fatalf("Command error = %v, want seed verification failure", err)
	}
}

func TestDistroboxBackendExistingImageCallsSeedServiceThenCreates(t *testing.T) {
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
			t.Fatalf("unexpected command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	ensurer := &fakeSeedEnsurer{}
	b := &server.DistroboxBackend{
		PodmanBinary:      "podman",
		ProfileConfigPath: classicProfileConfig(t),
		SeedImporter:      ensurer,
		Runner:            runner,
	}
	if _, err := b.Command("ubuntu"); err != nil {
		t.Fatalf("Command with existing image: %v", err)
	}
	if !created {
		t.Fatal("container was not created from existing image")
	}
	if calls := ensurer.recorded(); len(calls) != 1 {
		t.Fatalf("seed-import calls = %+v, want 1", calls)
	}
}

func TestDistroboxBackendCallsSeedImportOverSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "tb-si-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "seed.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	createLock := filepath.Join(dir, "create.lock")
	lockHeldDuringCall := false
	svc, err := seedimport.NewService(seedimport.ServiceConfig{
		SeedDir:  filepath.Join(dir, "missing-seed"),
		LockPath: filepath.Join(dir, "seed-import.lock"),
		Podman:   "podman",
		Runner: seedimport.RunnerFunc(func(ctx context.Context, argv []string, env []string) (seedimport.Result, error) {
			if strings.Join(argv, " ") != "podman container exists ubuntu" {
				t.Fatalf("service ran unexpected command %q", argv)
			}
			f, err := os.OpenFile(createLock, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatalf("open create lock during service call: %v", err)
			}
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			lockHeldDuringCall = errors.Is(err, syscall.EWOULDBLOCK)
			_ = f.Close()
			// Existing container -> service skips without touching the seed.
			return seedimport.Result{ExitCode: 0}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- svc.ServeOne(context.Background(), ln, 0) }()
	defer ln.Close()

	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		switch strings.Join(argv, " ") {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 1}, nil
		case "podman image exists localhost/ubuntu-toolbox:26.04":
			return server.RunResult{ExitCode: 0}, nil
		case "distrobox create --name ubuntu --image localhost/ubuntu-toolbox:26.04 --yes":
			return server.RunResult{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected backend command %q", argv)
			return server.RunResult{}, nil
		}
	}}
	b := &server.DistroboxBackend{
		PodmanBinary:      "podman",
		ProfileConfigPath: classicProfileConfig(t),
		LockPath:          createLock,
		SeedImporter:      &seedimport.Client{SocketPath: socketPath},
		Runner:            runner,
	}
	if _, err := b.Command("ubuntu"); err != nil {
		t.Fatalf("Command: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeOne: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("socket-activated seed service did not exit after one request")
	}
	if !lockHeldDuringCall {
		t.Fatal("create lock was not held during socket seed-import call")
	}
}

func TestDistroboxBackendExistingContainerSkipsCreate(t *testing.T) {
	runner := fakeRunner{run: func(ctx context.Context, argv []string, env []string) (server.RunResult, error) {
		switch strings.Join(argv, " ") {
		case "podman container exists ubuntu":
			return server.RunResult{ExitCode: 0}, nil
		case "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(nil), nil
		default:
			t.Fatalf("unexpected command %q", argv)
		}
		return server.RunResult{}, nil
	}}
	b := &server.DistroboxBackend{PodmanBinary: "podman", Runner: &runner}
	if _, err := b.Command("ubuntu"); err != nil {
		t.Fatalf("Command: %v", err)
	}
	if calls := runner.recorded(); len(calls) != 2 {
		t.Fatalf("calls = %#v, want existence + legacy label inspection", calls)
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
	b := &server.DistroboxBackend{PodmanBinary: "podman", ProfileConfigPath: classicProfileConfig(t), LockPath: lock, Runner: &runner}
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
		case "podman inspect --type container --format json ubuntu":
			return inspectLabelsResult(nil), nil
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
		PodmanBinary:      "podman",
		ProfileConfigPath: classicProfileConfig(t),
		LockPath:          lock,
		Runner:            &runner,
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
