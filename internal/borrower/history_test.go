package borrower

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHistoryBookCRUDPruningAndCorruption(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hb := NewHistoryBook(dir)

	if list, err := hb.List(); err != nil || len(list) != 0 {
		t.Fatalf("initial List() = %v, %v", list, err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	e1, err := hb.Upsert(BorrowedSession{
		Agent:          "claude",
		Mode:           "proxy",
		PeerID:         "peer-1",
		PeerName:       "alice\x1b[31m-evil",
		LeaseID:        "lease-1",
		Model:          "claude-sonnet-4-6",
		WorkingDir:     "/tmp/proj-a",
		StartedAt:      now.Add(-2 * time.Hour),
		LastUsedAt:     now.Add(-2 * time.Hour),
		LeaseState:     "active",
		AgentSessionID: "11111111-1111-4111-8111-111111111111",
		ResumeKind:     ResumeSessionID,
		Title:          "fix\x1b]0;pwn\x07bug",
	})
	if err != nil {
		t.Fatalf("Upsert e1 error = %v", err)
	}
	if strings.Contains(e1.PeerName, "\x1b") || strings.Contains(e1.Title, "\x1b") {
		t.Fatalf("escape sequences not stripped: %+v", e1)
	}

	// Resuming the same AgentSessionID in the same cwd deduplicates rather than creating a duplicate row.
	e1Updated, err := hb.Upsert(BorrowedSession{
		Agent:          "claude",
		Mode:           "proxy",
		PeerID:         "peer-1",
		PeerName:       "alice",
		LeaseID:        "lease-2",
		WorkingDir:     "/tmp/proj-a",
		StartedAt:      now.Add(-10 * time.Minute),
		LastUsedAt:     now.Add(-5 * time.Minute),
		LeaseState:     "active",
		AgentSessionID: "11111111-1111-4111-8111-111111111111",
		ResumeKind:     ResumeSessionID,
	})
	if err != nil {
		t.Fatalf("Upsert e1Updated error = %v", err)
	}
	if e1Updated.ID != e1.ID || !e1Updated.StartedAt.Equal(e1.StartedAt) || e1Updated.LeaseID != "lease-2" {
		t.Fatalf("dedup mismatch: got %+v, prev %+v", e1Updated, e1)
	}

	e2, err := hb.Upsert(BorrowedSession{
		Agent:      "codex",
		Mode:       "proxy",
		PeerID:     "peer-2",
		PeerName:   "bob",
		LeaseID:    "lease-3",
		WorkingDir: "/tmp/proj-b",
		StartedAt:  now.Add(-1 * time.Hour),
		LastUsedAt: now,
		LeaseState: "active",
	})
	if err != nil {
		t.Fatalf("Upsert e2 error = %v", err)
	}

	list, err := hb.List()
	if err != nil || len(list) != 2 || list[0].ID != e2.ID || list[1].ID != e1.ID {
		t.Fatalf("List() = %+v, err=%v", list, err)
	}

	if err := hb.MarkLeaseEnded("lease-3", now); err != nil {
		t.Fatalf("MarkLeaseEnded error = %v", err)
	}
	list, _ = hb.List()
	if list[0].LeaseState != "ended" || list[0].EndedAt == nil {
		t.Fatalf("MarkLeaseEnded did not update entry: %+v", list[0])
	}

	ok, err := hb.Delete(e2.ID)
	if err != nil || !ok {
		t.Fatalf("Delete(%s) = %v, %v", e2.ID, ok, err)
	}
	list, _ = hb.List()
	if len(list) != 1 || list[0].ID != e1.ID {
		t.Fatalf("after Delete List() = %+v", list)
	}

	// Corrupt JSON must be quarantined and recovered cleanly.
	if err := os.WriteFile(hb.path, []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err = hb.List()
	if err != nil || len(list) != 0 {
		t.Fatalf("List() after corruption = %+v, %v", list, err)
	}
	matches, _ := filepath.Glob(hb.path + ".corrupt.*")
	if len(matches) != 1 {
		t.Fatalf("expected 1 corrupt backup file, got %v", matches)
	}

	if err := hb.Clear(); err != nil {
		t.Fatalf("Clear() error = %v", err)
	}
}

func TestHistoryBookConcurrentWritesAndPruning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hb := NewHistoryBook(dir)

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := hb.Upsert(BorrowedSession{
				Agent:      "codex",
				Mode:       "proxy",
				PeerID:     "p1",
				PeerName:   "lender",
				LeaseID:    "lease",
				WorkingDir: "/tmp/w",
				LastUsedAt: time.Now().UTC().Add(time.Duration(i) * time.Second),
				LeaseState: "ended",
			})
			if err != nil {
				t.Errorf("concurrent Upsert %d error = %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	list, err := hb.List()
	if err != nil || len(list) != 16 {
		t.Fatalf("concurrent writes got %d entries (err=%v), want 16", len(list), err)
	}

	// Prune keeps active entries over older ended entries.
	base := time.Now().UTC()
	var many []BorrowedSession
	for i := range maxHistoryEntries + 20 {
		state := "ended"
		if i == 0 {
			state = "active" // oldest timestamp, but active
		}
		many = append(many, BorrowedSession{
			ID:         "h-" + string(rune('a'+i%26)) + time.Duration(i).String(),
			LeaseState: state,
			LastUsedAt: base.Add(time.Duration(i) * time.Second),
		})
	}
	sortHistorySessions(many)
	pruned := pruneHistorySessions(many, maxHistoryEntries)
	if len(pruned) != maxHistoryEntries {
		t.Fatalf("pruned len = %d, want %d", len(pruned), maxHistoryEntries)
	}
	foundActive := false
	for _, s := range pruned {
		if s.LeaseState == "active" {
			foundActive = true
		}
	}
	if !foundActive {
		t.Fatal("pruneHistorySessions dropped an active entry before ended entries")
	}
}

func TestExtractAndCaptureCodexRollout(t *testing.T) {
	t.Parallel()
	id, ok := ExtractCodexRolloutUUID("/a/b/rollout-2026-12-13T02-16-12-01a26c8a-e9b5-7001-ad4c-27654b87b1b4.jsonl")
	if !ok || id != "01a26c8a-e9b5-7001-ad4c-27654b87b1b4" {
		t.Fatalf("ExtractCodexRolloutUUID() = (%q, %v)", id, ok)
	}
	for _, bad := range []string{
		"other-01a26c8a-e9b5-7001-ad4c-27654b87b1b4.jsonl",
		"rollout-not-a-uuid.jsonl",
		"rollout-01a26c8a-e9b5-7001-ad4c-27654b87b1b4.txt",
	} {
		if got, ok := ExtractCodexRolloutUUID(bad); ok {
			t.Errorf("ExtractCodexRolloutUUID(%q) unexpectedly matched %q", bad, got)
		}
	}

	codexHome := t.TempDir()
	dayDir := filepath.Join(codexHome, "sessions", "2026", "12", "17")
	if err := os.MkdirAll(dayDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(dayDir, "rollout-2026-12-16T01-00-00-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa.jsonl")
	newFile := filepath.Join(dayDir, "rollout-2026-12-17T04-00-00-bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb.jsonl")
	if err := os.WriteFile(oldFile, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-time.Hour)
	_ = os.Chtimes(oldFile, oldTime, oldTime)

	started := time.Now()
	if err := os.WriteFile(newFile, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := CaptureCodexRollout(codexHome, started)
	if got != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" {
		t.Fatalf("CaptureCodexRollout() = %q, want bbbbbbbb-...", got)
	}
}

func TestMatchOpenCodeSessionJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	raw := []byte(`[
		{"id":"ses_other_dir","title":"Other","updated":` + jsonInt64(now.UnixMilli()) + `,"directory":"/nonexistent/other"},
		{"id":"ses_old","title":"Old","updated":` + jsonInt64(now.Add(-time.Hour).UnixMilli()) + `,"directory":` + jsonString(dir) + `},
		{"id":"ses_match","title":"Fix\u001b[31m Bug","updated":` + jsonInt64(now.UnixMilli()) + `,"directory":` + jsonString(dir) + `}
	]`)
	id, title := matchOpenCodeSessionJSON(raw, dir, now.Add(-5*time.Second))
	if id != "ses_match" || title != "Fix Bug" {
		t.Fatalf("matchOpenCodeSessionJSON() = (%q, %q), want (ses_match, Fix Bug)", id, title)
	}
}

func jsonInt64(v int64) string {
	return string([]byte(strings.TrimSpace(time.Duration(v).String()[:0]))) + formatInt64(v)
}

func formatInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func jsonString(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}
