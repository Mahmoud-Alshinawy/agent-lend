package lender

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/hashicorp/yamux"
)

func TestMain(m *testing.M) {
	// No test may reach the real claude: with an empty PATH the default
	// runner cannot find it.
	empty, err := os.MkdirTemp("", "agent-lend-nopath-*")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("PATH", empty)
	interruptGrace = 300 * time.Millisecond
	code := m.Run()
	_ = os.RemoveAll(empty)
	os.Exit(code)
}

// testClock is a settable clock for the quota engine.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock { return &testClock{now: time.Now().UTC()} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harnessOpts struct {
	adapters *adapters.Registry
	cfg      func(*config.LenderConfig)
	fc       *fakeClaude
	clock    *testClock
	paths    *config.Paths
	baseDir  string
	credDir  string
	lease    protocol.LeaseRequest
	noLease  bool
	platform *fakePlatform
}

// chatHarness is a running daemon with one authenticated borrower
// connection and, unless noLease, an approved lease.
type chatHarness struct {
	t       *testing.T
	d       *Daemon
	fc      *fakeClaude
	plat    *fakePlatform
	clock   *testClock
	paths   config.Paths
	baseDir string
	logs    *syncBuffer
	peerID  string
	token   string
	conn    *borrowerConn
	leaseID string
}

