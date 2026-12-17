package lender

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	// chatAttachTimeout bounds the wait for the chat stream after an open.
	chatAttachTimeout = 30 * time.Second
	// turnMCPTimeout bounds the wait for a turn's MCP stream.
	turnMCPTimeout = 10 * time.Second
	// maxStderrBytes keeps the tail of a turn's stderr for error reports.
	maxStderrBytes = 16 * 1024
)

// interruptGrace is how long an interrupted turn may take to stop before
// its process tree is killed (a variable so tests can shorten it).
var interruptGrace = 5 * time.Second

// chatSession is one borrower conversation on a lease. Each turn runs its
// own headless Claude process; the conversation continues with --resume.
type chatSession struct {
	d           *Daemon
	pc          *peerConn
	id          string
	leaseID     string
	peerID      string
	open        protocol.SessionOpen
	ws          *LeaseWorkspace
	gate        *CutoffGate // trips when the session closes
	releaseSlot func()

	attached chan struct{}
	done     chan struct{}

	mu            sync.Mutex
	codec         *protocol.ControlCodec
	stream        io.ReadWriteCloser
	claudeID      string
	resumable     bool // claudeID names a conversation that exists
	model         string
	turnSeq       int64
	turn          *chatTurn
	paused        *protocol.TurnEvent
	closing       bool
	relay         transcriptLog
	mcp           map[string]chan io.ReadWriteCloser
	authNoted     bool
	adapter       adapters.Adapter
	adapterModel  string
	adapterInstID string
	adapterSpec   *adapters.LaunchSpec
	adapterParser adapters.ExecStreamParser
	adapterSecret string
	agyHook       *AgyHookServer
	stopTelemetry func()

	closeOnce sync.Once
	turnWG    sync.WaitGroup
}

type chatTurn struct {
	id          string
	seq         int64
	done        chan struct{}
	doneOnce    sync.Once
	mu          sync.Mutex
	proc        Process
	interrupted bool
	stdinMu     sync.Mutex
}

func newChatSession(d *Daemon, pc *peerConn, open protocol.SessionOpen, lease LeaseRecord, ws *LeaseWorkspace, releaseSlot func()) *chatSession {
	return &chatSession{
		d:           d,
		pc:          pc,
		id:          open.SessionID,
		leaseID:     lease.ID,
		peerID:      lease.PeerID,
		open:        open,
		model:       nonEmpty(strings.TrimSpace(open.Model), lease.Model),
		ws:          ws,
		gate:        NewCutoffGate(),
		releaseSlot: releaseSlot,
		attached:    make(chan struct{}),
		done:        make(chan struct{}),
		mcp:         make(map[string]chan io.ReadWriteCloser),
	}
}

// restoreConversation picks up the session's earlier conversation. It
// returns why the conversation was lost, or "".
func (s *chatSession) restoreConversation() (resumed bool, lost string) {
	c, ok := s.d.conversations.Get(s.leaseID, s.id)
	if !ok {
		return false, ""
	}
	if _, exists := transcriptPath(s.ws.Dir.Path, c.ClaudeSessionID); !exists {
		_ = s.d.conversations.Delete(s.leaseID, s.id)
		return false, "the lender lost this session's conversation (its workspace was wiped); starting a new conversation"
	}
	s.mu.Lock()
	s.claudeID = c.ClaudeSessionID
	s.resumable = true
	s.mu.Unlock()
	return true, ""
}

// awaitAttach closes the session when the chat stream never arrives.
func (s *chatSession) awaitAttach() {
	t := time.NewTimer(chatAttachTimeout)
	defer t.Stop()
	select {
	case <-s.attached:
	case <-s.done:
	case <-t.C:
		s.closeSession("chat stream was not opened", false, false)
	}
}

