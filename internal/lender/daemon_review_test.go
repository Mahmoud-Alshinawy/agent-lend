package lender

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestDaemonStart_DoesNotDeadlockWithPersistedActiveAndExpiredLeases(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	past := now.Add(-10 * time.Minute)
	future := now.Add(2 * time.Hour)

	store := NewLeaseStore(paths.LeasesPath())
	if err := store.Save([]LeaseRecord{
		{
			ID:        "lease-expired",
			PeerID:    "peer-1",
			Agent:     "claude",
			Mode:      protocol.ModeProxy,
			State:     protocol.LeaseActive,
			CreatedAt: now.Add(-1 * time.Hour),
			ExpiresAt: &past,
		},
		{
			ID:        "lease-active",
			PeerID:    "peer-1",
			Agent:     "claude",
			Mode:      protocol.ModeProxy,
			State:     protocol.LeaseActive,
			CreatedAt: now.Add(-5 * time.Minute),
			ExpiresAt: &future,
		},
	}); err != nil {
		t.Fatal(err)
	}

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

	started := make(chan error, 1)
	go func() {
		started <- d.Start(context.Background())
	}()

	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("Server.Start failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Server.Start deadlocked with persisted active/expired leases")
	}
	defer func() {
		_ = d.Stop()
	}()

	expRec, ok := d.quota.GetLease("lease-expired")
	if !ok || expRec.State != protocol.LeaseExpired {
		t.Fatalf("lease-expired state = %v (ok=%v), want expired", expRec.State, ok)
	}
	actRec, ok := d.quota.GetLease("lease-active")
	if !ok || actRec.State != protocol.LeaseActive {
		t.Fatalf("lease-active state = %v (ok=%v), want active", actRec.State, ok)
	}
}
