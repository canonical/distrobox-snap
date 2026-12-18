package protocol_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/canonical/distrobox-snap/internal/protocol"
)

func frameHeader(length uint32, typ byte) []byte {
	b := make([]byte, 5)
	binary.BigEndian.PutUint32(b[:4], length)
	b[4] = typ
	return b
}

func TestFramedConnRoundTrip(t *testing.T) {
	payloads := []struct {
		typ     protocol.MessageType
		payload []byte
	}{
		{protocol.MsgHello, protocol.EncodeHello(protocol.Version)},
		{protocol.MsgHelloAck, protocol.EncodeHello(protocol.Version)},
		{protocol.MsgData, []byte("hello\n")},
		{protocol.MsgEOF, nil},
		{protocol.MsgResize, protocol.EncodeResize(protocol.Resize{Rows: 24, Cols: 80, XPixel: 640, YPixel: 480})},
		{protocol.MsgSignal, protocol.EncodeSignal(protocol.SigInt)},
		{protocol.MsgExit, protocol.EncodeExit(protocol.ExitStatus{ExitCode: 7})},
		{protocol.MsgError, protocol.EncodeError(protocol.ErrCodeBadRequest, "bad")},
		{protocol.MsgClose, nil},
	}
	for _, tc := range payloads {
		a, b := net.Pipe()
		fcA, fcB := protocol.NewFramedConn(a), protocol.NewFramedConn(b)
		writeErr := make(chan error, 1)
		go func() {
			writeErr <- fcA.WriteFrame(tc.typ, tc.payload)
		}()
		frame, err := fcB.ReadFrame()
		if err != nil {
			t.Fatalf("ReadFrame(%s): %v", tc.typ, err)
		}
		if frame.Type != tc.typ || !bytes.Equal(frame.Payload, tc.payload) {
			t.Fatalf("got (%s, %q), want (%s, %q)", frame.Type, frame.Payload, tc.typ, tc.payload)
		}
		if err := <-writeErr; err != nil {
			t.Fatalf("WriteFrame(%s): %v", tc.typ, err)
		}
		a.Close()
		b.Close()
	}
}

func TestWriteFrameValidation(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	fc := protocol.NewFramedConn(a)
	if err := fc.WriteFrame(protocol.MessageType(200), nil); !errors.Is(err, protocol.ErrUnknownMessage) {
		t.Fatalf("unknown type write error = %v", err)
	}
	if err := fc.WriteFrame(protocol.MsgData, make([]byte, protocol.MaxFramePayload+1)); !errors.Is(err, protocol.ErrFrameTooLarge) {
		t.Fatalf("oversized write error = %v", err)
	}
}

func TestReadFrameMalformed(t *testing.T) {
	tests := []struct {
		name string
		raw  []byte
		want error
	}{
		{"oversized length", frameHeader(protocol.MaxFramePayload+1, byte(protocol.MsgHello)), protocol.ErrFrameTooLarge},
		{"unknown type", frameHeader(0, 200), protocol.ErrUnknownMessage},
		{"truncated header", []byte{0, 0, 1}, io.ErrUnexpectedEOF},
		{"truncated payload", append(frameHeader(10, byte(protocol.MsgData)), []byte("abc")...), io.ErrUnexpectedEOF},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, b := net.Pipe()
			fc := protocol.NewFramedConn(b)
			go func() {
				_, _ = a.Write(tc.raw)
				a.Close()
			}()
			_, err := fc.ReadFrame()
			if !errors.Is(err, tc.want) {
				t.Fatalf("ReadFrame error = %v, want %v", err, tc.want)
			}
			b.Close()
		})
	}
}

func TestHello(t *testing.T) {
	v, err := protocol.ParseHello(protocol.EncodeHello(1))
	if err != nil || v != 1 {
		t.Fatalf("ParseHello = %d, %v", v, err)
	}
	for _, p := range [][]byte{nil, {1}, {1, 2, 3}} {
		if _, err := protocol.ParseHello(p); !errors.Is(err, protocol.ErrInvalidMessage) {
			t.Fatalf("ParseHello(%v) error = %v", p, err)
		}
	}
}

