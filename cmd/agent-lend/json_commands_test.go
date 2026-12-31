package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// fakeAnthropic answers every upstream request with a small generation.
type fakeAnthropic struct{}

func (fakeAnthropic) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	body := `{"type":"message","role":"assistant","content":[{"type":"text","text":"pong"}],"usage":{"input_tokens":3,"output_tokens":4}}`
	return &http.Response{
		StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1, Request: r,
		Header: http.Header{"Content-Type": {"application/json"}, "Anthropic-Ratelimit-Unified-5h-Utilization": {"0.12"}},
		Body:   io.NopCloser(strings.NewReader(body)),
	}, nil
}

// apiPair is a lender (with a running daemon) and a paired borrower.
type apiPair struct {
	lender, borrower *harness
	daemon           *daemon.Daemon
	lenderID         string // the lender, as the borrower knows it
	borrowerID       string // the borrower, as the lender knows it
}

func startAPILender(t *testing.T, h *harness, native platform.Platform) *daemon.Daemon {
	t.Helper()
	return startNamedLender(t, h, native, "lender box")
}

func startNamedLender(t *testing.T, h *harness, native platform.Platform, name string) *daemon.Daemon {
	t.Helper()
	if err := h.paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = name
	// Claude counts as installed; the lender never runs it.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ClaudeBinary = self
	if err := config.SaveLenderConfig(h.paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	// A signed-in Claude account and a fake api.anthropic.com.
	credDir := filepath.Join(h.paths.DataDir, "claude-creds")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-test","expiresAt":%d}}`, time.Now().Add(time.Hour).UnixMilli())
	if err := os.WriteFile(filepath.Join(credDir, ".credentials.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	// No Config override: the daemon follows lender.json like a real one.
	d, err := daemon.StartDaemon(context.Background(), daemon.DaemonOptions{
		Paths: h.paths,
		Lender: lender.ServerOptions{
			Platform:       native,
			CredentialsDir: credDir,
			TimerInterval:  time.Hour,
			ProxyTransport: fakeAnthropic{},
		},
		DetectEndpoints: func(context.Context) protocol.DetectedEndpoints { return protocol.DetectedEndpoints{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop() })
	return d
}

func newAPIPair(t *testing.T) *apiPair {
	t.Helper()
	p := &apiPair{lender: newHarness(t), borrower: newHarness(t)}
	p.daemon = startAPILender(t, p.lender, approveAll{})

	var inv struct {
		Pair        daemon.PairInfo `json:"pair"`
		Command     string          `json:"command"`
		InviteToken string          `json:"invite_token"`
	}
	p.lender.apiJSON(t, &inv, "api", "invite")
	if !strings.HasPrefix(inv.InviteToken, "alend1:") || !strings.Contains(inv.Command, inv.InviteToken) || inv.Pair.Code == "" || inv.Pair.SPKIPin == "" {
		t.Fatalf("invite = %+v", inv)
	}
	var joined struct {
		Peer map[string]any `json:"peer"`
	}
	p.borrower.apiJSONInput(t, inv.InviteToken+"\n", &joined, "api", "join", "--invite", "-", "--host", p.daemon.Addr(), "--alias", "friend")
	if joined.Peer["name"] != "friend" || joined.Peer["role"] != "lender" {
		t.Fatalf("joined peer = %v", joined.Peer)
	}
	for _, k := range []string{"token", "token_hash"} {
		if _, ok := joined.Peer[k]; ok {
			t.Errorf("join output has %q", k)
		}
	}
	p.lenderID = joined.Peer["id"].(string)
	store, err := config.LoadPeers(p.lender.paths.PeersPath())
	if err != nil || len(store.Peers) != 1 {
		t.Fatalf("lender peers = %+v, %v", store, err)
	}
	p.borrowerID = store.Peers[0].ID
	return p
}

// apiJSON runs an api command that must succeed and decodes its one line.
func (h *harness) apiJSON(t *testing.T, v any, args ...string) {
	t.Helper()
	h.apiJSONInput(t, "", v, args...)
}
func (h *harness) apiJSONInput(t *testing.T, input string, v any, args ...string) {
	t.Helper()
	if code := h.run(t, input, args...); code != exitOK {
		t.Fatalf("%v: exit %d\nstdout: %s\nstderr: %s", args, code, h.stdout.String(), h.stderr.String())
	}
	assertJSONOnly(t, h.stdout.String())
	if err := json.Unmarshal(h.stdout.Bytes(), v); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, h.stdout.String())
	}
}

func assertJSONOnly(t *testing.T, out string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if !json.Valid([]byte(line)) {
			t.Fatalf("stdout line is not JSON: %q", line)
		}
	}
}

// apiStream runs a long-lived api command with piped stdin and NDJSON stdout.
type apiStream struct {
	t     *testing.T
	stdin *io.PipeWriter
	lines chan map[string]any
	code  chan int
	errw  *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (h *harness) stream(t *testing.T, ctx context.Context, args ...string) *apiStream {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &apiStream{t: t, stdin: inW, lines: make(chan map[string]any, 64), code: make(chan int, 1), errw: &lockedBuffer{}}
	a := newApp(streams{in: inR, out: outW, err: s.errw})
	a.paths = func() (config.Paths, error) { return h.paths, nil }
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			var m map[string]any
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				m = map[string]any{"type": "INVALID", "raw": sc.Text()}
			}
			s.lines <- m
		}
		close(s.lines)
	}()
	go func() {
		code := a.run(ctx, args)
		_ = outW.Close()
		s.code <- code
	}()
	t.Cleanup(func() { _ = inW.Close() })
	return s
}

