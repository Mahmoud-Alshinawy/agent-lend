package main

import (
	"context"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
)

// likeOlderVersion drops the keys of borrower records: 0.3.5 saved none.
func likeOlderVersion(t *testing.T, machines ...*harness) {
	t.Helper()
	for _, h := range machines {
		if err := config.UpdatePeers(h.paths.PeersPath(), func(s *config.PeerStore) (bool, error) {
			for i := range s.Peers {
				if s.Peers[i].Role == config.RoleBorrower {
					s.Peers[i].SPKIPin = ""
				}
			}
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// upgradedPair is two machines paired both ways by an older version. a's
// default lender is b.
func upgradedPair(t *testing.T) (a, b *harness, da, db *daemon.Daemon) {
	t.Helper()
	a, b = newHarness(t), newHarness(t)
	da, db = startNamedLender(t, a, approveAll{}, "alice"), startNamedLender(t, b, approveAll{}, "bob")
	joinWithInvite(t, b, a)
	// Their first exchange of keys has passed; the next is minutes away.
	time.Sleep(2500 * time.Millisecond)
	likeOlderVersion(t, a, b)
	return a, b, da, db
}

func TestPeers_PairingAgainAfterAnUpgradeKeepsNamesAndRecords(t *testing.T) {
	t.Parallel()
	for name, join := range map[string]func(t *testing.T, a, b *harness){
		"friend joins": func(t *testing.T, a, b *harness) { joinWithInvite(t, a, b) },
		"owner joins":  func(t *testing.T, a, b *harness) { joinWithInvite(t, b, a) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b, da, db := upgradedPair(t)
			before := peersOf(t, a)
			join(t, a, b)
			for _, side := range []struct {
				h    *harness
				key  string
				name string
			}{{a, db.SPKIPin(), "bob"}, {b, da.SPKIPin(), "alice"}} {
				peers := peersOf(t, side.h)
				if len(peers) != 2 {
					t.Errorf("%d records of %s, want 2", len(peers), side.name)
				}
				for _, p := range peers {
					if p.Name != side.name || p.SPKIPin != side.key {
						t.Errorf("record = %s %q with key %q, want %q with %q", p.Role, p.Name, p.SPKIPin, side.name, side.key)
					}
				}
			}
			for _, p := range before {
				if p.Role != config.RoleBorrower {
					continue
				}
				if now, ok := storeOf(peersOf(t, a)).GetByID(p.ID); !ok || now.TokenHash == p.TokenHash {
					t.Error("the old borrower record was not the one updated, or its token still works")
				}
			}
			cfg, err := config.LoadBorrowerConfig(a.paths.BorrowerConfigPath())
			if err != nil {
				t.Fatal(err)
			}
			if p, err := borrower.FindLender(a.paths.PeersPath(), "", cfg.DefaultPeer); err != nil || p.SPKIPin != db.SPKIPin() {
				t.Errorf("default lender %q = %+v, %v", cfg.DefaultPeer, p, err)
			}
		})
	}
}

func storeOf(peers []config.Peer) *config.PeerStore { return &config.PeerStore{Peers: peers} }

// Only the token proves that a record without a key is the same machine.
func TestPeers_StrangerCannotTakeAnOldRecord(t *testing.T) {
	t.Parallel()
	a, _, _, db := upgradedPair(t)
	before := peersOf(t, a)
	mallory := newHarness(t)
	dm := startNamedLender(t, mallory, approveAll{}, "bob")
	joinWithInvite(t, a, mallory)
	joinWithInvite(t, mallory, a)
	after := storeOf(peersOf(t, a))
	for _, p := range before {
		if got, ok := after.GetByID(p.ID); !ok || got.Name != "bob" || got.SPKIPin != p.SPKIPin || got.TokenHash != p.TokenHash || got.Token != p.Token {
			t.Errorf("record of bob = %+v, was %+v", got, p)
		}
	}
	asLender, asBorrower := recordsOf(t, a, dm.SPKIPin())
	if asLender.Name != "bob (2)" || asBorrower.Name != "bob (2)" {
		t.Errorf("the other bob is saved as %q and %q, want bob (2)", asLender.Name, asBorrower.Name)
	}
	if p, err := borrower.FindLender(a.paths.PeersPath(), "bob", ""); err != nil || p.SPKIPin != db.SPKIPin() {
		t.Errorf("bob = %+v, %v", p, err)
	}
}

// A friend that only borrows runs no daemon, so its commands show its key.
func TestPeers_OrdinaryCommandShowsTheKey(t *testing.T) {
	t.Parallel()
	a, b := newHarness(t), newHarness(t)
	da := startNamedLender(t, a, approveAll{}, "alice")
	code, _, err := da.GeneratePairingCode()
	if err != nil {
		t.Fatal(err)
	}
	ep := borrower.Endpoints{LAN: da.Addr(), SPKIPin: da.SPKIPin()}
	lender, err := borrower.Join(context.Background(), ep, code, "bob", "", borrower.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := borrower.SaveLender(b.paths.PeersPath(), lender); err != nil {
		t.Fatal(err)
	}
	if p := peersOf(t, a)[0]; p.SPKIPin != "" {
		t.Fatalf("setup: record has a key: %+v", p)
	}
	if code := b.run(t, "", "api", "peers", "probe"); code != exitOK {
		t.Fatal(b.stderr.String())
	}
	_, pin, err := borrower.Identity(b.paths, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := peersOf(t, a); len(got) != 1 || got[0].SPKIPin != pin {
		t.Errorf("records = %+v, want one with key %s", got, pin)
	}
}

// Once one machine learns that the other was upgraded, it shows its own key
// without waiting for the next sync.
func TestPeers_UpgradedMachinesExchangeKeysAtOnce(t *testing.T) {
	t.Parallel()
	a, b, da, db := upgradedPair(t)
	if code := b.run(t, "", "api", "peers", "probe"); code != exitOK {
		t.Fatal(b.stderr.String())
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, onA := recordsOf(t, a, db.SPKIPin())
		_, onB := recordsOf(t, b, da.SPKIPin())
		if onA.ID != "" && onB.ID != "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("keys not exchanged: %+v, %+v", peersOf(t, a), peersOf(t, b))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