// attach binds the chat stream and starts reading turns from it.
func (s *chatSession) attach(stream io.ReadWriteCloser) bool {
	s.mu.Lock()
	if s.closing || s.codec != nil {
		s.mu.Unlock()
		return false
	}
	s.stream = stream
	s.codec = protocol.NewControlCodec(stream)
	s.mu.Unlock()
	close(s.attached)

	if rec, ok := s.d.quota.GetLease(s.leaseID); ok {
		if rec.State == protocol.LeasePaused {
			s.setPaused(pauseEvent(s.id, rec.PauseCause, timeOrNil(rec.FiveHourResetsAt)))
		}
		s.send(s.leaseUsageEvent(""))
	}
	s.d.wg.Add(1)
	go func() {
		defer s.d.wg.Done()
		s.readLoop()
	}()
	return true
}

func (s *chatSession) readLoop() {
	for {
		env, err := s.codec.ReadEnvelope()
		if err != nil {
			s.closeSession("borrower disconnected", false, false)
			return
		}
		switch env.Type {
		case protocol.MsgTurnRequest:
			req, err := protocol.DecodePayload[protocol.TurnRequest](env)
			if err != nil {
				continue
			}
			s.startTurn(req)
		case protocol.MsgTurnInterrupt:
			s.interruptTurn()
		case protocol.MsgSessionClose:
			s.closeSession("closed by borrower", false, false)
			return
		}
	}
}

func (s *chatSession) send(ev protocol.TurnEvent) {
	s.mu.Lock()
	codec := s.codec
	s.mu.Unlock()
	if codec == nil {
		return
	}
	ev.SessionID = s.id
	_ = codec.WriteMessage(protocol.MsgTurnEvent, "", ev)
}

// rejectTurn answers a turn that cannot run; every turn ends with turn_end.
func (s *chatSession) rejectTurn(turnID, msg string) {
	s.send(protocol.TurnEvent{TurnID: turnID, Kind: protocol.TurnError, Text: msg, IsError: true})
	s.send(protocol.TurnEvent{TurnID: turnID, Kind: protocol.TurnEnd, IsError: true})
}

func isValidTurnID(id string) bool {
	if len(id) == 0 || len(id) > 128 || strings.Contains(id, "..") {
		return false
	}
	for i, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false
		}
	}
	return true
}

func (s *chatSession) startTurn(req protocol.TurnRequest) {
	if req.TurnID == "" {
		return
	}
	if !isValidTurnID(req.TurnID) {
		s.rejectTurn(req.TurnID, "invalid turn_id")
		return
	}
	if len(req.Prompt) > protocol.MaxPromptBytes {
		s.rejectTurn(req.TurnID, fmt.Sprintf("message is too long (%d KB); the limit is %d KB", len(req.Prompt)/1024, protocol.MaxPromptBytes/1024))
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		s.rejectTurn(req.TurnID, "message is empty")
		return
	}
	rec, ok := s.d.quota.GetLease(s.leaseID)
	if !ok || rec.IsTerminal() {
		s.rejectTurn(req.TurnID, "the lease has ended")
		return
	}
	s.mu.Lock()
	switch {
	case s.closing:
		s.mu.Unlock()
		return
	case s.turn != nil:
		s.mu.Unlock()
		s.rejectTurn(req.TurnID, "a turn is already running")
		return
	case s.paused != nil || rec.State == protocol.LeasePaused:
		ev := s.paused
		s.mu.Unlock()
		if ev == nil {
			pe := pauseEvent(s.id, rec.PauseCause, timeOrNil(rec.FiveHourResetsAt))
			ev = &pe
		}
		paused := *ev
		paused.TurnID = req.TurnID
		s.send(paused)
		s.send(protocol.TurnEvent{TurnID: req.TurnID, Kind: protocol.TurnEnd, IsError: true})
		return
	}
	s.turnSeq++
	t := &chatTurn{id: req.TurnID, seq: s.turnSeq, done: make(chan struct{})}
	s.turn = t
	s.turnWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.turnWG.Done()
		defer s.clearTurn(t)
		s.runTurn(t, req)
	}()
}