func (s *apiStream) next() map[string]any {
	s.t.Helper()
	select {
	case m, ok := <-s.lines:
		if !ok {
			s.t.Fatalf("stream ended early; stderr: %s", s.errw.String())
		}
		if m["type"] == "INVALID" {
			s.t.Fatalf("non-JSON stdout line: %v", m["raw"])
		}
		return m
	case <-time.After(15 * time.Second):
		s.t.Fatalf("no event; stderr: %s", s.errw.String())
	}
	return nil
}

func (s *apiStream) expect(typ string) map[string]any {
	s.t.Helper()
	m := s.next()
	// Pairing in the setup can be reported late, before the awaited event.
	for typ != "peers_changed" && m["type"] == "peers_changed" {
		m = s.next()
	}
	if m["type"] != typ {
		s.t.Fatalf("event = %v, want type %q; stderr: %s", m, typ, s.errw.String())
	}
	return m
}

func (s *apiStream) send(cmd string) {
	s.t.Helper()
	if _, err := io.WriteString(s.stdin, cmd+"\n"); err != nil {
		s.t.Fatal(err)
	}
}

func (s *apiStream) exit() int {
	s.t.Helper()
	select {
	case c := <-s.code:
		for range s.lines {
		}
		return c
	case <-time.After(15 * time.Second):
		s.t.Fatal("command did not exit")
	}
	return -1
}

func TestAPI_ErrorsAreJSON(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for _, args := range [][]string{
		{"api"},
		{"api", "bogus"},
		{"api", "peer", "trust"},
		{"api", "approvals", "decide"},
		{"api", "proxy-serve", "--peer", "x", "--agent", "gemini"},
		{"api", "invite"}, // no daemon
	} {
		code := h.run(t, "", args...)
		if code == exitOK {
			t.Errorf("%v succeeded", args)
		}
		var e map[string]string
		if err := json.Unmarshal(h.stdout.Bytes(), &e); err != nil || e["error"] == "" {
			t.Errorf("%v: stdout %q is not an error object", args, h.stdout.String())
		}
	}
	if h.run(t, "", "api", "bogus"); !strings.Contains(h.stdout.String(), "unknown api subcommand") {
		t.Errorf("stdout = %s", h.stdout.String())
	}
}

