// Package pty provides minimal Linux PTY and terminal helpers using only
// the standard library. It is used by the server to allocate a PTY and by
// the client to put the local terminal in raw mode.
//
// All ioctls on *os.File values go through SyscallConn().Control instead of
// File.Fd(). Calling Fd() switches a pollable file (including a PTY master)
// into blocking mode, after which Close cannot interrupt a blocked Read. Keeping
// the file pollable lets Close wake readers and release the descriptor cleanly.
package pty

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// Winsize mirrors struct winsize from <termios.h>.
type Winsize struct {
	Rows   uint16
	Cols   uint16
	XPixel uint16
	YPixel uint16
}

func ioctl(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

// controlFile runs fn with the underlying file descriptor without switching
// the file to blocking mode.
func controlFile(f *os.File, fn func(fd uintptr) error) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var fnErr error
	if err := raw.Control(func(fd uintptr) {
		fnErr = fn(fd)
	}); err != nil {
		return err
	}
	return fnErr
}

// Open allocates a PTY pair and returns the master and slave files.
func Open() (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	cleanup := func(e error) (*os.File, *os.File, error) {
		master.Close()
		if slave != nil {
			slave.Close()
		}
		return nil, nil, e
	}
	var unlock int32
	if err := controlFile(master, func(fd uintptr) error {
		return ioctl(fd, syscall.TIOCSPTLCK, unsafe.Pointer(&unlock))
	}); err != nil {
		return cleanup(fmt.Errorf("unlockpt: %w", err))
	}
	var ptn uint32
	if err := controlFile(master, func(fd uintptr) error {
		return ioctl(fd, syscall.TIOCGPTN, unsafe.Pointer(&ptn))
	}); err != nil {
		return cleanup(fmt.Errorf("get pt number: %w", err))
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	slave, err = os.OpenFile(slavePath, os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return cleanup(fmt.Errorf("open %s: %w", slavePath, err))
	}
	return master, slave, nil
}

// SetWinsizeFile sets terminal geometry on f without switching it to blocking
// mode.
func SetWinsizeFile(f *os.File, ws Winsize) error {
	w := struct {
		Rows   uint16
		Cols   uint16
		XPixel uint16
		YPixel uint16
	}{ws.Rows, ws.Cols, ws.XPixel, ws.YPixel}
	err := controlFile(f, func(fd uintptr) error {
		return ioctl(fd, syscall.TIOCSWINSZ, unsafe.Pointer(&w))
	})
	if err != nil {
		return fmt.Errorf("TIOCSWINSZ: %w", err)
	}
	return nil
}

// GetWinsizeFile reads terminal geometry from f.
func GetWinsizeFile(f *os.File) (Winsize, error) {
	var w struct {
		Rows   uint16
		Cols   uint16
		XPixel uint16
		YPixel uint16
	}
	err := controlFile(f, func(fd uintptr) error {
		return ioctl(fd, syscall.TIOCGWINSZ, unsafe.Pointer(&w))
	})
	if err != nil {
		return Winsize{}, fmt.Errorf("TIOCGWINSZ: %w", err)
	}
	return Winsize{Rows: w.Rows, Cols: w.Cols, XPixel: w.XPixel, YPixel: w.YPixel}, nil
}

// GetTermiosFile reads terminal attributes from f.
func GetTermiosFile(f *os.File) (syscall.Termios, error) {
	var t syscall.Termios
	err := controlFile(f, func(fd uintptr) error {
		return ioctl(fd, syscall.TCGETS, unsafe.Pointer(&t))
	})
	if err != nil {
		return syscall.Termios{}, fmt.Errorf("TCGETS: %w", err)
	}
	return t, nil
}

// SetTermiosFile writes terminal attributes to f.
func SetTermiosFile(f *os.File, t syscall.Termios) error {
	err := controlFile(f, func(fd uintptr) error {
		return ioctl(fd, syscall.TCSETS, unsafe.Pointer(&t))
	})
	if err != nil {
		return fmt.Errorf("TCSETS: %w", err)
	}
	return nil
}

// IsTerminalFile reports whether f refers to a terminal.
func IsTerminalFile(f *os.File) bool {
	_, err := GetTermiosFile(f)
	return err == nil
}

// MakeRawFile puts f in raw mode (cfmakeraw semantics) and returns the
// previous attributes so the caller can restore them.
func MakeRawFile(f *os.File) (syscall.Termios, error) {
	orig, err := GetTermiosFile(f)
	if err != nil {
		return syscall.Termios{}, err
	}
	t := orig
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	t.Cflag &^= syscall.CSIZE | syscall.PARENB
	t.Cflag |= syscall.CS8
	t.Cc[syscall.VMIN] = 1
	t.Cc[syscall.VTIME] = 0
	if err := SetTermiosFile(f, t); err != nil {
		return syscall.Termios{}, err
	}
	return orig, nil
}
