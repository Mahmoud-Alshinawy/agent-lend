package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/service"
)

func peersOf(t *testing.T, h *harness) []config.Peer {
	t.Helper()
	st, err := config.LoadPeers(h.paths.PeersPath())
	if err != nil {
		t.Fatal(err)
	}
	return st.Peers
}

func waitNoPeers(t *testing.T, h *harness) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if len(peersOf(t, h)) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("peers left: %+v", peersOf(t, h))
}

// pairBothWays pairs two lending machines with one invite.
func pairBothWays(t *testing.T) (a, b *harness, da, db *service.Daemon) {
	t.Helper()
	a, b = newHarness(t), newHarness(t)
	da, db = startAPILender(t, a, approveAll{}), startAPILender(t, b, approveAll{})
	joinWithInvite(t, a, b)
	if len(peersOf(t, a)) != 2 || len(peersOf(t, b)) != 2 {
		t.Fatalf("not paired both ways: %+v / %+v", peersOf(t, a), peersOf(t, b))
	}
	return a, b, da, db
}

type joinResult struct {
	Mutual bool   `json:"mutual"`
	Code   string `json:"mutual_code"`
	Error  string `json:"mutual_error"`
}

func joinWithInvite(t *testing.T, inviter, joiner *harness) joinResult {
	t.Helper()
	var inv struct {
		InviteToken string `json:"invite_token"`
	}
	inviter.apiJSON(t, &inv, "api", "invite")
	var out joinResult
	joiner.apiJSONInput(t, inv.InviteToken+"\n", &out, "api", "join", "--invite", "-")
	return out
}

func removeAll(t *testing.T, h *harness) {
	t.Helper()
	for _, p := range peersOf(t, h) {
		var out map[string]bool
		h.apiJSON(t, &out, "api", "peer", "remove", "--peer", p.ID)
	}
}

func TestAPI_RemoveDropsBothSides(t *testing.T) {
	t.Parallel()
	a, b, _, _ := pairBothWays(t)
	removeAll(t, a)
	waitNoPeers(t, a)
	waitNoPeers(t, b)
	if _, err := os.Stat(a.paths.PendingUnpairPath()); err == nil {
		t.Error("an online friend was left queued")
	}
	// One new invite restores both directions.
	if got := joinWithInvite(t, b, a); !got.Mutual {
		t.Errorf("pairing again = %+v", got)
	}
}

func TestAPI_RemoveOfflineFriendIsDeliveredLater(t *testing.T) {
	t.Parallel()
	a, b, da, db := pairBothWays(t)
	addr := db.Addr()
	if err := db.Stop(); err != nil {
		t.Fatal(err)
	}
	removeAll(t, a)
	if len(peersOf(t, b)) != 2 {
		t.Fatal("an offline friend changed")
	}
	if _, err := os.Stat(a.paths.PendingUnpairPath()); err != nil {
		t.Fatalf("removal not queued: %v", err)
	}
	cfg, err := config.LoadLenderConfig(b.paths.LenderConfigPath())
	if err != nil {
		t.Fatal(err)
	}
	cfg.ListenAddr = addr
	if err := config.SaveLenderConfig(b.paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	back, err := service.StartDaemon(context.Background(), service.DaemonOptions{Paths: b.paths})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = back.Stop() })
	da.SyncPeers(context.Background())
	waitNoPeers(t, b)
	if _, err := os.Stat(a.paths.PendingUnpairPath()); err == nil {
		t.Error("delivered removal is still queued")
	}
}

func TestAPI_ProbeDropsLenderThatRemovedUs(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	var out map[string]bool
	p.lender.apiJSON(t, &out, "api", "peer", "remove", "--peer", p.borrowerID)
	var probe struct {
		Peers []struct {
			Removed bool `json:"removed"`
		} `json:"peers"`
	}
	p.borrower.apiJSON(t, &probe, "api", "peers", "probe")
	if len(probe.Peers) != 1 || !probe.Peers[0].Removed {
		t.Fatalf("probe = %+v", probe)
	}
	if left := peersOf(t, p.borrower); len(left) != 0 {
		t.Errorf("borrower still lists the lender: %+v", left)
	}
}

// A machine that removed us one-sidedly leaves a dead lender record; pairing
// again must replace it rather than count it as already paired.
func TestAPI_PairBackReplacesDeadLender(t *testing.T) {
	t.Parallel()
	a, b, _, _ := pairBothWays(t)
	st, err := config.LoadPeers(b.paths.PeersPath())
	if err != nil {
		t.Fatal(err)
	}
	st.Peers = nil
	if err := config.SavePeers(b.paths.PeersPath(), st); err != nil {
		t.Fatal(err)
	}
	if got := joinWithInvite(t, a, b); !got.Mutual {
		t.Fatalf("join = %+v", got)
	}
	var probe struct {
		Peers []struct {
			Online bool `json:"online"`
		} `json:"peers"`
	}
	a.apiJSON(t, &probe, "api", "peers", "probe")
	if len(probe.Peers) != 1 || !probe.Peers[0].Online {
		t.Errorf("a's probe = %+v", probe)
	}
}

func TestAPI_OneWayJoinSaysWhyAndCanBeFinished(t *testing.T) {
	t.Parallel()
	a, b := newHarness(t), newHarness(t)
	startAPILender(t, a, approveAll{})
	got := joinWithInvite(t, a, b)
	if got.Mutual || got.Code != "not_lending" || !strings.Contains(got.Error, "not running") {
		t.Fatalf("join = %+v", got)
	}
	startAPILender(t, b, approveAll{})
	var out joinResult
	b.apiJSON(t, &out, "api", "peer", "pair-back", "--peer", peersOf(t, b)[0].ID)
	if !out.Mutual {
		t.Fatalf("pair-back = %+v", out)
	}
	if len(peersOf(t, a)) != 2 || len(peersOf(t, b)) != 2 {
		t.Errorf("peers = %+v / %+v", peersOf(t, a), peersOf(t, b))
	}
}
