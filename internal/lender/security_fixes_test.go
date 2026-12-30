package lender

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
	"github.com/hashicorp/yamux"
)

func TestCorruptPeersFailsClosed(t *testing.T) {
	t.Parallel()
	h := newChatHarness(t, harnessOpts{})

	if _, ok := h.d.lookupLivePeer(h.peerID); !ok {
		t.Fatal("expected valid peer before corruption")
	}
	if _, ok := h.d.verifyPeerToken(protocol.AuthRequest{Token: h.token, PeerID: h.peerID}); !ok {
		t.Fatal("expected valid token before corruption")
	}

	if err := os.WriteFile(h.paths.PeersPath(), []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.d.lookupLivePeer(h.peerID); ok {
		t.Fatal("lookupLivePeer failed open on corrupt peers.json")
	}
	if _, ok := h.d.verifyPeerToken(protocol.AuthRequest{Token: h.token, PeerID: h.peerID}); ok {
		t.Fatal("verifyPeerToken failed open on corrupt peers.json")
	}
}

func TestLiveSessionCutOnFileRevocation(t *testing.T) {
	t.Parallel()
	h := newChatHarness(t, harnessOpts{})

	// Verify live control connection works before revocation.
	if err := h.conn.ctrl.WriteMessage(protocol.MsgLeaseStatus, "st-1", protocol.LeaseStatus{LeaseID: h.leaseID}); err != nil {
		t.Fatalf("WriteMessage(status) error = %v", err)
	}
	if env := h.conn.next(protocol.MsgLeaseStatus, protocol.MsgError); env.Type != protocol.MsgLeaseStatus {
		t.Fatalf("pre-revoke status type = %s, want lease.status", env.Type)
	}

	// Simulate out-of-band CLI edit to peers.json revoking the borrower.
	store, err := config.LoadPeers(h.paths.PeersPath())
	if err != nil {
		t.Fatal(err)
	}
	for i := range store.Peers {
		if store.Peers[i].ID == h.peerID {
			store.Peers[i].Revoked = true
		}
	}
	if err := config.SavePeers(h.paths.PeersPath(), store); err != nil {
		t.Fatal(err)
	}

	if err := h.conn.ctrl.WriteMessage(protocol.MsgLeaseStatus, "st-2", protocol.LeaseStatus{LeaseID: h.leaseID}); err != nil {
		// On a fast server teardown, yamux may observe GOAWAY/shutdown before
		// WriteMessage finishes waiting for its own send acknowledgement.
		if !errors.Is(err, yamux.ErrSessionShutdown) {
			t.Fatalf("WriteMessage(status 2) error = %v", err)
		}
		// Session was already torn down; drain any peer_revoked frame if queued.
		for env := range h.conn.in {
			if env.Type == protocol.MsgLeaseStatus {
				t.Fatalf("post-revoke status unexpectedly succeeded: %+v", env)
			}
		}
		return
	}
	env := h.conn.next(protocol.MsgLeaseStatus, protocol.MsgError)
	if env.Type != protocol.MsgError {
		t.Fatalf("post-revoke status type = %s, want error", env.Type)
	}
	errMsg, err := protocol.DecodePayload[protocol.ErrorMessage](env)
	if err != nil || errMsg.Code != "peer_revoked" {
		t.Fatalf("post-revoke error = %+v (decode err %v), want peer_revoked", errMsg, err)
	}
}

func TestUSDBlockedPersistsAcrossRestart(t *testing.T) {
	t.Parallel()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	e, err := NewQuotaEngine(store, 25)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.CreateLease(testUSDLease("l1", "opencode", "deepseek", protocol.ModeProxy, 2*proxypolicy.Dollar))
	if err != nil {
		t.Fatal(err)
	}
	plan := fixedPlan(50 * proxypolicy.Cent)
	hold, _, err := e.reserveUSD("l1", plan)
	if err != nil {
		t.Fatal(err)
	}
	// Overrun charge sets usdBlocked = true and persists it.
	if err := e.settleUSD("l1", hold, &proxypolicy.USDUsage{Input: 10, Output: 10, Charge: 60 * proxypolicy.Cent}); err == nil {
		t.Fatal("expected errLedger on overrun")
	}

	// Reloading from disk must keep USD lending blocked.
	reloaded, err := NewQuotaEngine(store, 25)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reloaded.CreateLease(testUSDLease("l2", "opencode", "deepseek", protocol.ModeProxy, 2*proxypolicy.Dollar))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reloaded.reserveUSD("l2", plan); err == nil {
		t.Fatal("usdBlocked did not persist across restart")
	}
}

func TestEndLeaseRollbackOnPersistFailure(t *testing.T) {
	t.Parallel()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	var transitions atomic.Int32
	e, err := NewQuotaEngine(store, 25, WithQuotaTransitionHandler(func(QuotaTransition) {
		transitions.Add(1)
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.CreateLease(LeaseCreateParams{ID: "l1", PeerID: "alice", Agent: "claude", Mode: protocol.ModeProxy})
	if err != nil {
		t.Fatal(err)
	}

	// Break store path by pointing it at a directory so Save fails.
	goodPath := store.path
	store.path = t.TempDir()
	if _, err := e.RevokeLease("l1", "test"); err == nil {
		t.Fatal("expected RevokeLease error on persist failure")
	}
	store.path = goodPath

	rec, ok := e.GetLease("l1")
	if !ok || rec.State != protocol.LeaseActive {
		t.Fatalf("lease state after persist failure = %+v, want active", rec)
	}
	if transitions.Load() != 0 {
		t.Fatalf("onChange fired %d times despite persist failure", transitions.Load())
	}
}

func TestMinUSDBudgetRejectedAtApproval(t *testing.T) {
	t.Parallel()
	reg, err := adapters.NewRegistry(&stubDetect{
		Adapter: adapters.NewOpenCode(),
		res:     adapters.DetectResult{Agent: "opencode", Binary: "opencode", AuthOK: true, KeyProviders: []string{"openrouter"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := newChatHarness(t, harnessOpts{adapters: reg})

	// $0.25 is below the $0.42 full-context minimum for openai/gpt-4.1-mini on OpenRouter (both proxy and chat modes).
	for _, mode := range []string{protocol.ModeProxy, protocol.ModeChat} {
		approval := h.conn.requestLease(protocol.LeaseRequest{
			RequestID:  "req-or-small-" + mode,
			Agent:      "opencode",
			Provider:   "openrouter",
			Mode:       mode,
			USDVersion: protocol.USDVersion,
			Budget:     25 * proxypolicy.Cent,
			MaxUSD:     0.25,
			MaxHours:   1,
		})
		if approval.Approved || !strings.Contains(approval.Reason, "below the minimum $0.42") {
			t.Fatalf("mode=%s approval = %+v, want minimum $0.42 refusal", mode, approval)
		}
	}
}
