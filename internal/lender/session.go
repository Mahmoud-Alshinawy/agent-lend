package lender

import (
	"errors"
	"io"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

const gracefulShutdownTimeout = 3 * time.Second

// activeSession coordinates a single running Claude Code PTY process, its Yamux PTY stream,
// its MCP bridge, and its statusLine telemetry server.
type activeSession struct {
	id          string
	leaseID     string
	peerID      string
	gate        *CutoffGate
	proc        PTYProcess
	ptyStream   io.ReadWriteCloser
	mcpBridge   *MCPBridgeServer
	statusLine  *StatusLineServer
	control     *protocol.ControlCodec
	releaseSlot func()
	onExit      func(sessionID string)

	mu         sync.Mutex
	stopped    bool
	stopReason string
	doneCh     chan struct{}
	auth401    string
}

func (s *activeSession) start() {
	s.doneCh = make(chan struct{})
	go s.run()
}

func (s *activeSession) run() {
	defer close(s.doneCh)
	defer func() {
		if s.releaseSlot != nil {
			s.releaseSlot()
		}
		if s.onExit != nil {
			s.onExit(s.id)
		}
	}()

	var copyWG sync.WaitGroup
	copyWG.Add(2)

	// Borrower PTY stdin -> Claude PTY
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(s.proc, s.ptyStream)
	}()

	// Claude PTY stdout -> Borrower PTY stdout (with 401 auth failure scanning)
	go func() {
		defer copyWG.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := s.proc.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				if msg, ok := DetectAuth401(chunk); ok {
					s.mu.Lock()
					if s.auth401 == "" {
						s.auth401 = msg
					}
					s.mu.Unlock()
				}
				if _, wErr := s.ptyStream.Write(chunk); wErr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	exitCode, waitErr := s.proc.Wait()

	// Process has exited: tear down local IPC and streams.
	// Unblock any blocked Read on a Yamux stream before waiting on copyWG.
	if dl, ok := s.ptyStream.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = dl.SetReadDeadline(time.Now())
	}
	_ = s.proc.Close()
	_ = s.ptyStream.Close()
	if s.mcpBridge != nil {
		_ = s.mcpBridge.Close()
	}
	if s.statusLine != nil {
		_ = s.statusLine.Close()
	}
	copyWG.Wait()

	s.mu.Lock()
	reason := s.stopReason
	authMsg := s.auth401
	s.mu.Unlock()

	if authMsg != "" {
		reason = authMsg
	} else if reason == "" && waitErr != nil && !errors.Is(waitErr, io.EOF) {
		reason = waitErr.Error()
	}

	if s.control != nil {
		_ = s.control.WriteMessage(protocol.MsgSessionClose, "", protocol.SessionClose{
			SessionID: s.id,
			ExitCode:  exitCode,
			Reason:    reason,
		})
	}
}

func (s *activeSession) Resize(cols, rows uint16) error {
	if s == nil || s.proc == nil {
		return nil
	}
	return s.proc.Resize(cols, rows)
}

// Stop trips the MCP cutoff gate immediately (preventing further tool execution),
// sends a graceful terminate signal to the PTY process group/job, and escalates to Kill
// if the process does not exit within gracefulShutdownTimeout.
func (s *activeSession) Stop(reason string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		<-s.doneCh
		return
	}
	s.stopped = true
	if reason != "" {
		s.stopReason = reason
	}
	s.mu.Unlock()

	// 1. Immediately trip MCP cutoff gate before tearing down PTY.
	if s.gate != nil {
		s.gate.Trip(reason)
	}

	// 2. Graceful terminate, then wait with deadline before hard kill.
	_ = s.proc.Terminate()
	timer := time.NewTimer(gracefulShutdownTimeout)
	defer timer.Stop()

	select {
	case <-s.doneCh:
		return
	case <-timer.C:
		_ = s.proc.Kill()
		_ = s.proc.Close()
		_ = s.ptyStream.Close()
		<-s.doneCh
	}
}
