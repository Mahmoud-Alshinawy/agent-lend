package borrower

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
)

func lenderPeer(id, name string) config.Peer {
	return config.Peer{ID: id, Name: name, Role: config.RoleLender, Token: "tok-" + id, SPKIPin: "sha256:00" + id, AddedAt: time.Now()}
}

func TestAddLender_NameBelongsToItsFirstKey(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "peers.json")
	if err := SaveLender(path, lenderPeer("p1", "Box")); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"box", " BOX ", "B\u200box", "Box\u3164", "box (2)", "\u202eBox\x07"} {
		p := lenderPeer(fmt.Sprint("other", i), config.CleanPeerName(name))
		saved, _, err := AddLender(path, p)
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("(%d)", i+2); !strings.HasSuffix(saved.Name, want) {
			t.Errorf("%q was saved as %q, want %s", name, saved.Name, want)
		}
	}
	first, err := FindLender(path, "box", "")
	if err != nil || first.ID != "p1" || first.Name != "Box" || first.Token != "tok-p1" {
		t.Fatalf("box = %+v, %v; want the first lender unchanged", first, err)
	}
	if p, err := FindLender(path, "BOX (2)", ""); err != nil || p.ID != "other0" {
		t.Errorf("box (2) = %+v, %v", p, err)
	}

	// Pairing again replaces the record of that key and keeps its number.
	again := lenderPeer("other0", "box")
	again.ID, again.Token = "new-id", "new-token"
	saved, old, err := AddLender(path, again)
	if err != nil || saved.Name != "box (2)" || old != "box (2)" {
		t.Errorf("paired again as %q (was %q), %v", saved.Name, old, err)
	}
	// A friend that pairs back under a new name keeps the one it has.
	again.Name = "Box"
	if err := AddLenderFromFriend(path, again, ""); err != nil {
		t.Fatal(err)
	}
	again.Name = "free name"
	if err := AddLenderFromFriend(path, again, ""); err != nil {
		t.Fatal(err)
	}
	lenders, err := ListLenders(path)
	if err != nil || len(lenders) != 7 {
		t.Fatalf("%d lenders, %v; want 7", len(lenders), err)
	}
	if p, err := FindLenderByID(path, "new-id"); err != nil || p.Name != "box (2)" || p.Token != "new-token" {
		t.Errorf("record after pairing again = %+v, %v", p, err)
	}

	// The ID comes from the lender, so it must not reach another record either.
	thief := lenderPeer("thief", "thief")
	thief.ID = "p1"
	if err := SaveLender(path, thief); err == nil {
		t.Error("a lender with another key replaced p1 by sending its ID")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 {
		t.Errorf("peers.json mode = %v, want 0600", perm)
	}
}

// A friend paired by an older version has a borrower record without a key under
// the same name. It must not push the friend's lender record off its name.
func TestAddLender_OldRecordWithoutKeyDoesNotRenameFriend(t *testing.T) {
	t.Parallel()
	for name, add := range map[string]func(path string, p config.Peer) error{
		"join":      SaveLender,
		"pair back": func(path string, p config.Peer) error { return AddLenderFromFriend(path, p, "new") },
	} {
		path := filepath.Join(t.TempDir(), "peers.json")
		if err := SaveLender(path, lenderPeer("p1", "bob")); err != nil {
			t.Fatal(err)
		}
		if err := config.UpdatePeers(path, func(s *config.PeerStore) (bool, error) {
			_ = s.Upsert(config.Peer{ID: "old", Name: "bob", Role: config.RoleBorrower, TokenHash: "h"})
			return true, s.Upsert(config.Peer{ID: "new", Name: "bob (2)", Role: config.RoleBorrower, TokenHash: "h2"})
		}); err != nil {
			t.Fatal(err)
		}
		again := lenderPeer("p1", "bob")
		again.ID = "again"
		if err := add(path, again); err != nil {
			t.Fatal(err)
		}
		if p, err := FindLender(path, "bob", ""); err != nil || p.ID != "again" || p.Name != "bob" {
			t.Errorf("%s: bob = %+v, %v", name, p, err)
		}
		// Another machine still gets its own name.
		if err := add(path, lenderPeer("p2", "bob")); err != nil {
			t.Fatal(err)
		}
		if p, err := FindLenderByID(path, "p2"); err != nil || p.Name == "bob" {
			t.Errorf("%s: another machine = %+v, %v", name, p, err)
		}
	}
}

func TestFindLender(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	one := filepath.Join(dir, "one.json")
	two := filepath.Join(dir, "two.json")
	if err := SaveLender(one, lenderPeer("p1", "alpha")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []config.Peer{lenderPeer("p1", "alpha"), lenderPeer("p2", "beta")} {
		if err := SaveLender(two, p); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name, path, peer, fallback string
		wantID                     string
		wantErr                    bool
	}{
		{name: "no peers file", path: filepath.Join(dir, "none.json"), wantErr: true},
		{name: "single lender implicit", path: one, wantID: "p1"},
		{name: "ambiguous", path: two, wantErr: true},
		{name: "by name case-insensitive", path: two, peer: "BETA", wantID: "p2"},
		{name: "by id", path: two, peer: "p1", wantID: "p1"},
		{name: "fallback default", path: two, fallback: "beta", wantID: "p2"},
		{name: "unknown", path: two, peer: "gamma", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p, err := FindLender(tt.path, tt.peer, tt.fallback)
			if (err != nil) != tt.wantErr || (err == nil && p.ID != tt.wantID) {
				t.Errorf("FindLender = %+v, %v; want id %q err=%v", p, err, tt.wantID, tt.wantErr)
			}
		})
	}
}

