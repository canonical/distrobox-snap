package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// EnvVar is one allowlisted environment variable.
type EnvVar struct {
	Key   string
	Value string
}

// StartRequest is the payload of the client Start message.
//
// The server controls the session scope (the configured default container);
// clients cannot supply a command, arguments, or a container name.
type StartRequest struct {
	Rows   uint16
	Cols   uint16
	XPixel uint16
	YPixel uint16
	Env    []EnvVar
}

// Resize carries terminal geometry. Pixel dimensions may be zero.
type Resize struct {
	Rows   uint16
	Cols   uint16
	XPixel uint16
	YPixel uint16
}

// ExitStatus carries the child's exit status.
//
// For a normal exit ExitCode is the exit status (0..255) and Signal is 0.
// For a signal termination ExitCode is 0 and Signal is the terminating signal.
type ExitStatus struct {
	ExitCode int32
	Signal   int32
}

// ExitCodeValue returns the process exit status a client should use.
func (s ExitStatus) ExitCodeValue() int {
	if s.Signal != 0 {
		return 128 + int(s.Signal)
	}
	return int(s.ExitCode)
}

// ErrorMessage is the payload of an Error message.
type ErrorMessage struct {
	Code ErrorCode
	Text string
}

// Allowlisted signal numbers accepted in Signal frames.
//
// SIGTSTP/SIGCONT job-control signalling is intentionally not supported: the
// server has no way to resume a stopped session and forwarding TSTP would
// wedge it. Ctrl-Z bytes still reach the server PTY line discipline, where an
// interactive shell can manage its own jobs.
const (
	SigHup  uint8 = 1
	SigInt  uint8 = 2
	SigQuit uint8 = 3
	SigTerm uint8 = 15
)

// ValidSignal reports whether sig is in the allowed set.
func ValidSignal(sig uint8) bool {
	switch sig {
	case SigHup, SigInt, SigQuit, SigTerm:
		return true
	default:
		return false
	}
}

// SignalName returns a readable signal name.
func SignalName(sig uint8) string {
	switch sig {
	case SigHup:
		return "HUP"
	case SigInt:
		return "INT"
	case SigQuit:
		return "QUIT"
	case SigTerm:
		return "TERM"
	default:
		return fmt.Sprintf("%d", sig)
	}
}

var (
	envKeyRe     = regexp.MustCompile(`^(TERM|COLORTERM|LANG|LC_[A-Za-z0-9_]+)$`)
	containerRe  = regexp.MustCompile(`^[a-zA-Z0-9]+([._-][a-zA-Z0-9]+)*$`)
	utf8ValidStr = func(s string) bool { return utf8.ValidString(s) }
)

// ValidateEnvKey checks that key is an allowlisted environment variable name.
func ValidateEnvKey(key string) error {
	if len(key) == 0 || len(key) > MaxEnvKey {
		return fmt.Errorf("environment key length out of range")
	}
	if !envKeyRe.MatchString(key) {
		return fmt.Errorf("environment key %q is not allowlisted", key)
	}
	return nil
}

// ValidateEnvValue checks value length and contents.
func ValidateEnvValue(value string) error {
	if len(value) > MaxEnvValue {
		return fmt.Errorf("environment value too long")
	}
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("environment value contains NUL")
	}
	if !utf8ValidStr(value) {
		return fmt.Errorf("environment value is not valid UTF-8")
	}
	return nil
}

// ValidateContainerName checks that name is safe to pass to the backend.
func ValidateContainerName(name string) error {
	if len(name) == 0 || len(name) > MaxContainerName {
		return fmt.Errorf("container name length out of range")
	}
	if !containerRe.MatchString(name) {
		return fmt.Errorf("invalid container name %q", name)
	}
	return nil
}

// ValidateWinsize checks terminal dimension bounds.
func ValidateWinsize(rows, cols, xpix, ypix uint16) error {
	if rows > MaxRows {
		return fmt.Errorf("rows %d exceeds maximum %d", rows, MaxRows)
	}
	if cols > MaxCols {
		return fmt.Errorf("cols %d exceeds maximum %d", cols, MaxCols)
	}
	return nil
}

