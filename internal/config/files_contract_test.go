package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Saved files must stay readable by, and written for, installed versions.
// File names and JSON are literals on purpose.

func TestFilesContract_Names(t *testing.T) {
	t.Parallel()
	p := Paths{ConfigDir: "cfg", DataDir: "data"}
	for _, c := range []struct{ got, dir, name string }{
		{p.LenderConfigPath(), "cfg", "lender.json"},
		{p.BorrowerConfigPath(), "cfg", "borrower.json"},
		{p.PeersPath(), "cfg", "peers.json"},
		{p.PendingUnpairPath(), "cfg", "pending_unpair.json"},
		{p.geminiPath(), "cfg", "gemini.key"},
		{p.LeasesPath(), "data", "leases.json"},
		{p.BorrowedHistoryPath(), "data", "borrowed_history.json"},
		{p.AuditLogPath(), "data", "audit.log"},
		{p.CertPath(), "data", "cert.pem"},
		{p.KeyPath(), "data", "key.pem"},
	} {
		if want := filepath.Join(c.dir, c.name); c.got != want {
			t.Errorf("path = %q, want %q", c.got, want)
		}
	}
	none := func() (string, error) { return "base", nil }
	got, err := resolvePaths("linux", func(string) string { return "" }, none, none)
	if err != nil || filepath.Base(got.ConfigDir) != "agent-lend" || filepath.Base(got.DataDir) != "agent-lend" {
		t.Errorf("directories = %+v, %v; want both named agent-lend", got, err)
	}
}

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

func TestFilesContract_LoadSaveKeepsJSON(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, golden string
		copy         func(from, to string) error
	}{
		{"peers", `{"version":1,"peers":[
			{"id":"peer-l","name":"lender box","role":"lender","endpoints":{"lan":"192.0.2.1:7433","tailscale":"box.ts.net:7433"},"spki_pin":"pin","token":"secret",
			 "added_at":"2026-01-02T03:04:05Z","last_seen_at":"2026-01-03T03:04:05Z"},
			{"id":"peer-b","name":"laptop","role":"borrower","endpoints":{},"token_hash":"2bb80d537b1da3e38bd30361aa855686bde0eacd7162fef6a25fe97bf527a25b",
			 "added_at":"2026-01-02T03:04:05Z","last_seen_at":"2026-01-03T03:04:05Z","revoked":true,
			 "auto_approve":{"enabled":true,"max_hours":2.5,"max_five_hour_pct":10,"max_weekly_pct":5,"max_usd":1.5,"max_turns":7,"allowed_agents":["claude"]}}]}`,
			func(from, to string) error {
				s, err := LoadPeers(from)
				if err != nil {
					return err
				}
				return SavePeers(to, s)
			}},
		{"lender", `{"listen_addr":"127.0.0.1:1","display_name":"box","reserve_pct":30,"max_concurrent_sessions":3,"default_lease_duration":"1h0m0s","max_lease_duration":"12h0m0s",
			"approval_timeout":"45s","claude_binary":"claude","codex_binary":"codex","opencode_binary":"opencode","antigravity_binary":"agy","allow_experimental_agents":true,
			"allowed_opencode_providers":["openai"],"opencode_provider_endpoints":{"groq":{"base_url":"https://api.groq.com/openai/v1","wire":"openai"}},"opencode_go_enabled":true,
			"auto_approve_trusted":true,"allowed_models":["m"],"summary_on_cutoff":true,"share_usage_summary":false}`,
			func(from, to string) error {
				c, err := LoadLenderConfig(from)
				if err != nil {
					return err
				}
				return SaveLenderConfig(to, c)
			}},
		{"borrower", `{"display_name":"laptop","default_peer":"box","connect_timeout":"10s","default_lease_duration":"1h0m0s","prefer_tailscale":true}`,
			func(from, to string) error {
				c, err := LoadBorrowerConfig(from)
				if err != nil {
					return err
				}
				return SaveBorrowerConfig(to, c)
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
			if err := os.WriteFile(from, []byte(c.golden), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := c.copy(from, to); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(to)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := canonicalJSON(t, raw), canonicalJSON(t, []byte(c.golden)); got != want {
				t.Errorf("saved JSON changed\n got %s\nwant %s", got, want)
			}
		})
	}
}