func TestAPI_OverviewRedactsSecrets(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	for _, h := range []*harness{p.lender, p.borrower} {
		var rep apiOverviewReport
		h.apiJSON(t, &rep, "api", "overview", "--skip-doctor")
		raw := h.stdout.String()
		if strings.Contains(raw, `"token"`) || strings.Contains(raw, `"token_hash"`) {
			t.Errorf("overview leaks peer credentials: %s", raw)
		}
		store, _ := config.LoadPeers(h.paths.PeersPath())
		for _, peer := range store.Peers {
			for _, secret := range []string{peer.Token, peer.TokenHash} {
				if secret != "" && strings.Contains(raw, secret) {
					t.Errorf("overview contains a peer secret")
				}
			}
		}
		if !rep.Installed || len(rep.Peers) != 1 || rep.Version != version || rep.Doctor == nil || rep.BorrowedLeases == nil {
			t.Errorf("overview = %+v", rep)
		}
	}
	var rep apiOverviewReport
	p.lender.apiJSON(t, &rep, "api", "overview", "--skip-doctor")
	if !rep.Daemon.Running || rep.Daemon.Status == nil || rep.Daemon.Status.Addr != p.daemon.Addr() || rep.Peers[0].Role != config.RoleBorrower {
		t.Errorf("lender overview daemon = %+v peers = %+v", rep.Daemon, rep.Peers)
	}
	p.borrower.apiJSON(t, &rep, "api", "overview", "--skip-doctor")
	if rep.Daemon.Running || rep.Peers[0].ID != p.lenderID || rep.Peers[0].SPKIPin == "" {
		t.Errorf("borrower overview = %+v", rep)
	}
}

func TestAPI_PeersProbeAndUsageSharingToggle(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	// An unreachable second lender reports offline without failing the probe.
	store, _ := config.LoadPeers(p.borrower.paths.PeersPath())
	dead := store.Peers[0]
	dead.ID, dead.Name, dead.Endpoints = "dead-lender", "gone", config.PeerEndpoints{LAN: "127.0.0.1:1"}
	if err := store.Upsert(dead); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePeers(p.borrower.paths.PeersPath(), store); err != nil {
		t.Fatal(err)
	}

	probe := func(args ...string) map[string]apiProbeResult {
		t.Helper()
		var out struct {
			Peers []apiProbeResult `json:"peers"`
		}
		p.borrower.apiJSON(t, &out, append([]string{"api", "peers", "probe"}, args...)...)
		m := map[string]apiProbeResult{}
		for _, r := range out.Peers {
			m[r.PeerID] = r
		}
		return m
	}
	got := probe()
	live, off := got[p.lenderID], got["dead-lender"]
	if len(got) != 2 || !live.Online || live.Error != "" || live.Name != "friend" || off.Online || off.Error == "" || off.Agents == nil {
		t.Fatalf("probe = %+v", got)
	}
	var claude *struct{ reserve int }
	for _, a := range live.Agents {
		if a.Name == "claude" && a.Available {
			if a.Usage == nil {
				t.Fatalf("claude has no usage summary: %+v", a)
			}
			claude = &struct{ reserve int }{a.Usage.ReservePct}
		}
	}
	if claude == nil || claude.reserve != config.DefaultReservePct {
		t.Fatalf("claude agent/usage missing: %+v", live.Agents)
	}
	if !strings.Contains(p.borrower.stdout.String(), `"usage":{"reserve_pct":25}`) {
		t.Errorf("usage summary JSON = %s", p.borrower.stdout.String())
	}

	// The lender opts out; the running daemon applies it without a restart.
	var cfgs struct {
		Lender config.LenderConfig `json:"lender_config"`
	}
	if code := p.lender.run(t, "", "config", "get", "lender.allow_usage_credits"); code != exitOK || strings.TrimSpace(p.lender.stdout.String()) != "false" {
		t.Errorf("default allow_usage_credits = %q", p.lender.stdout.String())
	}
	p.lender.apiJSON(t, &cfgs, "api", "config", "set", "--json", `{"lender":{"allow_usage_credits":true}}`)
	if !cfgs.Lender.AllowUsageCredits {
		t.Errorf("allow_usage_credits was not saved: %+v", cfgs.Lender)
	}
	p.lender.apiJSON(t, &cfgs, "api", "config", "set", "--key", "lender.share_usage_summary", "--value", "false")
	if cfgs.Lender.SharesUsageSummary() {
		t.Fatalf("lender config = %+v", cfgs.Lender)
	}
	only := probe("--peer", p.lenderID)
	if len(only) != 1 {
		t.Fatalf("--peer probe = %+v", only)
	}
	for _, a := range only[p.lenderID].Agents {
		if a.Usage != nil {
			t.Errorf("%s still shares usage: %+v", a.Name, a.Usage)
		}
	}
	if strings.Contains(p.borrower.stdout.String(), `"usage"`) {
		t.Errorf("probe output still has usage: %s", p.borrower.stdout.String())
	}
	if code := p.borrower.run(t, "", "config", "get", "lender.share_usage_summary"); code != exitOK || strings.TrimSpace(p.borrower.stdout.String()) != "true" {
		t.Errorf("default share_usage_summary get = %q", p.borrower.stdout.String())
	}
}