func TestLeaseBook(t *testing.T) {
	t.Parallel()
	book := NewLeaseBook(t.TempDir())
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	future := now.Add(time.Hour)

	if _, ok, err := book.Latest(""); err != nil || ok {
		t.Fatalf("empty book Latest = %v, %v", ok, err)
	}
	for _, l := range []BorrowedLease{
		{LeaseID: "old", PeerID: "p1", GrantedAt: now.Add(-2 * time.Hour), ExpiresAt: &past},
		{LeaseID: "a", PeerID: "p1", GrantedAt: now.Add(-time.Hour), ExpiresAt: &future},
		{LeaseID: "b", PeerID: "p2", GrantedAt: now, ExpiresAt: &future},
	} {
		if err := book.Add(l); err != nil {
			t.Fatal(err)
		}
	}
	if l, ok, _ := book.Latest(""); !ok || l.LeaseID != "b" {
		t.Errorf("Latest(any) = %q", l.LeaseID)
	}
	if l, ok, _ := book.Latest("p1"); !ok || l.LeaseID != "a" {
		t.Errorf("Latest(p1) = %q", l.LeaseID)
	}
	if _, ok, _ := book.Find("old"); ok {
		t.Error("expired lease was kept after a later Add")
	}
	if err := book.Remove("a"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := book.Latest("p1"); ok {
		t.Error("removed lease still returned")
	}
}

func TestLeaseBook_LatestForAgent(t *testing.T) {
	t.Parallel()

	book := NewLeaseBook(t.TempDir())
	now := time.Now().UTC()
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)

	_ = book.Add(BorrowedLease{LeaseID: "l-claude", PeerID: "p1", Agent: "claude", GrantedAt: now.Add(-2 * time.Minute), ExpiresAt: &future})
	_ = book.Add(BorrowedLease{LeaseID: "l-codex", PeerID: "p1", Agent: "codex", GrantedAt: now.Add(-time.Minute), ExpiresAt: &future})
	_ = book.Add(BorrowedLease{LeaseID: "l-expired", PeerID: "p1", Agent: "opencode", GrantedAt: now, ExpiresAt: &past})

	got, ok, err := book.LatestForAgent("p1", "claude")
	if err != nil || !ok || got.LeaseID != "l-claude" {
		t.Fatalf("LatestForAgent(claude) = (%+v, %v, %v)", got, ok, err)
	}
	got, ok, err = book.LatestForAgent("p1", "codex")
	if err != nil || !ok || got.LeaseID != "l-codex" {
		t.Fatalf("LatestForAgent(codex) = (%+v, %v, %v)", got, ok, err)
	}
	if _, ok, _ := book.LatestForAgent("p1", "opencode"); ok {
		t.Fatal("expired opencode lease should not be returned")
	}
}

// Names an older version saved twice must not be resolved by position.
func TestFindLender_AmbiguousNameListsChoices(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "peers.json")
	if err := config.SavePeers(path, &config.PeerStore{Peers: []config.Peer{lenderPeer("p1", "alice"), lenderPeer("p2", "Alice")}}); err != nil {
		t.Fatal(err)
	}
	_, err := FindLender(path, "alice", "")
	if !errors.Is(err, config.ErrAmbiguousPeer) || !strings.Contains(err.Error(), "p1") || !strings.Contains(err.Error(), "p2") {
		t.Fatalf("err = %v, want both IDs", err)
	}
}

func TestLeaseBook_ConcurrentChangesAreKept(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	future := time.Now().Add(time.Hour)
	const n = 20
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A book of its own, as in another process.
			book := NewLeaseBook(dir)
			id := fmt.Sprint("lease", i)
			if err := book.Add(BorrowedLease{LeaseID: id, GrantedAt: time.Now(), ExpiresAt: &future}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	leases, err := NewLeaseBook(dir).List()
	if err != nil || len(leases) != n {
		t.Fatalf("%d leases, %v; want %d", len(leases), err, n)
	}
}

func TestForgetLender_LeavesANewerPairing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths := config.Paths{ConfigDir: dir, DataDir: dir}
	old := lenderPeer("p1", "box")
	renewed := old
	renewed.Token = "renewed"
	if err := SaveLender(paths.PeersPath(), renewed); err != nil {
		t.Fatal(err)
	}
	if err := ForgetLender(paths, old); err != nil {
		t.Fatal(err)
	}
	if _, err := FindLenderByID(paths.PeersPath(), "p1"); err != nil {
		t.Errorf("the new pairing was dropped: %v", err)
	}
	if err := ForgetLender(paths, renewed); err != nil {
		t.Fatal(err)
	}
	if _, err := FindLenderByID(paths.PeersPath(), "p1"); err == nil {
		t.Error("the lender is still saved")
	}
}
