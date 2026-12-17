// Package protocol implements the toolboxd/toolbox-shell wire protocol.
//
// The protocol runs over a Unix stream socket. Every frame is a 5-byte
// header (big-endian uint32 payload length followed by a uint8 message
// type) and a payload. See PROTOCOL.md for the full specification.
package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

const (
	// Version is the protocol version implemented by this package.
	Version uint16 = 1

	// MaxFramePayload is the largest payload accepted in a single frame.
	MaxFramePayload = 64 * 1024

	// MaxDataPayload is the largest Data payload accepted in each direction.
	MaxDataPayload = 32 * 1024

	// MaxErrorText is the largest error message text carried by an Error frame.
	MaxErrorText = 512

	// MaxEnvVars is the maximum number of environment variables in a Start frame.
	MaxEnvVars = 32
	// MaxEnvKey is the maximum length of an environment variable name.
	MaxEnvKey = 64
	// MaxEnvValue is the maximum length of an environment variable value.
	MaxEnvValue = 1024

	// MaxRows and MaxCols bound the terminal dimensions accepted by the server.
	MaxRows = 4096
	MaxCols = 4096

	// MaxContainerName is the maximum length of a container name.
	MaxContainerName = 64
)

// MessageType identifies a protocol frame.
type MessageType uint8

const (
	MsgHello    MessageType = 1
	MsgHelloAck MessageType = 2
	MsgStart    MessageType = 3
	MsgStarted  MessageType = 4
	MsgData     MessageType = 5
	MsgResize   MessageType = 6
	MsgEOF      MessageType = 7
	MsgSignal   MessageType = 8
	MsgExit     MessageType = 9
	MsgError    MessageType = 10
	MsgClose    MessageType = 11
)

// String returns a readable message type name.
func (t MessageType) String() string {
	switch t {
	case MsgHello:
		return "Hello"
	case MsgHelloAck:
		return "HelloAck"
	case MsgStart:
		return "Start"
	case MsgStarted:
		return "Started"
	case MsgData:
		return "Data"
	case MsgResize:
		return "Resize"
	case MsgEOF:
		return "EOF"
	case MsgSignal:
		return "Signal"
	case MsgExit:
		return "Exit"
	case MsgError:
		return "Error"
	case MsgClose:
		return "Close"
	default:
		return fmt.Sprintf("Unknown(%d)", uint8(t))
	}
}

// Valid reports whether t is a known message type.
func (t MessageType) Valid() bool {
	return t >= MsgHello && t <= MsgClose
}

// ErrorCode is the numeric code in an Error message.
type ErrorCode uint16

const (
	ErrCodeProtocol   ErrorCode = 1
	ErrCodeVersion    ErrorCode = 2
	ErrCodeBadRequest ErrorCode = 3
	ErrCodePermission ErrorCode = 4
	ErrCodeBackend    ErrorCode = 5
	ErrCodeBusy       ErrorCode = 6
	ErrCodeInternal   ErrorCode = 7
	ErrCodeShutdown   ErrorCode = 8
)

// String returns a readable error code name.
func (c ErrorCode) String() string {
	switch c {
	case ErrCodeProtocol:
		return "protocol"
	case ErrCodeVersion:
		return "version"
	case ErrCodeBadRequest:
		return "bad_request"
	case ErrCodePermission:
		return "permission"
	case ErrCodeBackend:
		return "backend"
	case ErrCodeBusy:
		return "busy"
	case ErrCodeInternal:
		return "internal"
	case ErrCodeShutdown:
		return "shutdown"
	default:
		return fmt.Sprintf("unknown(%d)", uint16(c))
	}
}

// Frame is a decoded protocol frame.
type Frame struct {
	Type    MessageType
	Payload []byte
}

// FramedConn reads and writes protocol frames on a stream connection.
// Writes are serialized so concurrent goroutines can send frames safely.
type FramedConn struct {
	conn net.Conn
	wmu  sync.Mutex
}

// NewFramedConn wraps conn in a FramedConn.
func NewFramedConn(conn net.Conn) *FramedConn {
	return &FramedConn{conn: conn}
}

// Conn returns the underlying connection.
func (f *FramedConn) Conn() net.Conn {
	return f.conn
}

// Close closes the underlying connection.
func (f *FramedConn) Close() error {
	return f.conn.Close()
}

// ReadFrame reads one frame from the connection.
//
// It returns ErrFrameTooLarge if the declared payload exceeds MaxFramePayload,
// ErrUnknownMessage if the type is not recognized, ErrInvalidMessage for
// malformed frames, and an io error if the connection fails or the frame is
// truncated.
func (f *FramedConn) ReadFrame() (Frame, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(f.conn, hdr[:]); err != nil {
		return Frame{}, err
	}
	length := binary.BigEndian.Uint32(hdr[:4])
	if length > MaxFramePayload {
		return Frame{}, fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, length)
	}
	typ := MessageType(hdr[4])
	if !typ.Valid() {
		return Frame{}, fmt.Errorf("%w: %d", ErrUnknownMessage, uint8(typ))
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(f.conn, payload); err != nil {
			if errors.Is(err, io.EOF) {
				return Frame{}, io.ErrUnexpectedEOF
			}
			return Frame{}, err
		}
	}
	return Frame{Type: typ, Payload: payload}, nil
}

// WriteFrame writes one frame to the connection.
func (f *FramedConn) WriteFrame(typ MessageType, payload []byte) error {
	if !typ.Valid() {
		return fmt.Errorf("%w: %d", ErrUnknownMessage, uint8(typ))
	}
	if len(payload) > MaxFramePayload {
		return fmt.Errorf("%w: %d bytes", ErrFrameTooLarge, len(payload))
	}
	buf := make([]byte, 5+len(payload))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(payload)))
	buf[4] = byte(typ)
	copy(buf[5:], payload)

	f.wmu.Lock()
	defer f.wmu.Unlock()
	for len(buf) > 0 {
		n, err := f.conn.Write(buf)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		buf = buf[n:]
	}
	return nil
}

// WriteError encodes and sends an Error frame.
func (f *FramedConn) WriteError(code ErrorCode, text string) error {
	return f.WriteFrame(MsgError, EncodeError(code, text))
}

// Errors returned for malformed frames or payloads.
var (
	ErrFrameTooLarge  = errors.New("protocol: frame payload too large")
	ErrUnknownMessage = errors.New("protocol: unknown message type")
	ErrInvalidMessage = errors.New("protocol: invalid message payload")
)