func TestStartRoundTripAndValidation(t *testing.T) {
	req := protocol.StartRequest{
		Rows: 24, Cols: 80, XPixel: 800, YPixel: 600,
		Env: []protocol.EnvVar{
			{Key: "COLORTERM", Value: "truecolor"},
			{Key: "DISPLAY", Value: ":0"},
			{Key: "LANG", Value: "en_US.UTF-8"},
			{Key: "LC_ALL", Value: "C.UTF-8"},
			{Key: "PIPEWIRE_RUNTIME_DIR", Value: "/run/user/1000"},
			{Key: "PULSE_SERVER", Value: "unix:/run/user/1000/pulse/native"},
			{Key: "TERM", Value: "xterm-256color"},
			{Key: "VTE_VERSION", Value: "8400"},
			{Key: "WAYLAND_DISPLAY", Value: "/run/user/1000/snap.ubuntu-desktop-session/wayland-0"},
			{Key: "XAUTHORITY", Value: "/run/user/1000/snap.ubuntu-desktop-session/.mutter-Xwaylandauth.ABC123"},
			{Key: "XDG_CURRENT_DESKTOP", Value: "ubuntu:GNOME"},
			{Key: "XDG_SESSION_DESKTOP", Value: "ubuntu"},
			{Key: "XDG_SESSION_TYPE", Value: "wayland"},
		},
	}
	got, err := protocol.ParseStart(req.Encode())
	if err != nil {
		t.Fatalf("ParseStart: %v", err)
	}
	if !reflect.DeepEqual(got, req) {
		t.Fatalf("roundtrip mismatch: %#v != %#v", got, req)
	}

	validPayload := req.Encode()
	mutate := func(f func([]byte) []byte) []byte {
		cp := append([]byte(nil), validPayload...)
		return f(cp)
	}
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"short header", validPayload[:9]},
		{"trailing byte", append(append([]byte(nil), validPayload...), 0)},
		{"truncated env", validPayload[:len(validPayload)-1]},
		{"rows too large", protocol.StartRequest{Rows: protocol.MaxRows + 1, Cols: 80}.Encode()},
		{"cols too large", protocol.StartRequest{Rows: 24, Cols: protocol.MaxCols + 1}.Encode()},
		{"disallowed LD_PRELOAD", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "LD_PRELOAD", Value: "/tmp/x.so"}}}.Encode()},
		{"disallowed SNAP_NAME", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "SNAP_NAME", Value: "x"}}}.Encode()},
		{"disallowed PATH", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "PATH", Value: "/bin"}}}.Encode()},
		{"disallowed XDG_RUNTIME_DIR", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "XDG_RUNTIME_DIR", Value: "/run/user/1000"}}}.Encode()},
		{"disallowed DBUS_SESSION_BUS_ADDRESS", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "DBUS_SESSION_BUS_ADDRESS", Value: "unix:path=/run/user/1000/bus"}}}.Encode()},
		{"duplicate key", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "TERM", Value: "a"}, {Key: "TERM", Value: "b"}}}.Encode()},
		{"NUL value", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "TERM", Value: "a\x00b"}}}.Encode()},
		{"newline value", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "TERM", Value: "a\nb"}}}.Encode()},
		{"relative WAYLAND_DISPLAY", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "WAYLAND_DISPLAY", Value: "wayland-0"}}}.Encode()},
		{"relative XAUTHORITY", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "XAUTHORITY", Value: ".Xauthority"}}}.Encode()},
		{"relative PULSE_SERVER", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "PULSE_SERVER", Value: "unix:pulse/native"}}}.Encode()},
		{"invalid DISPLAY", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "DISPLAY", Value: ":0;x"}}}.Encode()},
		{"invalid VTE_VERSION", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "VTE_VERSION", Value: "0.84.0"}}}.Encode()},
		{"empty VTE_VERSION", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "VTE_VERSION", Value: ""}}}.Encode()},
		{"invalid XDG_CURRENT_DESKTOP", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "XDG_CURRENT_DESKTOP", Value: "ubuntu:GNOME$bad"}}}.Encode()},
		{"path traversal WAYLAND_DISPLAY", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "WAYLAND_DISPLAY", Value: "/run/user/1000/../wayland-0"}}}.Encode()},
		{"env count too high", mutate(func(b []byte) []byte {
			binary.BigEndian.PutUint16(b[8:10], protocol.MaxEnvVars+1)
			return b
		})},
		{"oversized env value header", mutate(func(b []byte) []byte {
			// First entry starts at offset 10; set valLen to MaxEnvValue+1.
			binary.BigEndian.PutUint16(b[12:14], uint16(protocol.MaxEnvValue+1))
			return b
		})},
		{"invalid UTF-8 value", protocol.StartRequest{Rows: 24, Cols: 80, Env: []protocol.EnvVar{{Key: "TERM", Value: string([]byte{0xff})}}}.Encode()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := protocol.ParseStart(tc.payload); !errors.Is(err, protocol.ErrInvalidMessage) {
				t.Fatalf("ParseStart error = %v, want ErrInvalidMessage", err)
			}
		})
	}
}

