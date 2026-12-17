package server

import (
	"bytes"
	"syscall"
	"testing"
)

func TestVEOFSequence(t *testing.T) {
	canon := syscall.Termios{Lflag: syscall.ICANON}
	canon.Cc[syscall.VEOF] = 4
	if got := veofSequence(canon); !bytes.Equal(got, []byte{4, 4}) {
		t.Fatalf("canonical VEOF sequence = %v, want [4 4]", got)
	}

	custom := canon
	custom.Cc[syscall.VEOF] = 0x1a
	if got := veofSequence(custom); !bytes.Equal(got, []byte{0x1a, 0x1a}) {
		t.Fatalf("custom VEOF sequence = %v", got)
	}

	disabled := canon
	disabled.Cc[syscall.VEOF] = 0
	if got := veofSequence(disabled); len(got) != 0 {
		t.Fatalf("disabled VEOF (0) injected %v, want no bytes", got)
	}

	noncanon := canon
	noncanon.Lflag &^= syscall.ICANON
	if got := veofSequence(noncanon); len(got) != 0 {
		t.Fatalf("non-canonical termios injected %v, want no bytes", got)
	}
}
