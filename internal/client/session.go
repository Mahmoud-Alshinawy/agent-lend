package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/mcp"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	defaultCols = 80
	defaultRows = 24
	// outputDrainTimeout is how long remaining PTY output may keep arriving
	// after the lender reports the session closed, and vice versa.
	outputDrainTimeout = time.Second
)

// SessionOptions configures one borrowed terminal.
type SessionOptions struct {
	LeaseID  string
	PeerName string

	// ProjectDir is the borrower directory Claude works in (required).
	ProjectDir string
	// AllowDirs are extra directories the tools may touch (--allow).
	AllowDirs       []string
	Mode            gate.Mode
	AllowedPrefixes []string
	// Approver shows borrower approval dialogs; nil uses the native one.
	Approver     platform.Approver
	AuditLogPath string
	AppPaths     *config.Paths
	MCP          mcp.Options

	// ExecPrompt runs Claude non-interactively with this prompt; keyboard
	// input is not forwarded.
	ExecPrompt          string
	Model               string
	SystemPromptContext string

	Terminal Terminal
}

// SessionResult describes how a session ended.
type SessionResult struct {
	ExitCode int
	// Reason is the lender's explanation, if any (exit, pause, revoke).
	Reason string
	// Disconnected is true when the borrower typed the "~." chord.
	Disconnected bool
}

// RunSession opens a Claude terminal on an active lease and runs it to
// completion. The borrower's MCP server and security gate exist only for the
// lifetime of this call. Raw mode and the window title are restored on every
// exit path, including a panic in any session goroutine.
func RunSession(ctx context.Context, c *Conn, opts SessionOptions) (SessionResult, error) {
	if opts.Terminal == nil {
		return SessionResult{}, errors.New("session needs a terminal")
	}
	if opts.LeaseID == "" {
		return SessionResult{}, errors.New("session needs a lease id")
	}

	g, err := gate.New(gate.Config{
		ProjectDir:      opts.ProjectDir,
		AllowDirs:       opts.AllowDirs,
		Mode:            opts.Mode,
		AllowedPrefixes: opts.AllowedPrefixes,
		Approver:        opts.Approver,
		AuditLogPath:    opts.AuditLogPath,
		AppPaths:        opts.AppPaths,
	})
	if err != nil {
		return SessionResult{}, fmt.Errorf("security gate: %w", err)
	}
	defer func() { _ = g.Close() }()

	srv, err := mcp.New(g, opts.MCP)
	if err != nil {
		return SessionResult{}, fmt.Errorf("mcp server: %w", err)
	}
	defer func() { _ = srv.Close() }()

	t := opts.Terminal
	cols, rows := t.Size()
	if cols == 0 || rows == 0 {
		cols, rows = defaultCols, defaultRows
	}
	sessionID := newID("sess")
	ackEnv, err := c.call(ctx, protocol.MsgSessionOpen, protocol.SessionOpen{
		LeaseID:             opts.LeaseID,
		SessionID:           sessionID,
		Workdir:             g.ProjectDir(),
		Term:                t.Env("TERM"),
		ColorTerm:           t.Env("COLORTERM"),
		Cols:                cols,
		Rows:                rows,
		SystemPromptContext: opts.SystemPromptContext,
		ExecPrompt:          opts.ExecPrompt,
		Model:               opts.Model,
	})
	if err != nil {
		return SessionResult{}, fmt.Errorf("open session: %w", err)
	}
	ack, err := protocol.DecodePayload[protocol.SessionOpenAck](ackEnv)
	if err != nil {
		return SessionResult{}, err
	}
	if !ack.Accepted {
		return SessionResult{}, fmt.Errorf("lender refused session: %s", ack.Reason)
	}

	ptyStream, err := c.openStream(protocol.StreamPTY, sessionID)
	if err != nil {
		return SessionResult{}, fmt.Errorf("open terminal stream: %w", err)
	}
	defer func() { _ = ptyStream.Close() }()
	mcpStream, err := c.openStream(protocol.StreamMCP, sessionID)
	if err != nil {
		return SessionResult{}, fmt.Errorf("open tool stream: %w", err)
	}
	defer func() { _ = mcpStream.Close() }()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	r := &sessionRun{panics: make(chan any, 4)}

	mcpDone := make(chan struct{})
	r.goSafe(func() {
		defer close(mcpDone)
		_ = srv.Serve(ctx, mcpStream)
	})
	// Closing the stream unblocks Serve; wait for it before srv.Close.
	defer func() {
		_ = mcpStream.Close()
		<-mcpDone
	}()

	interactive := opts.ExecPrompt == "" && t.IsTerminal()
	if interactive {
		restore, err := t.MakeRaw()
		if err != nil {
			return SessionResult{}, fmt.Errorf("raw mode: %w", err)
		}
		defer func() { _ = restore() }()
		_, _ = io.WriteString(t, titlePush+sessionTitle(opts.PeerName, g.ProjectDir()))
		defer func() { _, _ = io.WriteString(t, titlePop) }()
	}

	outDone := make(chan struct{})
	r.goSafe(func() {
		defer close(outDone)
		_, _ = io.Copy(newSanitizingWriter(t), ptyStream)
	})

	disconnect := make(chan struct{})
	if opts.ExecPrompt == "" {
		r.goSafe(func() { pumpInput(t, ptyStream, disconnect) })
	}

	r.goSafe(func() {
		for range t.Resizes(ctx) {
			cw, rw := t.Size()
			if cw == 0 || rw == 0 {
				continue
			}
			_ = c.send(protocol.MsgSessionResize, protocol.SessionResize{SessionID: sessionID, Cols: cw, Rows: rw})
		}
	})

	res, err := r.wait(ctx, c, opts.LeaseID, sessionID, outDone, disconnect)
	if res.Disconnected || errors.Is(err, context.Canceled) {
		_ = c.send(protocol.MsgSessionClose, protocol.SessionClose{SessionID: sessionID, Reason: "borrower disconnected"})
	}
	_ = ptyStream.Close()
	return res, err
}

