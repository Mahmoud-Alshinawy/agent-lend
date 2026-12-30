package lender

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const goGeneration = `{"model":"` + proxypolicy.OpenCodeGoModel + `","messages":[{"role":"user","content":"hello"}]}`

func goRequest() protocol.LeaseRequest {
	return protocol.LeaseRequest{RequestID: "go", Agent: openCodeGo, Provider: proxypolicy.OpenCodeGoProvider, Mode: protocol.ModeProxy, MaxHours: 2}
}

func goMeters(now time.Time, rolling, weekly, monthly int) string {
	meter := func(pct int, reset time.Duration) string {
		status := "ok"
		if pct == 100 {
			status = "rate-limited"
		}
		return fmt.Sprintf(`{"percent":%d,"status":%q,"resetsAt":%q}`, pct, status, now.Add(reset).Format(time.RFC3339))
	}
	return fmt.Sprintf(`{"usage":{"rolling":%s,"weekly":%s,"monthly":%s}}`, meter(rolling, time.Hour), meter(weekly, 48*time.Hour), meter(monthly, 20*24*time.Hour))
}

func goCompletion(source string) string {
	return fmt.Sprintf(`{"usage":{"prompt_tokens":4,"completion_tokens":2,"opencode":{"billing_source":%q}}}`, source)
}

func newGoHarness(t *testing.T, enabled bool, handle func(*http.Request, []byte) *http.Response) (*proxyHarness, *atomic.Value) {
	t.Helper()
	reg, err := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewOpenCode(), res: adapters.DetectResult{
		Binary: "opencode", AuthOK: true, KeyProviders: []string{openCodeGoIntegration},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := &proxyHarness{chatHarness: newChatHarness(t, harnessOpts{
		adapters: reg, noLease: true,
		cfg: func(c *config.LenderConfig) {
			c.OpenCodeGoEnabled = enabled
			c.AutoApproveTrusted = true
		},
	})}
	h.up = &fakeUpstream{handle: handle}
	h.d.proxy.client.Transport = h.up
	h.d.proxy.slotWait = 300 * time.Millisecond
	var key atomic.Value
	key.Store(lenderToken)
	h.d.proxy.creds.run = func(_ context.Context, req refreshCmd) ([]byte, error) {
		if !slices.Equal(req.args, []string{"auth", "export", openCodeGoIntegration, "--standalone"}) {
			return nil, fmt.Errorf("unexpected credential arguments %v", req.args)
		}
		return []byte(fmt.Sprintf(`[{"integrationID":"opencode","active":true,"value":{"type":"key","key":%q}}]`, key.Load().(string))), nil
	}
	return h, &key
}

func (h *proxyHarness) approveGo(req protocol.LeaseRequest) protocol.LeaseApproval {
	h.t.Helper()
	approval := h.conn.requestLease(req)
	wantModel := strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), proxypolicy.OpenCodeGoProvider+"/")
	if !approval.Approved || approval.Agent != openCodeGo || approval.USDVersion != 0 || approval.Budget != 0 ||
		approval.Model != wantModel {
		h.t.Fatalf("invalid Go approval: %+v", approval)
	}
	check, found := h.d.quota.GetLease(approval.LeaseID)
	if !found || check.Provider != proxypolicy.OpenCodeGoProvider || check.GoKeyFingerprint == "" || strings.Contains(check.GoKeyFingerprint, lenderToken) {
		h.t.Fatalf("invalid Go lease: %+v", check)
	}
	h.leaseID = approval.LeaseID
	return approval
}

func TestOpenCodeGoDiscovery(t *testing.T) {
	cfg := config.DefaultLenderConfig()
	det := AgentDetection{Name: "opencode", Result: adapters.DetectResult{Binary: "opencode", AuthOK: true, KeyProviders: []string{openCodeGoIntegration}}}
	if goAgent := openCodeGoAvailability([]AgentDetection{det}, cfg); goAgent.Available || goAgent.Reason != reasonOpenCodeGoOff {
		t.Fatalf("default Go availability: %+v", goAgent)
	}
	if paid := BuildAgentAvailability([]AgentDetection{det}, cfg)[0]; paid.Available || paid.Reason != "lender disallows the signed-in OpenCode providers" {
		t.Fatalf("paid availability with the Console key: %+v", paid)
	}
	cfg.OpenCodeGoEnabled = true
	goAgent := openCodeGoAvailability([]AgentDetection{det}, cfg)
	if !goAgent.Available || goAgent.Name != openCodeGo || goAgent.QuotaKind != protocol.QuotaPercentWindows || goAgent.USDVersion != 0 ||
		!slices.Equal(goAgent.Providers, []string{proxypolicy.OpenCodeGoProvider}) || !slices.Equal(goAgent.Modes, []string{protocol.ModeProxy}) {
		t.Fatalf("enabled Go availability: %+v", goAgent)
	}
	det.Result.KeyProviders = []string{"unpriced"}
	if paid := BuildAgentAvailability([]AgentDetection{det}, cfg)[0]; paid.Available || paid.Reason != "signed-in OpenCode providers lack verified USD support" {
		t.Fatalf("paid availability with unsupported key: %+v", paid)
	}
}