func TestFilterClientEnvCap(t *testing.T) {
	var environ []string
	environ = append(environ,
		"TERM=xterm-256color", "COLORTERM=truecolor", "LANG=C.UTF-8",
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=/run/user/1000/snap.ubuntu-desktop-session/wayland-0",
		"XAUTHORITY=/run/user/1000/snap.ubuntu-desktop-session/.mutter-Xwaylandauth.ABC123",
		"XDG_SESSION_TYPE=wayland",
		"XDG_CURRENT_DESKTOP=ubuntu:GNOME",
		"XDG_SESSION_DESKTOP=ubuntu",
		"PULSE_SERVER=unix:/run/user/1000/pulse/native",
		"PIPEWIRE_RUNTIME_DIR=/run/user/1000",
	)
	for i := 0; i < 40; i++ {
		environ = append(environ, "LC_VAR_"+string(rune('A'+i%26))+string(rune('0'+i/26))+"=v")
	}
	got := protocol.FilterClientEnv(environ)
	if len(got) != protocol.MaxEnvVars {
		t.Fatalf("FilterClientEnv returned %d entries, want cap %d", len(got), protocol.MaxEnvVars)
	}
	if _, err := protocol.ParseStart((protocol.StartRequest{Rows: 24, Cols: 80, Env: got}).Encode()); err != nil {
		t.Fatalf("capped env not accepted by ParseStart: %v", err)
	}
	seen := make(map[string]string, len(got))
	prev := ""
	for _, e := range got {
		if prev > e.Key {
			t.Fatalf("env not sorted: %q after %q", e.Key, prev)
		}
		prev = e.Key
		seen[e.Key] = e.Value
	}
	for _, core := range []string{
		"TERM", "COLORTERM", "LANG", "DISPLAY", "WAYLAND_DISPLAY",
		"XAUTHORITY", "XDG_SESSION_TYPE", "XDG_CURRENT_DESKTOP",
		"XDG_SESSION_DESKTOP", "PULSE_SERVER", "PIPEWIRE_RUNTIME_DIR",
	} {
		if _, ok := seen[core]; !ok {
			t.Errorf("core variable %s was dropped", core)
		}
	}
}

