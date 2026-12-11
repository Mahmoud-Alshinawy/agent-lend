package lender

import (
	"errors"
	"io"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	gracefulShutdownTimeout = 3 * time.Second
	// outputDrainTimeout bounds how long a finished session keeps forwarding
	// output the process wrote just before exiting (an exec run's final
	// answer). The PTY master never reports EOF on its own, so the drain
	// normally ends once output has been quiet for outputQuietPeriod.
	outputDrainTimeout = 2 * time.Second
	outputQuietPeriod  = 100 * time.Millisecond
)

// activeSession coordinates a single running Claude Code PTY process, its Yamux PTY stream,
// its MCP bridge, and its statusLine telemetry server.
type activeSession struct {
	id          string
	leaseID     string
	peerID      string
	sessionGate *CutoffGate
	proc        PTYProcess
	ptyStream   io.ReadWriteCloser
	mcpBridge   *MCPBridgeServer
	statusLine  *StatusLineServer
	control     *protocol.ControlCodec
	releaseSlot func()
	// exec marks a `claude -p` run whose stdout is stream-json; telemetry
	// receives the rate limits and cost parsed from it.
	exec      bool
	telemetry func(StatusLinePayload)
	onExit    func(sessionID string)

	mu         sync.Mutex
	stopped    bool
	stopReason string
	doneCh     chan struct{}
	auth401    string
}

func (s *activeSession) start() {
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

	// Borrower PTY stdin -> Claude PTY.
	// If the borrower disconnects or closes the PTY stream, tear down the session
	// so the Claude process does not remain orphaned holding a concurrency slot.
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(s.proc, s.ptyStream)
		s.triggerStop("borrower PTY stream closed")
	}()

	// Claude PTY stdout -> Borrower PTY stdout (with 401 auth failure scanning)
	outputDone := make(chan struct{})
	out := &outputTracker{r: s.proc}
	go func() {
		defer copyWG.Done()
		defer close(outputDone)
		if s.exec {
			pumpExecStream(out, s.ptyStream, execStreamHandlers{
				telemetry: s.telemetry,
				auth401:   s.recordAuth401,
			})
			return
		}
		buf := make([]byte, 32*1024)
		for {
			n, err := out.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				if msg, ok := DetectAuth401(chunk); ok {
					s.recordAuth401(msg)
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

	out.waitDrained(outputDone)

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

// outputTracker wraps the process output so teardown can tell when the
// forwarding goroutine has handled everything the process wrote: it is idle
// while blocked in Read with nothing new for outputQuietPeriod.
type outputTracker struct {
	r io.Reader

	mu      sync.Mutex
	reading bool
	last    time.Time
}

func (o *outputTracker) Read(p []byte) (int, error) {
	o.mu.Lock()
	o.reading = true
	o.mu.Unlock()
	n, err := o.r.Read(p)
	o.mu.Lock()
	o.reading = false
	if n > 0 {
		o.last = time.Now()
	}
	o.mu.Unlock()
	return n, err
}

func (o *outputTracker) idle(now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.reading && now.Sub(o.last) >= outputQuietPeriod
}

// waitDrained returns once done is closed, the output has gone idle, or
// outputDrainTimeout passes.
func (o *outputTracker) waitDrained(done <-chan struct{}) {
	deadline := time.NewTimer(outputDrainTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(outputQuietPeriod / 4)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-deadline.C:
			return
		case now := <-tick.C:
			if o.idle(now) {
				return
			}
		}
	}
}

func (s *activeSession) recordAuth401(msg string) {
	s.mu.Lock()
	if s.auth401 == "" {
		s.auth401 = msg
	}
	s.mu.Unlock()
}

func (s *activeSession) Resize(cols, rows uint16) error {
	if s == nil || s.proc == nil {
		return nil
	}
	return s.proc.Resize(cols, rows)
}

// triggerStop initiates Stop asynchronously if the session has not already been stopped.
func (s *activeSession) triggerStop(reason string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	already := s.stopped
	s.mu.Unlock()
	if !already {
		go s.Stop(reason)
	}
}

// Stop trips only this session's MCP cutoff gate immediately (without affecting sibling
// terminals on the same lease), sends a graceful terminate signal to the PTY process
// group/job, and escalates to Kill if the process does not exit within gracefulShutdownTimeout.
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

	// 1. Immediately trip this session's MCP cutoff gate before tearing down PTY.
	if s.sessionGate != nil {
		s.sessionGate.Trip(reason)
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