// SanitizeErrorText makes text safe and bounded for an Error frame.
func SanitizeErrorText(text string) string {
	text = strings.ToValidUTF8(text, "?")
	if len(text) > MaxErrorText {
		text = text[:MaxErrorText]
		for len(text) > 0 && !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return text
}

// FilterClientEnv extracts allowlisted variables from an environment slice.
// Invalid and non-allowlisted variables are skipped. The result is sorted by
// key and duplicates are resolved last-wins, matching normal environment rules.
// At most MaxEnvVars variables are returned: the core variables (TERM,
// COLORTERM, LANG) are always kept, and LC_* keys are included in sorted order
// up to the limit.
func FilterClientEnv(environ []string) []EnvVar {
	filtered := make(map[string]string)
	for _, entry := range environ {
		i := strings.IndexByte(entry, '=')
		if i <= 0 {
			continue
		}
		key, val := entry[:i], entry[i+1:]
		if ValidateEnvKey(key) != nil || ValidateEnvValue(val) != nil {
			continue
		}
		filtered[key] = val
	}
	keys := make([]string, 0, len(filtered))
	for k := range filtered {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > MaxEnvVars {
		var core, lc []string
		for _, k := range keys {
			if strings.HasPrefix(k, "LC_") {
				lc = append(lc, k)
			} else {
				core = append(core, k)
			}
		}
		selected := make([]string, 0, MaxEnvVars)
		if len(core) > MaxEnvVars {
			core = core[:MaxEnvVars]
		}
		selected = append(selected, core...)
		remaining := MaxEnvVars - len(selected)
		if remaining > len(lc) {
			remaining = len(lc)
		}
		selected = append(selected, lc[:remaining]...)
		sort.Strings(selected)
		keys = selected
	}
	out := make([]EnvVar, 0, len(keys))
	for _, k := range keys {
		out = append(out, EnvVar{Key: k, Value: filtered[k]})
	}
	return out
}

// EncodeHello encodes a Hello payload.
func EncodeHello(version uint16) []byte {
	b := make([]byte, 2)
	binary.BigEndian.PutUint16(b, version)
	return b
}

// ParseHello decodes a Hello payload.
func ParseHello(p []byte) (uint16, error) {
	if len(p) != 2 {
		return 0, invalidf("Hello payload length %d, want 2", len(p))
	}
	return binary.BigEndian.Uint16(p), nil
}

// EncodeStart encodes a Start payload.
func (r StartRequest) Encode() []byte {
	size := 10
	for _, e := range r.Env {
		size += 4 + len(e.Key) + len(e.Value)
	}
	b := make([]byte, 0, size)
	b = binary.BigEndian.AppendUint16(b, r.Rows)
	b = binary.BigEndian.AppendUint16(b, r.Cols)
	b = binary.BigEndian.AppendUint16(b, r.XPixel)
	b = binary.BigEndian.AppendUint16(b, r.YPixel)
	b = binary.BigEndian.AppendUint16(b, uint16(len(r.Env)))
	for _, e := range r.Env {
		b = binary.BigEndian.AppendUint16(b, uint16(len(e.Key)))
		b = binary.BigEndian.AppendUint16(b, uint16(len(e.Value)))
		b = append(b, e.Key...)
		b = append(b, e.Value...)
	}
	return b
}

// ParseStart decodes and validates a Start payload.
func ParseStart(p []byte) (StartRequest, error) {
	var req StartRequest
	if len(p) < 10 {
		return req, invalidf("Start payload too short: %d", len(p))
	}
	req.Rows = binary.BigEndian.Uint16(p[0:2])
	req.Cols = binary.BigEndian.Uint16(p[2:4])
	req.XPixel = binary.BigEndian.Uint16(p[4:6])
	req.YPixel = binary.BigEndian.Uint16(p[6:8])
	envCount := int(binary.BigEndian.Uint16(p[8:10]))
	if err := ValidateWinsize(req.Rows, req.Cols, req.XPixel, req.YPixel); err != nil {
		return StartRequest{}, invalidf("Start winsize: %v", err)
	}
	if envCount > MaxEnvVars {
		return StartRequest{}, invalidf("Start environment count %d exceeds maximum %d", envCount, MaxEnvVars)
	}
	off := 10
	seen := make(map[string]struct{}, envCount)
	for i := 0; i < envCount; i++ {
		if len(p)-off < 4 {
			return StartRequest{}, invalidf("Start environment entry %d truncated", i)
		}
		keyLen := int(binary.BigEndian.Uint16(p[off : off+2]))
		valLen := int(binary.BigEndian.Uint16(p[off+2 : off+4]))
		off += 4
		if keyLen <= 0 || keyLen > MaxEnvKey || valLen > MaxEnvValue {
			return StartRequest{}, invalidf("Start environment entry %d has invalid lengths", i)
		}
		if len(p)-off < keyLen+valLen {
			return StartRequest{}, invalidf("Start environment entry %d truncated", i)
		}
		key := string(p[off : off+keyLen])
		off += keyLen
		val := string(p[off : off+valLen])
		off += valLen
		if err := ValidateEnvKey(key); err != nil {
			return StartRequest{}, invalidf("Start environment: %v", err)
		}
		if err := ValidateEnvValue(val); err != nil {
			return StartRequest{}, invalidf("Start environment %s: %v", key, err)
		}
		if _, dup := seen[key]; dup {
			return StartRequest{}, invalidf("Start environment has duplicate key %q", key)
		}
		seen[key] = struct{}{}
		req.Env = append(req.Env, EnvVar{Key: key, Value: val})
	}
	if off != len(p) {
		return StartRequest{}, invalidf("Start payload has %d trailing bytes", len(p)-off)
	}
	return req, nil
}

// EncodeStarted encodes a Started payload.
func EncodeStarted(container string) []byte {
	b := make([]byte, 2, 2+len(container))
	binary.BigEndian.PutUint16(b, uint16(len(container)))
	return append(b, container...)
}

// ParseStarted decodes and validates a Started payload.
func ParseStarted(p []byte) (string, error) {
	if len(p) < 2 {
		return "", invalidf("Started payload too short: %d", len(p))
	}
	n := int(binary.BigEndian.Uint16(p[:2]))
	if n == 0 || n > MaxContainerName {
		return "", invalidf("Started container name length %d invalid", n)
	}
	if len(p) != 2+n {
		return "", invalidf("Started payload length %d, want %d", len(p), 2+n)
	}
	name := string(p[2:])
	if err := ValidateContainerName(name); err != nil {
		return "", invalidf("Started container: %v", err)
	}
	return name, nil
}

// EncodeResize encodes a Resize payload.
func EncodeResize(r Resize) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint16(b[0:2], r.Rows)
	binary.BigEndian.PutUint16(b[2:4], r.Cols)
	binary.BigEndian.PutUint16(b[4:6], r.XPixel)
	binary.BigEndian.PutUint16(b[6:8], r.YPixel)
	return b
}

// ParseResize decodes and validates a Resize payload.
func ParseResize(p []byte) (Resize, error) {
	var r Resize
	if len(p) != 8 {
		return r, invalidf("Resize payload length %d, want 8", len(p))
	}
	r.Rows = binary.BigEndian.Uint16(p[0:2])
	r.Cols = binary.BigEndian.Uint16(p[2:4])
	r.XPixel = binary.BigEndian.Uint16(p[4:6])
	r.YPixel = binary.BigEndian.Uint16(p[6:8])
	if err := ValidateWinsize(r.Rows, r.Cols, r.XPixel, r.YPixel); err != nil {
		return Resize{}, invalidf("Resize winsize: %v", err)
	}
	return r, nil
}

// ValidateData checks a Data payload.
func ValidateData(p []byte) error {
	if len(p) > MaxDataPayload {
		return invalidf("Data payload %d exceeds maximum %d", len(p), MaxDataPayload)
	}
	return nil
}

// ParseEOF validates an EOF payload (must be empty).
func ParseEOF(p []byte) error {
	if len(p) != 0 {
		return invalidf("EOF payload length %d, want 0", len(p))
	}
	return nil
}

// EncodeSignal encodes a Signal payload.
func EncodeSignal(sig uint8) []byte {
	return []byte{sig}
}

// ParseSignal decodes and validates a Signal payload.
func ParseSignal(p []byte) (uint8, error) {
	if len(p) != 1 {
		return 0, invalidf("Signal payload length %d, want 1", len(p))
	}
	if !ValidSignal(p[0]) {
		return 0, invalidf("signal %d not allowed", p[0])
	}
	return p[0], nil
}

// EncodeExit encodes an Exit payload.
func EncodeExit(s ExitStatus) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b[0:4], uint32(s.ExitCode))
	binary.BigEndian.PutUint32(b[4:8], uint32(s.Signal))
	return b
}

