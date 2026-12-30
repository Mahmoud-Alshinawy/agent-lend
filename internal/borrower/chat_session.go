package borrower

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/mcp"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// continuePrompt resumes an --exec run that a 5-hour pause interrupted.
const continuePrompt = "Continue where you left off."

// ErrOutdatedLender means the lender still runs a release that only offers
// Claude's terminal UI, which agent-lend no longer uses.
var ErrOutdatedLender = errors.New("the lender runs an older agent-lend without chat sessions; ask the lender to update agent-lend")

// SessionOptions configures one borrowed chat session.
type SessionOptions struct {
	LeaseID  string
	PeerName string
	// SessionID re-attaches to an earlier session's conversation; empty
	// starts a new session.
	SessionID string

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

	// ExecPrompt runs a single turn with this prompt instead of a chat.
	ExecPrompt          string
	Model               string
	SystemPromptContext string

	Terminal Terminal
	// OnSession is called with the session ID once the lender accepts it.
	OnSession func(sessionID string)
	// Now overrides the clock (tests).
	Now func() time.Time
}

// SessionResult describes how a session ended.
type SessionResult struct {
	ExitCode int
	// Reason is the lender's explanation when it ended the session.
	Reason string
	// Disconnected is true when the borrower left (/exit, Ctrl+C twice,
	// Ctrl+D or end of input); the lease and conversation stay.
	Disconnected bool
	// Handoff is the saved handoff file relative to the project, if any.
	Handoff string
	// Resumed reports that an earlier conversation continued.
	Resumed bool
}

