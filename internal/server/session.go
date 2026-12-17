package server

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"sync"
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

func (s *session) run() {
	defer s.conn.Close()
	defer s.master.Close()
	done := make(chan struct{})
	defer close(done)

	dataCh := make(chan []byte)
	readDone := make(chan error, 1)
	go s.pumpMaster(dataCh, readDone, done)

	waitCh := make(chan error, 1)
	go func() { waitCh <- s.cmd.Wait() }()

	clientMsgs := make(chan protocol.Frame)
	clientErrs := make(chan error, 1)
	go s.pumpClient(clientMsgs, clientErrs, done)

	logger := s.srv.logger
	grace := s.srv.cfg.TerminateGrace
	drainTimeout := s.srv.cfg.DrainTimeout

	var (
		exitStatus   *protocol.ExitStatus
		readClosed   bool
		drainExpired bool
		clientGone   bool
		inputEOF     bool
		terminating  bool
		termStage    int
		termTimer    <-chan time.Time
		drainTimer   <-chan time.Time
		readDoneCh   = readDone
	)

	killGroup := func(sig syscall.Signal) {
		if s.cmd.Process == nil {
			return
		}
		if err := syscall.Kill(-s.cmd.Process.Pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			logger.Printf("kill -%d %d: %v", sig, s.cmd.Process.Pid, err)
		}
	}
	initiateTerminate := func(reason string) {
		if terminating || s.cmd.Process == nil {
			return
		}
		terminating = true
		termStage = 1
		logger.Printf("terminating session pid %d: %s", s.cmd.Process.Pid, reason)
		killGroup(syscall.SIGHUP)
		termTimer = time.After(grace)
	}
	failProtocol := func(msg string) {
		if !clientGone {
			_ = s.fc.WriteError(protocol.ErrCodeProtocol, msg)
			clientGone = true
		}
		_ = s.conn.Close()
		initiateTerminate("protocol error")
	}

	for {
		if exitStatus != nil && (readClosed || drainExpired) {
			break
		}
		select {
		case <-s.shutdownCh:
			if !clientGone {
				clientGone = true
			}
			initiateTerminate("server shutdown")

		case data := <-dataCh:
			if !clientGone {
				if err := s.fc.WriteFrame(protocol.MsgData, data); err != nil {
					clientGone = true
					_ = s.conn.Close()
					initiateTerminate("client write failed")
				}
			}

		case <-readDoneCh:
			readClosed = true
			readDoneCh = nil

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
				if err := pty.SetWinsize(s.master.Fd(), ws); err != nil {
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

		case <-clientErrs:
			if !clientGone {
				clientGone = true
				initiateTerminate("client disconnected")
			}

		case err := <-waitCh:
			st := waitStatus(s.cmd, err)
			exitStatus = &st
			if !readClosed {
				drainTimer = time.After(drainTimeout)
			}

		case <-drainTimer:
			drainExpired = true
			drainTimer = nil
			_ = s.master.Close()

		case <-termTimer:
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

	if !clientGone {
		_ = s.fc.WriteFrame(protocol.MsgExit, protocol.EncodeExit(*exitStatus))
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

// injectVEOF translates a client EOF half-close into the PTY's logical
// end-of-file character when the line discipline is in canonical mode. In
// non-canonical mode (for example a shell's own line reader) there is no
// kernel EOF character, so only the relay input is closed.
func (s *session) injectVEOF() {
	t, err := pty.GetTermios(s.master.Fd())
	if err != nil {
		return
	}
	if t.Lflag&syscall.ICANON == 0 {
		return
	}
	c := byte(t.Cc[syscall.VEOF])
	if c == 0 {
		c = 4
	}
	if _, err := s.master.Write([]byte{c}); err != nil && !errors.Is(err, syscall.EIO) {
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
