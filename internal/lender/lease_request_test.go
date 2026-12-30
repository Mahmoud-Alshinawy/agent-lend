package lender

import (
	"context"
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
		{Mode: protocol.ModeProxy},
		{MaxTokens: 500},
	} {
		body := buildApprovalPopup("peer", "codex", false, req, QuotaSnapshot{ReservePct: 20}, UsageReading{}, time.Hour, time.Minute).Body
		if !strings.Contains(body, "Current 5h Usage: unknown (Lender Reserve: 20%)") ||
			!strings.Contains(body, "Current Weekly Usage: unknown") ||
			strings.Contains(body, "Lease percentages are estimates") ||
			strings.Contains(body, "Input is estimated") != (req.Mode == protocol.ModeProxy && req.MaxTokens > 0) {
			t.Fatalf("unexpected approval for %+v: %s", req, body)
		}
	}
	withUsage := buildApprovalPopup("peer", "claude", false, protocol.LeaseRequest{Mode: protocol.ModeProxy, FiveHourPct: 50, WeeklyPct: 10}, QuotaSnapshot{ReservePct: 25}, UsageReading{
		FiveHour: &windowSnapshot{UsedPct: 14.5},
		SevenDay: &windowSnapshot{UsedPct: 22.0},
	}, time.Hour, time.Minute).Body
	if !strings.Contains(withUsage, "Current 5h Usage: 14.5% (Lender Reserve: 25%)") ||
		!strings.Contains(withUsage, "Current Weekly Usage: 22.0%") {
		t.Fatalf("expected live usage lines in popup: %s", withUsage)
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

	d, err := NewDaemon(DaemonOptions{
		Config:   cfg,
		Paths:    paths,
		Platform: plat,
		// A fake runner: the lender refuses Claude leases when the claude
		// binary is missing, and CI has none.
		LauncherOpts: []LauncherOption{WithProcessRunner(newFakeClaude()), WithLaunchStagger(0)},
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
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
	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "3", protocol.LeaseRequest{RequestID: "slow-req", WeeklyPct: 10})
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

	// Daemon.Stop() MUST cancel the pending approval dialog and return promptly (not wait 30s).
	stopDone := make(chan error, 1)
	go func() { stopDone <- d.Stop() }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Daemon.Stop() hung waiting for approval dialog")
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

	d, err := NewDaemon(DaemonOptions{
		Config:   cfg,
		Paths:    paths,
		Platform: plat,
		// A fake runner: the lender refuses Claude leases when the claude
		// binary is missing, and CI has none.
		LauncherOpts: []LauncherOption{WithProcessRunner(newFakeClaude()), WithLaunchStagger(0)},
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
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
