package containerlock

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAcquireTryAcquireAndRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locks", "box.lock")
	lock, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	other, ok, err := TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		_ = other.Close()
		t.Fatal("TryAcquire succeeded while lock held")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	other, ok, err = TryAcquire(path)
	if err != nil || !ok {
		t.Fatalf("TryAcquire after release = (%v, %v), want ok", ok, err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file removed: %v", err)
	}
}

func TestHelperHoldLock(t *testing.T) {
	if os.Getenv("GO_WANT_HOLD_CONTAINER_LOCK") != "1" {
		return
	}
	lock, err := Acquire(os.Getenv("CONTAINER_LOCK_PATH"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "acquire:", err)
		os.Exit(2)
	}
	fmt.Println("locked")
	time.Sleep(30 * time.Second)
	_ = lock.Close()
}

func TestStaleLockReleasedOnProcessExit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locks", "box.lock")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldLock$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_HOLD_CONTAINER_LOCK=1",
		"CONTAINER_LOCK_PATH="+path,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	ready := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if strings.TrimSpace(scanner.Text()) == "locked" {
				ready <- nil
				return
			}
		}
		if err := scanner.Err(); err != nil {
			ready <- err
			return
		}
		ready <- errors.New("helper exited before locking")
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for helper lock")
	}
	lock, ok, err := TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		_ = lock.Close()
		t.Fatal("TryAcquire succeeded while helper held lock")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	// Kernel releases the flock when the holder process exits, even without
	// deleting the lock file or closing it gracefully.
	lock, ok, err = TryAcquire(path)
	if err != nil || !ok {
		t.Fatalf("stale lock not released after process exit: ok=%v err=%v", ok, err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}