func TestAPI_ConfigTrustRemoveAndInit(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)

	var cfgs struct {
		Lender   config.LenderConfig   `json:"lender_config"`
		Borrower config.BorrowerConfig `json:"borrower_config"`
	}
	// Apps from the time of chat mode still send its keys.
	p.lender.apiJSON(t, &cfgs, "api", "config", "set", "--json", `{"lender":{"reserve_pct":40,"summary_on_cutoff":false,"allow_experimental_agents":true},"borrower":{"prefer_tailscale":true}}`)
	if cfgs.Lender.ReservePct != 40 || !cfgs.Borrower.PreferTailscale {
		t.Fatalf("configs = %+v", cfgs)
	}
	for _, bad := range []string{`{"lender":{"reserve_pct":0}}`, `{"lender":{"nope":1}}`, `{}`, `not json`} {
		if code := p.lender.run(t, "", "api", "config", "set", "--json", bad); code == exitOK || !strings.Contains(p.lender.stdout.String(), `"error"`) {
			t.Errorf("patch %s: exit %d, %s", bad, code, p.lender.stdout.String())
		}
	}
	if lc, _ := config.LoadLenderConfig(p.lender.paths.LenderConfigPath()); lc.ReservePct != 40 {
		t.Errorf("a rejected patch changed reserve to %d", lc.ReservePct)
	}

	var trusted struct {
		Peer apiPeer `json:"peer"`
	}
	p.lender.apiJSON(t, &trusted, "api", "peer", "trust", "--peer", p.borrowerID, "--max-hours", "2", "--max-5h", "10", "--allowed-agents", "claude,codex")
	if ap := trusted.Peer.AutoApprove; ap == nil || !ap.Enabled || ap.MaxHours != 2 || ap.MaxFiveHourPct != 10 || strings.Join(ap.AllowedAgents, ",") != "claude,codex" {
		t.Fatalf("trusted = %+v", trusted.Peer)
	}
	p.lender.apiJSON(t, &trusted, "api", "peer", "trust", "--peer", p.borrowerID, "--enabled=false")
	if trusted.Peer.AutoApprove != nil {
		t.Errorf("untrusted = %+v", trusted.Peer.AutoApprove)
	}
	if code := p.lender.run(t, "", "api", "peer", "trust", "--peer", "nobody"); code == exitOK {
		t.Error("trusting an unknown peer succeeded")
	}

	var removed map[string]bool
	p.lender.apiJSON(t, &removed, "api", "peer", "remove", "--peer", p.borrowerID)
	if !removed["removed"] {
		t.Fatal(removed)
	}
	if st, _ := config.LoadPeers(p.lender.paths.PeersPath()); len(st.Peers) != 0 {
		t.Errorf("borrower not removed: %+v", st.Peers)
	}
	p.borrower.apiJSON(t, &removed, "api", "peer", "remove", "--peer", p.lenderID)
	if st, _ := config.LoadPeers(p.borrower.paths.PeersPath()); len(st.Peers) != 0 {
		t.Errorf("lender not unpaired: %+v", st.Peers)
	}

	fresh := newHarness(t)
	var initOut struct {
		Initialized bool                `json:"initialized"`
		Lender      config.LenderConfig `json:"lender_config"`
	}
	fresh.apiJSON(t, &initOut, "api", "init", "--name", "box", "--reserve", "30")
	if !initOut.Initialized || initOut.Lender.DisplayName != "box" || initOut.Lender.ReservePct != 30 {
		t.Fatalf("init = %+v", initOut)
	}
	for _, f := range []string{fresh.paths.LenderConfigPath(), fresh.paths.BorrowerConfigPath(), fresh.paths.CertPath()} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("init did not create %s", filepath.Base(f))
		}
	}
	if code := fresh.run(t, "", "api", "init", "--reserve", "100"); code != exitUsage {
		t.Errorf("bad reserve exit %d", code)
	}
}

