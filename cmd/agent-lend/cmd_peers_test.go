package main

import (
	"context"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// recordsOf returns h's records of the machine with key pin, by role.
func recordsOf(t *testing.T, h *harness, pin string) (asLender, asBorrower config.Peer) {
	t.Helper()
	seen := map[config.PeerRole]bool{}
	for _, p := range peersOf(t, h) {
		if p.SPKIPin != pin {
			continue
		}
		if seen[p.Role] {
			t.Fatalf("two %s records of one machine: %+v", p.Role, peersOf(t, h))
		}
		seen[p.Role] = true
		if p.Role == config.RoleLender {
			asLender = p
		} else {
			asBorrower = p
		}
	}
	return asLender, asBorrower
}

func TestPeers_FriendCannotTakeAnotherFriendsName(t *testing.T) {
	t.Parallel()
	victim, alice, mallory := newHarness(t), newHarness(t), newHarness(t)
	startNamedLender(t, victim, approveAll{}, "victim")
	da := startNamedLender(t, alice, approveAll{}, "alice")
	dm := startNamedLender(t, mallory, approveAll{}, "Alice\u200b ")
	joinWithInvite(t, alice, victim)
	lenderBefore, borrowerBefore := recordsOf(t, victim, da.SPKIPin())
	if lenderBefore.Name != "alice" || borrowerBefore.Name != "alice" {
		t.Fatalf("alice is saved as %q and %q", lenderBefore.Name, borrowerBefore.Name)
	}

	joinWithInvite(t, victim, mallory)
	lenderAfter, borrowerAfter := recordsOf(t, victim, da.SPKIPin())
	if lenderAfter.Token != lenderBefore.Token || lenderAfter.Name != "alice" || borrowerAfter.TokenHash != borrowerBefore.TokenHash || borrowerAfter.Name != "alice" {
		t.Fatalf("alice's records changed: %+v, %+v", lenderAfter, borrowerAfter)
	}
	asLender, asBorrower := recordsOf(t, victim, dm.SPKIPin())
	if asLender.Name != "Alice (2)" || asBorrower.Name != "Alice (2)" {
		t.Fatalf("mallory is saved as %q and %q", asLender.Name, asBorrower.Name)
	}
	if p, err := borrower.FindLender(victim.paths.PeersPath(), "alice", ""); err != nil || p.SPKIPin != da.SPKIPin() {
		t.Errorf("alice now means %+v, %v", p, err)
	}

	// Commands reach the friend that has the name.
	if code := victim.run(t, "", "peers", "trust", "alice", "--hours", "1"); code != exitOK {
		t.Fatal(victim.stderr.String())
	}
	_, trusted := recordsOf(t, victim, da.SPKIPin())
	_, other := recordsOf(t, victim, dm.SPKIPin())
	if trusted.AutoApprove == nil || other.AutoApprove != nil {
		t.Errorf("trust alice: alice %+v, mallory %+v", trusted.AutoApprove, other.AutoApprove)
	}
	if code := victim.run(t, "", "peers", "remove", "alice (2)"); code != exitOK {
		t.Fatal(victim.stderr.String())
	}
	if left := peersOf(t, victim); len(left) != 2 || left[0].SPKIPin != da.SPKIPin() || left[1].SPKIPin != da.SPKIPin() {
		t.Errorf("after removing mallory: %+v", left)
	}
}

func TestPeers_RenamedFriendKeepsItsSavedName(t *testing.T) {
	t.Parallel()
	victim, alice, mallory := newHarness(t), newHarness(t), newHarness(t)
	startNamedLender(t, victim, approveAll{}, "victim")
	da := startNamedLender(t, alice, approveAll{}, "alice")
	dm := startNamedLender(t, mallory, approveAll{}, "mallory")
	joinWithInvite(t, alice, victim)
	joinWithInvite(t, victim, mallory)

	for _, name := range []string{"alice", "someone new"} {
		if err := dm.Stop(); err != nil {
			t.Fatal(err)
		}
		dm = startNamedLender(t, mallory, approveAll{}, name)
		toVictim, err := borrower.FindLender(mallory.paths.PeersPath(), "victim", "")
		if err != nil {
			t.Fatal(err)
		}
		var out joinResult
		mallory.apiJSON(t, &out, "api", "peer", "pair-back", "--peer", toVictim.ID)
		if !out.Mutual {
			t.Fatalf("pair-back = %+v", out)
		}
		if p, _ := recordsOf(t, victim, dm.SPKIPin()); p.Name != "mallory" {
			t.Errorf("mallory renamed itself to %q on the victim", p.Name)
		}
		if p, _ := recordsOf(t, victim, da.SPKIPin()); p.Name != "alice" || p.Token == "" {
			t.Errorf("alice's record = %+v", p)
		}
	}
}

func TestPeers_PairingAgainUpdatesAndRemoveDropsEveryRecord(t *testing.T) {
	t.Parallel()
	a, b := newHarness(t), newHarness(t)
	startNamedLender(t, a, approveAll{}, "a")
	db := startNamedLender(t, b, approveAll{}, "b")
	joinWithInvite(t, a, b)
	if code := a.run(t, "", "peers", "trust", "b", "--hours", "1"); code != exitOK {
		t.Fatal(a.stderr.String())
	}
	oldToken, err := borrower.FindLender(b.paths.PeersPath(), "a", "")
	if err != nil {
		t.Fatal(err)
	}
	_, before := recordsOf(t, a, db.SPKIPin())

	// Once in each direction.
	joinWithInvite(t, a, b)
	joinWithInvite(t, b, a)
	if na, nb := len(peersOf(t, a)), len(peersOf(t, b)); na != 2 || nb != 2 {
		t.Fatalf("%d and %d records after pairing again, want 2 and 2", na, nb)
	}
	_, after := recordsOf(t, a, db.SPKIPin())
	if after.ID != before.ID || after.Name != "b" || after.AutoApprove == nil || after.TokenHash == before.TokenHash {
		t.Errorf("record after pairing again = %+v, was %+v", after, before)
	}
	if c, err := borrower.Connect(context.Background(), oldToken, borrower.DialOptions{}); err == nil {
		_ = c.Close()
		t.Error("the replaced token still works")
	}

	if code := a.run(t, "", "peers", "remove", "b"); code != exitOK {
		t.Fatal(a.stderr.String())
	}
	if left := peersOf(t, a); len(left) != 0 {
		t.Errorf("records left after removing b: %+v", left)
	}
}

// Older versions pair without showing a certificate.
func TestPeers_OlderFriendKeepsOneName(t *testing.T) {
	t.Parallel()
	a, old := newHarness(t), newHarness(t)
	da := startNamedLender(t, a, approveAll{}, "a")
	dold := startNamedLender(t, old, approveAll{}, "old")
	reverseTo := func(h *harness, lenderSPKI string) *protocol.ReverseInvite {
		inv := reverseInvite(context.Background(), h.paths, "", lenderSPKI)
		if inv == nil {
			t.Fatal("no reverse invite")
		}
		return inv
	}
	code, _, err := da.GeneratePairingCode()
	if err != nil {
		t.Fatal(err)
	}
	ep := borrower.Endpoints{LAN: da.Addr(), SPKIPin: da.SPKIPin()}
	if _, reverseErr, err := borrower.JoinMutual(context.Background(), ep, code, "old", "", reverseTo(old, ""), borrower.DialOptions{}); err != nil || reverseErr != nil {
		t.Fatal(err, reverseErr)
	}
	got := peersOf(t, a)
	if len(got) != 2 || got[0].Name != "old" || got[1].Name != "old" {
		t.Fatalf("a's records = %+v, want two called old", got)
	}

	// A reverse invite is bound to the lender it is handed to, so that lender is
	// recognised even though it shows no certificate.
	b := newHarness(t)
	startNamedLender(t, b, approveAll{}, "b")
	inv := reverseTo(b, dold.SPKIPin())
	ep = borrower.Endpoints{LAN: inv.LAN, SPKIPin: inv.SPKIPin}
	if _, err := borrower.Join(context.Background(), ep, inv.Code, "old", "", borrower.DialOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, asBorrower := recordsOf(t, b, dold.SPKIPin()); asBorrower.Name != "old" {
		t.Errorf("borrower record = %+v", asBorrower)
	}
}

func TestPeersTrust_AmbiguousNameListsChoices(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	store := config.NewPeerStore()
	_ = store.Upsert(config.Peer{ID: "peer-1", Name: "alice", Role: config.RoleBorrower, TokenHash: "h1"})
	_ = store.Upsert(config.Peer{ID: "peer-2", Name: "Alice ", Role: config.RoleBorrower, TokenHash: "h2", AutoApprove: &config.AutoApprovePolicy{Enabled: true}})
	if err := config.SavePeers(h.paths.PeersPath(), store); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"trust", "alice", "--hours", "1"}, {"untrust", "alice"}} {
		if code := h.run(t, "", append([]string{"peers"}, args...)...); code == exitOK {
			t.Errorf("%v acted on an ambiguous name", args)
		}
		if s := h.stderr.String(); !strings.Contains(s, "peer-1") || !strings.Contains(s, "peer-2") {
			t.Errorf("%v does not list the choices:\n%s", args, s)
		}
	}
	if code := h.run(t, "", "peers", "untrust", "peer-2"); code != exitOK {
		t.Fatal(h.stderr.String())
	}
	for _, p := range peersOf(t, h) {
		if p.AutoApprove != nil {
			t.Errorf("%s is trusted", p.ID)
		}
	}
}

func TestJoin_RenamedDefaultLenderStaysDefault(t *testing.T) {
	t.Parallel()
	a, b := newHarness(t), newHarness(t)
	var d *daemon.Daemon
	for _, name := range []string{"first name", "second name"} {
		if d != nil {
			_ = d.Stop()
		}
		d = startNamedLender(t, a, approveAll{}, name)
		joinWithInvite(t, a, b)
		cfg, err := config.LoadBorrowerConfig(b.paths.BorrowerConfigPath())
		if err != nil || cfg.DefaultPeer != name {
			t.Errorf("default peer = %q, %v; want %q", cfg.DefaultPeer, err, name)
		}
	}
}