func TestOpenCodeGoApproval(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		h, _ := newGoHarness(t, false, nil)
		if got := h.conn.requestLease(goRequest()); got.Approved || got.Reason != reasonOpenCodeGoOff || h.up.n() != 0 {
			t.Fatalf("disabled lease: %+v", got)
		}
	})
	t.Run("enabled", func(t *testing.T) {
		now := time.Now().UTC()
		var entitled atomic.Bool
		h, _ := newGoHarness(t, true, func(r *http.Request, _ []byte) *http.Response {
			if r.Method != http.MethodGet || r.URL.String() != openCodeGoUsageURL {
				t.Errorf("approval sent unexpected upstream request: %s %s", r.Method, r.URL)
			}
			if !entitled.Load() {
				return respond(403, nil, strings.NewReader(lenderToken))
			}
			return respond(200, nil, strings.NewReader(goMeters(now, 13, 17, 25)))
		})
		invalid := goRequest()
		invalid.MaxUSD = 1
		if got := h.conn.requestLease(invalid); got.Approved || !strings.Contains(got.Reason, "zero paid budget") || h.up.n() != 0 {
			t.Fatalf("accepted paid Go lease: %+v", got)
		}
		if got := h.conn.requestLease(goRequest()); got.Approved || !strings.Contains(got.Reason, "not entitled") || strings.Contains(got.Reason, lenderToken) {
			t.Fatalf("bad entitlement failure: %+v", got)
		}
		h.plat.mu.Lock()
		last := h.plat.lastReq
		h.plat.outcome = platform.Denied
		h.plat.mu.Unlock()
		if last.Body != "" {
			t.Fatalf("showed approval for unentitled key: %+v", last)
		}
		entitled.Store(true)
		if got := h.conn.requestLease(goRequest()); got.Approved {
			t.Fatalf("approval bypassed manual denial: %+v", got)
		}
		h.plat.mu.Lock()
		last = h.plat.lastReq
		h.plat.outcome = platform.ApprovedOnce
		h.plat.mu.Unlock()
		for _, want := range []string{"Paid fallback risk", "Use balance is OFF", "paid budget is zero", "Current 5h Usage: 13.0%"} {
			if !strings.Contains(last.Body, want) {
				t.Errorf("approval missing %q: %+v", want, last)
			}
		}
		h.approveGo(goRequest())
	})
}

func TestOpenCodeGoPreflightRefusals(t *testing.T) {
	now := time.Now().UTC()
	for _, tt := range []struct {
		name, usage, want string
		status, upstream  int
		headers           map[string]string
	}{
		{name: "reserve", usage: goMeters(now, 95, 10, 10), status: 429, want: "reserve"},
		{name: "weekly", usage: goMeters(now, 2, 100, 10), status: 429, want: "weekly limit"},
		{name: "monthly", usage: goMeters(now, 2, 10, 100), status: 429, want: "monthly limit"},
		{name: "rolling", usage: goMeters(now, 100, 10, 10), status: 429, want: "5-hour limit"},
		{name: "malformed", usage: `{"usage":{"rolling":{}}}`, status: 502, want: "could not be verified"},
		{name: "expired", usage: goMeters(now.Add(-2*time.Hour), 2, 10, 10), status: 502, want: "could not be verified"},
		{name: "cached", usage: goMeters(now, 2, 10, 10), headers: map[string]string{"Age": "30"}, status: 502, want: "could not be verified"},
		{name: "failure", upstream: 503, status: 502, want: "could not be verified"},
		{name: "regressed", usage: goMeters(now, 0, 0, 0), status: 502, want: "could not be verified"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var reading atomic.Int32
			h, _ := newGoHarness(t, true, func(r *http.Request, _ []byte) *http.Response {
				if r.Method != http.MethodGet || r.URL.String() != openCodeGoUsageURL {
					t.Errorf("generation passed an invalid preflight: %s %s", r.Method, r.URL)
				}
				if reading.Add(1) == 1 {
					return respond(200, nil, strings.NewReader(goMeters(now, 1, 1, 1)))
				}
				status := tt.upstream
				if status == 0 {
					status = 200
				}
				return respond(status, tt.headers, strings.NewReader(tt.usage))
			})
			h.approveGo(goRequest())
			resp, body := h.do(http.MethodPost, "/chat/completions", nil, goGeneration)
			if resp.StatusCode != tt.status || !strings.Contains(body, tt.want) || h.up.n() != 2 {
				t.Fatalf("preflight yielded %d with %q after %d upstream calls", resp.StatusCode, body, h.up.n())
			}
		})
	}
}

