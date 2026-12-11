package lender

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// addPeerBehindDaemon writes a lender record the way `agent-lend join` does
// from a separate process while the daemon is running.
func addPeerBehindDaemon(t *testing.T, path, id string) {
	t.Helper()
	store, err := config.LoadPeers(path)
	if err != nil {
		store = config.NewPeerStore()
	}
	if err := store.Upsert(config.Peer{ID: id, Name: id, Role: config.RoleLender, Token: "tok-" + id, AddedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePeers(path, store); err != nil {
		t.Fatal(err)
	}
}

func assertPeers(t *testing.T, path string, ids ...string) {
	t.Helper()
	store, err := config.LoadPeers(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if _, ok := store.GetByID(id); !ok {
			t.Errorf("peers.json lost %s; has %+v", id, store.Peers)
		}
	}
}

func TestDaemon_PeerSavesKeepEntriesWrittenByOtherProcesses(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	d, err := NewDaemon(DaemonOptions{
		Config:   cfg,
		Paths:    paths,
		Platform: &fakePlatform{baseDir: filepath.Join(tmp, "eph"), outcome: platform.ApprovedOnce},
	})
	if err != nil {
		t.Fatal(err)
	}
	peersPath := paths.PeersPath()

	// Pairing save after `join` wrote a lender entry.
	addPeerBehindDaemon(t, peersPath, "lender-a")
	borrower, token, err := d.addPairedPeer("laptop", "", protocol.EndpointInfo{})
	if err != nil {
		t.Fatal(err)
	}
	assertPeers(t, peersPath, "lender-a", borrower.ID)

	// Last-seen save after another `join`.
	addPeerBehindDaemon(t, peersPath, "lender-b")
	d.touchPeerLastSeen(borrower.ID)
	assertPeers(t, peersPath, "lender-a", "lender-b", borrower.ID)

	store, err := config.LoadPeers(peersPath)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := store.GetByID(borrower.ID); p.LastSeenAt.IsZero() {
		t.Error("last-seen time was not saved")
	}
	// The daemon adopted the merged store and still authenticates the borrower.
	if _, ok := d.verifyPeerToken(protocol.AuthRequest{PeerID: borrower.ID, Token: token}); !ok {
		t.Error("borrower no longer authenticates after the merged save")
	}
	d.peersMu.RLock()
	n := len(d.peers.Peers)
	d.peersMu.RUnlock()
	if n != 3 {
		t.Errorf("in-memory store has %d peers, want 3", n)
	}
}