// clearTurn releases the active-turn slot and closes t.done. Calling it before
// sending TurnEnd guarantees that a client reacting immediately to TurnEnd can
// start the next turn without racing against turn teardown.
func (s *chatSession) clearTurn(t *chatTurn) {
	t.doneOnce.Do(func() {
		s.mu.Lock()
		if s.turn == t {
			s.turn = nil
		}
		delete(s.mcp, t.id)
		s.mu.Unlock()
		close(t.done)
	})
}

// mcpSlot returns the channel that hands a turn its MCP stream.
func (s *chatSession) mcpSlot(turnID string) chan io.ReadWriteCloser {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.mcp[turnID]
	if !ok {
		ch = make(chan io.ReadWriteCloser, 1)
		s.mcp[turnID] = ch
	}
	return ch
}

// deliverMCP hands a turn its MCP stream. It refuses streams for invalid
// turn IDs, closed sessions, or when too many unclaimed slots are pending.
func (s *chatSession) deliverMCP(turnID string, stream io.ReadWriteCloser) bool {
	if !isValidTurnID(turnID) {
		return false
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return false
	}
	ch, ok := s.mcp[turnID]
	if !ok {
		if len(s.mcp) >= 4 {
			s.mu.Unlock()
			return false
		}
		ch = make(chan io.ReadWriteCloser, 1)
		s.mcp[turnID] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- stream:
		return true
	default:
		return false
	}
}