func TestFilterClientEnv(t *testing.T) {
	environ := []string{
		"TERM=first",
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"LANG=en_US.UTF-8",
		"LC_ALL=C.UTF-8",
		"LC_CTYPE=C.UTF-8",
		"LC_bad-key=nope",
		"LC_=empty",
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=wayland-0",
		"XAUTHORITY=/run/user/1000/snap.ubuntu-desktop-session/.mutter-Xwaylandauth.ABC123",
		"XDG_SESSION_TYPE=wayland",
		"XDG_CURRENT_DESKTOP=ubuntu:GNOME",
		"XDG_SESSION_DESKTOP=ubuntu",
		"PULSE_SERVER=unix:/run/user/1000/pulse/native",
		"PIPEWIRE_RUNTIME_DIR=/run/user/1000",
		"XDG_RUNTIME_DIR=/run/user/1000/snap.ubuntu-desktop-session",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
		"SNAP_NAME=distrobox",
		"SNAP_USER_DATA=/x",
		"LD_PRELOAD=/evil.so",
		"ld_lower=/not-snap",
		"PATH=/usr/bin",
		"NOEQUALS",
		"=value",
		"LC_BIG=" + strings.Repeat("a", protocol.MaxEnvValue+1),
	}
	got := protocol.FilterClientEnv(environ)
	want := []protocol.EnvVar{
		{Key: "COLORTERM", Value: "truecolor"},
		{Key: "DISPLAY", Value: ":0"},
		{Key: "LANG", Value: "en_US.UTF-8"},
		{Key: "LC_ALL", Value: "C.UTF-8"},
		{Key: "LC_CTYPE", Value: "C.UTF-8"},
		{Key: "PIPEWIRE_RUNTIME_DIR", Value: "/run/user/1000"},
		{Key: "PULSE_SERVER", Value: "unix:/run/user/1000/pulse/native"},
		{Key: "TERM", Value: "xterm-256color"},
		{Key: "WAYLAND_DISPLAY", Value: "/run/user/1000/snap.ubuntu-desktop-session/wayland-0"},
		{Key: "XAUTHORITY", Value: "/run/user/1000/snap.ubuntu-desktop-session/.mutter-Xwaylandauth.ABC123"},
		{Key: "XDG_CURRENT_DESKTOP", Value: "ubuntu:GNOME"},
		{Key: "XDG_SESSION_DESKTOP", Value: "ubuntu"},
		{Key: "XDG_SESSION_TYPE", Value: "wayland"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterClientEnv = %#v, want %#v", got, want)
	}
}

func TestFilterClientEnvWaylandNormalizationAndRejection(t *testing.T) {
	t.Run("relative uses runtime dir", func(t *testing.T) {
		got := protocol.FilterClientEnv([]string{
			"XDG_RUNTIME_DIR=/run/user/1000/snap.ubuntu-desktop-session",
			"WAYLAND_DISPLAY=wayland-0",
		})
		want := []protocol.EnvVar{{Key: "WAYLAND_DISPLAY", Value: "/run/user/1000/snap.ubuntu-desktop-session/wayland-0"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("FilterClientEnv = %#v, want %#v", got, want)
		}
	})
	t.Run("absolute preserved", func(t *testing.T) {
		got := protocol.FilterClientEnv([]string{
			"XDG_RUNTIME_DIR=/run/user/1000/snap.ubuntu-desktop-session",
			"WAYLAND_DISPLAY=/run/user/1000/wayland-0",
		})
		want := []protocol.EnvVar{{Key: "WAYLAND_DISPLAY", Value: "/run/user/1000/wayland-0"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("FilterClientEnv = %#v, want %#v", got, want)
		}
	})
	t.Run("relative without absolute runtime dir dropped", func(t *testing.T) {
		for _, environ := range [][]string{
			{"WAYLAND_DISPLAY=wayland-0"},
			{"XDG_RUNTIME_DIR=relative/runtime", "WAYLAND_DISPLAY=wayland-0"},
			{"XDG_RUNTIME_DIR=/run/user/1000", "WAYLAND_DISPLAY=../wayland-0"},
		} {
			if got := protocol.FilterClientEnv(environ); len(got) != 0 {
				t.Fatalf("FilterClientEnv(%q) = %#v, want no WAYLAND_DISPLAY", environ, got)
			}
		}
	})
	t.Run("invalid session values dropped", func(t *testing.T) {
		got := protocol.FilterClientEnv([]string{
			"DISPLAY=:0;bad",
			"XAUTHORITY=relative/.Xauthority",
			"PULSE_SERVER=unix:relative/native",
			"PIPEWIRE_RUNTIME_DIR=/run/user/1000/../x",
			"XDG_SESSION_TYPE=wayland\nEVIL",
			"XDG_CURRENT_DESKTOP=ubuntu:GNOME;bad",
			"WAYLAND_DISPLAY=/run/user/1000/../wayland-0",
		})
		if len(got) != 0 {
			t.Fatalf("FilterClientEnv = %#v, want all invalid values dropped", got)
		}
	})
}

func TestFilterClientEnvDuplicateLastWins(t *testing.T) {
	got := protocol.FilterClientEnv([]string{
		"XDG_RUNTIME_DIR=/run/user/1000",
		"WAYLAND_DISPLAY=first",
		"WAYLAND_DISPLAY=second",
		"DISPLAY=:0",
		"DISPLAY=:1",
	})
	want := []protocol.EnvVar{
		{Key: "DISPLAY", Value: ":1"},
		{Key: "WAYLAND_DISPLAY", Value: "/run/user/1000/second"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterClientEnv = %#v, want %#v", got, want)
	}
}

func TestStarted(t *testing.T) {
	name, err := protocol.ParseStarted(protocol.EncodeStarted("ubuntu"))
	if err != nil || name != "ubuntu" {
		t.Fatalf("ParseStarted = %q, %v", name, err)
	}
	for _, p := range [][]byte{
		nil,
		{0, 3, 'a'},
		protocol.EncodeStarted(""),
		protocol.EncodeStarted("-bad"),
		protocol.EncodeStarted(strings.Repeat("a", protocol.MaxContainerName+1)),
	} {
		if _, err := protocol.ParseStarted(p); !errors.Is(err, protocol.ErrInvalidMessage) {
			t.Fatalf("ParseStarted(%q) error = %v", p, err)
		}
	}
}

func TestResize(t *testing.T) {
	r := protocol.Resize{Rows: 40, Cols: 120, XPixel: 1024, YPixel: 768}
	got, err := protocol.ParseResize(protocol.EncodeResize(r))
	if err != nil || got != r {
		t.Fatalf("Resize roundtrip = %+v, %v", got, err)
	}
	if _, err := protocol.ParseResize([]byte{1, 2, 3}); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatalf("short Resize error = %v", err)
	}
	if _, err := protocol.ParseResize(protocol.EncodeResize(protocol.Resize{Rows: 5000, Cols: 80})); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatalf("large rows error = %v", err)
	}
	if _, err := protocol.ParseResize(protocol.EncodeResize(protocol.Resize{Rows: 24, Cols: 5000})); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatalf("large cols error = %v", err)
	}
}

func TestDataEOFClose(t *testing.T) {
	if err := protocol.ValidateData(nil); err != nil {
		t.Fatal(err)
	}
	if err := protocol.ValidateData(make([]byte, protocol.MaxDataPayload)); err != nil {
		t.Fatal(err)
	}
	if err := protocol.ValidateData(make([]byte, protocol.MaxDataPayload+1)); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatal(err)
	}
	if err := protocol.ParseEOF(nil); err != nil {
		t.Fatal(err)
	}
	if err := protocol.ParseEOF([]byte{1}); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatal(err)
	}
	if err := protocol.ParseClose(nil); err != nil {
		t.Fatal(err)
	}
	if err := protocol.ParseClose([]byte{1}); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatal(err)
	}
}

