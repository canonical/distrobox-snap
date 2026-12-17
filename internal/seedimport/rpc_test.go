package seedimport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "si-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func startTestService(t *testing.T, cfg ServiceConfig) (string, <-chan error) {
	t.Helper()
	if cfg.LockPath == "" {
		cfg.LockPath = filepath.Join(shortTempDir(t), "seed-import.lock")
	}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	sockPath := filepath.Join(shortTempDir(t), "seed-import.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- svc.ServeOne(context.Background(), ln, cfg.AcceptTimeout)
		close(done)
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	})
	return sockPath, done
}

func waitServiceDone(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeOne: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("seed-import service did not exit after one request")
	}
}

func TestServiceImportsOverSocketAndCleansTemp(t *testing.T) {
	seed, entries := writeTestSeed(t, nil)
	lockDir := shortTempDir(t)
	lockPath := filepath.Join(lockDir, "seed-import.lock")
	var mu sync.Mutex
	imageExists := false
	var pullTempDir string
	var commands []string
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		mu.Lock()
		defer mu.Unlock()
		cmd := strings.Join(argv, " ")
		commands = append(commands, cmd)
		switch {
		case cmd == "podman container exists ubuntu":
			return Result{ExitCode: 1}, nil
		case cmd == "podman image exists "+DefaultImage:
			if imageExists {
				return Result{ExitCode: 0}, nil
			}
			return Result{ExitCode: 1}, nil
		case len(argv) == 3 && argv[0] == "podman" && argv[1] == "pull":
			if !strings.HasPrefix(argv[2], "oci:") || !strings.HasSuffix(argv[2], ":"+DefaultImage) {
				t.Fatalf("unexpected pull argv %q", argv)
			}
			ref := strings.TrimSuffix(strings.TrimPrefix(argv[2], "oci:"), ":"+DefaultImage)
			pullTempDir = filepath.Dir(ref)
			if filepath.Dir(pullTempDir) != lockDir {
				t.Fatalf("pull temp dir %q not under %q", pullTempDir, lockDir)
			}
			if _, err := os.Stat(filepath.Join(pullTempDir, "oci", "index.json")); err != nil {
				t.Fatalf("copied index.json missing: %v", err)
			}
			assertNoOpenSeedHandles(t, seed)
			imageExists = true
			return Result{ExitCode: 0}, nil
		default:
			t.Fatalf("unexpected service command %q", argv)
			return Result{}, nil
		}
	}}
	sockPath, done := startTestService(t, ServiceConfig{
		SeedDir:   seed,
		LockPath:  lockPath,
		Podman:    "podman",
		Env:       []string{"TEST=1"},
		Image:     DefaultImage,
		Container: DefaultContainer,
		Runner:    runner,
	})
	client := &Client{SocketPath: sockPath}
	resp, err := client.EnsureResponse(context.Background(), DefaultImage, DefaultContainer)
	if err != nil {
		t.Fatalf("EnsureResponse: %v", err)
	}
	if resp.Status != StatusImported || resp.VerifiedFiles != entries {
		t.Fatalf("response = %+v, want imported with %d verified files", resp, entries)
	}
	waitServiceDone(t, done)
	if pullTempDir == "" {
		t.Fatal("pull did not use a temporary OCI copy")
	}
	if _, err := os.Stat(pullTempDir); !os.IsNotExist(err) {
		t.Fatalf("temporary copy left behind: %v", err)
	}
	entriesDir, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entriesDir) != 1 || entriesDir[0].Name() != "seed-import.lock" {
		t.Fatalf("unexpected files in lock dir: %v", entriesDir)
	}
	mu.Lock()
	gotCommands := append([]string(nil), commands...)
	mu.Unlock()
	wantCommands := []string{
		"podman container exists ubuntu",
		"podman image exists " + DefaultImage,
		"podman container exists ubuntu",
		"podman image exists " + DefaultImage,
		"podman pull oci:<temp>/oci:" + DefaultImage,
		"podman image exists " + DefaultImage,
	}
	if len(gotCommands) != len(wantCommands) {
		t.Fatalf("commands = %q, want %d commands", gotCommands, len(wantCommands))
	}
	for i, want := range wantCommands {
		if strings.Contains(want, "<temp>") {
			if !strings.HasPrefix(gotCommands[i], "podman pull oci:") || !strings.HasSuffix(gotCommands[i], "/oci:"+DefaultImage) {
				t.Fatalf("command[%d] = %q, want temp pull %q", i, gotCommands[i], want)
			}
		} else if gotCommands[i] != want {
			t.Fatalf("command[%d] = %q, want %q", i, gotCommands[i], want)
		}
	}
}