func TestAPI_InAppApprovalAndProxyServeLifecycle(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The lender's app watches approvals; the native dialog must not run.
	watch := p.lender.stream(t, ctx, "api", "approvals", "watch")
	watch.expect("subscribed")

	serve := p.borrower.stream(t, ctx, "api", "proxy-serve", "--peer", p.lenderID, "--agent", "claude", "--5h", "20", "--hours", "1")
	aw := serve.expect("awaiting_approval")
	if aw["peer_id"] != p.lenderID || aw["peer_name"] != "friend" || aw["agent"] != "claude" {
		t.Fatalf("awaiting = %v", aw)
	}
	pending := watch.expect("pending")["approval"].(map[string]any)
	if pending["peer_id"] != p.borrowerID || pending["agent"] != "claude" || pending["mode"] != "proxy" ||
		pending["five_hour_pct"].(float64) != 20 || pending["duration_seconds"].(float64) != 3600 || pending["body"] == "" || pending["approve_label"] == "" {
		t.Fatalf("pending = %v", pending)
	}
	var ok map[string]bool
	p.lender.apiJSON(t, &ok, "api", "approvals", "decide", "--id", pending["id"].(string), "--approve=true")
	if !ok["ok"] {
		t.Fatal(ok)
	}
	if r := watch.expect("resolved"); r["id"] != pending["id"] || r["outcome"] != "approved_once" {
		t.Errorf("resolved = %v", r)
	}

	ready := serve.expect("ready")
	proxyURL, secret := ready["proxy_url"].(string), ready["secret"].(string)
	lease := ready["lease"].(map[string]any)
	leaseID := lease["lease_id"].(string)
	denv := ready["driver_env"].(map[string]any)
	if !strings.HasPrefix(proxyURL, "http://127.0.0.1:") || secret == "" || ready["wire"] != "anthropic" || lease["mode"] != "proxy" ||
		denv["ANTHROPIC_BASE_URL"] != proxyURL || denv["ANTHROPIC_AUTH_TOKEN"] != secret {
		t.Fatalf("ready = %v", ready)
	}
	for k := range denv {
		if strings.HasPrefix(k, "AGENT_LEND_STATUS") || k == borrower.EnvChainStatusLine {
			t.Errorf("driver env injects the status line: %s", k)
		}
	}
	if args, _ := ready["launch_args"].([]any); len(args) != 0 {
		t.Errorf("claude launch args = %v, want none (no --settings status line)", args)
	}
	if _, has := ready["codex_launch_args"]; has {
		t.Error("claude ready event has codex_launch_args")
	}
	if st := ready["status"].(map[string]any); st["lease_id"] != leaseID || st["state"] != "active" {
		t.Errorf("ready status = %v", st)
	}
	if l, found, _ := borrower.NewLeaseBook(p.borrower.paths.DataDir).Find(leaseID); !found || !l.IsProxy() {
		t.Fatal("lease not saved in the lease book")
	}

	// A proxied generation makes the lender push usage.
	if code := proxyRequest(t, proxyURL, secret); code == http.StatusUnauthorized {
		t.Fatal("proxy rejected its own secret")
	}
	usage := serve.expect("usage")["status"].(map[string]any)
	if usage["lease_id"] != leaseID {
		t.Errorf("usage = %v", usage)
	}
	if code := proxyRequest(t, proxyURL, "wrong"); code != http.StatusUnauthorized {
		t.Errorf("wrong secret got %d", code)
	}

	// stop closes the proxy but keeps the lease.
	serve.send(`{"cmd":"stop"}`)
	serve.expect("stopped")
	if c := serve.exit(); c != exitOK {
		t.Fatalf("stop exit %d", c)
	}
	if code := proxyRequest(t, proxyURL, secret); code != -1 {
		t.Errorf("proxy still serving after stop: %d", code)
	}
	if _, found, _ := borrower.NewLeaseBook(p.borrower.paths.DataDir).Find(leaseID); !found {
		t.Fatal("stop dropped the lease")
	}

	// --resume picks the lease up; a bad command is reported, then release
	// ends it on the lender.
	serve = p.borrower.stream(t, ctx, "api", "proxy-serve", "--resume", leaseID)
	if r := serve.expect("ready"); r["lease"].(map[string]any)["lease_id"] != leaseID || r["proxy_url"] == proxyURL && r["secret"] == secret {
		t.Fatalf("resumed ready = %v", r)
	}
	serve.send(`{"cmd":"dance"}`)
	serve.expect("error")
	serve.send(`{"cmd":"release","reason":"done for today"}`)
	if e := serve.expect("ended"); e["reason"] != "done for today" {
		t.Errorf("ended = %v", e)
	}
	if c := serve.exit(); c != exitOK {
		t.Fatalf("release exit %d", c)
	}
	if _, found, _ := borrower.NewLeaseBook(p.borrower.paths.DataDir).Find(leaseID); found {
		t.Error("released lease still in the lease book")
	}
	var status daemon.ControlResponse
	if status, _ = daemon.Call(ctx, p.lender.paths, daemon.ControlRequest{Op: daemon.OpStatus}); status.Status == nil {
		t.Fatal("no lender status")
	}
	for _, l := range status.Status.Leases {
		if l.ID == leaseID && l.State != "released" {
			t.Errorf("lender lease state = %s", l.State)
		}
	}

	// Closing the watcher's stdin ends the watch cleanly.
	_ = watch.stdin.Close()
	if c := watch.exit(); c != exitOK {
		t.Errorf("watch exit %d: %s", c, watch.errw.String())
	}
}

