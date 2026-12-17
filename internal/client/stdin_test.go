package client

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestReadStdinCancelableHighFD(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	raw, err := r.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	const minFD = 1100 // above select(2) FD_SETSIZE of 1024
	highFD := -1
	var dupErr error
	if err := raw.Control(func(fd uintptr) {
		for target := minFD; target < minFD+256; target++ {
			err := syscall.Dup3(int(fd), target, syscall.O_CLOEXEC)
			if err == nil {
				highFD = target
				return
			}
			if !errors.Is(err, syscall.EBUSY) && !errors.Is(err, syscall.EEXIST) {
				dupErr = err
				return
			}
		}
		dupErr = errors.New("no free high fd found")
	}); err != nil {
		t.Fatal(err)
	}
	if dupErr != nil || highFD < minFD {
		t.Fatalf("could not duplicate stdin to high fd: fd=%d err=%v", highFD, dupErr)
	}
	high := os.NewFile(uintptr(highFD), "highfd-stdin")
	defer high.Close()

	stop := make(chan struct{})
	if _, err := w.Write([]byte("z")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	n, err := readStdinCancelable(high, buf, stop)
	if err != nil {
		t.Fatalf("reading high fd %d failed: %v", highFD, err)
	}
	if n != 1 || buf[0] != 'z' {
		t.Fatalf("read high fd returned n=%d data=%q, want 1 %q", n, buf[:n], "z")
	}

	// With no data pending, cancellation must still stop the high-fd waiter.
	done := make(chan error, 1)
	go func() {
		_, err := readStdinCancelable(high, buf, stop)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	close(stop)
	select {
	case err := <-done:
		if !errors.Is(err, errStdinCanceled) {
			t.Fatalf("cancelled high-fd read error = %v, want errStdinCanceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("high-fd stdin read did not stop after cancellation")
	}
}