func TestServiceSkipsExistingContainerOrImageWithoutSeed(t *testing.T) {
	t.Run("container exists", func(t *testing.T) {
		missingSeed := filepath.Join(shortTempDir(t), "removed-seed")
		lockDir := filepath.Join(shortTempDir(t), "never-created")
		runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
			if strings.Join(argv, " ") != "podman container exists ubuntu" {
				t.Fatalf("unexpected command %q", argv)
			}
			return Result{ExitCode: 0}, nil
		}}
		sockPath, done := startTestService(t, ServiceConfig{
			SeedDir:   missingSeed,
			LockPath:  filepath.Join(lockDir, "seed-import.lock"),
			Podman:    "podman",
			Image:     DefaultImage,
			Container: DefaultContainer,
			Runner:    runner,
		})
		resp, err := (&Client{SocketPath: sockPath}).EnsureResponse(context.Background(), DefaultImage, DefaultContainer)
		if err != nil {
			t.Fatalf("EnsureResponse: %v", err)
		}
		if resp.Status != StatusSkipped || resp.VerifiedFiles != 0 {
			t.Fatalf("response = %+v, want skipped without seed verification", resp)
		}
		waitServiceDone(t, done)
		if _, err := os.Stat(lockDir); !os.IsNotExist(err) {
			t.Fatalf("lock dir created despite skip: %v", err)
		}
		if calls := runner.recorded(); len(calls) != 1 {
			t.Fatalf("calls = %q, want only container exists", calls)
		}
	})
	t.Run("image exists", func(t *testing.T) {
		missingSeed := filepath.Join(shortTempDir(t), "removed-seed")
		lockDir := filepath.Join(shortTempDir(t), "never-created")
		runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
			switch strings.Join(argv, " ") {
			case "podman container exists ubuntu":
				return Result{ExitCode: 1}, nil
			case "podman image exists " + DefaultImage:
				return Result{ExitCode: 0}, nil
			default:
				t.Fatalf("unexpected command %q", argv)
				return Result{}, nil
			}
		}}
		sockPath, done := startTestService(t, ServiceConfig{
			SeedDir:   missingSeed,
			LockPath:  filepath.Join(lockDir, "seed-import.lock"),
			Podman:    "podman",
			Image:     DefaultImage,
			Container: DefaultContainer,
			Runner:    runner,
		})
		resp, err := (&Client{SocketPath: sockPath}).EnsureResponse(context.Background(), DefaultImage, DefaultContainer)
		if err != nil {
			t.Fatalf("EnsureResponse: %v", err)
		}
		if resp.Status != StatusSkipped || resp.VerifiedFiles != 0 {
			t.Fatalf("response = %+v, want skipped without seed verification", resp)
		}
		waitServiceDone(t, done)
		if _, err := os.Stat(lockDir); !os.IsNotExist(err) {
			t.Fatalf("lock dir created despite skip: %v", err)
		}
		if calls := runner.recorded(); len(calls) != 2 {
			t.Fatalf("calls = %q, want container + image checks", calls)
		}
	})
}

func TestServiceReturnsChecksumErrorWithoutPull(t *testing.T) {
	seed, _ := writeTestSeed(t, nil)
	if err := os.WriteFile(filepath.Join(seed, "manifest.txt"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lockDir := shortTempDir(t)
	lockPath := filepath.Join(lockDir, "seed-import.lock")
	runner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		switch strings.Join(argv, " ") {
		case "podman container exists ubuntu", "podman image exists " + DefaultImage:
			return Result{ExitCode: 1}, nil
		default:
			t.Fatalf("storage command ran on bad checksum: %q", argv)
			return Result{}, nil
		}
	}}
	sockPath, done := startTestService(t, ServiceConfig{
		SeedDir:   seed,
		LockPath:  lockPath,
		Podman:    "podman",
		Image:     DefaultImage,
		Container: DefaultContainer,
		Runner:    runner,
	})
	resp, err := (&Client{SocketPath: sockPath}).EnsureResponse(context.Background(), DefaultImage, DefaultContainer)
	if err != nil {
		t.Fatalf("EnsureResponse transport: %v", err)
	}
	if resp.Status != StatusError || !strings.Contains(resp.Error, "checksum mismatch") {
		t.Fatalf("response = %+v, want checksum error", resp)
	}
	waitServiceDone(t, done)
	entries, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "seed-import.lock" {
		t.Fatalf("unexpected files after checksum failure: %v", entries)
	}
}