func TestAPI_ProxyServeLenderRevokeAndEOF(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// No watcher: the lender's native approver (approveAll) answers.
	serve := p.borrower.stream(t, ctx, "api", "proxy-serve", "--peer", p.lenderID, "--agent", "claude", "--5h", "10")
	serve.expect("awaiting_approval")
	leaseID := serve.expect("ready")["lease"].(map[string]any)["lease_id"].(string)

	var revoked struct {
		Lease daemon.LeaseSummary `json:"lease"`
	}
	p.lender.apiJSON(t, &revoked, "api", "revoke", "--lease", leaseID, "--reason", "need it back")
	if revoked.Lease.ID != leaseID || revoked.Lease.State != "revoked" {
		t.Fatalf("revoke = %+v", revoked)
	}
	for {
		m := serve.next()
		if m["type"] == "usage" {
			continue
		}
		if m["type"] != "ended" || !strings.Contains(m["reason"].(string), "need it back") {
			t.Fatalf("event = %v", m)
		}
		break
	}
	if c := serve.exit(); c != exitOK {
		t.Fatalf("exit %d", c)
	}
	if _, found, _ := borrower.NewLeaseBook(p.borrower.paths.DataDir).Find(leaseID); found {
		t.Error("revoked lease still in the lease book")
	}

	// EOF on stdin closes the proxy without releasing; api release ends it.
	serve = p.borrower.stream(t, ctx, "api", "proxy-serve", "--peer", p.lenderID, "--agent", "claude")
	serve.expect("awaiting_approval")
	leaseID = serve.expect("ready")["lease"].(map[string]any)["lease_id"].(string)
	_ = serve.stdin.Close()
	serve.expect("stopped")
	if c := serve.exit(); c != exitOK {
		t.Fatalf("EOF exit %d", c)
	}
	var rel map[string]bool
	p.borrower.apiJSON(t, &rel, "api", "release", "--lease", leaseID)
	if !rel["released"] || !rel["lender_notified"] {
		t.Fatal(rel)
	}
	if code := p.borrower.run(t, "", "api", "proxy-serve", "--resume", leaseID); code == exitOK || !strings.Contains(p.borrower.stdout.String(), `"error"`) {
		t.Errorf("resume of a released lease: exit %d, %s", code, p.borrower.stdout.String())
	}
}