func TestSignal(t *testing.T) {
	for _, sig := range []uint8{protocol.SigHup, protocol.SigInt, protocol.SigQuit, protocol.SigTerm} {
		got, err := protocol.ParseSignal(protocol.EncodeSignal(sig))
		if err != nil || got != sig {
			t.Fatalf("ParseSignal(%d) = %d, %v", sig, got, err)
		}
		if !protocol.ValidSignal(sig) {
			t.Fatalf("ValidSignal(%d) = false", sig)
		}
	}
	for _, p := range [][]byte{nil, {1, 2}, {0}, {9}, {14}, {20}, {255}} {
		if _, err := protocol.ParseSignal(p); !errors.Is(err, protocol.ErrInvalidMessage) {
			t.Fatalf("ParseSignal(%v) error = %v", p, err)
		}
	}
}

func TestExit(t *testing.T) {
	cases := []protocol.ExitStatus{
		{ExitCode: 0},
		{ExitCode: 7},
		{ExitCode: 255},
		{Signal: 15},
		{Signal: 64},
	}
	for _, st := range cases {
		got, err := protocol.ParseExit(protocol.EncodeExit(st))
		if err != nil || got != st {
			t.Fatalf("ParseExit(%+v) = %+v, %v", st, got, err)
		}
	}
	if (protocol.ExitStatus{ExitCode: 7}).ExitCodeValue() != 7 {
		t.Fatal("normal exit code")
	}
	if (protocol.ExitStatus{Signal: 15}).ExitCodeValue() != 143 {
		t.Fatal("signal exit code")
	}
	invalid := []protocol.ExitStatus{
		{ExitCode: -1},
		{ExitCode: 256},
		{Signal: -1},
		{Signal: 65},
		{ExitCode: 1, Signal: 15},
	}
	for _, st := range invalid {
		if _, err := protocol.ParseExit(protocol.EncodeExit(st)); !errors.Is(err, protocol.ErrInvalidMessage) {
			t.Fatalf("ParseExit(%+v) error = %v", st, err)
		}
	}
	if _, err := protocol.ParseExit([]byte{1, 2}); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatalf("short Exit error = %v", err)
	}
}

