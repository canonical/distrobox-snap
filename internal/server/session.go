package server

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/canonical/distrobox-snap/internal/protocol"
	"github.com/canonical/distrobox-snap/internal/pty"
)

type session struct {
	srv        *Server
	conn       *net.UnixConn
	fc         *protocol.FramedConn
	cmd        *exec.Cmd
	master     *os.File
	shutdownCh chan struct{}
	shutdown   sync.Once
}

func newSession(srv *Server, conn *net.UnixConn, fc *protocol.FramedConn, cmd *exec.Cmd, master *os.File) *session {
	return &session{
		srv:        srv,
		conn:       conn,
		fc:         fc,
		cmd:        cmd,
		master:     master,
		shutdownCh: make(chan struct{}),
	}
}

func (s *session) requestShutdown() {
	s.shutdown.Do(func() {
		close(s.shutdownCh)
		_ = s.conn.Close()
	})
}

// writeFrame writes one frame with the configured write timeout so a client
// that stops reading cannot block the session loop forever.
func (s *session) writeFrame(typ protocol.MessageType, payload []byte) error {
	if timeout := s.srv.cfg.WriteTimeout; timeout > 0 {
		_ = s.conn.SetWriteDeadline(time.Now().Add(timeout))
	}
	return s.fc.WriteFrame(typ, payload)
}

func (s *session) run() {
	defer s.conn.Close()
	defer s.master.Close()
	done := make(chan struct{})
	defer close(done)

	dataCh := make(chan []byte)
	readDone := make(chan error, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		s.pumpMaster(dataCh, readDone, done)
	}()

	var reaped atomic.Bool
	waitCh := make(chan error, 1)
	go func() {
		err := s.cmd.Wait()
		reaped.Store(true)
		waitCh <- err
	}()

	clientMsgs := make(chan protocol.Frame)
	clientErrs := make(chan error, 1)
	go s.pumpClient(clientMsgs, clientErrs, done)

	logger := s.srv.logger
	grace := s.srv.cfg.TerminateGrace
	drainTimeout := s.srv.cfg.DrainTimeout

	var (
		exitStatus   *protocol.ExitStatus
		readClosed   bool
		forcedClose  bool
		clientGone   bool
		inputEOF     bool
		terminating  bool
		termStage    int
		termTimer    <-chan time.Time
		drainTimer   <-chan time.Time
		cleanupTimer <-chan time.Time
		readDoneCh   = readDone
		shutdownCh   = s.shutdownCh
	)

	killGroup := func(sig syscall.Signal) {
		if reaped.Load() || s.cmd.Process == nil {
			return
		}
		if err := syscall.Kill(-s.cmd.Process.Pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			logger.Printf("kill -%d %d: %v", sig, s.cmd.Process.Pid, err)
		}
	}
	initiateTerminate := func(reason string) {
		if terminating {
			return
		}
		terminating = true
		if reaped.Load() || s.cmd.Process == nil {
			return
		}
		termStage = 1
		logger.Printf("terminating session pid %d: %s", s.cmd.Process.Pid, reason)
		killGroup(syscall.SIGHUP)
		termTimer = time.After(grace)
	}
	handleExit := func(err error) {
		if exitStatus != nil {
			return
		}
		st := waitStatus(s.cmd, err)
		exitStatus = &st
		// The direct child has been reaped. Do not keep escalation timers
		// armed: signaling the process group after Wait risks PID reuse and
		// can kill background processes left in the group.
		termTimer = nil
		if !readClosed {
			drainTimer = time.After(drainTimeout)
		}
	}
	failProtocol := func(msg string) {
		if !clientGone {
			_ = s.writeFrame(protocol.MsgError, protocol.EncodeError(protocol.ErrCodeProtocol, msg))
			clientGone = true
		}
		_ = s.conn.Close()
		initiateTerminate("protocol error")
	}

	for {
		if exitStatus != nil && readClosed {
			break
		}
		select {
		case <-shutdownCh:
			shutdownCh = nil
			if !clientGone {
				clientGone = true
			}
			initiateTerminate("server shutdown")

		case data := <-dataCh:
			if !clientGone {
				if err := s.writeFrame(protocol.MsgData, data); err != nil {
					clientGone = true
					_ = s.conn.Close()
					initiateTerminate("client write failed")
				}
			}

		case err := <-readDoneCh:
			_ = err
			readClosed = true
			readDoneCh = nil
			cleanupTimer = nil

		case frame := <-clientMsgs:
			if clientGone {
				continue
			}
			switch frame.Type {
			case protocol.MsgData:
				if inputEOF {
					continue
				}
				if err := protocol.ValidateData(frame.Payload); err != nil {
					failProtocol(err.Error())
					continue
				}
				if len(frame.Payload) > 0 {
					if _, err := s.master.Write(frame.Payload); err != nil && !errors.Is(err, syscall.EIO) {
						logger.Printf("write pty master: %v", err)
					}
				}
			case protocol.MsgEOF:
				if err := protocol.ParseEOF(frame.Payload); err != nil {
					failProtocol(err.Error())
					continue
				}
				if !inputEOF {
					inputEOF = true
					s.injectVEOF()
				}
			case protocol.MsgResize:
				r, err := protocol.ParseResize(frame.Payload)
				if err != nil {
					failProtocol(err.Error())
					continue
				}
				ws := pty.Winsize{Rows: r.Rows, Cols: r.Cols, XPixel: r.XPixel, YPixel: r.YPixel}
				if err := pty.SetWinsizeFile(s.master, ws); err != nil {
					logger.Printf("resize pty: %v", err)
				}
			case protocol.MsgSignal:
				sig, err := protocol.ParseSignal(frame.Payload)
				if err != nil {
					failProtocol(err.Error())
					continue
				}
				killGroup(syscall.Signal(sig))
			case protocol.MsgClose:
				if err := protocol.ParseClose(frame.Payload); err != nil {
					failProtocol(err.Error())
					continue
				}
				initiateTerminate("client requested close")
			default:
				failProtocol("unexpected message " + frame.Type.String())
			}

		case err := <-clientErrs:
			if clientGone {
				continue
			}
			switch {
			case errors.Is(err, io.EOF):
				// Clean end-of-stream at a frame boundary: client disconnected.
				clientGone = true
				initiateTerminate("client disconnected")
			case protocol.IsInvalid(err) || errors.Is(err, io.ErrUnexpectedEOF):
				// Malformed, oversized, unknown or truncated frame while the
				// read side of the stream is still open (or half-closed).
				failProtocol(err.Error())
			default:
				clientGone = true
				initiateTerminate("client read error")
			}

		case err := <-waitCh:
			waitCh = nil
			handleExit(err)

		case <-drainTimer:
			drainTimer = nil
			// The direct child exited but something still holds the PTY
			// slave open. Close the pollable master; this wakes the reader
			// goroutine so it exits and releases the fd.
			_ = s.master.Close()
			cleanupTimer = time.After(2 * time.Second)

		case <-cleanupTimer:
			cleanupTimer = nil
			logger.Printf("pty reader did not stop after master close")
			forcedClose = true
			readClosed = true
			readDoneCh = nil

		case <-termTimer:
			// If the child already exited, handle that instead of signaling
			// a possibly reused process group.
			if waitCh != nil {
				select {
				case err := <-waitCh:
					waitCh = nil
					handleExit(err)
					continue
				default:
				}
			}
			if reaped.Load() {
				termTimer = nil
				continue
			}
			switch termStage {
			case 1:
				termStage = 2
				killGroup(syscall.SIGTERM)
				termTimer = time.After(grace)
			case 2:
				termStage = 3
				killGroup(syscall.SIGKILL)
				termTimer = nil
			}
		}
	}

	if !forcedClose {
		<-readerDone
	}
	if !clientGone {
		_ = s.writeFrame(protocol.MsgExit, protocol.EncodeExit(*exitStatus))
	}
	_ = s.conn.Close()
}