func TestServicePeerUIDRejected(t *testing.T) {
	var runner fakeRunner
	cfg := ServiceConfig{
		SeedDir:    filepath.Join(shortTempDir(t), "seed"),
		LockPath:   filepath.Join(shortTempDir(t), "seed-import.lock"),
		Podman:     "podman",
		Runner:     &runner,
		AllowedUID: func() uint32 { return uint32(os.Getuid()) + 1 },
	}
	sockPath, done := startTestService(t, cfg)
	err := (&Client{SocketPath: sockPath}).Ensure(context.Background(), DefaultImage, DefaultContainer)
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("Ensure error = %v, want permission denied", err)
	}
	waitServiceDone(t, done)
	if calls := runner.recorded(); len(calls) != 0 {
		t.Fatalf("runner called for rejected peer: %q", calls)
	}
}

func callRawService(t *testing.T, cfg ServiceConfig, payload []byte) Response {
	t.Helper()
	sockPath, done := startTestService(t, cfg)
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if _, err := conn.Write(payload); err != nil {
		_ = conn.Close()
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := readRPCLine(conn)
	_ = conn.Close()
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var resp Response
	if err := decodeStrictJSON(line, &resp); err != nil {
		t.Fatalf("decode response %q: %v", line, err)
	}
	waitServiceDone(t, done)
	return resp
}

func TestServiceRejectsWrongScopeAndMalformedRequests(t *testing.T) {
	noRunner := &fakeRunner{run: func(ctx context.Context, argv []string, env []string) (Result, error) {
		t.Fatalf("runner called for rejected request: %q", argv)
		return Result{}, nil
	}}
	baseCfg := ServiceConfig{
		SeedDir:   filepath.Join(shortTempDir(t), "seed"),
		LockPath:  filepath.Join(shortTempDir(t), "seed-import.lock"),
		Podman:    "podman",
		Image:     DefaultImage,
		Container: DefaultContainer,
		Runner:    noRunner,
	}
	t.Run("wrong image via client", func(t *testing.T) {
		sockPath, done := startTestService(t, baseCfg)
		resp, err := (&Client{SocketPath: sockPath}).EnsureResponse(context.Background(), "localhost/other:1", DefaultContainer)
		if err != nil {
			t.Fatalf("EnsureResponse transport: %v", err)
		}
		if resp.Status != StatusError || !strings.Contains(resp.Error, "fixed offline image") {
			t.Fatalf("response = %+v, want fixed image error", resp)
		}
		waitServiceDone(t, done)
	})
	t.Run("wrong container via client", func(t *testing.T) {
		sockPath, done := startTestService(t, baseCfg)
		resp, err := (&Client{SocketPath: sockPath}).EnsureResponse(context.Background(), DefaultImage, "other")
		if err != nil {
			t.Fatalf("EnsureResponse transport: %v", err)
		}
		if resp.Status != StatusError || !strings.Contains(resp.Error, "fixed container") {
			t.Fatalf("response = %+v, want fixed container error", resp)
		}
		waitServiceDone(t, done)
	})
	t.Run("wrong version", func(t *testing.T) {
		resp := callRawService(t, baseCfg, []byte(`{"version":2,"image":"`+DefaultImage+`","container":"ubuntu"}`+"\n"))
		if resp.Status != StatusError || !strings.Contains(resp.Error, "protocol version") {
			t.Fatalf("response = %+v, want version error", resp)
		}
	})
	t.Run("malformed json", func(t *testing.T) {
		resp := callRawService(t, baseCfg, []byte(`{"version":1,`+"\n"))
		if resp.Status != StatusError || !strings.Contains(resp.Error, "decode request") {
			t.Fatalf("response = %+v, want decode error", resp)
		}
	})
	t.Run("unknown field", func(t *testing.T) {
		resp := callRawService(t, baseCfg, []byte(`{"version":1,"image":"`+DefaultImage+`","container":"ubuntu","extra":1}`+"\n"))
		if resp.Status != StatusError || !strings.Contains(resp.Error, "decode request") {
			t.Fatalf("response = %+v, want decode error", resp)
		}
	})
	t.Run("oversized", func(t *testing.T) {
		resp := callRawService(t, baseCfg, append(bytes.Repeat([]byte("x"), maxRPCMessage+100), '\n'))
		if resp.Status != StatusError {
			t.Fatalf("response = %+v, want error", resp)
		}
	})
}

func TestClientMissingSocketFails(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "missing.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := (&Client{SocketPath: sock, DialTimeout: 100 * time.Millisecond}).Ensure(ctx, DefaultImage, DefaultContainer)
	if err == nil || !strings.Contains(err.Error(), "connect to seed-import service") {
		t.Fatalf("Ensure error = %v, want connect error", err)
	}
}

func TestServiceServeOneAcceptTimeoutAndCancel(t *testing.T) {
	t.Run("accept timeout", func(t *testing.T) {
		svc, err := NewService(ServiceConfig{
			LockPath: filepath.Join(shortTempDir(t), "seed-import.lock"),
			Podman:   "podman",
		})
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(shortTempDir(t), "idle.sock"))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		start := time.Now()
		err = svc.ServeOne(context.Background(), ln, 50*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "accept seed-import connection") {
			t.Fatalf("ServeOne error = %v, want accept timeout", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("ServeOne took %v, want bounded by accept timeout", elapsed)
		}
	})
	t.Run("context cancel", func(t *testing.T) {
		svc, err := NewService(ServiceConfig{
			LockPath: filepath.Join(shortTempDir(t), "seed-import.lock"),
			Podman:   "podman",
		})
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", filepath.Join(shortTempDir(t), "cancel.sock"))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- svc.ServeOne(ctx, ln, time.Minute) }()
		time.Sleep(50 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ServeOne error = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			_ = ln.Close()
			t.Fatal("ServeOne did not return after context cancellation")
		}
	})
}

func TestParseActivationFD(t *testing.T) {
	pid := 1234
	valid := map[string]string{"LISTEN_PID": strconv.Itoa(pid), "LISTEN_FDS": "1"}
	if fd, err := parseActivationFD(func(k string) string { return valid[k] }, pid); err != nil || fd != listenFDStart {
		t.Fatalf("parseActivationFD = %d, %v; want %d, nil", fd, err, listenFDStart)
	}
	cases := []struct {
		name string
		vals map[string]string
		want string
	}{
		{"missing pid", map[string]string{"LISTEN_FDS": "1"}, "LISTEN_PID"},
		{"bad pid", map[string]string{"LISTEN_PID": "x", "LISTEN_FDS": "1"}, "invalid LISTEN_PID"},
		{"pid mismatch", map[string]string{"LISTEN_PID": "99", "LISTEN_FDS": "1"}, "does not match"},
		{"missing fds", map[string]string{"LISTEN_PID": strconv.Itoa(pid)}, "LISTEN_FDS"},
		{"zero fds", map[string]string{"LISTEN_PID": strconv.Itoa(pid), "LISTEN_FDS": "0"}, "invalid LISTEN_FDS"},
		{"multiple fds", map[string]string{"LISTEN_PID": strconv.Itoa(pid), "LISTEN_FDS": "2"}, "exactly one"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseActivationFD(func(k string) string { return tc.vals[k] }, pid)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestActivationListenerHelper(t *testing.T) {
	if os.Getenv("GO_WANT_ACTIVATION_HELPER") != "1" {
		return
	}
	os.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
	os.Setenv("LISTEN_FDS", "1")
	ln, err := ActivationListener(os.Getenv, os.Getpid())
	if err != nil {
		fmt.Fprintln(os.Stderr, "ActivationListener:", err)
		os.Exit(3)
	}
	defer ln.Close()
	conn, err := ln.Accept()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Accept:", err)
		os.Exit(4)
	}
	defer conn.Close()
	line, err := readRPCLine(conn)
	if err != nil || strings.TrimSpace(string(line)) != "ping" {
		fmt.Fprintf(os.Stderr, "read request: %q %v\n", line, err)
		os.Exit(5)
	}
	if _, err := conn.Write([]byte("pong\n")); err != nil {
		fmt.Fprintln(os.Stderr, "write:", err)
		os.Exit(6)
	}
	os.Exit(0)
}

func TestActivationListenerInheritedFD3(t *testing.T) {
	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "activation.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	uln, ok := ln.(*net.UnixListener)
	if !ok {
		t.Fatal("listener is not UnixListener")
	}
	f, err := uln.File()
	if err != nil {
		t.Fatalf("listener File: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestActivationListenerHelper$")
	cmd.Env = append(os.Environ(), "GO_WANT_ACTIVATION_HELPER=1")
	cmd.ExtraFiles = []*os.File{f}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		t.Fatalf("start helper: %v", err)
	}
	_ = f.Close()
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("dial helper listener: %v", err)
	}
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		_ = conn.Close()
		_ = cmd.Process.Kill()
		t.Fatalf("write to helper: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := readRPCLine(conn)
	_ = conn.Close()
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("read from helper: %v (%s)", err, stderr.String())
	}
	if string(line) != "pong" {
		_ = cmd.Process.Kill()
		t.Fatalf("helper response = %q, want pong", line)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper failed: %v (stderr: %s)", err, stderr.String())
	}
}
