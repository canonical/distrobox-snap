package pty_test

import (
	"syscall"
	"testing"

	"github.com/canonical/distrobox-snap/internal/pty"
)

func TestOpenWinsizeAndRawMode(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer master.Close()
	defer slave.Close()

	want := pty.Winsize{Rows: 33, Cols: 101, XPixel: 800, YPixel: 600}
	if err := pty.SetWinsize(master.Fd(), want); err != nil {
		t.Fatalf("SetWinsize: %v", err)
	}
	got, err := pty.GetWinsize(slave.Fd())
	if err != nil {
		t.Fatalf("GetWinsize: %v", err)
	}
	if got != want {
		t.Fatalf("winsize = %+v, want %+v", got, want)
	}

	if !pty.IsTerminal(slave.Fd()) {
		t.Fatal("slave is not reported as a terminal")
	}
	orig, err := pty.GetTermios(slave.Fd())
	if err != nil {
		t.Fatalf("GetTermios: %v", err)
	}
	if orig.Lflag&syscall.ICANON == 0 || orig.Lflag&syscall.ECHO == 0 {
		t.Fatalf("fresh PTY is not canonical/echo: Lflag=%#x", orig.Lflag)
	}
	saved, err := pty.MakeRaw(slave.Fd())
	if err != nil {
		t.Fatalf("MakeRaw: %v", err)
	}
	raw, err := pty.GetTermios(slave.Fd())
	if err != nil {
		t.Fatalf("GetTermios raw: %v", err)
	}
	if raw.Lflag&(syscall.ICANON|syscall.ECHO|syscall.ISIG|syscall.IEXTEN) != 0 {
		t.Fatalf("raw mode left flags set: %#x", raw.Lflag)
	}
	if raw.Iflag&(syscall.ICRNL|syscall.IXON) != 0 || raw.Oflag&syscall.OPOST != 0 {
		t.Fatalf("raw mode left input/output flags: I=%#x O=%#x", raw.Iflag, raw.Oflag)
	}
	if raw.Cflag&syscall.CSIZE != syscall.CS8 {
		t.Fatalf("raw mode cflag = %#x", raw.Cflag)
	}
	if raw.Cc[syscall.VMIN] != 1 || raw.Cc[syscall.VTIME] != 0 {
		t.Fatalf("raw mode cc VMIN=%d VTIME=%d", raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME])
	}
	if err := pty.SetTermios(slave.Fd(), saved); err != nil {
		t.Fatalf("restore: %v", err)
	}
	restored, err := pty.GetTermios(slave.Fd())
	if err != nil {
		t.Fatalf("GetTermios restored: %v", err)
	}
	if restored.Lflag != orig.Lflag || restored.Iflag != orig.Iflag || restored.Oflag != orig.Oflag || restored.Cflag != orig.Cflag {
		t.Fatalf("termios not restored: got %+v want %+v", restored, orig)
	}
}