func TestErrorEncoding(t *testing.T) {
	long := strings.Repeat("é", 1000)
	p := protocol.EncodeError(protocol.ErrCodeBadRequest, long)
	msg, err := protocol.ParseError(p)
	if err != nil {
		t.Fatalf("ParseError: %v", err)
	}
	if msg.Code != protocol.ErrCodeBadRequest {
		t.Fatalf("code = %v", msg.Code)
	}
	if len(msg.Text) > protocol.MaxErrorText || !utf8.ValidString(msg.Text) {
		t.Fatalf("sanitized text len=%d valid=%v", len(msg.Text), utf8.ValidString(msg.Text))
	}
	inval := strings.ToValidUTF8("a\xffb", "?")
	msg2, err := protocol.ParseError(protocol.EncodeError(protocol.ErrCodeProtocol, inval))
	if err != nil || msg2.Text != "a?b" {
		t.Fatalf("sanitize invalid UTF-8: %+v, %v", msg2, err)
	}
	if _, err := protocol.ParseError([]byte{1}); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatalf("short Error error = %v", err)
	}
	tooLong := append([]byte{0, 1}, bytes.Repeat([]byte{'a'}, protocol.MaxErrorText+1)...)
	if _, err := protocol.ParseError(tooLong); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatalf("long Error error = %v", err)
	}
	badUTF8 := append([]byte{0, 1}, 0xff)
	if _, err := protocol.ParseError(badUTF8); !errors.Is(err, protocol.ErrInvalidMessage) {
		t.Fatalf("bad UTF-8 Error error = %v", err)
	}
}

func TestValidateContainerName(t *testing.T) {
	valid := []string{"ubuntu", "foo.bar", "a1", "x_y-z.2", "A"}
	for _, n := range valid {
		if err := protocol.ValidateContainerName(n); err != nil {
			t.Fatalf("ValidateContainerName(%q) = %v", n, err)
		}
	}
	invalid := []string{
		"", "-foo", "foo-", ".foo", "a..b", "foo/bar", "a b", "a;b",
		"a'b", "foo\n", strings.Repeat("a", protocol.MaxContainerName+1),
	}
	for _, n := range invalid {
		if err := protocol.ValidateContainerName(n); err == nil {
			t.Fatalf("ValidateContainerName(%q) unexpectedly succeeded", n)
		}
	}
}

