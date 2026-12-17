package client

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

var errStdinCanceled = errors.New("stdin read canceled")

// readStdinCancelable reads from f while remaining responsive to stop. It uses
// select with a short timeout on the raw descriptor through SyscallConn so the
// file is not switched to blocking mode and the read loop can exit when the
// client run ends (important when Run is used as a library).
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
			ready  bool
			selErr error
		)
		if err := raw.Control(func(u uintptr) {
			fd := int(u)
			var set syscall.FdSet
			wordBits := int(unsafe.Sizeof(set.Bits[0])) * 8
			if fd < 0 || fd/wordBits >= len(set.Bits) {
				selErr = syscall.EINVAL
				return
			}
			set.Bits[fd/wordBits] |= 1 << (uint(fd) % uint(wordBits))
			tv := syscall.Timeval{Usec: 50_000}
			n, err := syscall.Select(fd+1, &set, nil, nil, &tv)
			if err != nil {
				if errors.Is(err, syscall.EINTR) {
					return
				}
				selErr = err
				return
			}
			ready = n > 0
		}); err != nil {
			return 0, err
		}
		if selErr != nil {
			return 0, selErr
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