func (s *chatSession) runTurn(t *chatTurn, req protocol.TurnRequest) {
	if s.adapter != nil {
		s.runAdapterTurn(t, req)
		return
	}
	interrupted := false
	failed := ""
	defer func() {
		s.clearTurn(t)
		if failed != "" {
			s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnError, Text: failed, IsError: true})
		}
		s.send(s.leaseUsageEvent(t.id))
		s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnEnd, Interrupted: interrupted, IsError: failed != ""})
	}()

	model, err := s.applyTurnModel(req.Model)
	if err != nil {
		failed = err.Error()
		return
	}
	if req.NewConversation {
		s.mu.Lock()
		s.claudeID, s.resumable = "", false
		s.relay = transcriptLog{}
		s.mu.Unlock()
		_ = s.d.conversations.Delete(s.leaseID, s.id)
	}
	s.mu.Lock()
	if s.claudeID == "" {
		s.claudeID = newUUID()
	}
	claudeID, resume := s.claudeID, s.resumable
	s.mu.Unlock()

	var mcpStream io.ReadWriteCloser
	timer := time.NewTimer(turnMCPTimeout)
	select {
	case mcpStream = <-s.mcpSlot(t.id):
		timer.Stop()
	case <-timer.C:
		failed = "the tool channel for this turn did not open"
		return
	case <-s.gate.Done():
		timer.Stop()
		return
	}

	secret, err := generateIPCSecret()
	if err != nil {
		_ = mcpStream.Close()
		failed = "internal error: " + err.Error()
		return
	}
	bridge, err := StartMCPBridgeServer(s.ws.Dir.Path, s.id+"-"+t.id, secret, mcpStream, s.d.getOrCreateLeaseGate(s.leaseID), s.gate)
	if err != nil {
		_ = mcpStream.Close()
		failed = "internal error: " + err.Error()
		return
	}
	defer func() { _ = bridge.Close() }()

	proc, err := s.d.launcher.StartTurn(context.Background(), TurnLaunch{
		Workspace:           s.ws,
		SessionID:           s.id,
		Workdir:             s.open.Workdir,
		SystemPromptContext: s.open.SystemPromptContext,
		Model:               model,
		ClaudeSessionID:     claudeID,
		Resume:              resume,
		MCPBridgeAddr:       bridge.Addr(),
		IPCSecret:           secret,
	})
	if err != nil {
		failed = "could not start Claude on the lender: " + err.Error()
		return
	}
	t.mu.Lock()
	t.proc = proc
	pending := t.interrupted
	t.mu.Unlock()
	if pending {
		_ = proc.Kill()
	}

	s.mu.Lock()
	s.relay.add("user", req.Prompt)
	s.mu.Unlock()
	t.stdinMu.Lock()
	werr := writeUserMessage(proc.Stdin(), neutralizePrompt(req.Prompt))
	t.stdinMu.Unlock()
	if werr != nil {
		_ = proc.Kill()
	}

	stderr := &tailBuffer{max: maxStderrBytes}
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(stderr, proc.Stderr())
	}()

	var result *streamResult
	auth := ""
	// Key cost tracking with a server-side monotonic turn sequence so a borrower
	// cannot reset or skip cost attribution by reusing TurnID.
	costKey := fmt.Sprintf("%s#%d", s.id, t.seq)
	parseStreamJSON(proc.Stdout(), streamHandlers{
		init: func(id string) {
			s.mu.Lock()
			if id != "" && id != s.claudeID {
				s.claudeID = id
			}
			s.resumable = true
			cid := s.claudeID
			s.mu.Unlock()
			_ = s.d.conversations.Put(conversation{LeaseID: s.leaseID, SessionID: s.id, ClaudeSessionID: cid})
		},
		textDelta: func(text string) {
			s.mu.Lock()
			s.relay.add("assistant", text)
			s.mu.Unlock()
			s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnTextDelta, Text: text})
		},
		assistantText: func(text string) {
			s.mu.Lock()
			s.relay.add("assistant", text)
			s.mu.Unlock()
			s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnTextDelta, Text: text})
		},
		toolCall: func(name string, input json.RawMessage) {
			summary := toolSummary(name, input)
			s.mu.Lock()
			s.relay.add("tool", summary)
			s.mu.Unlock()
			s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnToolCall, Tool: strings.TrimPrefix(name, "mcp__remote__"), Text: summary})
		},
		toolError: func(text string) {
			s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnToolResult, Text: text, IsError: true})
		},
		telemetry: func(p StatusLinePayload) {
			_, _ = s.d.quota.IngestStatusLine(s.leaseID, costKey, p)
			s.send(s.claudeUsageEvent(t.id, p))
		},
		result: func(r streamResult) {
			rr := r
			result = &rr
			t.stdinMu.Lock()
			_ = proc.Stdin().Close()
			t.stdinMu.Unlock()
		},
		auth401: func(msg string) { auth = msg },
	})
	<-stderrDone
	_, _ = proc.Wait()

	if auth == "" {
		if msg, ok := DetectAuth401(stderr.Bytes()); ok {
			auth = msg
		}
	}
	t.mu.Lock()
	interrupted = t.interrupted
	t.mu.Unlock()
	if auth == "" && !interrupted && result != nil {
		_, _ = s.d.quota.RecordTurn(s.leaseID)
	}
	switch {
	case auth != "":
		if !resume {
			if _, exists := transcriptPath(s.ws.Dir.Path, claudeID); !exists {
				s.mu.Lock()
				s.resumable = false
				s.mu.Unlock()
			}
		}
		s.noteAuthFailure(auth)
		failed = "the lender's Claude login has expired or was rejected; the lender has been told to sign in again"
	case interrupted:
	case result == nil:
		failed = "Claude stopped without finishing the turn"
		if line := lastLine(stderr.String()); line != "" {
			failed += ": " + truncateRunes(line, 200)
		}
	case result.Subtype == "error_during_execution":
		interrupted = true
	case result.IsError:
		failed = firstLine(result.Text, 300)
		if failed == "" {
			failed = "the turn failed (" + result.Subtype + ")"
		}
	}
}

func (s *chatSession) noteAuthFailure(msg string) {
	s.mu.Lock()
	first := !s.authNoted
	s.authNoted = true
	s.mu.Unlock()
	if first {
		s.d.logf("lease %s session %s: Claude authentication failed: %s", s.leaseID, s.id, msg)
	}
}

