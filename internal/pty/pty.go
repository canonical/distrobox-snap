// Package pty provides minimal Linux PTY and terminal helpers using only
// the standard library. It is used by the server to allocate a PTY and by
// the client to put the local terminal in raw mode.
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
	if err := ioctl(master.Fd(), syscall.TIOCSPTLCK, unsafe.Pointer(&unlock)); err != nil {
		return cleanup(fmt.Errorf("unlockpt: %w", err))
	}
	var ptn uint32
	if err := ioctl(master.Fd(), syscall.TIOCGPTN, unsafe.Pointer(&ptn)); err != nil {
		return cleanup(fmt.Errorf("get pt number: %w", err))
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	slave, err = os.OpenFile(slavePath, os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return cleanup(fmt.Errorf("open %s: %w", slavePath, err))
	}
	return master, slave, nil
}

// SetWinsize sets terminal geometry on fd.
func SetWinsize(fd uintptr, ws Winsize) error {
	w := struct {
		Rows   uint16
		Cols   uint16
		XPixel uint16
		YPixel uint16
	}{ws.Rows, ws.Cols, ws.XPixel, ws.YPixel}
	if err := ioctl(fd, syscall.TIOCSWINSZ, unsafe.Pointer(&w)); err != nil {
		return fmt.Errorf("TIOCSWINSZ: %w", err)
	}
	return nil
}

// GetWinsize reads terminal geometry from fd.
func GetWinsize(fd uintptr) (Winsize, error) {
	var w struct {
		Rows   uint16
		Cols   uint16
		XPixel uint16
		YPixel uint16
	}
	if err := ioctl(fd, syscall.TIOCGWINSZ, unsafe.Pointer(&w)); err != nil {
		return Winsize{}, fmt.Errorf("TIOCGWINSZ: %w", err)
	}
	return Winsize{Rows: w.Rows, Cols: w.Cols, XPixel: w.XPixel, YPixel: w.YPixel}, nil
}

// GetTermios reads terminal attributes from fd.
func GetTermios(fd uintptr) (syscall.Termios, error) {
	var t syscall.Termios
	if err := ioctl(fd, syscall.TCGETS, unsafe.Pointer(&t)); err != nil {
		return syscall.Termios{}, fmt.Errorf("TCGETS: %w", err)
	}
	return t, nil
}

// SetTermios writes terminal attributes to fd.
func SetTermios(fd uintptr, t syscall.Termios) error {
	if err := ioctl(fd, syscall.TCSETS, unsafe.Pointer(&t)); err != nil {
		return fmt.Errorf("TCSETS: %w", err)
	}
	return nil
}

// IsTerminal reports whether fd refers to a terminal.
func IsTerminal(fd uintptr) bool {
	_, err := GetTermios(fd)
	return err == nil
}

// MakeRaw puts fd in raw mode (cfmakeraw semantics) and returns the previous
// attributes so the caller can restore them.
func MakeRaw(fd uintptr) (syscall.Termios, error) {
	orig, err := GetTermios(fd)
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
	if err := SetTermios(fd, t); err != nil {
		return syscall.Termios{}, err
	}
	return orig, nil
}
