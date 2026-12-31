package borrower

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
)

func lenderPeer(id, name string) config.Peer {
	return config.Peer{ID: id, Name: name, Role: config.RoleLender, Token: "tok-" + id, SPKIPin: "sha256:00" + id, AddedAt: time.Now()}
}

func TestSaveLender_ReplacesSameName(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "peers.json")
	if err := SaveLender(path, lenderPeer("p1", "Box")); err != nil {
		t.Fatal(err)
	}
	if err := SaveLender(path, lenderPeer("p2", "box")); err != nil {
		t.Fatal(err)
	}
	store, err := config.LoadPeers(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.Peers) != 1 || store.Peers[0].ID != "p2" {
		t.Fatalf("peers = %+v, want only p2", store.Peers)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 {
		t.Errorf("peers.json mode = %v, want 0600", perm)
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