func TestValidateEnvKeyValue(t *testing.T) {
	for _, k := range []string{
		"TERM", "COLORTERM", "VTE_VERSION", "LANG", "LC_ALL", "LC_CTYPE", "LC_1",
		"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY",
		"XDG_SESSION_TYPE", "XDG_CURRENT_DESKTOP", "XDG_SESSION_DESKTOP",
		"PULSE_SERVER", "PIPEWIRE_RUNTIME_DIR",
	} {
		if err := protocol.ValidateEnvKey(k); err != nil {
			t.Fatalf("ValidateEnvKey(%q) = %v", k, err)
		}
	}
	for _, k := range []string{
		"", "PATH", "HOME", "SNAP_NAME", "LD_PRELOAD", "LC_", "LC_a-b", "LC_é",
		"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XAUTHLOCALHOSTNAME",
		strings.Repeat("A", protocol.MaxEnvKey+1),
	} {
		if err := protocol.ValidateEnvKey(k); err == nil {
			t.Fatalf("ValidateEnvKey(%q) unexpectedly succeeded", k)
		}
	}
	for _, v := range []string{"", "xterm-256color", "en_US.UTF-8", "ü"} {
		if err := protocol.ValidateEnvValue(v); err != nil {
			t.Fatalf("ValidateEnvValue(%q) = %v", v, err)
		}
	}
	for _, v := range []string{"a\x00b", "a\nb", "a\rb", string([]byte{0xff}), strings.Repeat("a", protocol.MaxEnvValue+1)} {
		if err := protocol.ValidateEnvValue(v); err == nil {
			t.Fatalf("ValidateEnvValue(%q) unexpectedly succeeded", v)
		}
	}
	validEntries := []protocol.EnvVar{
		{Key: "DISPLAY", Value: ":0"},
		{Key: "DISPLAY", Value: "localhost:10.0"},
		{Key: "WAYLAND_DISPLAY", Value: "/run/user/1000/snap.ubuntu-desktop-session/wayland-0"},
		{Key: "XAUTHORITY", Value: "/run/user/1000/snap.ubuntu-desktop-session/.mutter-Xwaylandauth.ABC123"},
		{Key: "XDG_SESSION_TYPE", Value: "wayland"},
		{Key: "XDG_CURRENT_DESKTOP", Value: "ubuntu:GNOME"},
		{Key: "XDG_SESSION_DESKTOP", Value: "ubuntu"},
		{Key: "PULSE_SERVER", Value: "unix:/run/user/1000/pulse/native"},
		{Key: "PULSE_SERVER", Value: "/run/user/1000/pulse/native"},
		{Key: "PIPEWIRE_RUNTIME_DIR", Value: "/run/user/1000"},
	}
	for _, e := range validEntries {
		if err := protocol.ValidateEnvEntry(e.Key, e.Value); err != nil {
			t.Fatalf("ValidateEnvEntry(%q, %q) = %v", e.Key, e.Value, err)
		}
	}
	invalidEntries := []protocol.EnvVar{
		{Key: "DISPLAY", Value: ""},
		{Key: "DISPLAY", Value: ":0 bad"},
		{Key: "WAYLAND_DISPLAY", Value: "wayland-0"},
		{Key: "WAYLAND_DISPLAY", Value: "/run/user/1000/../wayland-0"},
		{Key: "XAUTHORITY", Value: ".Xauthority"},
		{Key: "XAUTHORITY", Value: "/run/user/1000/.Xauthority;bad"},
		{Key: "PULSE_SERVER", Value: "unix:pulse/native"},
		{Key: "PULSE_SERVER", Value: "tcp:127.0.0.1:4713"},
		{Key: "PIPEWIRE_RUNTIME_DIR", Value: "/run/user/1000/"},
		{Key: "XDG_SESSION_TYPE", Value: "wayland\nEVIL"},
		{Key: "XDG_SESSION_DESKTOP", Value: ""},
		{Key: "XDG_CURRENT_DESKTOP", Value: "ubuntu:GNOME;bad"},
	}
	for _, e := range invalidEntries {
		if err := protocol.ValidateEnvEntry(e.Key, e.Value); err == nil {
			t.Fatalf("ValidateEnvEntry(%q, %q) unexpectedly succeeded", e.Key, e.Value)
		}
	}
}
