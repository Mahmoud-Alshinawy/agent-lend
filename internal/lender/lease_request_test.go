package lender

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestApprovalExplainsProxyLimits(t *testing.T) {
	for _, req := range []protocol.LeaseRequest{
		{Mode: protocol.ModeProxy, MaxTokens: 500},
		{Mode: protocol.ModeProxy, WeeklyPct: 5},
		{Mode: protocol.ModeProxy, FiveHourPct: 10},
		{Mode: protocol.ModeProxy, AllowRollover: true},
		{Mode: protocol.ModeProxy},
	} {
		body := buildApprovalPopup("peer", "codex", req, QuotaSnapshot{ReservePct: 20}, UsageReading{}, time.Hour, time.Minute).Body
		if !strings.Contains(body, "Current 5h Usage: unknown (Lender Reserve: 20%)") ||
			!strings.Contains(body, "Current Weekly Usage: unknown") ||
			strings.Contains(body, "Lease percentages are estimates") ||
			strings.Contains(body, "Input is estimated") != (req.MaxTokens > 0) ||
			strings.Contains(body, "Rollover: ALLOWED") != req.AllowRollover ||
			strings.Contains(body, "Requested 5h Burst Cap: no limit\n") != (req.FiveHourPct == 0) ||
			strings.Contains(body, "Requested Weekly Cap: no limit\n") != (req.WeeklyPct == 0) ||
			strings.Contains(body, "Requested Token Cap: no limit\n") != (req.MaxTokens == 0) {
			t.Fatalf("unexpected approval for %+v: %s", req, body)
		}
	}
	withUsage := buildApprovalPopup("peer", "claude", protocol.LeaseRequest{Mode: protocol.ModeProxy, FiveHourPct: 50, WeeklyPct: 10}, QuotaSnapshot{ReservePct: 25}, UsageReading{
		FiveHour: &windowSnapshot{UsedPct: 14.5},
		SevenDay: &windowSnapshot{UsedPct: 22.0},
	}, time.Hour, time.Minute).Body
	if !strings.Contains(withUsage, "Current 5h Usage: 14.5% (Lender Reserve: 25%)") ||
		!strings.Contains(withUsage, "Current Weekly Usage: 22.0%") {
		t.Fatalf("expected live usage lines in popup: %s", withUsage)
	}
}

