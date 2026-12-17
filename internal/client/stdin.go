package client

import (
	"errors"
	"os"
	"syscall"
	"time"
	"unsafe"
)

var errStdinCanceled = errors.New("stdin read canceled")

type pollFD struct {
	FD      int32
	Events  int16
	Revents int16
}

const (
	pollIn   int16 = 0x1
	pollErr  int16 = 0x8
	pollHup  int16 = 0x10
	pollNval int16 = 0x20
)

// waitReadable waits up to timeout for fd to become readable using ppoll(2).
// Unlike select(2) it has no FD_SETSIZE limit, so high-numbered stdin fds work.
func waitReadable(fd int, timeout time.Duration) (bool, error) {
	pfd := pollFD{FD: int32(fd), Events: pollIn}
	ts := syscall.NsecToTimespec(int64(timeout))
	_, _, errno := syscall.Syscall6(
		syscall.SYS_PPOLL,
		uintptr(unsafe.Pointer(&pfd)),
		1,
		uintptr(unsafe.Pointer(&ts)),
		0,
		0,
		0,
	)
	if errno == syscall.EINTR {
		return false, nil
	}
	if errno != 0 {
		return false, errno
	}
	if pfd.Revents&(pollIn|pollErr|pollHup|pollNval) != 0 {
		return true, nil
	}
	return false, nil
}

// readStdinCancelable reads from f while remaining responsive to stop. It uses
// ppoll with a short timeout on the raw descriptor through SyscallConn so the
// file is not switched to blocking mode, there is no select(2) FD_SETSIZE
// limitation, and the read loop can exit when the client run ends (important
// when Run is used as a library).
func readStdinCancelable(f *os.File, buf []byte, stop <-chan struct{}) (int, error) {
	raw, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	for {
		select {
		case <-stop:
			return 0, errStdinCanceled
		default:
		}
		var (
			ready   bool
			pollErr error
		)
		if err := raw.Control(func(u uintptr) {
			ready, pollErr = waitReadable(int(u), 50*time.Millisecond)
		}); err != nil {
			return 0, err
		}
		if pollErr != nil {
			return 0, pollErr
		}
		if !ready {
			continue
		}
		var (
			n    int
			rerr error
		)
		if err := raw.Control(func(u uintptr) {
			for {
				n, rerr = syscall.Read(int(u), buf)
				if errors.Is(rerr, syscall.EINTR) {
					continue
				}
				return
			}
		}); err != nil {
			return 0, err
		}
		if errors.Is(rerr, syscall.EAGAIN) || errors.Is(rerr, syscall.EWOULDBLOCK) {
			continue
		}
		if rerr != nil {
			return n, rerr
		}
		return n, nil
	}
}
