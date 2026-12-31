package borrower

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/config"
)

// The borrower's saved files, by literal name and JSON.
func TestFilesContract_BorrowerFiles(t *testing.T) {
	t.Parallel()
	const (
		peer   = `{"id":"peer-l","name":"box","role":"lender","endpoints":{"lan":"192.0.2.1:7433"},"spki_pin":"pin","token":"secret","added_at":"2026-01-02T03:04:05Z","last_seen_at":"2026-01-03T03:04:05Z"}`
		leases = `{"leases":[{"balance":{"version":1,"sequence":2,"limit":3,"confirmed":4,"calculated":5,"reserved":6,"uncertain":7},"lease_id":"l1","peer_id":"peer-l","peer_name":"box",
			"agent":"claude","granted_at":"2026-01-02T03:04:05Z","expires_at":"2099-01-02T03:04:05Z","session_id":"old","mode":"proxy","model":"m","provider":"p","allowed_models":["m"]}]}`
		history = `{"version":1,"sessions":[{"id":"h1","agent":"claude","provider":"p","source":"s","mode":"proxy","peer_id":"peer-l","peer_name":"box","lease_id":"l1","model":"m",
			"working_dir":"w","started_at":"2026-01-02T03:04:05Z","last_used_at":"2026-01-02T03:04:05Z","ended_at":"2026-01-02T03:04:05Z","lease_expires_at":"2099-01-02T03:04:05Z",
			"lease_state":"ended","usage":{"requests":1,"input_tokens":2,"output_tokens":3,"used_usd":4.5,"five_hour_pct":5.5,"weekly_pct":6.5},"agent_session_id":"a","resume_kind":"session-id","title":"t"}]}`
	)
	dir := t.TempDir()
	paths := config.Paths{ConfigDir: dir, DataDir: dir}
	write := func(name, raw string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string, v any) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatal(err)
		}
	}
	same := func(got any, golden string) {
		t.Helper()
		var want any
		if err := json.Unmarshal([]byte(golden), &want); err != nil {
			t.Fatal(err)
		}
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		if string(g) != string(w) {
			t.Errorf("saved JSON changed\n got %s\nwant %s", g, w)
		}
	}

	var lender config.Peer
	if err := json.Unmarshal([]byte(peer), &lender); err != nil {
		t.Fatal(err)
	}
	if err := QueueUnpair(paths, lender); err != nil {
		t.Fatal(err)
	}
	var pending struct {
		Version int              `json:"version"`
		Peers   []map[string]any `json:"peers"`
	}
	read("pending_unpair.json", &pending)
	if pending.Version != 1 || len(pending.Peers) != 1 {
		t.Fatalf("pending = %+v", pending)
	}
	if at := pending.Peers[0]["added_at"]; at == "2026-01-02T03:04:05Z" {
		t.Error("added_at must become the time of the removal: it starts the notice's 30 day life")
	}
	pending.Peers[0]["added_at"] = "2026-01-02T03:04:05Z"
	same(pending.Peers[0], peer)

	write("borrowed.json", leases)
	saved, err := NewLeaseBook(dir).List()
	if err != nil || len(saved) != 1 {
		t.Fatalf("leases = %+v, %v", saved, err)
	}
	if err := NewLeaseBook(dir).Add(saved[0]); err != nil {
		t.Fatal(err)
	}
	var book any
	read("borrowed.json", &book)
	// Releases with chat mode also saved a session_id.
	same(book, strings.Replace(leases, `"session_id":"old",`, "", 1))

	write("borrowed_history.json", history)
	hist := NewHistoryBook(dir)
	sessions, err := hist.List()
	if err != nil || len(sessions) != 1 {
		t.Fatalf("history = %+v, %v", sessions, err)
	}
	if _, err := hist.Upsert(sessions[0]); err != nil {
		t.Fatal(err)
	}
	var doc any
	read("borrowed_history.json", &doc)
	same(doc, history)
}