func (s *session) pumpMaster(dataCh chan<- []byte, readDone chan<- error, done <-chan struct{}) {
	buf := make([]byte, protocol.MaxDataPayload)
	for {
		n, err := s.master.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			select {
			case dataCh <- chunk:
			case <-done:
				return
			}
		}
		if err != nil {
			readDone <- err
			return
		}
	}
}

func (s *session) pumpClient(msgs chan<- protocol.Frame, errCh chan<- error, done <-chan struct{}) {
	for {
		frame, err := s.fc.ReadFrame()
		if err != nil {
			errCh <- err
			return
		}
		select {
		case msgs <- frame:
		case <-done:
			return
		}
	}
}

// veofSequence returns the bytes to inject for a client EOF half-close on a
// canonical PTY. Two VEOF characters are needed when a partial line is
// pending: the first makes the partial line available to the reader, the
// second signals end-of-file. If VEOF is disabled (_POSIX_VDISABLE == 0), no
// bytes are injected; the relay input is still closed.
func veofSequence(t syscall.Termios) []byte {
	if t.Lflag&syscall.ICANON == 0 {
		return nil
	}
	c := byte(t.Cc[syscall.VEOF])
	if c == 0 {
		return nil
	}
	return []byte{c, c}
}

func (s *session) injectVEOF() {
	t, err := pty.GetTermiosFile(s.master)
	if err != nil {
		return
	}
	seq := veofSequence(t)
	if len(seq) == 0 {
		return
	}
	if _, err := s.master.Write(seq); err != nil && !errors.Is(err, syscall.EIO) {
		s.srv.logger.Printf("inject VEOF: %v", err)
	}
}

func waitStatus(cmd *exec.Cmd, waitErr error) protocol.ExitStatus {
	if cmd.ProcessState == nil {
		return protocol.ExitStatus{ExitCode: 255}
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
		if ws.Signaled() {
			return protocol.ExitStatus{Signal: int32(ws.Signal())}
		}
		code := ws.ExitStatus()
		if code < 0 || code > 255 {
			code = 255
		}
		return protocol.ExitStatus{ExitCode: int32(code)}
	}
	code := cmd.ProcessState.ExitCode()
	if code < 0 || code > 255 {
		code = 255
	}
	_ = waitErr
	return protocol.ExitStatus{ExitCode: int32(code)}
}
