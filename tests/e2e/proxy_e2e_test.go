package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const e2eLenderToken = "sk-ant-oat01-E2E-LENDER-TOKEN-abcdef0123"

// e2eUpstream is a fake api.anthropic.com.
type e2eUpstream struct {
	mu    sync.Mutex
	reqs  []*http.Request
	reset time.Time
}

func (u *e2eUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.reqs = append(u.reqs, r)
	u.mu.Unlock()
	if r.URL.Host != "api.anthropic.com" || r.Header.Get("Authorization") != "Bearer "+e2eLenderToken {
		return &http.Response{StatusCode: 401, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"type":"error"}`)), Request: r}, nil
	}
	if strings.Contains(string(body), "borrower-laptop-device") {
		return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"type":"error","error":{"message":"identity leaked"}}`)), Request: r}, nil
	}
	h := http.Header{}
	h.Set("Content-Type", "text/event-stream")
	if u.reset.IsZero() {
		h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.80")
	} else {
		h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.42")
		h.Set("Anthropic-Ratelimit-Unified-5h-Reset", fmt.Sprint(u.reset.Unix()))
	}
	sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":1}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"PONG\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":2}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(sse)), Request: r}, nil
}

func proxyWorld(t *testing.T, up http.RoundTripper, registry *adapters.Registry) (*world, config.Peer, func() *borrower.Conn) {
	t.Helper()
	root := shortTempDir(t)
	credDir := filepath.Join(root, "claude-creds")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, e2eLenderToken, time.Now().Add(2*time.Hour).UnixMilli())
	if err := os.WriteFile(filepath.Join(credDir, ".credentials.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	w := &world{
		lenderPaths:   sidePaths(filepath.Join(root, "l")),
		borrowerPaths: sidePaths(filepath.Join(root, "b")),
		plat:          &fakePlatform{base: filepath.Join(root, "eph"), approve: true},
		runner:        &mockRunner{},
		approver:      &fakeApprover{},
	}
	if err := w.borrowerPaths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-box"
	start := func() {
		t.Helper()
		d, err := daemon.StartDaemon(context.Background(), daemon.DaemonOptions{
			Paths:  w.lenderPaths,
			Config: &cfg,
			Lender: lender.ServerOptions{
				Platform: w.plat,
				LauncherOpts: []lender.LauncherOption{
					lender.WithProcessRunner(w.runner),
					lender.WithLaunchStagger(0),
					lender.WithCredentialsDir(credDir),
				},
				TimerInterval:  50 * time.Millisecond,
				Adapters:       registry,
				ProxyTransport: up,
			},
		})
		if err != nil {
			t.Fatalf("StartDaemon: %v", err)
		}
		w.daemon = d
		t.Cleanup(func() { _ = d.Stop() })
	}
	start()
	peer := w.join(t)
	restart := func() *borrower.Conn {
		t.Helper()
		if err := w.daemon.Stop(); err != nil {
			t.Fatal(err)
		}
		start()
		peer.Endpoints.LAN = w.daemon.Addr()
		conn, err := borrower.Connect(context.Background(), peer, borrower.DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	return w, peer, restart
}

func TestProxyModeEndToEnd(t *testing.T) {
	up := &e2eUpstream{reset: time.Now().Add(90 * time.Minute).Truncate(time.Second)}
	w, peer, restart := proxyWorld(t, up, noAdapters)
	ctx := context.Background()
	conn, err := borrower.Connect(ctx, peer, borrower.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	agents, err := conn.LendableAgents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var claude protocol.LendableAgent
	for _, a := range agents {
		if a.Name == "claude" {
			claude = a
		}
	}
	if strings.Join(claude.Modes, ",") != "proxy,chat" || claude.ProxyVersion != protocol.ProxyProtocolVersion {
		t.Fatalf("claude capabilities = %+v", claude)
	}

	appr, err := conn.RequestLease(ctx, protocol.LeaseRequest{Agent: "claude", Mode: protocol.ModeProxy, MaxHours: 1, FiveHourPct: 30})
	if err != nil {
		t.Fatal(err)
	}
	if appr.Mode != protocol.ModeProxy {
		t.Fatalf("approval mode = %q", appr.Mode)
	}
	if !strings.Contains(w.plat.lastRequest().Body, "proxy") {
		t.Errorf("approval dialog doesn't mention proxy mode: %q", w.plat.lastRequest().Body)
	}

	board := borrower.NewStatusBoard(peer.Name, "claude")
	px, err := borrower.StartLocalProxy(borrower.LocalProxyOptions{Conn: conn, LeaseID: appr.LeaseID, Wire: proxypolicy.WireAnthropic, Board: board})
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()

	claudeGeneration(t, px, http.StatusOK)
	if s := px.Stats(); s.Requests != 1 || s.InputTokens != 12 || s.OutputTokens != 2 {
		t.Errorf("stats = %+v", s)
	}

	// The lender pushes lease.usage with its real 5h window.
	env := awaitEvent(t, conn, protocol.MsgLeaseUsage, appr.LeaseID)
	st, err := protocol.DecodePayload[protocol.LeaseStatus](env)
	if err != nil {
		t.Fatal(err)
	}
	if st.FiveHourUtilization < 41.9 || st.FiveHourUtilization > 42.1 || st.FiveHourResetsAt == nil || !st.FiveHourResetsAt.Equal(up.reset) || st.Mode != protocol.ModeProxy {
		t.Errorf("lease.usage = %+v", st)
	}
	board.ApplyLeaseStatus(st)
	got, err := borrower.FetchStatus(px.Addr(), px.StatusKey(), time.Second)
	if err != nil || !strings.HasPrefix(borrower.FormatStatusLine(got, time.Now()), "◈ BORROWED from lender-box · 14 tok · 5h no change/30% · lender 5h 42%") {
		t.Errorf("status line = %q (%v)", borrower.FormatStatusLine(got, time.Now()), err)
	}

	px.Close()
	conn.Close()
	// A new borrower connection must receive the same cumulative usage.
	reconnected, err := borrower.Connect(ctx, peer, borrower.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Close()
	current, err := reconnected.LeaseStatus(ctx, appr.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	if u := current.TokenUsage; u.Requests != 1 || u.Input != 12 || u.Output != 2 || u != st.TokenUsage {
		t.Fatalf("usage changed on reconnect: %+v -> %+v", st.TokenUsage, u)
	}

	px2 := leaseProxy(t, reconnected, appr.LeaseID, proxypolicy.WireAnthropic)
	claudeGeneration(t, px2, http.StatusOK)
	awaitEvent(t, reconnected, protocol.MsgLeaseUsage, appr.LeaseID)
	assertTotals(t, reconnected, appr.LeaseID, 2)
	px2.Close()
	reconnected.Close()

	restored := restart()
	assertTotals(t, restored, appr.LeaseID, 2)
	px3 := leaseProxy(t, restored, appr.LeaseID, proxypolicy.WireAnthropic)
	claudeGeneration(t, px3, http.StatusOK)
	awaitEvent(t, restored, protocol.MsgLeaseUsage, appr.LeaseID)
	assertTotals(t, restored, appr.LeaseID, 3)

	// Revoking ends the lease.
	if _, err := w.daemon.RevokeLease(appr.LeaseID, "test over"); err != nil {
		t.Fatal(err)
	}
	claudeGeneration(t, px3, http.StatusForbidden)
	up.mu.Lock()
	defer up.mu.Unlock()
	if len(up.reqs) != 3 {
		t.Fatalf("upstream calls = %d", len(up.reqs))
	}
}

func assertTotals(t *testing.T, c *borrower.Conn, id string, n int64) protocol.LeaseStatus {
	t.Helper()
	st, err := c.LeaseStatus(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if u := st.TokenUsage; u.Requests != n || u.Input != 12*n || u.Output != 2*n || u.Pending || u.Incomplete != 0 {
		t.Fatalf("after %d generations: %+v", n, u)
	}
	return st
}

func leaseProxy(t *testing.T, c *borrower.Conn, id string, wire proxypolicy.Wire) *borrower.LocalProxy {
	t.Helper()
	px, err := borrower.StartLocalProxy(borrower.LocalProxyOptions{Conn: c, LeaseID: id, Wire: wire})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { px.Close() })
	return px
}

func claudeGeneration(t *testing.T, px *borrower.LocalProxy, want int) {
	t.Helper()
	body := `{"model":"claude-haiku-4-5","max_tokens":5,"stream":true,"metadata":{"user_id":"{\"device_id\":\"borrower-laptop-device\",\"account_uuid\":\"\",\"session_id\":\"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee\"}"},"messages":[{"role":"user","content":"say PONG"}]}`
	req, err := http.NewRequest(http.MethodPost, px.URL()+"/v1/messages?beta=true", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+px.Secret())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != want || (want == 200 && !strings.Contains(string(out), "PONG")) {
		t.Fatalf("turn: %d %s", resp.StatusCode, out)
	}
	if strings.Contains(string(out), e2eLenderToken) {
		t.Fatal("lender token reached the borrower")
	}
}

func TestProxyUntimedReserveRestart(t *testing.T) {
	up := &e2eUpstream{}
	_, peer, restart := proxyWorld(t, up, noAdapters)
	ctx := context.Background()
	c, err := borrower.Connect(ctx, peer, borrower.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	req := protocol.LeaseRequest{Agent: "claude", Mode: protocol.ModeProxy, MaxHours: 1}
	appr, err := c.RequestLease(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	claudeGeneration(t, leaseProxy(t, c, appr.LeaseID, proxypolicy.WireAnthropic), 200)
	awaitEvent(t, c, protocol.MsgLeaseUsage, appr.LeaseID)
	for i := 0; i < 2; i++ {
		if i == 1 {
			c = restart()
		}
		st := assertTotals(t, c, appr.LeaseID, 1)
		if st.State != protocol.LeasePaused || st.ResetsAt != nil || st.FiveHourResetsAt != nil || !st.FiveHourKnown || st.FiveHourUtilization != 80 || st.ReservePct != 25 {
			t.Fatalf("reserve (restart=%v): %+v", i == 1, st)
		}
		claudeGeneration(t, leaseProxy(t, c, appr.LeaseID, proxypolicy.WireAnthropic), 429)
		denied, err := c.RequestLease(ctx, req)
		if err == nil || denied.ResetsAt != nil || !strings.Contains(denied.Reason, "no quota") {
			t.Fatalf("approval = %+v, %v", denied, err)
		}
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if len(up.reqs) != 1 {
		t.Fatalf("upstream calls = %d", len(up.reqs))
	}
}

// Expose only the base adapter interface so no account probe can run.
type proxyCodex struct{ adapters.Adapter }

func (proxyCodex) Detect(context.Context) adapters.DetectResult {
	return adapters.DetectResult{Agent: "codex", Binary: "fake-codex", AuthOK: true}
}

type ambiguousUpstream struct{ calls atomic.Int32 }

func (up *ambiguousUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	up.calls.Add(1)
	r.Body.Close()
	return nil, io.ErrUnexpectedEOF
}

func TestProxyPendingRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"tokens":{"access_token":"fake-codex-token"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	reg, err := adapters.NewRegistry(proxyCodex{adapters.NewCodex()})
	if err != nil {
		t.Fatal(err)
	}
	up := &ambiguousUpstream{}
	_, peer, restart := proxyWorld(t, up, reg)
	ctx := context.Background()
	c, err := borrower.Connect(ctx, peer, borrower.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	appr, err := c.RequestLease(ctx, protocol.LeaseRequest{Agent: "codex", Mode: protocol.ModeProxy, MaxHours: 1, MaxTokens: 10000})
	if err != nil {
		t.Fatal(err)
	}
	send := func(c *borrower.Conn, want int) {
		t.Helper()
		px := leaseProxy(t, c, appr.LeaseID, proxypolicy.WireCodex)
		req, err := http.NewRequest(http.MethodPost, px.URL()+"/responses", strings.NewReader(`{"model":"gpt-5","input":"hi","max_output_tokens":20}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+px.Secret())
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			data, _ := io.ReadAll(resp.Body)
			t.Fatalf("status %d: %s", resp.StatusCode, data)
		}
	}
	check := func(c *borrower.Conn) {
		t.Helper()
		st, err := c.LeaseStatus(ctx, appr.LeaseID)
		if err != nil {
			t.Fatal(err)
		}
		if u := st.TokenUsage; !u.Pending || u.InFlight || u.Requests != 0 || st.UsedTokens != 0 || st.MaxTokens != 10000 {
			t.Fatalf("ambiguous request: %+v", st)
		}
	}
	send(c, 502)
	check(c)
	c.Close()
	restored := restart()
	check(restored)
	send(restored, 403)
	check(restored)
	if up.calls.Load() != 1 {
		t.Fatal("pending request dispatched again")
	}
}