func TestOpenCodeGoCapsAndRoute(t *testing.T) {
	for _, weekly := range []bool{false, true} {
		name, state := "5-hour", protocol.LeasePaused
		if weekly {
			name, state = "weekly", protocol.LeaseExpired
		}
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			var used atomic.Int32
			h, key := newGoHarness(t, true, func(r *http.Request, body []byte) *http.Response {
				if r.Header.Get("Authorization") != "Bearer "+lenderToken {
					t.Error("proxy did not use the lender key")
				}
				if r.Method == http.MethodGet {
					return respond(200, nil, strings.NewReader(goMeters(now, int(used.Load()), int(used.Load()), int(used.Load()))))
				}
				if r.URL.String() != "https://opencode.ai/inference/go/openai/v1/chat/completions" || r.Header.Get("X-OpenCode-Session") != "test-session" || strings.Contains(string(body), "borrower-only") {
					t.Errorf("unexpected generation request: %s, session=%q, body=%q", r.URL, r.Header.Get("X-OpenCode-Session"), body)
				}
				used.Store(5)
				return respond(200, map[string]string{"X-Echo": lenderToken}, strings.NewReader(goCompletion("go")))
			})
			req := goRequest()
			if weekly {
				req.WeeklyPct = 3
			} else {
				req.FiveHourPct = 3
			}
			h.approveGo(req)
			for _, tc := range []struct{ path, body string }{
				{"/usage", goGeneration}, {"/chat/completions?unused=1", goGeneration},
				{"/chat/completions", `{"model":"` + proxypolicy.OpenCodeGoModel + `","models":["fallback"]}`},
				{"/chat/completions", `{"model":"glm-5.4","billing_source":"balance"}`},
			} {
				if resp, _ := h.do(http.MethodPost, tc.path, nil, tc.body); resp.StatusCode < 400 || h.up.n() != 1 {
					t.Fatalf("forbidden request reached upstream: %s %s (%d)", tc.path, tc.body, resp.StatusCode)
				}
			}
			key.Store(lenderToken2)
			if resp, msg := h.do(http.MethodPost, "/chat/completions", nil, goGeneration); resp.StatusCode != 403 || !strings.Contains(msg, "credentials changed") || h.up.n() != 1 {
				t.Fatalf("rotated credential was used: %d %s", resp.StatusCode, msg)
			}
			key.Store(lenderToken)
			head := map[string]string{"Authorization": "Bearer " + borrowerToken, "X-Session-Id": "test-session"}
			body := strings.Replace(goGeneration, `"messages":`, `"user":"borrower-only","messages":`, 1)
			resp, msg := h.do(http.MethodPost, "/chat/completions", head, body)
			if resp.StatusCode != 200 || strings.Contains(resp.Header.Get("X-Echo")+msg, lenderToken) {
				t.Fatalf("generation failed or leaked key: %d %s", resp.StatusCode, msg)
			}
			if resp, msg = h.do(http.MethodPost, "/chat/completions", head, goGeneration); resp.StatusCode < 400 || h.up.n() != 4 {
				t.Fatalf("generation ignored cap: %d %s, calls %d", resp.StatusCode, msg, h.up.n())
			}
			lease, _ := h.d.quota.GetLease(h.leaseID)
			if lease.State != state || lease.UsedWeeklyPct != 5 || lease.UsedFiveHourPct != 5 || lease.TokenUsage.Incomplete != 0 {
				t.Fatalf("incorrect OpenCode Go usage: %+v", lease)
			}
		})
	}
}

func TestOpenCodeGoBillingAudit(t *testing.T) {
	for _, source := range []string{"balance", ""} {
		name := nonEmpty(source, "missing")
		t.Run(name, func(t *testing.T) {
			now := time.Now().UTC()
			h, _ := newGoHarness(t, true, func(r *http.Request, _ []byte) *http.Response {
				if r.Method == http.MethodGet {
					return respond(200, nil, strings.NewReader(goMeters(now, 0, 0, 0)))
				}
				return respond(200, nil, strings.NewReader(goCompletion(source)))
			})
			h.approveGo(goRequest())
			_, _ = h.do(http.MethodPost, "/chat/completions", nil, goGeneration)
			revoked, err := protocol.DecodePayload[protocol.LeaseRevoke](h.conn.next(protocol.MsgLeaseRevoke))
			if err != nil || revoked.LeaseID != h.leaseID || !strings.Contains(revoked.Reason, "billing") {
				t.Fatalf("missing billing audit alert: %+v, %v", revoked, err)
			}
			if source != "" {
				if got := h.conn.requestLease(goRequest()); got.Approved || got.Reason != reasonOpenCodeGoBillingBlocked || h.up.n() != 4 {
					t.Fatalf("Go accepted new inference after balance charge: %+v, upstream %d", got, h.up.n())
				}
			}
		})
	}
}