// An offline lender must not trap a borrowed lease: release forgets it here
// and says the lender was not told.
func TestAPI_ReleaseWithLenderOffline(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serve := p.borrower.stream(t, ctx, "api", "proxy-serve", "--peer", p.lenderID, "--agent", "claude")
	serve.expect("awaiting_approval")
	leaseID := serve.expect("ready")["lease"].(map[string]any)["lease_id"].(string)
	_ = serve.stdin.Close()
	serve.expect("stopped")
	if c := serve.exit(); c != exitOK {
		t.Fatalf("EOF exit %d", c)
	}
	if err := p.daemon.Stop(); err != nil {
		t.Fatal(err)
	}

	var rel map[string]bool
	p.borrower.apiJSON(t, &rel, "api", "release", "--lease", leaseID)
	if !rel["released"] || rel["lender_notified"] {
		t.Fatalf("release = %v", rel)
	}
	if _, found, _ := borrower.NewLeaseBook(p.borrower.paths.DataDir).Find(leaseID); found {
		t.Error("released lease still in the lease book")
	}
}

// One invite pairs both ways when the joiner lends too: the inviter redeems
// the joiner's reverse invite and can borrow from it without a second invite.
func TestAPI_JoinPairsBothWays(t *testing.T) {
	t.Parallel()
	inviter, joiner := newHarness(t), newHarness(t)
	inviterDaemon := startAPILender(t, inviter, approveAll{})
	startAPILender(t, joiner, approveAll{})

	// The joiner's own invite, sent before it joins, must survive the reverse pairing.
	var own struct {
		InviteToken string `json:"invite_token"`
	}
	joiner.apiJSON(t, &own, "api", "invite")

	var inv struct {
		InviteToken string `json:"invite_token"`
	}
	inviter.apiJSON(t, &inv, "api", "invite")
	var joined struct {
		Peer   map[string]any `json:"peer"`
		Mutual bool           `json:"mutual"`
	}
	joiner.apiJSONInput(t, inv.InviteToken+"\n", &joined, "api", "join", "--invite", "-", "--host", inviterDaemon.Addr())
	if !joined.Mutual || joined.Peer["role"] != "lender" {
		t.Fatalf("join = %+v", joined)
	}

	roles := func(h *harness) map[config.PeerRole]int {
		st, err := config.LoadPeers(h.paths.PeersPath())
		if err != nil {
			t.Fatal(err)
		}
		n := map[config.PeerRole]int{}
		for _, p := range st.Peers {
			n[p.Role]++
		}
		return n
	}
	if got := roles(inviter); got[config.RoleBorrower] != 1 || got[config.RoleLender] != 1 {
		t.Errorf("inviter peers = %v, want one borrower and one lender", got)
	}
	if got := roles(joiner); got[config.RoleBorrower] != 1 || got[config.RoleLender] != 1 {
		t.Errorf("joiner peers = %v, want one borrower and one lender", got)
	}
	// Both records for the other machine carry one name, so it shows as a
	// single friend rather than two.
	for _, h := range []*harness{inviter, joiner} {
		st, err := config.LoadPeers(h.paths.PeersPath())
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, p := range st.Peers {
			names[p.Name] = true
		}
		if len(names) != 1 {
			t.Errorf("peer names = %v, want one name for both roles", names)
		}
	}

	// The inviter can now reach the joiner as a lender.
	var probe struct {
		Peers []struct {
			Online bool `json:"online"`
		} `json:"peers"`
	}
	inviter.apiJSON(t, &probe, "api", "peers", "probe")
	if len(probe.Peers) != 1 || !probe.Peers[0].Online {
		t.Errorf("inviter probe = %+v", probe)
	}

	// The joiner's earlier invite still works for someone else.
	third := newHarness(t)
	var third_ struct {
		Peer map[string]any `json:"peer"`
	}
	third.apiJSONInput(t, own.InviteToken+"\n", &third_, "api", "join", "--invite", "-")
	if third_.Peer["role"] != "lender" {
		t.Errorf("third join = %+v", third_)
	}
}