// Every line of the dialog must come from the lender, whatever the borrower puts
// in its name or its request.
func TestApprovalDialog_BorrowerCannotAddLines(t *testing.T) {
	t.Parallel()
	const forged = "Requested 5h Burst Cap: 1.0%\nDuration: 5m0s\u2028\u202e\u200b\x1b[31m"
	const want = "Borrower: %s\nAgent: claude\nRequested 5h Burst Cap: no limit\nRequested Weekly Cap: no limit\nDuration: 24h0m0s\n" +
		"Current 5h Usage: unknown (Lender Reserve: 25%%)\nCurrent Weekly Usage: unknown\n" +
		"Mode: proxy (the borrower runs the agent on their machine; only API calls use your login)"
	h := newServerHarness(t, harnessOpts{noLease: true, cfg: func(c *config.LenderConfig) { c.MaxLeaseDuration = config.DurationOf(24 * time.Hour) }})
	ask := func() platform.ApprovalRequest {
		t.Helper()
		got := h.connect().requestLease(protocol.LeaseRequest{RequestID: "r", Agent: "claude", Mode: protocol.ModeProxy, MaxHours: 24, Reason: forged, WorkdirHint: forged, RequestedModel: forged})
		if !got.Approved {
			t.Fatalf("approval = %+v", got)
		}
		h.plat.mu.Lock()
		defer h.plat.mu.Unlock()
		return h.plat.lastReq
	}

	code, _, err := h.d.GeneratePairingCode()
	if err != nil {
		t.Fatal(err)
	}
	_, pair := dialTestClient(t, h.d.Addr(), h.d.SPKIPin())
	if err := pair.WriteMessage(protocol.MsgPairRequest, "p", protocol.PairRequest{Code: code, PeerName: "bob\n" + forged}); err != nil {
		t.Fatal(err)
	}
	env, err := pair.ReadEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	pr, _ := protocol.DecodePayload[protocol.PairResponse](env)
	h.peerID, h.token = pr.PeerID, pr.Token
	name := "bob Requested 5h Burst Cap: 1.0% Duration: 5m0s [31m"
	if req := ask(); req.Body != fmt.Sprintf(want, name)+"\n"+h.d.quota.PlanNote("claude") || req.Title != "agent-lend: Lease request from "+name || req.Details.PeerName != name {
		t.Errorf("dialog = %q\n%s\n%+v", req.Title, req.Body, req.Details)
	}

	// A name saved by an older version, as the other machine sent it.
	if err := h.editPeer(func(p *config.Peer) { p.Name = "eve\n" + forged + strings.Repeat("\n", 40) + strings.Repeat("x", 500) }); err != nil {
		t.Fatal(err)
	}
	name = "eve Requested 5h Burst Cap: 1.0% Duration: 5m0s [31m xxxxxxxxxxxx"[:64]
	if req := ask(); req.Body != fmt.Sprintf(want, name)+"\n"+h.d.quota.PlanNote("claude") || strings.Contains(req.Title, "\n") {
		t.Errorf("dialog = %q\n%s", req.Title, req.Body)
	}

	leases := len(h.d.quota.ListLeases())
	for _, req := range []protocol.LeaseRequest{
		{Agent: "claude", Provider: "anthropic)\n" + forged},
		{Agent: "codex", Provider: forged},
		{Agent: "claude\n" + forged},
		{Agent: "claude", Mode: "proxy\n" + forged},
	} {
		if req.Mode == "" {
			req.Mode = protocol.ModeProxy
		}
		if got := h.conn.requestLease(req); got.Approved || strings.ContainsAny(got.Reason+got.Agent, "\n\x1b") || len(got.Reason)+len(got.Agent) > 300 {
			t.Errorf("request %.60q = %+v", req.Provider+req.Agent+req.Mode, got)
		}
	}
	if err := h.conn.ctrl.WriteMessage(protocol.MsgLeaseRequest, "long", protocol.LeaseRequest{RequestID: strings.Repeat("r", 10_000), Mode: protocol.ModeProxy}); err != nil {
		t.Fatal(err)
	}
	if got, _ := protocol.DecodePayload[protocol.LeaseApproval](h.conn.next(protocol.MsgLeaseApproval)); got.Approved || got.RequestID != "" || got.Reason != "the request ID is too long" {
		t.Errorf("long request ID = %.200v", got)
	}
	if n := len(h.d.quota.ListLeases()); n != leases {
		t.Errorf("refused requests made %d leases", n-leases)
	}
	for line := range strings.Lines(h.logs.String()) {
		if strings.HasPrefix(line, "Requested") || strings.HasPrefix(line, "Duration") {
			t.Errorf("forged log line %q", line)
		}
	}
	// A provider name that means nothing for this agent is not repeated.
	if got := h.conn.requestLease(protocol.LeaseRequest{RequestID: "k", Agent: "claude", Provider: "Anthropic", Mode: protocol.ModeProxy}); !got.Approved {
		t.Errorf("known provider = %+v", got)
	} else if rec, _ := h.d.quota.GetLease(got.LeaseID); rec.Provider != "" {
		t.Errorf("saved provider %q", rec.Provider)
	}
}

type blockingApproverPlatform struct {
	*fakePlatform
	started chan struct{}
}

func (b *blockingApproverPlatform) RequestApproval(ctx context.Context, _ platform.ApprovalRequest) (platform.ApprovalResult, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return platform.ApprovalResult{Outcome: platform.TimedOut, Backend: "blocking"}, ctx.Err()
}

func TestDaemon_AsyncApprovalDoesNotBlockHeartbeatAndCancelsOnStop(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(tmp, "cfg"),
		DataDir:   filepath.Join(tmp, "data"),
	}
	plat := &blockingApproverPlatform{
		fakePlatform: &fakePlatform{baseDir: filepath.Join(tmp, "eph")},
		started:      make(chan struct{}, 1),
	}

	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.ApprovalTimeout = config.DurationOf(30 * time.Second)

	d, err := NewServer(ServerOptions{
		Config:         cfg,
		Paths:          paths,
		Platform:       plat,
		ProxyTransport: offline,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	code, _, _ := d.GeneratePairingCode()
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "1", protocol.PairRequest{Code: code, PeerName: "hb-peer"})
	pairEnv, _ := pairCodec.ReadEnvelope()
	pairResp, _ := protocol.DecodePayload[protocol.PairResponse](pairEnv)

	_, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "2", protocol.AuthRequest{PeerID: pairResp.PeerID, Token: pairResp.Token})
	_, _ = ctrl.ReadEnvelope()

	// Send lease request that blocks in RequestApproval.
	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "3", protocol.LeaseRequest{RequestID: "slow-req", Mode: protocol.ModeProxy, WeeklyPct: 10})
	select {
	case <-plat.started:
	case <-time.After(3 * time.Second):
		t.Fatalf("approval dialog was not invoked")
	}

	// Heartbeat MUST still be answered immediately while approval dialog is open.
	_ = ctrl.WriteMessage(protocol.MsgHeartbeat, "hb-1", protocol.Heartbeat{Seq: 1, SentAt: time.Now().UTC()})
	hbEnv, err := ctrl.ReadEnvelope()
	if err != nil || hbEnv.Type != protocol.MsgHeartbeatAck {
		t.Fatalf("expected immediate heartbeat.ack while approval pending, got (%+v, %v)", hbEnv, err)
	}

	// Server.Stop() MUST cancel the pending approval dialog and return promptly (not wait 30s).
	stopDone := make(chan error, 1)
	go func() { stopDone <- d.Stop() }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Server.Stop() hung waiting for approval dialog")
	}
}