// interruptTurn asks the running turn to stop and kills its process tree
// if it has not stopped after interruptGrace.
func (s *chatSession) interruptTurn() {
	s.mu.Lock()
	t := s.turn
	s.mu.Unlock()
	if t == nil {
		return
	}
	t.mu.Lock()
	already := t.interrupted
	t.interrupted = true
	proc := t.proc
	t.mu.Unlock()
	if already || proc == nil {
		return
	}
	if s.adapter != nil {
		_ = proc.Kill()
		return
	}
	t.stdinMu.Lock()
	err := writeInterrupt(proc.Stdin(), "interrupt-"+t.id)
	t.stdinMu.Unlock()
	if err != nil {
		_ = proc.Kill()
		return
	}
	go func() {
		timer := time.NewTimer(interruptGrace)
		defer timer.Stop()
		select {
		case <-t.done:
		case <-timer.C:
			_ = proc.Kill()
		}
	}()
}

func (s *chatSession) setPaused(ev protocol.TurnEvent) {
	s.mu.Lock()
	s.paused = &ev
	s.mu.Unlock()
}

// pause refuses new turns, stops the running one and tells the borrower.
// The conversation is kept for when the window resets.
func (s *chatSession) pause(ev protocol.TurnEvent) {
	s.setPaused(ev)
	s.send(ev)
	s.interruptTurn()
}

func (s *chatSession) resume(reason string) {
	s.mu.Lock()
	was := s.paused != nil
	s.paused = nil
	s.mu.Unlock()
	if was {
		s.send(protocol.TurnEvent{Kind: protocol.TurnResumed, Text: reason})
	}
}

// closeSession ends the session. With handoff set (the lease ended for
// good) the borrower first gets the session's transcript and, when
// withSummary is set, a model-written summary.
func (s *chatSession) closeSession(reason string, handoff, withSummary bool) {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()
		s.gate.Trip(reason)
		s.interruptTurn()
		s.turnWG.Wait()

		if handoff {
			s.sendHandoff(reason, withSummary)
		}
		s.mu.Lock()
		codec, stream := s.codec, s.stream
		mcp := s.mcp
		s.mcp = map[string]chan io.ReadWriteCloser{}
		stopTel := s.stopTelemetry
		s.stopTelemetry = nil
		agyHook := s.agyHook
		s.agyHook = nil
		adSpec := s.adapterSpec
		s.adapterSpec = nil
		s.mu.Unlock()
		if stopTel != nil {
			stopTel()
		}
		if agyHook != nil {
			_ = agyHook.Close()
		}
		if adSpec != nil && adSpec.Cleanup != nil {
			_ = adSpec.Cleanup()
		}
		for _, ch := range mcp {
			select {
			case st := <-ch:
				_ = st.Close()
			default:
			}
		}
		if codec != nil {
			_ = codec.WriteMessage(protocol.MsgSessionClose, "", protocol.SessionClose{SessionID: s.id, Reason: reason})
		}
		if stream != nil {
			_ = stream.Close()
		}
		s.d.unregisterSession(s)
		if s.releaseSlot != nil {
			s.releaseSlot()
		}
		close(s.done)
	})
	<-s.done
}

func (s *chatSession) sendHandoff(reason string, withSummary bool) {
	s.mu.Lock()
	claudeID := s.claudeID
	relayed := append([]transcriptEntry(nil), s.relay.entries...)
	codec := s.codec
	s.mu.Unlock()
	if codec == nil {
		return
	}
	entries := loadTranscript(s.ws.Dir.Path, claudeID, relayed)
	if len(entries) == 0 {
		return
	}
	transcript := renderTranscript(entries)
	summary := ""
	if withSummary && s.adapter == nil {
		summary = s.d.summarize(s.leaseID, s.id, transcript)
	}
	h := buildHandoff(s.leaseID, s.id, reason, summary, transcript)
	_ = codec.WriteMessage(protocol.MsgSessionHandoff, "", h)
}