type sessionRun struct {
	panics chan any
}

// goSafe runs fn on a goroutine; a panic is handed to the session's main
// goroutine so deferred terminal restoration runs before the process dies.
func (r *sessionRun) goSafe(fn func()) {
	go func() {
		defer func() {
			if p := recover(); p != nil {
				select {
				case r.panics <- p:
				default:
				}
			}
		}()
		fn()
	}()
}

func (r *sessionRun) wait(ctx context.Context, c *Conn, leaseID, sessionID string,
	outDone, disconnect <-chan struct{}) (SessionResult, error) {
	var res SessionResult
	events := c.Events()
	for {
		select {
		case p := <-r.panics:
			panic(p)
		case <-disconnect:
			res.Disconnected = true
			return res, nil
		case <-ctx.Done():
			return res, ctx.Err()
		case <-outDone:
			// Output ended; give the lender a moment to report the exit code.
			return r.awaitClose(events, sessionID, res, outputDrainTimeout), nil
		case env, ok := <-events:
			if !ok {
				return res, ErrClosed
			}
			if done := applyEvent(&res, env, leaseID, sessionID); done {
				select {
				case <-outDone:
				case <-time.After(outputDrainTimeout):
				}
				return res, nil
			}
		}
	}
}

func (r *sessionRun) awaitClose(events <-chan protocol.Envelope, sessionID string, res SessionResult, d time.Duration) SessionResult {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case env, ok := <-events:
			if !ok {
				return res
			}
			if applyEvent(&res, env, "", sessionID) {
				return res
			}
		case <-timer.C:
			return res
		}
	}
}

// applyEvent folds a lender notification into res and reports whether it
// ends this session.
func applyEvent(res *SessionResult, env protocol.Envelope, leaseID, sessionID string) bool {
	switch env.Type {
	case protocol.MsgSessionClose:
		msg, err := protocol.DecodePayload[protocol.SessionClose](env)
		if err != nil || msg.SessionID != sessionID {
			return false
		}
		res.ExitCode = msg.ExitCode
		if res.Reason == "" {
			res.Reason = msg.Reason
		}
		return true
	case protocol.MsgLeasePause:
		msg, err := protocol.DecodePayload[protocol.LeasePause](env)
		if err == nil && msg.Paused && (leaseID == "" || msg.LeaseID == leaseID) {
			res.Reason = "lease paused: " + msg.Reason + resumeHint(msg.ResetsAt)
		}
	case protocol.MsgLeaseRevoke:
		msg, err := protocol.DecodePayload[protocol.LeaseRevoke](env)
		if err == nil && (leaseID == "" || msg.LeaseID == leaseID) {
			res.Reason = "lease ended: " + msg.Reason
		}
	}
	return false
}

func resumeHint(at *time.Time) string {
	if at == nil || at.IsZero() {
		return ""
	}
	return " (resumes around " + at.Local().Format("15:04") + ")"
}

// pumpInput forwards keyboard input to the remote PTY until the disconnect
// chord, a read error or a write error.
func pumpInput(in io.Reader, out io.Writer, disconnect chan<- struct{}) {
	f := newChordFilter()
	buf := make([]byte, 4096)
	var fwd []byte
	for {
		n, err := in.Read(buf)
		if n > 0 {
			var quit bool
			fwd, quit = f.Filter(fwd[:0], buf[:n])
			if len(fwd) > 0 {
				if _, werr := out.Write(fwd); werr != nil {
					return
				}
			}
			if quit {
				close(disconnect)
				return
			}
		}
		if err != nil {
			return
		}
	}
}