// RunSession opens a chat on an active lease and runs it until the borrower
// leaves or the lender ends it. The borrower's MCP server and security gate
// exist only for the lifetime of this call. Raw mode and the window title
// are restored on every exit path, including a panic.
func RunSession(ctx context.Context, c *Conn, opts SessionOptions) (SessionResult, error) {
	if opts.Terminal == nil {
		return SessionResult{}, errors.New("session needs a terminal")
	}
	if opts.LeaseID == "" {
		return SessionResult{}, errors.New("session needs a lease id")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if len(opts.ExecPrompt) > protocol.MaxPromptBytes {
		return SessionResult{}, fmt.Errorf("prompt is too long (%d KB); the limit is %d KB", len(opts.ExecPrompt)/1024, protocol.MaxPromptBytes/1024)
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

	sessionID := opts.SessionID
	if sessionID == "" {
		sessionID = newID("sess")
	}
	ackEnv, err := c.call(ctx, protocol.MsgSessionOpen, protocol.SessionOpen{
		LeaseID:             opts.LeaseID,
		SessionID:           sessionID,
		Workdir:             g.ProjectDir(),
		SystemPromptContext: opts.SystemPromptContext,
		Model:               opts.Model,
		Chat:                true,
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
	if !ack.Chat {
		_ = c.send(protocol.MsgSessionClose, protocol.SessionClose{SessionID: sessionID, Reason: "borrower needs chat sessions"})
		return SessionResult{}, ErrOutdatedLender
	}
	if opts.OnSession != nil {
		opts.OnSession(sessionID)
	}

	stream, err := c.openStream(protocol.StreamChat, sessionID)
	if err != nil {
		return SessionResult{}, fmt.Errorf("open chat stream: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch := newChat(ctx, c, stream, opts.LeaseID, sessionID, srv)
	ch.model = strings.TrimSpace(opts.Model)
	defer ch.close()

	s := &session{
		ch:    ch,
		g:     g,
		opts:  opts,
		t:     opts.Terminal,
		ack:   ack,
		res:   SessionResult{Resumed: ack.Resumed},
		panic: make(chan any, 4),
	}
	if ack.ExpiresAt != nil {
		t := *ack.ExpiresAt
		s.usage = &protocol.TurnEvent{Kind: protocol.TurnUsage, ExpiresAt: &t}
	}
	if ack.Paused != nil {
		ev := protocol.TurnEvent{Kind: protocol.TurnPaused, Text: ack.Paused.Reason, ResetsAt: ack.Paused.ResetsAt}
		s.paused = &ev
	}

	switch {
	case opts.ExecPrompt != "":
		err = s.runExec(ctx)
	case opts.Terminal.IsTerminal():
		err = s.runREPL(ctx)
	default:
		err = s.runLines(ctx)
	}
	return s.res, err
}

// chat is the borrower side of one session's chat stream.
type chat struct {
	ctx       context.Context
	c         *Conn
	stream    io.ReadWriteCloser
	codec     *protocol.ControlCodec
	leaseID   string
	sessionID string
	srv       *mcp.Server
	events    chan protocol.Envelope

	mu           sync.Mutex
	seq          int
	newConv      bool
	model        string
	modelPending string
	mcpStream    io.Closer
	mcpDone      chan struct{}
}

func newChat(ctx context.Context, c *Conn, stream io.ReadWriteCloser, leaseID, sessionID string, srv *mcp.Server) *chat {
	ch := &chat{
		ctx:       ctx,
		c:         c,
		stream:    stream,
		codec:     protocol.NewControlCodec(stream),
		leaseID:   leaseID,
		sessionID: sessionID,
		srv:       srv,
		events:    make(chan protocol.Envelope, 64),
	}
	go func() {
		defer close(ch.events)
		for {
			env, err := ch.codec.ReadEnvelope()
			if err != nil {
				return
			}
			select {
			case ch.events <- env:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

// startTurn sends a prompt and opens the turn's tool stream, served by the
// borrower's MCP server until the turn ends.
func (ch *chat) currentModel() string {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.model
}

func (ch *chat) setModel(model string) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	model = strings.TrimSpace(model)
	if model == "" || strings.EqualFold(model, "default") {
		ch.model = ""
		ch.modelPending = "default"
		return
	}
	ch.model = model
	ch.modelPending = model
}

func (ch *chat) startTurn(prompt string) (string, error) {
	ch.finishTurn()
	ch.mu.Lock()
	ch.seq++
	turnID := fmt.Sprintf("turn-%d-%s", ch.seq, newID("t")[2:10])
	newConv := ch.newConv
	ch.newConv = false
	model := ch.modelPending
	ch.modelPending = ""
	ch.mu.Unlock()

	err := ch.codec.WriteMessage(protocol.MsgTurnRequest, "", protocol.TurnRequest{
		SessionID:       ch.sessionID,
		TurnID:          turnID,
		Prompt:          prompt,
		NewConversation: newConv,
		Model:           model,
	})
	if err != nil {
		return "", err
	}
	st, err := ch.c.openStream(protocol.StreamMCP, ch.sessionID+"/"+turnID)
	if err != nil {
		return "", err
	}
	done := make(chan struct{})
	ch.mu.Lock()
	ch.mcpStream, ch.mcpDone = st, done
	ch.mu.Unlock()
	go func() {
		defer close(done)
		_ = ch.srv.Serve(ch.ctx, st)
	}()
	return turnID, nil
}

// finishTurn closes the last turn's tool stream.
func (ch *chat) finishTurn() {
	ch.mu.Lock()
	st, done := ch.mcpStream, ch.mcpDone
	ch.mcpStream, ch.mcpDone = nil, nil
	ch.mu.Unlock()
	if st != nil {
		_ = st.Close()
		<-done
	}
}

func (ch *chat) interrupt(turnID string) {
	_ = ch.codec.WriteMessage(protocol.MsgTurnInterrupt, "", protocol.TurnInterrupt{SessionID: ch.sessionID, TurnID: turnID})
}

func (ch *chat) startNewConversation() {
	ch.mu.Lock()
	ch.newConv = true
	ch.mu.Unlock()
}

// close leaves the session; the lender keeps the conversation.
func (ch *chat) close() {
	_ = ch.codec.WriteMessage(protocol.MsgSessionClose, "", protocol.SessionClose{SessionID: ch.sessionID, Reason: "borrower disconnected"})
	_ = ch.stream.Close()
	ch.finishTurn()
}

// session holds what every front end (REPL, line mode, --exec) shares.
type session struct {
	ch    *chat
	g     *gate.Gate
	opts  SessionOptions
	t     Terminal
	ack   protocol.SessionOpenAck
	res   SessionResult
	panic chan any
	usage *protocol.TurnEvent

	r      *renderer
	paused *protocol.TurnEvent
	turnID string
	// turnFailed records that the last turn ended with an error.
	turnFailed bool
}

// goSafe runs fn on a goroutine; a panic is handed to the session's main
// goroutine so deferred terminal restoration runs before the process dies.
func (s *session) goSafe(fn func()) {
	go func() {
		defer func() {
			if p := recover(); p != nil {
				select {
				case s.panic <- p:
				default:
				}
			}
		}()
		fn()
	}()
}

// handleHandoff saves the lender's handoff and reports where.
func (s *session) handleHandoff(env protocol.Envelope) {
	h, err := protocol.DecodePayload[protocol.SessionHandoff](env)
	if err != nil {
		return
	}
	out, err := saveHandoff(s.g, h, s.opts.Now())
	r := s.r
	r.endLine()
	if err != nil {
		r.errorLine("Could not save the session handoff: " + err.Error())
		return
	}
	s.res.Handoff = out.RelPath
	if s.res.Reason == "" {
		s.res.Reason = PlainText(h.Reason)
	}
	r.line(fmt.Sprintf("Session ended: %s. A summary of this session was saved to %s", oneLine(h.Reason), out.RelPath))
	for _, n := range out.Notes {
		r.line(n)
	}
}

// pauseLine renders the pause notice with a countdown to resets_at.
func pauseLine(ev *protocol.TurnEvent, now time.Time) string {
	reason := strings.TrimSpace(stripControls(ev.Text))
	if reason == "" {
		reason = "the 5-hour quota is used up"
	}
	msg := "⏸ Paused: " + reason + "."
	if ev.ResetsAt != nil && !ev.ResetsAt.IsZero() {
		msg += " Resumes at " + ev.ResetsAt.Local().Format("15:04") + " (" + countdown(ev.ResetsAt.Sub(now)) + ")."
	} else {
		msg += " It resumes when the 5-hour window resets."
	}
	return msg
}

func countdown(d time.Duration) string {
	if d <= 0 {
		return "any moment now"
	}
	if d < time.Minute {
		return fmt.Sprintf("in %ds", int(d.Seconds()+0.5))
	}
	d = d.Round(time.Minute)
	h, m := int(d.Hours()), int(d.Minutes())%60
	if h == 0 {
		return fmt.Sprintf("in %dm", m)
	}
	return fmt.Sprintf("in %dh %dm", h, m)
}

// renderer writes turn output: model text through the sanitizer, tool calls
// as one line each, errors in red.
type renderer struct {
	w     io.Writer
	san   Sanitizer
	crlf  bool
	color bool
	bol   bool // the cursor is at the start of a line
}

func newRenderer(w io.Writer, crlf, color bool) *renderer {
	return &renderer{w: w, crlf: crlf, color: color, bol: true}
}

func (r *renderer) raw(s string) {
	if s == "" {
		return
	}
	_, _ = io.WriteString(r.w, s)
}

// text writes untrusted model output.
func (r *renderer) text(s string) {
	clean := string(r.san.Filter(nil, []byte(s)))
	if clean == "" {
		return
	}
	if r.crlf {
		clean = toCRLF(clean)
	}
	r.raw(clean)
	r.bol = clean[len(clean)-1] == '\n'
}

func (r *renderer) nl() string {
	if r.crlf {
		return "\r\n"
	}
	return "\n"
}

func (r *renderer) endLine() {
	if !r.bol {
		r.raw(r.nl())
		r.bol = true
	}
}

func (r *renderer) styled(code, s string) {
	r.endLine()
	s = stripControls(s)
	if r.color {
		s = "\x1b[" + code + "m" + s + "\x1b[0m"
	}
	r.raw(s + r.nl())
	r.bol = true
}

func (r *renderer) line(s string)      { r.styled("0", s) }
func (r *renderer) dim(s string)       { r.styled("2", s) }
func (r *renderer) errorLine(s string) { r.styled("31", s) }
func (r *renderer) notice(s string)    { r.styled("33", s) }
func (r *renderer) good(s string)      { r.styled("32", s) }

func toCRLF(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' && (i == 0 || s[i-1] != '\r') {
			b = append(b, '\r')
		}
		b = append(b, s[i])
	}
	return string(b)
}

// renderTurnEvent shows one event of the running turn. It reports whether
// the turn ended.
func (s *session) renderTurnEvent(ev protocol.TurnEvent) (ended bool) {
	r := s.r
	switch ev.Kind {
	case protocol.TurnTextDelta:
		r.text(ev.Text)
	case protocol.TurnToolCall:
		r.dim("→ " + ev.Text)
	case protocol.TurnToolResult:
		if ev.IsError {
			r.errorLine("  ✗ " + ev.Text)
		}
	case protocol.TurnUsage:
		s.usage = mergeUsage(s.usage, ev)
		return false
	case protocol.TurnError:
		r.errorLine(ev.Text)
		s.turnFailed = true
	case protocol.TurnEnd:
		if ev.TurnID != s.turnID {
			return false
		}
		r.endLine()
		if ev.Interrupted && s.paused == nil {
			r.dim("(interrupted)")
		}
		if ev.IsError {
			s.turnFailed = true
		}
		s.turnID = ""
		s.ch.finishTurn()
		return true
	}
	return false
}

// sessionClosed records why the lender closed the session.
func (s *session) sessionClosed(env protocol.Envelope) {
	msg, err := protocol.DecodePayload[protocol.SessionClose](env)
	if err != nil {
		return
	}
	if s.res.Reason == "" {
		s.res.Reason = PlainText(msg.Reason)
	}
	if msg.ExitCode != 0 {
		s.res.ExitCode = msg.ExitCode
	}
}

// runExec runs one prompt to completion. A pause waits for the window to
// reset and then continues the turn.
func (s *session) runExec(ctx context.Context) error {
	s.r = newRenderer(newSanitizingWriter(s.t), false, false)
	prompt := s.opts.ExecPrompt
	progressed := false
	waiting := s.paused != nil
	if waiting {
		s.r.notice(pauseLine(s.paused, s.opts.Now()))
	} else {
		id, err := s.ch.startTurn(prompt)
		if err != nil {
			return err
		}
		s.turnID = id
	}
	for {
		select {
		case <-ctx.Done():
			if s.turnID != "" {
				s.ch.interrupt(s.turnID)
			}
			s.res.Disconnected = true
			return ctx.Err()
		case env, ok := <-s.ch.events:
			if !ok {
				return errors.New("lost the connection to the lender")
			}
			switch env.Type {
			case protocol.MsgSessionHandoff:
				s.handleHandoff(env)
			case protocol.MsgSessionClose:
				s.sessionClosed(env)
				if s.res.ExitCode == 0 {
					s.res.ExitCode = 1
				}
				return nil
			case protocol.MsgTurnEvent:
				ev, err := protocol.DecodePayload[protocol.TurnEvent](env)
				if err != nil {
					continue
				}
				switch ev.Kind {
				case protocol.TurnPaused:
					e := ev
					s.paused = &e
					waiting = true
					s.r.notice(pauseLine(s.paused, s.opts.Now()))
					if ev.TurnID != "" && ev.TurnID == s.turnID {
						// The lender refused the turn; it never ran.
						continue
					}
				case protocol.TurnResumed:
					s.paused = nil
					s.r.good("▶ Resumed")
					if waiting && s.turnID == "" {
						waiting = false
						next := continuePrompt
						if !progressed {
							next = prompt
						}
						id, err := s.ch.startTurn(next)
						if err != nil {
							return err
						}
						s.turnID = id
						s.turnFailed = false
					}
				case protocol.TurnTextDelta, protocol.TurnToolCall:
					progressed = true
					s.renderTurnEvent(ev)
				default:
					if s.renderTurnEvent(ev) {
						if waiting {
							if s.paused == nil {
								// TurnResumed already arrived while we were waiting for TurnEnd.
								waiting = false
								next := continuePrompt
								if !progressed {
									next = prompt
								}
								id, err := s.ch.startTurn(next)
								if err != nil {
									return err
								}
								s.turnID = id
								s.turnFailed = false
							}
							continue
						}
						if s.turnFailed {
							s.res.ExitCode = 1
						}
						return nil
					}
				}
			}
		}
	}
}

// runLines is the chat for piped input: one line per message, with a
// trailing backslash continuing the message on the next line.
func (s *session) runLines(ctx context.Context) error {
	s.r = newRenderer(newSanitizingWriter(s.t), false, false)
	lines := make(chan string)
	s.goSafe(func() {
		defer close(lines)
		readLines(s.t, func(l string) bool {
			select {
			case lines <- l:
				return true
			case <-ctx.Done():
				return false
			}
		})
	})
	var pending []string
	for {
		var lineCh <-chan string
		if s.turnID == "" {
			lineCh = lines
		}
		select {
		case p := <-s.panic:
			panic(p)
		case <-ctx.Done():
			return ctx.Err()
		case l, ok := <-lineCh:
			if !ok {
				s.res.Disconnected = true
				return nil
			}
			if len(l) > 0 && l[len(l)-1] == '\\' {
				pending = append(pending, l[:len(l)-1])
				continue
			}
			text := joinLines(append(pending, l))
			pending = nil
			if quit := s.submit(ctx, text); quit {
				s.res.Disconnected = true
				return nil
			}
		case env, ok := <-s.ch.events:
			if !ok {
				return errors.New("lost the connection to the lender")
			}
			if done := s.handleChatEnvelope(env); done {
				return nil
			}
		}
	}
}

// handleChatEnvelope applies a lender message; it reports whether the
// session is over.
func (s *session) handleChatEnvelope(env protocol.Envelope) bool {
	switch env.Type {
	case protocol.MsgSessionHandoff:
		s.handleHandoff(env)
	case protocol.MsgSessionClose:
		s.sessionClosed(env)
		return true
	case protocol.MsgTurnEvent:
		ev, err := protocol.DecodePayload[protocol.TurnEvent](env)
		if err != nil {
			return false
		}
		switch ev.Kind {
		case protocol.TurnPaused:
			e := ev
			s.paused = &e
			s.r.notice(pauseLine(s.paused, s.opts.Now()))
		case protocol.TurnResumed:
			s.paused = nil
			s.r.good("▶ Resumed")
		default:
			s.renderTurnEvent(ev)
		}
	}
	return false
}

func joinLines(ls []string) string {
	out := ""
	for i, l := range ls {
		if i > 0 {
			out += "\n"
		}
		out += l
	}
	return out
}

// readLines calls fn with each input line (without its line ending) until
// EOF or fn returns false.
func readLines(r io.Reader, fn func(string) bool) {
	buf := make([]byte, 4096)
	var line []byte
	for {
		n, err := r.Read(buf)
		for _, b := range buf[:n] {
			if b == '\n' {
				l := string(line)
				if len(l) > 0 && l[len(l)-1] == '\r' {
					l = l[:len(l)-1]
				}
				line = line[:0]
				if !fn(l) {
					return
				}
				continue
			}
			if len(line) < protocol.MaxPromptBytes+1 {
				line = append(line, b)
			}
		}
		if err != nil {
			if len(line) > 0 {
				fn(string(line))
			}
			return
		}
	}
}
