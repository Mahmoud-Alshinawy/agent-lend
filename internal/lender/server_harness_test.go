package lender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
	"github.com/hashicorp/yamux"
)

func TestMain(m *testing.M) {
	proxypolicy.PriceClock = func() time.Time { return proxypolicy.BuiltInPricesExpire().AddDate(0, 0, -90) }
	// No test may reach a real agent or its login. Any lent CLI but Claude is
	// missing, and Claude is a file that is found but never run, signed in with
	// a made-up token.
	home, err := os.MkdirTemp("", "agent-lend-home-*")
	if err != nil {
		panic(err)
	}
	claude := "claude"
	if runtime.GOOS == "windows" {
		claude += ".exe"
	}
	login := fmt.Appendf(nil, `{"claudeAiOauth":{"accessToken":"t","expiresAt":%d}}`, time.Now().Add(24*time.Hour).UnixMilli())
	if err := errors.Join(
		os.WriteFile(filepath.Join(home, claude), nil, 0o700),
		os.Mkdir(filepath.Join(home, ".claude"), 0o700),
		os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), login, 0o600),
	); err != nil {
		panic(err)
	}
	for _, name := range []string{"PATH", "HOME", "USERPROFILE"} {
		_ = os.Setenv(name, home)
	}
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		_ = os.Unsetenv(name)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

type fakePlatform struct {
	baseDir string
	mu      sync.Mutex
	lastReq platform.ApprovalRequest
	outcome platform.ApprovalOutcome
	reqErr  error
}

func (f *fakePlatform) RequestApproval(_ context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	f.mu.Lock()
	f.lastReq = req
	outcome := f.outcome
	err := f.reqErr
	f.mu.Unlock()
	if err != nil {
		return platform.ApprovalResult{}, err
	}
	if outcome == "" {
		outcome = platform.ApprovedOnce
	}
	return platform.ApprovalResult{Outcome: outcome, Backend: "fake"}, nil
}

func (f *fakePlatform) Notify(_ context.Context, _ platform.Notification) error { return nil }

func (f *fakePlatform) EphemeralDirs() []string { return []string{f.baseDir} }

// offline is an upstream that no request may reach.
var offline = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("tests are offline") })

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
	clock    *testClock
	paths    *config.Paths
	baseDir  string
	credDir  string
	lease    protocol.LeaseRequest
	noLease  bool
	platform *fakePlatform
	upstream http.RoundTripper
	tune     func(*Server) // before it starts
}

// serverHarness is a running daemon with one authenticated borrower
// connection and, unless noLease, an approved lease.
type serverHarness struct {
	t       *testing.T
	d       *Server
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

func newServerHarness(t *testing.T, o harnessOpts) *serverHarness {
	t.Helper()
	tmp := t.TempDir()
	h := &serverHarness{t: t, clock: o.clock, logs: &syncBuffer{}}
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
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-box"
	if o.cfg != nil {
		o.cfg(&cfg)
	}
	if o.upstream == nil {
		o.upstream = offline
	}
	d, err := NewServer(ServerOptions{
		Adapters:       o.adapters,
		Config:         cfg,
		Paths:          h.paths,
		Platform:       h.plat,
		CredentialsDir: o.credDir,
		ProxyTransport: o.upstream,
		QuotaOpts:      []QuotaOption{WithQuotaClock(h.clock.Now)},
		TimerInterval:  time.Hour, // tests drive CheckTimers themselves
		Logger:         log.New(h.logs, "", 0),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h.d = d
	if o.tune != nil {
		o.tune(d)
	}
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
		if req.Mode == "" {
			req.Mode = protocol.ModeProxy
		}
		if req.MaxHours == 0 {
			req.MaxHours = 2
		}
		appr := h.conn.requestLease(req)
		if !appr.Approved {
			t.Fatalf("lease refused: %+v", appr)
		}
		h.leaseID = appr.LeaseID
	}
	return h
}

// borrowerConn is one authenticated borrower connection.
type borrowerConn struct {
	h    *serverHarness
	mux  *yamux.Session
	ctrl *protocol.ControlCodec
	in   chan protocol.Envelope

	mu      sync.Mutex
	backlog []protocol.Envelope
}

func (h *serverHarness) connect() *borrowerConn {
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

// observe feeds one response for a lease into the engine: tokens is what the
// borrower used, and the windows are what the provider reported.
func observe(t *testing.T, e *QuotaEngine, leaseID string, tokens int64, w proxypolicy.Windows) []QuotaTransition {
	t.Helper()
	trs, err := e.ingestProxy(leaseID, proxyUsage{generation: tokens > 0, deltaInput: tokens, windows: w})
	if err != nil {
		t.Fatalf("ingestProxy(%s): %v", leaseID, err)
	}
	return trs
}