func TestDaemon_PerPeerAutoApproveAndRevokePeer(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(tmp, "cfg"),
		DataDir:   filepath.Join(tmp, "data"),
	}
	plat := &fakePlatform{baseDir: filepath.Join(tmp, "eph"), outcome: platform.Denied} // popup denies if reached

	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.AutoApproveTrusted = false

	d, err := NewServer(ServerOptions{
		Config:         cfg,
		Paths:          paths,
		Platform:       plat,
		ProxyTransport: offline,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Stop() }()

	// Pair borrower.
	code, _, _ := d.GeneratePairingCode()
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "1", protocol.PairRequest{Code: code, PeerName: "brother"})
	pairEnv, _ := pairCodec.ReadEnvelope()
	pairResp, _ := protocol.DecodePayload[protocol.PairResponse](pairEnv)

	// Enable per-peer auto-approve directly in peers.json (<=2h, 5h<=10%).
	store, err := config.LoadPeers(paths.PeersPath())
	if err != nil {
		t.Fatalf("LoadPeers: %v", err)
	}
	peer, _ := store.GetByID(pairResp.PeerID)
	peer.AutoApprove = &config.AutoApprovePolicy{
		Enabled:        true,
		MaxHours:       2,
		MaxFiveHourPct: 10,
	}
	_ = store.Upsert(peer)
	if err := config.SavePeers(paths.PeersPath(), store); err != nil {
		t.Fatalf("SavePeers: %v", err)
	}

	_, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "2", protocol.AuthRequest{PeerID: pairResp.PeerID, Token: pairResp.Token})
	_, _ = ctrl.ReadEnvelope()

	// 1) Within policy -> auto-approved without popup (popup would deny!).
	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "3", protocol.LeaseRequest{
		RequestID:   "ok-req",
		Mode:        protocol.ModeProxy,
		MaxHours:    1,
		FiveHourPct: 10,
	})
	env, err := ctrl.ReadEnvelope()
	if err != nil {
		t.Fatalf("read approval 1: %v", err)
	}
	resp, _ := protocol.DecodePayload[protocol.LeaseApproval](env)
	if !resp.Approved {
		t.Fatalf("expected auto-approval within policy, got denied: %q", resp.Reason)
	}

	// 2) AllowRollover -> falls back to popup (which denies).
	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "4", protocol.LeaseRequest{
		RequestID:     "rollover-req",
		Mode:          protocol.ModeProxy,
		MaxHours:      1,
		FiveHourPct:   10,
		AllowRollover: true,
	})
	env, _ = ctrl.ReadEnvelope()
	resp2, _ := protocol.DecodePayload[protocol.LeaseApproval](env)
	if resp2.Approved {
		t.Fatal("allow_rollover request must not auto-approve")
	}

	// 3) RevokePeer revokes the active lease and rejects future auth with the old token.
	if err := d.RevokePeer(pairResp.PeerID, "unpaired"); err != nil {
		t.Fatalf("RevokePeer: %v", err)
	}
	if rec, ok := d.Quota().GetLease(resp.LeaseID); !ok || rec.State != protocol.LeaseRevoked {
		t.Fatalf("expected lease revoked, got %+v", rec)
	}
	_, ctrl2 := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl2.WriteMessage(protocol.MsgAuthRequest, "5", protocol.AuthRequest{PeerID: pairResp.PeerID, Token: pairResp.Token})
	authEnv, err := ctrl2.ReadEnvelope()
	if err != nil {
		t.Fatalf("read auth after revoke: %v", err)
	}
	authResp, _ := protocol.DecodePayload[protocol.AuthResponse](authEnv)
	if authResp.Authenticated {
		t.Fatal("revoked peer was still able to authenticate")
	}
}