func newChatHarness(t *testing.T, o harnessOpts) *chatHarness {
	t.Helper()
	tmp := t.TempDir()
	h := &chatHarness{t: t, fc: o.fc, clock: o.clock, logs: &syncBuffer{}}
	if h.fc == nil {
		h.fc = newFakeClaude()
	}
	if h.clock == nil {
		h.clock = newTestClock()
	}
	if o.paths != nil {
		h.paths = *o.paths
	} else {
		h.paths = config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")}
	}
	h.baseDir = o.baseDir
	if h.baseDir == "" {
		h.baseDir = filepath.Join(tmp, "eph")
	}
	h.plat = o.platform
	if h.plat == nil {
		h.plat = &fakePlatform{baseDir: h.baseDir, outcome: platform.ApprovedOnce}
	}
	credDir := o.credDir
	if credDir == "" {
		credDir = filepath.Join(tmp, "claude-home")
		if err := os.MkdirAll(credDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(credDir, credentialsFile), []byte(`{"token":"t"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-box"
	if o.cfg != nil {
		o.cfg(&cfg)
	}
	d, err := NewDaemon(DaemonOptions{
		Adapters: o.adapters,
		Config:   cfg,
		Paths:    h.paths,
		Platform: h.plat,
		LauncherOpts: []LauncherOption{
			WithProcessRunner(h.fc), WithLaunchStagger(0), WithCredentialsDir(credDir),
			WithSelfExecutable("/nonexistent/agent-lend"),
		},
		QuotaOpts:     []QuotaOption{WithQuotaClock(h.clock.Now)},
		TimerInterval: time.Hour, // tests drive CheckTimers themselves
		Logger:        log.New(h.logs, "", 0),
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	h.d = d
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = d.Stop() })

	code, _, err := d.GeneratePairingCode()
	if err != nil {
		t.Fatal(err)
	}
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "p", protocol.PairRequest{Code: code, PeerName: "borrower-laptop"})
	env, err := pairCodec.ReadEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	pr, _ := protocol.DecodePayload[protocol.PairResponse](env)
	if !pr.Accepted {
		t.Fatalf("pairing refused: %+v", pr)
	}
	h.peerID, h.token = pr.PeerID, pr.Token
	h.conn = h.connect()

	if !o.noLease {
		req := o.lease
		if req.RequestID == "" {
			req.RequestID = "req-1"
		}
		if req.MaxHours == 0 {
			req.MaxHours = 2
		}
		appr := h.conn.requestLease(req)
		if !appr.Approved {
			t.Fatalf("lease refused: %+v", appr)
		}
		h.leaseID = appr.LeaseID
		h.fc.reset()
	}
	return h
}

// borrowerConn is one authenticated borrower connection.
type borrowerConn struct {
	h    *chatHarness
	mux  *yamux.Session
	ctrl *protocol.ControlCodec
	in   chan protocol.Envelope

	mu      sync.Mutex
	backlog []protocol.Envelope
}

func (h *chatHarness) connect() *borrowerConn {
	h.t.Helper()
	mux, ctrl := dialTestClient(h.t, h.d.Addr(), h.d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "a", protocol.AuthRequest{PeerID: h.peerID, Token: h.token})
	env, err := ctrl.ReadEnvelope()
	if err != nil {
		h.t.Fatal(err)
	}
	if ar, _ := protocol.DecodePayload[protocol.AuthResponse](env); !ar.Authenticated {
		h.t.Fatalf("auth refused: %+v", ar)
	}
	bc := &borrowerConn{h: h, mux: mux, ctrl: ctrl, in: make(chan protocol.Envelope, 64)}
	go func() {
		defer close(bc.in)
		for {
			env, err := ctrl.ReadEnvelope()
			if err != nil {
				return
			}
			bc.in <- env
		}
	}()
	return bc
}

// next returns the next control message of one of types, keeping others.
func (bc *borrowerConn) next(types ...protocol.MessageType) protocol.Envelope {
	bc.h.t.Helper()
	match := func(e protocol.Envelope) bool {
		for _, t := range types {
			if e.Type == t {
				return true
			}
		}
		return false
	}
	bc.mu.Lock()
	for i, e := range bc.backlog {
		if match(e) {
			bc.backlog = append(bc.backlog[:i], bc.backlog[i+1:]...)
			bc.mu.Unlock()
			return e
		}
	}
	bc.mu.Unlock()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e, ok := <-bc.in:
			if !ok {
				bc.h.t.Fatalf("control stream closed waiting for %v", types)
			}
			if match(e) {
				return e
			}
			bc.mu.Lock()
			bc.backlog = append(bc.backlog, e)
			bc.mu.Unlock()
		case <-timeout:
			bc.h.t.Fatalf("timed out waiting for %v", types)
		}
	}
}

func (bc *borrowerConn) requestLease(req protocol.LeaseRequest) protocol.LeaseApproval {
	bc.h.t.Helper()
	if err := bc.ctrl.WriteMessage(protocol.MsgLeaseRequest, "lr-"+req.RequestID, req); err != nil {
		bc.h.t.Fatal(err)
	}
	env := bc.next(protocol.MsgLeaseApproval)
	appr, err := protocol.DecodePayload[protocol.LeaseApproval](env)
	if err != nil {
		bc.h.t.Fatal(err)
	}
	return appr
}

func (bc *borrowerConn) openSession(open protocol.SessionOpen) (protocol.SessionOpenAck, *chatClient) {
	bc.h.t.Helper()
	if open.LeaseID == "" {
		open.LeaseID = bc.h.leaseID
	}
	if err := bc.ctrl.WriteMessage(protocol.MsgSessionOpen, "open-"+open.SessionID, open); err != nil {
		bc.h.t.Fatal(err)
	}
	ack, err := protocol.DecodePayload[protocol.SessionOpenAck](bc.next(protocol.MsgSessionOpenAck))
	if err != nil {
		bc.h.t.Fatal(err)
	}
	if !ack.Accepted {
		return ack, nil
	}
	stream, err := protocol.OpenTypedStream(bc.mux, protocol.StreamHeader{Type: protocol.StreamChat, SessionID: open.SessionID})
	if err != nil {
		bc.h.t.Fatal(err)
	}
	cc := &chatClient{bc: bc, id: open.SessionID, stream: stream, codec: protocol.NewControlCodec(stream), in: make(chan protocol.Envelope, 256)}
	go func() {
		defer close(cc.in)
		for {
			env, err := cc.codec.ReadEnvelope()
			if err != nil {
				return
			}
			cc.in <- env
		}
	}()
	return ack, cc
}

// open opens a chat session that must be accepted.
func (h *chatHarness) open(sessionID string) *chatClient {
	h.t.Helper()
	ack, cc := h.conn.openSession(protocol.SessionOpen{SessionID: sessionID, Chat: true, Workdir: "/home/borrower/proj"})
	if !ack.Accepted || !ack.Chat {
		h.t.Fatalf("session refused: %+v", ack)
	}
	return cc
}

// chatClient is the borrower end of a chat stream.
type chatClient struct {
	bc     *borrowerConn
	id     string
	stream io.ReadWriteCloser
	codec  *protocol.ControlCodec
	in     chan protocol.Envelope
	seq    int
	mcp    []io.Closer
}

// turn sends a prompt and opens its MCP stream (answered by nobody: the
// fake claude makes no tool calls).
func (cc *chatClient) turn(prompt string, newConv bool) string {
	cc.bc.h.t.Helper()
	cc.seq++
	id := fmt.Sprintf("t%d", cc.seq)
	if err := cc.codec.WriteMessage(protocol.MsgTurnRequest, "", protocol.TurnRequest{SessionID: cc.id, TurnID: id, Prompt: prompt, NewConversation: newConv}); err != nil {
		cc.bc.h.t.Fatal(err)
	}
	st, err := protocol.OpenTypedStream(cc.bc.mux, protocol.StreamHeader{Type: protocol.StreamMCP, SessionID: cc.id + "/" + id})
	if err != nil {
		cc.bc.h.t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, st) }()
	cc.mcp = append(cc.mcp, st)
	return id
}

func (cc *chatClient) interrupt(turnID string) {
	_ = cc.codec.WriteMessage(protocol.MsgTurnInterrupt, "", protocol.TurnInterrupt{SessionID: cc.id, TurnID: turnID})
}

// next returns the next message on the chat stream.
func (cc *chatClient) next() (protocol.Envelope, bool) {
	select {
	case e, ok := <-cc.in:
		return e, ok
	case <-time.After(10 * time.Second):
		cc.bc.h.t.Fatalf("timed out waiting on chat stream %s", cc.id)
		return protocol.Envelope{}, false
	}
}

// event returns the next turn event, failing on anything else.
func (cc *chatClient) event() protocol.TurnEvent {
	cc.bc.h.t.Helper()
	env, ok := cc.next()
	if !ok {
		cc.bc.h.t.Fatalf("chat stream %s closed", cc.id)
	}
	if env.Type != protocol.MsgTurnEvent {
		cc.bc.h.t.Fatalf("got %s, want a turn event", env.Type)
	}
	ev, err := protocol.DecodePayload[protocol.TurnEvent](env)
	if err != nil {
		cc.bc.h.t.Fatal(err)
	}
	return ev
}

// untilKind returns events up to and including the first of kind.
func (cc *chatClient) untilKind(kind protocol.TurnEventKind) []protocol.TurnEvent {
	cc.bc.h.t.Helper()
	var evs []protocol.TurnEvent
	for {
		ev := cc.event()
		evs = append(evs, ev)
		if ev.Kind == kind {
			return evs
		}
	}
}

// runTurn sends a prompt and returns the streamed text and the turn_end.
func (cc *chatClient) runTurn(prompt string) (string, protocol.TurnEvent, []protocol.TurnEvent) {
	cc.bc.h.t.Helper()
	id := cc.turn(prompt, false)
	evs := cc.untilKind(protocol.TurnEnd)
	var text strings.Builder
	for _, ev := range evs {
		if ev.TurnID != id && ev.Kind != protocol.TurnPaused && ev.Kind != protocol.TurnResumed && ev.Kind != protocol.TurnUsage {
			cc.bc.h.t.Fatalf("event for turn %q during %q: %+v", ev.TurnID, id, ev)
		}
		if ev.Kind == protocol.TurnTextDelta {
			text.WriteString(ev.Text)
		}
	}
	return text.String(), evs[len(evs)-1], evs
}

// closing reads the handoff (if any) and the session close.
func (cc *chatClient) closing() (*protocol.SessionHandoff, protocol.SessionClose) {
	cc.bc.h.t.Helper()
	var h *protocol.SessionHandoff
	for {
		env, ok := cc.next()
		if !ok {
			cc.bc.h.t.Fatalf("chat stream closed without session.close")
		}
		switch env.Type {
		case protocol.MsgSessionHandoff:
			v, err := protocol.DecodePayload[protocol.SessionHandoff](env)
			if err != nil {
				cc.bc.h.t.Fatal(err)
			}
			h = &v
		case protocol.MsgSessionClose:
			v, _ := protocol.DecodePayload[protocol.SessionClose](env)
			return h, v
		}
	}
}

func (h *chatHarness) workspacePath() string {
	h.d.mu.Lock()
	defer h.d.mu.Unlock()
	if ws := h.d.workspaces[h.leaseID]; ws != nil {
		return ws.Dir.Path
	}
	return ""
}

func (h *chatHarness) assertNoFakeViolations() {
	h.t.Helper()
	if p := h.fc.problems(); len(p) > 0 {
		h.t.Errorf("fake claude saw: %q", p)
	}
}

// eventually polls cond for up to 5s.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
