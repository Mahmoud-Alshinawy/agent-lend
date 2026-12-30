package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/client"
	"github.com/agent-lend/agent-lend/internal/config"
)

// T3 Code parses this output. Expected JSON is literal on purpose, so that a
// renamed key or a changed type fails here. Values that differ on every run
// are replaced by <placeholders> before comparing.

var (
	timeValue = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)$`)
	yearOne   = "0001-01-01T00:00:00Z"
)

// golden compares got with the JSON text want. subs maps actual strings to
// placeholders.
func golden(t *testing.T, name string, got any, want string, subs map[string]string) {
	t.Helper()
	var walk func(any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			for k := range v {
				v[k] = walk(v[k])
			}
		case []any:
			for i := range v {
				v[i] = walk(v[i])
			}
		case string:
			if p, ok := subs[v]; ok && v != "" {
				return p
			}
			if v != yearOne && timeValue.MatchString(v) {
				return "<time>"
			}
		}
		return v
	}
	var w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%s: bad golden: %v", name, err)
	}
	g, _ := json.Marshal(walk(got))
	wb, _ := json.Marshal(w)
	if string(g) != string(wb) {
		t.Errorf("%s JSON changed\n got %s\nwant %s", name, g, wb)
	}
}

// api runs an api command that must succeed and returns its JSON.
func (h *harness) api(t *testing.T, args ...string) map[string]any {
	t.Helper()
	var v map[string]any
	h.apiJSON(t, &v, append([]string{"api"}, args...)...)
	return v
}

func (h *harness) write(t *testing.T, dir, name, raw string) {
	t.Helper()
	if err := h.paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	contractLender = `{"listen_addr":"127.0.0.1:0","display_name":"box","reserve_pct":30,"max_concurrent_sessions":2,"default_lease_duration":"2h0m0s","max_lease_duration":"24h0m0s",
		"approval_timeout":"1m0s","claude_binary":"claude","allow_experimental_agents":false,"allowed_opencode_providers":["openai"],"opencode_go_enabled":false,
		"auto_approve_trusted":false,"summary_on_cutoff":true}`
	contractBorrower = `{"display_name":"box","connect_timeout":"10s","default_lease_duration":"1h0m0s","prefer_tailscale":false}`
	// An unreachable lender and a revoked borrower with a trust rule.
	contractPeers = `{"version":1,"peers":[
		{"id":"gone","name":"friend","role":"lender","endpoints":{"lan":"127.0.0.1:1"},"spki_pin":"sha256:abababababababababababababababababababababababababababababababab","token":"secret","added_at":"2026-01-02T03:04:05Z","last_seen_at":"0001-01-01T00:00:00Z"},
		{"id":"b1","name":"laptop","role":"borrower","endpoints":{},"token_hash":"2bb80d537b1da3e38bd30361aa855686bde0eacd7162fef6a25fe97bf527a25b","added_at":"2026-01-02T03:04:05Z","last_seen_at":"0001-01-01T00:00:00Z",
		 "revoked":true,"auto_approve":{"enabled":true,"max_hours":2,"max_five_hour_pct":10,"max_weekly_pct":5,"max_usd":1.5,"max_turns":7,"allowed_agents":["claude"]}}]}`
	contractLeases = `{"leases":[
		{"lease_id":"l1","peer_id":"gone","peer_name":"friend","agent":"claude","granted_at":"2026-01-02T03:04:05Z","expires_at":"2099-01-02T03:04:05Z","session_id":"s1","mode":"proxy","model":"m","provider":"p","allowed_models":["m"]},
		{"lease_id":"old","peer_id":"gone","peer_name":"friend","granted_at":"2026-01-01T03:04:05Z","expires_at":"2026-01-02T03:04:05Z"}]}`
)

// Saved files in, JSON out, with no daemon and no reachable friend.
func TestAPIContract_Offline(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.write(t, h.paths.ConfigDir, "lender.json", contractLender)
	h.write(t, h.paths.ConfigDir, "borrower.json", contractBorrower)
	h.write(t, h.paths.ConfigDir, "peers.json", contractPeers)
	h.write(t, h.paths.DataDir, "borrowed.json", contractLeases)

	golden(t, "overview", h.api(t, "overview", "--skip-doctor"), `{"version":"dev","installed":true,
		"daemon":{"running":false,"service_installed":false,"status":null},
		"lender_config":`+contractLender+`,"borrower_config":`+contractBorrower+`,
		"peers":[
			{"id":"gone","name":"friend","role":"lender","endpoints":{"lan":"127.0.0.1:1"},"spki_pin":"sha256:abababababababababababababababababababababababababababababababab","added_at":"<time>","last_seen_at":"0001-01-01T00:00:00Z","revoked":false,"auto_approve":null},
			{"id":"b1","name":"laptop","role":"borrower","endpoints":{},"spki_pin":"","added_at":"<time>","last_seen_at":"0001-01-01T00:00:00Z","revoked":true,
			 "auto_approve":{"enabled":true,"max_hours":2,"max_five_hour_pct":10,"max_weekly_pct":5,"max_usd":1.5,"max_turns":7,"allowed_agents":["claude"]}}],
		"borrowed_leases":[{"lease_id":"l1","peer_id":"gone","peer_name":"friend","agent":"claude","granted_at":"<time>","expires_at":"<time>","session_id":"s1","mode":"proxy","model":"m","provider":"p","allowed_models":["m"]}],
		"doctor":[]}`, nil)

	// The other doctor checks depend on this machine; their keys do not.
	doctor := h.api(t, "overview")["doctor"].([]any)
	golden(t, "doctor check", doctor[0], `{"name":"config dir","severity":"ok","detail":"<dir>","fix":""}`, map[string]string{h.paths.ConfigDir: "<dir>"})
	for _, c := range doctor {
		c := c.(map[string]any)
		for _, k := range []string{"name", "severity", "detail", "fix"} {
			if _, ok := c[k].(string); !ok || len(c) != 4 {
				t.Errorf("doctor check = %v", c)
			}
		}
	}

	probe := h.api(t, "peers", "probe")
	dead := probe["peers"].([]any)[0].(map[string]any)
	if msg, _ := dead["error"].(string); msg == "" {
		t.Errorf("probe of an unreachable lender = %v", dead)
	}
	dead["error"] = "<os error>"
	golden(t, "probe", probe, `{"peers":[{"peer_id":"gone","name":"friend","online":false,"latency_ms":0,"error":"<os error>","agents":[]}]}`, nil)

	golden(t, "release", h.api(t, "release", "--lease", "l1"), `{"released":true,"lender_notified":false}`, nil)
	golden(t, "remove", h.api(t, "peer", "remove", "--peer", "gone"), `{"removed":true,"friend_notified":false}`, nil)
	if _, err := os.Stat(filepath.Join(h.paths.ConfigDir, "pending_unpair.json")); err != nil {
		t.Errorf("removal of an unreachable lender was not queued: %v", err)
	}

	want := `{"lender_config":` + strings.Replace(contractLender, `"reserve_pct":30`, `"reserve_pct":40`, 1) + `,"borrower_config":` + contractBorrower + `}`
	golden(t, "config set --key", h.api(t, "config", "set", "--key", "lender.reserve_pct", "--value", "40"), want, nil)
	want = strings.Replace(want, `"prefer_tailscale":false`, `"prefer_tailscale":true,"default_peer":"friend"`, 1)
	golden(t, "config set --json", h.api(t, "config", "set", "--json", `{"borrower":{"prefer_tailscale":true,"default_peer":"friend"}}`), want, nil)
}

func TestAPIContract_FreshMachine(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	rep := h.api(t, "overview", "--skip-doctor")
	delete(rep, "lender_config")
	delete(rep, "borrower_config")
	golden(t, "overview", rep, `{"version":"dev","installed":false,"daemon":{"running":false,"service_installed":false,"status":null},"peers":[],"borrowed_leases":[],"doctor":[]}`, nil)
	golden(t, "init", h.api(t, "init", "--name", "box", "--reserve", "30"), `{"initialized":true,
		"lender_config":{"listen_addr":":7433","display_name":"box","reserve_pct":30,"max_concurrent_sessions":2,"default_lease_duration":"2h0m0s","max_lease_duration":"24h0m0s",
			"approval_timeout":"1m0s","claude_binary":"claude","allow_experimental_agents":false,"allowed_opencode_providers":["anthropic","deepseek","openai","openrouter"],
			"opencode_go_enabled":false,"auto_approve_trusted":false,"summary_on_cutoff":true},
		"borrower_config":`+contractBorrower+`}`, nil)
	for _, name := range []string{"lender.json", "borrower.json"} {
		if _, err := os.Stat(filepath.Join(h.paths.ConfigDir, name)); err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{"cert.pem", "key.pem"} {
		if _, err := os.Stat(filepath.Join(h.paths.DataDir, name)); err != nil {
			t.Error(err)
		}
	}
}

func TestAPIContract_Errors(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	const noDaemon = "lender daemon is not running (start it with `agent-lend daemon` or `agent-lend service install`)"
	for _, tt := range []struct {
		args string
		code int
		msg  string
	}{
		{"", 2, "api needs a subcommand: overview, peers, invite, join, peer, config, init, service, revoke, release, approvals or proxy-serve"},
		{"bogus", 2, `unknown api subcommand "bogus"`},
		{"overview extra", 2, `unexpected argument "extra"`},
		{"peers probe --peer x", 1, `no paired lender with ID "x"`},
		{"invite", 1, noDaemon},
		{"join", 2, "join needs --invite or --host"},
		{"peer remove", 2, "--peer is required"},
		{"peer remove --peer x", 1, `no paired peer with ID "x"`},
		{"config set --key nope --value 1", 2, `unknown key "nope"`},
		{"revoke", 2, "--lease is required"},
		{"revoke --lease x", 1, noDaemon},
		{"release --lease x", 1, `no borrowed lease "x"`},
		{"approvals decide", 2, "--id is required"},
		{"approvals decide --id x", 1, noDaemon},
	} {
		if code := h.run(t, "", append([]string{"api"}, strings.Fields(tt.args)...)...); code != tt.code {
			t.Errorf("api %s: exit %d, want %d", tt.args, code, tt.code)
		}
		var got map[string]any
		if err := json.Unmarshal(h.stdout.Bytes(), &got); err != nil || len(got) != 1 || got["error"] != tt.msg {
			t.Errorf("api %s printed %s, want error %q", tt.args, h.stdout.String(), tt.msg)
		}
	}
}

// The whole life of a pairing between two running machines.
func TestAPIContract_Live(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lend, bor := newHarness(t), newHarness(t)
	d := startAPILender(t, lend, approveAll{})
	bor.write(t, bor.paths.ConfigDir, "borrower.json", contractBorrower)
	str := func(v any) string { s, _ := v.(string); return s }

	inv := lend.api(t, "invite")
	pair := inv["pair"].(map[string]any)
	token := str(inv["invite_token"])
	subs := map[string]string{
		d.Addr(): "<addr>", token: "<token>", str(pair["code"]): "<code>", str(pair["spki_pin"]): "<pin>",
		"agent-lend join " + token: "agent-lend join <token>",
	}
	golden(t, "invite", inv, `{"pair":{"code":"<code>","expires_at":"<time>","name":"lender box","lan":"<addr>","spki_pin":"<pin>"},
		"command":"agent-lend join <token>","invite_token":"<token>"}`, subs)

	joined := bor.api(t, "join", "--invite", token, "--host", d.Addr(), "--alias", "friend")
	lenderID := str(joined["peer"].(map[string]any)["id"])
	subs[lenderID] = "<peer>" // both machines know the pairing by one ID
	const friend = `{"id":"<peer>","name":"friend","role":"lender","endpoints":{"lan":"<addr>"},"spki_pin":"<pin>","added_at":"<time>","last_seen_at":"0001-01-01T00:00:00Z","revoked":false,"auto_approve":null}`
	const oneWay = `{"peer":` + friend + `,"mutual":false,"mutual_code":"not_lending","mutual_error":"agent-lend is not running as a lender on this device"}`
	golden(t, "one-way join", joined, oneWay, subs)
	golden(t, "failed pair-back", bor.api(t, "peer", "pair-back", "--peer", lenderID), oneWay, subs)

	probe := bor.api(t, "peers", "probe")
	live := probe["peers"].([]any)[0].(map[string]any)
	if _, ok := live["latency_ms"].(float64); !ok {
		t.Errorf("latency_ms = %v", live["latency_ms"])
	}
	live["latency_ms"] = 0
	var claude []any // other agents depend on what is installed here
	for _, a := range live["agents"].([]any) {
		if a.(map[string]any)["name"] == "claude" {
			claude = append(claude, a)
		}
	}
	live["agents"] = claude
	golden(t, "probe", probe, `{"peers":[{"peer_id":"<peer>","name":"friend","online":true,"latency_ms":0,"error":"","agents":[
		{"name":"claude","available":true,"quota_kind":"percent_windows","modes":["proxy","chat"],"proxy_version":1,"usage":{"reserve_pct":25}}]}]}`, subs)

	watch := lend.stream(t, ctx, "api", "approvals", "watch")
	golden(t, "subscribed", watch.next(), `{"type":"subscribed"}`, nil)

	// borrow asks for a lease that the lender approves in-app, and returns
	// its ID with the local proxy already closed.
	borrow := func() string {
		t.Helper()
		serve := bor.stream(t, ctx, "api", "proxy-serve", "--peer", lenderID, "--agent", "claude", "--5h", "20", "--weekly", "10", "--hours", "1")
		serve.expect("awaiting_approval")
		ev := watch.next()
		id := str(ev["approval"].(map[string]any)["id"])
		subs[id] = "<approval>"
		golden(t, "pending", ev, `{"type":"pending","approval":{"id":"<approval>","peer_id":"<peer>","peer_name":"box","agent":"claude","mode":"proxy","weekly_pct":10,"five_hour_pct":20,
			"duration_seconds":3600,"expires_at":"<time>","title":"agent-lend: Lease request from box",
			"body":"Borrower: box\nAgent: claude\nMode: proxy (the borrower runs the agent on their machine; only API calls use your login)\nRequested Weekly Cap: 10.0%\nRequested 5h Burst Cap: 20.0%\nDuration: 1h0m0s\nCurrent 5h Usage: unknown (Lender Reserve: 25%)\nCurrent Weekly Usage: unknown",
			"approve_label":"Approve Lease"}}`, subs)
		golden(t, "decide", lend.api(t, "approvals", "decide", "--id", id, "--approve=true"), `{"ok":true}`, nil)
		golden(t, "resolved", watch.next(), `{"type":"resolved","id":"<approval>","outcome":"approved_once"}`, subs)
		lease := str(serve.expect("ready")["lease"].(map[string]any)["lease_id"])
		subs[lease] = "<lease>"
		serve.send(`{"cmd":"stop"}`)
		serve.expect("stopped")
		if c := serve.exit(); c != exitOK {
			t.Fatalf("proxy-serve exit %d", c)
		}
		return lease
	}

	lease := borrow()
	const summary = `{"id":"<lease>","peer":"box","agent":"claude","state":"active","proxy":true,"five_hour_cap_pct":20,"used_weekly_pct":0,"weekly_cap_pct":10,"used_usd":0,"expires_at":"<time>"}`
	golden(t, "daemon info", lend.api(t, "overview", "--skip-doctor")["daemon"], `{"running":true,"service_installed":false,"status":{
		"name":"lender box","addr":"<addr>","spki_pin":"<pin>","reserve_pct":25,"five_hour_pct":0,"weekly_pct":0,"leases":[`+summary+`]}}`, subs)
	golden(t, "borrowed leases", bor.api(t, "overview", "--skip-doctor")["borrowed_leases"],
		`[{"lease_id":"<lease>","peer_id":"<peer>","peer_name":"friend","agent":"claude","granted_at":"<time>","expires_at":"<time>","mode":"proxy"}]`, subs)
	golden(t, "release", bor.api(t, "release", "--lease", lease), `{"released":true,"lender_notified":true}`, nil)

	lease = borrow()
	golden(t, "revoke", lend.api(t, "revoke", "--lease", lease, "--reason", "mine"), `{"lease":`+strings.Replace(summary, `"active"`, `"revoked"`, 1)+`}`, subs)

	// With a daemon of its own the borrower can finish the pairing.
	startAPILender(t, bor, approveAll{})
	golden(t, "pair-back", bor.api(t, "peer", "pair-back", "--peer", lenderID), `{"peer":`+friend+`,"mutual":true}`, subs)
	golden(t, "peers changed", watch.next(), `{"type":"peers_changed"}`, nil)
	golden(t, "remove", bor.api(t, "peer", "remove", "--peer", lenderID), `{"removed":true,"friend_notified":true}`, nil)
	_ = watch.stdin.Close()
	if c := watch.exit(); c != exitOK {
		t.Errorf("watch exit %d", c)
	}

	for _, f := range []string{"control.json", "leases.json"} {
		if _, err := os.Stat(filepath.Join(lend.paths.DataDir, f)); err != nil {
			t.Error(err)
		}
	}
}

func TestAPIContract_PairResultCodes(t *testing.T) {
	t.Parallel()
	for want, err := range map[string]error{"not_lending": errNotLending, "friend_outdated": client.ErrUnsupported, "failed": errors.New("boom")} {
		if got := pairResult(config.Peer{}, err); got["mutual_code"] != want || got["mutual_error"] != err.Error() || got["mutual"] != false {
			t.Errorf("pairResult(%v) = %v, want code %s", err, got, want)
		}
	}
}