func TestAPI_ServiceStartStop(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	if err := h.paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveLenderConfig(h.paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	var spawned sync.WaitGroup
	run := func(args ...string) map[string]any {
		t.Helper()
		h.stdout.Reset()
		h.stderr.Reset()
		a := newApp(streams{in: strings.NewReader(""), out: &h.stdout, err: &h.stderr})
		a.paths = func() (config.Paths, error) { return h.paths, nil }
		a.installer = func() (*daemon.Installer, error) {
			return &daemon.Installer{GOOS: "linux", Home: filepath.Dir(h.paths.ConfigDir), Exe: "/usr/local/bin/agent-lend",
				Run: func(context.Context, string, ...string) ([]byte, error) { return nil, nil }}, nil
		}
		a.spawnDaemon = func(paths config.Paths) error {
			d, err := daemon.StartDaemon(context.Background(), daemon.DaemonOptions{Paths: paths, Lender: lender.ServerOptions{Platform: approveAll{}, TimerInterval: time.Hour}})
			if err != nil {
				return err
			}
			spawned.Add(1)
			go func() {
				defer spawned.Done()
				<-d.ShutdownRequested()
				_ = d.Stop()
			}()
			return nil
		}
		if code := a.run(context.Background(), args); code != exitOK {
			t.Fatalf("%v exit %d: %s", args, code, h.stdout.String())
		}
		var m map[string]any
		if err := json.Unmarshal(h.stdout.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := run("api", "service", "stop"); m["ok"] != true || m["running"] != false {
		t.Errorf("stop while stopped = %v", m)
	}
	if m := run("api", "service", "start"); m["running"] != true || m["service_installed"] != false {
		t.Fatalf("start = %v", m)
	}
	if m := run("api", "service", "start"); m["running"] != true {
		t.Errorf("second start = %v", m)
	}
	if m := run("api", "service", "restart"); m["running"] != true {
		t.Errorf("restart = %v", m)
	}
	if m := run("api", "service", "stop"); m["running"] != false {
		t.Errorf("stop = %v", m)
	}
	spawned.Wait()
}

func TestDriverEnv(t *testing.T) {
	t.Parallel()
	set, unset := driverEnv(
		[]string{"PATH=/bin", "ANTHROPIC_API_KEY=sk-mine", "HOME=/h", "OLD=1"},
		[]string{"PATH=/bin", "HOME=/h2", "OLD=1", "ANTHROPIC_BASE_URL=http://127.0.0.1:9"},
	)
	if len(set) != 2 || set["HOME"] != "/h2" || set["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:9" {
		t.Errorf("set = %v", set)
	}
	if strings.Join(unset, ",") != "ANTHROPIC_API_KEY" {
		t.Errorf("unset = %v", unset)
	}
}

func TestProxyServeRequestValidation(t *testing.T) {
	t.Parallel()
	explicit := map[string]bool{}
	r, err := proxyServeRequest("opencode-go", "", "", "", 10, 0, 0, 1, explicit)
	if err != nil || r.agent != "opencode" || r.req.Provider != "opencode-go" || r.source != sourceSubscription {
		t.Errorf("opencode-go = %+v, %v", r, err)
	}
	r, err = proxyServeRequest("codex", "openai", "", "2.50", 0, 0, 0, 1, map[string]bool{"usd": true})
	if err != nil || r.source != sourceAPIKey || r.req.Budget == 0 || r.req.Provider != "openai" {
		t.Errorf("codex api-key = %+v, %v", r, err)
	}
	for _, tc := range []struct {
		agent, provider, usd string
		explicit             map[string]bool
	}{
		{"gemini", "", "", explicit},
		{" ", "", "", explicit},
		{"claude", "", "5", map[string]bool{"usd": true}},
		{"codex", "anthropic", "", explicit},
		{"opencode-go", "", "", map[string]bool{"tokens": true}},
	} {
		if _, err := proxyServeRequest(tc.agent, tc.provider, "", tc.usd, 0, 0, 0, 0, tc.explicit); err == nil {
			t.Errorf("%+v: accepted", tc)
		}
	}
}

// proxyRequest sends one Anthropic request through the loopback proxy and
// returns its status, or -1 when nothing is listening.
func proxyRequest(t *testing.T, proxyURL, secret string) int {
	t.Helper()
	body := `{"model":"claude-sonnet-4-5","max_tokens":5,"messages":[{"role":"user","content":"ping"}]}`
	req, _ := http.NewRequest(http.MethodPost, proxyURL+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return -1
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}
