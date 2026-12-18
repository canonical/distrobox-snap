// Package containerlock provides advisory per-container flock locks shared
// between container create/reconcile operations and the D-Bus proxy scanner.
// Locks are associated with an open file description, so the kernel releases
// them automatically if the holding process exits or crashes.
package containerlock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Lock is a held exclusive flock on a container lock file.
type Lock struct {
	f *os.File
}

func openFile(path string) (*os.File, error) {
	if path == "" {
		return nil, errors.New("container lock path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// Acquire blocks until it holds an exclusive flock on path.
func Acquire(path string) (*Lock, error) {
	f, err := openFile(path)
	if err != nil {
		return nil, err
	}
	if err := flock(f, syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Lock{f: f}, nil
}

// TryAcquire attempts a non-blocking exclusive flock on path. It returns
// (nil, false, nil) when the lock is currently held elsewhere.
func TryAcquire(path string) (lock *Lock, ok bool, err error) {
	f, err := openFile(path)
	if err != nil {
		return nil, false, err
	}
	if err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return &Lock{f: f}, true, nil
}

// Close releases the lock and closes the lock file. The file is left in place
// so concurrent users keep the same inode.
func (l *Lock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil && !errors.Is(err, syscall.EBADF) {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close container lock: %w", err)
	}
	return nil
}