// ParseExit decodes and validates an Exit payload.
func ParseExit(p []byte) (ExitStatus, error) {
	var s ExitStatus
	if len(p) != 8 {
		return s, invalidf("Exit payload length %d, want 8", len(p))
	}
	s.ExitCode = int32(binary.BigEndian.Uint32(p[0:4]))
	s.Signal = int32(binary.BigEndian.Uint32(p[4:8]))
	if s.Signal != 0 {
		if s.Signal < 0 || s.Signal > 64 || s.ExitCode != 0 {
			return ExitStatus{}, invalidf("Exit payload invalid signal status")
		}
	} else if s.ExitCode < 0 || s.ExitCode > 255 {
		return ExitStatus{}, invalidf("Exit payload exit code %d out of range", s.ExitCode)
	}
	return s, nil
}

// EncodeError encodes an Error payload, truncating and sanitizing text.
func EncodeError(code ErrorCode, text string) []byte {
	text = SanitizeErrorText(text)
	b := make([]byte, 2, 2+len(text))
	binary.BigEndian.PutUint16(b, uint16(code))
	return append(b, text...)
}

// ParseError decodes an Error payload.
func ParseError(p []byte) (ErrorMessage, error) {
	if len(p) < 2 {
		return ErrorMessage{}, invalidf("Error payload too short: %d", len(p))
	}
	if len(p)-2 > MaxErrorText {
		return ErrorMessage{}, invalidf("Error text too long")
	}
	msg := ErrorMessage{
		Code: ErrorCode(binary.BigEndian.Uint16(p[:2])),
		Text: string(p[2:]),
	}
	if !utf8.ValidString(msg.Text) {
		return ErrorMessage{}, invalidf("Error text is not valid UTF-8")
	}
	return msg, nil
}

// ParseClose validates a Close payload (must be empty).
func ParseClose(p []byte) error {
	if len(p) != 0 {
		return invalidf("Close payload length %d, want 0", len(p))
	}
	return nil
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidMessage, fmt.Sprintf(format, args...))
}

// IsInvalid reports whether err is a protocol validation error.
func IsInvalid(err error) bool {
	return errors.Is(err, ErrInvalidMessage) || errors.Is(err, ErrFrameTooLarge) || errors.Is(err, ErrUnknownMessage)
}