// summarize asks Haiku for a handoff summary. Its usage counts against the
// lease that ended. On failure the handoff carries the transcript alone.
func (d *Daemon) summarize(leaseID, sessionID, transcript string) string {
	ctx, cancel := context.WithTimeout(context.Background(), summaryTimeout)
	defer cancel()
	out, err := d.launcher.RunOneShot(ctx, summaryPrompt(transcript))
	key := sessionID + "#summary"
	if out.RateLimit != nil {
		_, _ = d.quota.IngestStatusLine(leaseID, key, *out.RateLimit)
	}
	if out.Cost > 0 {
		_, _ = d.quota.IngestStatusLine(leaseID, key, StatusLinePayload{Cost: &StatusLineCost{TotalCostUSD: out.Cost}})
	}
	if err != nil {
		d.logf("lease %s session %s: handoff summary failed: %v", leaseID, sessionID, err)
		return ""
	}
	return out.Text
}

func (s *chatSession) applyTurnModel(reqModel string) (string, error) {
	reqModel = strings.TrimSpace(reqModel)
	if reqModel != "" {
		if strings.EqualFold(reqModel, "default") {
			s.mu.Lock()
			s.model = ""
			s.mu.Unlock()
			return "", nil
		}
		if !s.d.launcher.isModelAllowed(reqModel) {
			return "", fmt.Errorf("model %q is not allowed by the lender", reqModel)
		}
		s.mu.Lock()
		s.model = reqModel
		s.mu.Unlock()
		return reqModel, nil
	}
	s.mu.Lock()
	m := s.model
	s.mu.Unlock()
	if m != "" && !s.d.launcher.isModelAllowed(m) {
		return "", fmt.Errorf("model %q is not allowed by the lender", m)
	}
	return m, nil
}

func (s *chatSession) claudeUsageEvent(turnID string, p StatusLinePayload) protocol.TurnEvent {
	ev := s.leaseUsageEvent(turnID)
	raw := usageEvent(turnID, p)
	ev.FiveHourPct = raw.FiveHourPct
	ev.WeeklyPct = raw.WeeklyPct
	ev.CostUSD = raw.CostUSD
	ev.ResetsAt = raw.ResetsAt
	return ev
}

func usageEvent(turnID string, p StatusLinePayload) protocol.TurnEvent {
	ev := protocol.TurnEvent{TurnID: turnID, Kind: protocol.TurnUsage}
	if rl := p.RateLimits; rl != nil {
		if rl.FiveHour != nil {
			v := rl.FiveHour.Utilization
			ev.FiveHourPct = &v
			if !rl.FiveHour.ResetsAt.IsZero() {
				t := rl.FiveHour.ResetsAt.Time
				ev.ResetsAt = &t
			}
		}
		if rl.SevenDay != nil {
			v := rl.SevenDay.Utilization
			ev.WeeklyPct = &v
		}
	}
	if p.Cost != nil {
		v := p.Cost.TotalCostUSD
		ev.CostUSD = &v
	}
	return ev
}

// pauseEvent describes a 5-hour pause for the borrower.
func pauseEvent(sessionID string, cause PauseCause, resetsAt *time.Time) protocol.TurnEvent {
	return protocol.TurnEvent{SessionID: sessionID, Kind: protocol.TurnPaused, Text: pauseText(cause), ResetsAt: resetsAt}
}

func pauseText(cause PauseCause) string {
	if cause == PauseFiveHourBurst {
		return "this lease's 5-hour limit is used up"
	}
	return "the lender's 5-hour safety reserve was reached"
}

// pauseGateReason is what a tool call sees while the lease is paused.
func pauseGateReason(cause PauseCause, resetsAt *time.Time) string {
	until := "the 5-hour window resets"
	if resetsAt != nil {
		until = clockTime(*resetsAt)
	}
	return "lease paused until " + until + ": " + pauseText(cause)
}

func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.max; over > 0 {
		b.buf = append([]byte(nil), b.buf[over:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf...)
}

func (b *tailBuffer) String() string { return string(b.Bytes()) }

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}
