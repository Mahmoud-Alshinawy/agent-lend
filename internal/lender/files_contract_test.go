package lender

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-lend/agent-lend/internal/config"
)

func canonicalJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// The lender's saved files, by literal name and JSON: leases must survive an
// upgrade. Every field of a record is set, so none can be renamed unnoticed.
func TestFilesContract_LenderFiles(t *testing.T) {
	t.Parallel()
	const (
		at      = `"2026-01-02T03:04:05Z"`
		window  = `{"peak_at":` + at + `,"used_pct":12.5,"resets_at":` + at + `,"observed_at":` + at + `}`
		windows = `{"five_hour":` + window + `,"seven_day":` + window + `}`
		leases  = `{"version":1,"usd_blocked":true,"windows":{"codex":` + windows + `},"leases":[
			{"balance":{"version":1,"sequence":2,"limit":3,"confirmed":4,"calculated":5,"reserved":6,"uncertain":7},
			 "holds":[{"id":1,"amount":2},{"id":0,"amount":0},{"id":0,"amount":0},{"id":0,"amount":0}],
			 "id":"l1","peer_id":"p1","agent":"codex","provider":"p","model":"m","opencode_go_key_fingerprint":"f","mode":"proxy","state":"paused","pause_cause":"lender_reserve",
			 "private":true,"stop_at_weekly_reset":true,"weekly_cap_pct":1.5,"five_hour_cap_pct":2.5,"max_usd":3.5,"max_turns":4,"max_tokens":5,
			 "used_weekly_pct":6.5,"last_pct":7.5,"last_resets_at":` + at + `,"used_five_hour_pct":8.5,"five_hour_resets_at":` + at + `,"used_usd":9.5,"used_turns":10,
			 "used_input_tokens":11,"used_output_tokens":12,"token_usage":{"requests":1,"input":2,"output":3},"last_activity_at":` + at + `,"pending_unit":2,
			 "pending_weekly_cost":13.5,"pending_five_hour_cost":14.5,"pending_weekly_requests":15,"pending_five_hour_requests":16,"missing_five_hour":1,"missing_weekly":2,
			 "created_at":` + at + `,"updated_at":` + at + `,"expires_at":` + at + `,"ended_at":` + at + `}]}`
		conversations = `{"version":1,"conversations":[{"lease_id":"l1","session_id":"s1","claude_session_id":"c1","updated_at":` + at + `}]}`
	)
	same := func(name string, v any, golden string) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := canonicalJSON(t, raw), canonicalJSON(t, []byte(golden)); got != want {
			t.Errorf("%s JSON changed\n got %s\nwant %s", name, got, want)
		}
	}
	paths := config.Paths{DataDir: t.TempDir()}
	write := func(name, raw string) string {
		t.Helper()
		p := filepath.Join(paths.DataDir, name)
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	path := write("leases.json", leases)
	store := NewLeaseStore(paths.LeasesPath())
	file, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.save(file); err != nil {
		t.Fatal(err)
	}
	var saved any
	if err := config.ReadJSON(path, &saved); err != nil {
		t.Fatal(err)
	}
	same("leases.json", saved, leases)

	var doc rateSnapshotDoc
	if err := config.ReadJSON(write("ratelimits.json", windows), &doc); err != nil {
		t.Fatal(err)
	}
	same("ratelimits.json", doc, windows)
	var conv conversationsDoc
	if err := config.ReadJSON(write("conversations.json", conversations), &conv); err != nil {
		t.Fatal(err)
	}
	same("conversations.json", conv, conversations)
	if cs, err := loadConversationStore(paths.DataDir); err != nil || len(cs.byID) != 1 {
		t.Errorf("conversations.json was not loaded: %+v, %v", cs, err)
	}
	if rateSnapshotFile != "ratelimits.json" {
		t.Errorf("rate snapshot file = %q", rateSnapshotFile)
	}
}