func TestOpenCodeGoMultiProtocolModels(t *testing.T) {
	now := time.Now().UTC()
	var seenURLs []string
	h, _ := newGoHarness(t, true, func(r *http.Request, body []byte) *http.Response {
		if r.Method == http.MethodGet {
			return respond(200, nil, strings.NewReader(goMeters(now, 10, 20, 30)))
		}
		seenURLs = append(seenURLs, r.URL.String())
		switch r.URL.Path {
		case "/inference/go/openai/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer "+lenderToken {
				t.Errorf("chat/completions missing bearer token")
			}
			if !strings.Contains(string(body), `"stream_options":{"include_usage":true}`) {
				t.Errorf("chat/completions missing stream_options: %s", body)
			}
			return respond(200, nil, strings.NewReader(goCompletion("go")))
		case "/inference/go/openai/v1/responses":
			if r.Header.Get("Authorization") != "Bearer "+lenderToken {
				t.Errorf("responses missing bearer token")
			}
			if strings.Contains(string(body), "stream_options") {
				t.Errorf("responses must not inject stream_options: %s", body)
			}
			return respond(200, nil, strings.NewReader(`{"id":"resp_1","usage":{"input_tokens":5,"output_tokens":3}}`))
		case "/inference/go/anthropic/v1/messages":
			if r.Header.Get("X-Api-Key") != lenderToken || r.Header.Get("Authorization") != "" {
				t.Errorf("messages wrong auth headers: x-api-key=%q auth=%q", r.Header.Get("X-Api-Key"), r.Header.Get("Authorization"))
			}
			if r.Header.Get("Anthropic-Version") != "2023-06-01" || r.Header.Get("Anthropic-Beta") != "interleaved-thinking-2025-05-14" {
				t.Errorf("messages missing anthropic headers: version=%q beta=%q", r.Header.Get("Anthropic-Version"), r.Header.Get("Anthropic-Beta"))
			}
			if strings.Contains(string(body), "stream_options") {
				t.Errorf("messages must not inject stream_options: %s", body)
			}
			return respond(200, nil, strings.NewReader(`{"id":"msg_1","usage":{"input_tokens":5,"output_tokens":3}}`))
		case "/inference/go/google/v1beta/interactions":
			if r.Header.Get("X-Goog-Api-Key") != lenderToken || r.Header.Get("Authorization") != "" {
				t.Errorf("interactions wrong auth headers: x-goog-api-key=%q auth=%q", r.Header.Get("X-Goog-Api-Key"), r.Header.Get("Authorization"))
			}
			if strings.Contains(string(body), "stream_options") {
				t.Errorf("interactions must not inject stream_options: %s", body)
			}
			return respond(200, nil, strings.NewReader(`{"id":"int_1"}`))
		default:
			t.Errorf("unexpected upstream URL %s", r.URL.String())
			return respond(404, nil, strings.NewReader(`{}`))
		}
	})
	h.approveGo(goRequest())

	cases := []struct {
		path string
		hdr  map[string]string
		body string
	}{
		{"/chat/completions", nil, `{"model":"glm-5.4","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{"/responses", nil, `{"model":"gpt-6-luna","stream":true,"input":"hi"}`},
		{"/messages", map[string]string{"Anthropic-Version": "2023-06-01", "Anthropic-Beta": "interleaved-thinking-2025-05-14"}, `{"model":"claude-haiku-5-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{"/interactions", nil, `{"model":"gemini-4-argon","stream":true,"input":"hi"}`},
	}
	for _, tc := range cases {
		if resp, msg := h.do(http.MethodPost, tc.path, tc.hdr, tc.body); resp.StatusCode != 200 {
			t.Fatalf("%s failed: %d %s", tc.path, resp.StatusCode, msg)
		}
	}
	wantURLs := []string{
		"https://opencode.ai/inference/go/openai/v1/chat/completions",
		"https://opencode.ai/inference/go/openai/v1/responses",
		"https://opencode.ai/inference/go/anthropic/v1/messages",
		"https://opencode.ai/inference/go/google/v1beta/interactions",
	}
	if strings.Join(seenURLs, ",") != strings.Join(wantURLs, ",") {
		t.Fatalf("unexpected upstream URLs: got %v, want %v", seenURLs, wantURLs)
	}
}
