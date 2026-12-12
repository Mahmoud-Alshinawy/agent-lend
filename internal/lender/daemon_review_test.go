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
			State:     protocol.LeaseActive,
			CreatedAt: now.Add(-1 * time.Hour),
			ExpiresAt: &past,
		},
		{
			ID:        "lease-active",
			PeerID:    "peer-1",
			Agent:     "claude",
			State:     protocol.LeaseActive,
			CreatedAt: now.Add(-5 * time.Minute),
			ExpiresAt: &future,
		},
	}); err != nil {
		t.Fatal(err)
	}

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

	started := make(chan error, 1)
	go func() {
		started <- d.Start(context.Background())
	}()

	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("Daemon.Start failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Daemon.Start deadlocked with persisted active/expired leases")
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

func TestTurnIDValidationAndIPCSanitization(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "../../evil", "a/b", `a\b`, "a..b", "turn with space", strings.Repeat("a", 129)} {
		if isValidTurnID(bad) {
			t.Errorf("isValidTurnID(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{"turn-1", "abc_123", "t.1-a_b"} {
		if !isValidTurnID(good) {
			t.Errorf("isValidTurnID(%q) = false, want true", good)
		}
	}

	dir := t.TempDir()
	ln, err := listenLocalIPC(dir, "../../../escape")
	if err != nil {
		t.Fatalf("listenLocalIPC: %v", err)
	}
	defer func() { _ = ln.Close() }()
	if strings.Contains(ln.addr, "..") {
		t.Fatalf("IPC addr escaped via traversal: %q", ln.addr)
	}
}

func TestStreamJSON_NoFalseAuth401OnAssistantText(t *testing.T) {
	t.Parallel()
	auth401Count := 0
	var deltas []string
	input := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"If you see 401 Unauthorized or OAuth token has expired, run claude login."}]}}`,
		`{"type":"result","is_error":false,"result":"If you see 401 Unauthorized or OAuth token has expired, run claude login."}`,
	}, "\n") + "\n"
	parseStreamJSON(strings.NewReader(input), streamHandlers{
		assistantText: func(s string) { deltas = append(deltas, s) },
		auth401:       func(string) { auth401Count++ },
	})
	if auth401Count != 0 {
		t.Fatalf("auth401 fired %d times on normal assistant text, want 0", auth401Count)
	}
	if len(deltas) == 0 {
		t.Fatal("expected assistant text")
	}

	// Real error result MUST still trigger auth401.
	parseStreamJSON(strings.NewReader(`{"type":"result","is_error":true,"result":"API Error: 401 OAuth token has expired"}`+"\n"), streamHandlers{
		auth401: func(string) { auth401Count++ },
	})
	if auth401Count != 1 {
		t.Fatalf("auth401 fired %d times on error result, want 1", auth401Count)
	}
}
