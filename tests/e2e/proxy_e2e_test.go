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
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/apiproxy"
	"github.com/agent-lend/agent-lend/internal/client"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/service"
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
	h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.42")
	h.Set("Anthropic-Ratelimit-Unified-5h-Reset", fmt.Sprint(u.reset.Unix()))
	sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":1}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"PONG\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":2}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(sse)), Request: r}, nil
}

func TestProxyModeEndToEnd(t *testing.T) {
	root := shortTempDir(t)
	credDir := filepath.Join(root, "claude-creds")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, e2eLenderToken, time.Now().Add(2*time.Hour).UnixMilli())
	if err := os.WriteFile(filepath.Join(credDir, ".credentials.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	up := &e2eUpstream{reset: time.Now().Add(90 * time.Minute).Truncate(time.Second)}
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
	d, err := service.StartDaemon(context.Background(), service.DaemonOptions{
		Paths:  w.lenderPaths,
		Config: &cfg,
		Lender: lender.DaemonOptions{
			Platform: w.plat,
			LauncherOpts: []lender.LauncherOption{
				lender.WithProcessRunner(w.runner),
				lender.WithLaunchStagger(0),
				lender.WithCredentialsDir(credDir),
			},
			TimerInterval:  50 * time.Millisecond,
			Adapters:       noAdapters,
			ProxyTransport: up,
		},
	})
	if err != nil {
		t.Fatalf("StartDaemon: %v", err)
	}
	w.daemon = d
	t.Cleanup(func() { _ = d.Stop() })

	ctx := context.Background()
	peer := w.join(t)
	conn, err := client.Connect(ctx, peer, client.DialOptions{})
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

	board := client.NewStatusBoard(peer.Name, "claude")
	px, err := client.StartAPIProxy(client.APIProxyOptions{Conn: conn, LeaseID: appr.LeaseID, Wire: apiproxy.WireAnthropic, Board: board})
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()

	body := `{"model":"claude-haiku-4-5","max_tokens":5,"stream":true,"metadata":{"user_id":"{\"device_id\":\"borrower-laptop-device\",\"account_uuid\":\"\",\"session_id\":\"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee\"}"},"messages":[{"role":"user","content":"say PONG"}]}`
	req, _ := http.NewRequest(http.MethodPost, px.URL()+"/v1/messages?beta=true", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+px.Secret())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(out), "PONG") {
		t.Fatalf("turn: %d %s", resp.StatusCode, out)
	}
	if strings.Contains(string(out), e2eLenderToken) {
		t.Fatal("lender token reached the borrower")
	}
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
	got, err := client.FetchStatus(px.Addr(), px.StatusKey(), time.Second)
	if err != nil || !strings.HasPrefix(client.FormatStatusLine(got, time.Now()), "◈ BORROWED from lender-box · 5h 0.0%/30% · lender 5h 42%") {
		t.Errorf("status line = %q (%v)", client.FormatStatusLine(got, time.Now()), err)
	}

	// Revoking ends the lease: further requests are refused.
	if _, err := w.daemon.RevokeLease(appr.LeaseID, "test over"); err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest(http.MethodPost, px.URL()+"/v1/messages", strings.NewReader(body))
	req.Header.Set("X-Api-Key", px.Secret())
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("after revoke: %d", resp.StatusCode)
	}
}
