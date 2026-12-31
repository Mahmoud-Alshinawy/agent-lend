package lender

import (
	"context"
	"path/filepath"
	"sync"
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
	d, err := NewServer(ServerOptions{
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
	d.touchPeerLastSeen(borrower, "")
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

// A friend that keeps reconnecting must not undo what the CLI saves.
func TestDaemon_ReconnectsDoNotUndoUntrust(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	d, err := NewServer(ServerOptions{Config: cfg, Paths: paths, Platform: &fakePlatform{baseDir: filepath.Join(tmp, "eph")}})
	if err != nil {
		t.Fatal(err)
	}
	peer, _, err := d.addPairedPeer("mallory", "", protocol.EndpointInfo{})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					// Never seen, so every login writes.
					d.touchPeerLastSeen(peer, "")
				}
			}
		}()
	}
	for i := range 40 {
		var policy *config.AutoApprovePolicy
		if i%2 == 0 {
			policy = &config.AutoApprovePolicy{Enabled: true}
		}
		if err := config.UpdatePeers(paths.PeersPath(), func(s *config.PeerStore) (bool, error) {
			p, _ := s.GetByID(peer.ID)
			p.AutoApprove = policy
			return true, s.Upsert(p)
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		if live, ok := d.lookupLivePeer(peer.ID); !ok || (live.AutoApprove != nil) != (policy != nil) {
			t.Fatalf("change %d was lost: %+v", i, live)
		}
	}
	close(stop)
	wg.Wait()
}

func TestDaemon_LastSeenIsNotSavedOnEveryLogin(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")}
	d, err := NewServer(ServerOptions{Config: config.DefaultLenderConfig(), Paths: paths, Platform: &fakePlatform{baseDir: filepath.Join(tmp, "eph")}})
	if err != nil {
		t.Fatal(err)
	}
	peer, _, err := d.addPairedPeer("friend", "", protocol.EndpointInfo{})
	if err != nil {
		t.Fatal(err)
	}
	seen := func() config.Peer {
		p, _ := d.lookupLivePeer(peer.ID)
		return p
	}
	d.touchPeerLastSeen(seen(), "")
	first := seen()
	d.touchPeerLastSeen(first, "")
	if again := seen(); first.LastSeenAt.IsZero() || !again.LastSeenAt.Equal(first.LastSeenAt) {
		t.Errorf("last seen %v, then %v; want one save", first.LastSeenAt, again.LastSeenAt)
	}
	// The first login that shows a key is saved at once, and later ones do not change it.
	d.touchPeerLastSeen(first, "sha256:aa")
	d.touchPeerLastSeen(first, "sha256:bb")
	if p := seen(); p.SPKIPin != "sha256:aa" {
		t.Errorf("pin = %q", p.SPKIPin)
	}
}

func TestPairing_IgnoresAKeyThatIsOnlyClaimed(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	d, err := NewServer(ServerOptions{Config: cfg, Paths: paths, Platform: &fakePlatform{baseDir: filepath.Join(tmp, "eph")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()
	alice, _, err := d.addPairedPeer("alice", "sha256:alice", protocol.EndpointInfo{})
	if err != nil {
		t.Fatal(err)
	}
	code, _, _ := d.GeneratePairingCode()
	_, codec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = codec.WriteMessage(protocol.MsgPairRequest, "1", protocol.PairRequest{Code: code, PeerName: "alice", PeerSPKI: "sha256:alice"})
	env, err := codec.ReadEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := protocol.DecodePayload[protocol.PairResponse](env)
	other, ok := d.lookupLivePeer(resp.PeerID)
	if !ok || other.ID == alice.ID || other.SPKIPin != "" || other.Name != "alice (2)" {
		t.Errorf("claimed key gave %+v", other)
	}
	if p, _ := d.lookupLivePeer(alice.ID); p.TokenHash != alice.TokenHash {
		t.Error("alice's token was replaced")
	}
}
