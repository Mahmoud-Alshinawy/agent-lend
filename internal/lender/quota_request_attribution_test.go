package lender

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func requestHarness(t *testing.T) *proxyHarness {
	t.Helper()
	reg, err := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewCodex(), res: installed("codex")})
	if err != nil {
		t.Fatal(err)
	}
	h := &proxyHarness{chatHarness: newChatHarness(t, harnessOpts{
		adapters: reg, lease: protocol.LeaseRequest{Agent: "codex", Mode: protocol.ModeProxy, WeeklyPct: 5},
	}), up: &fakeUpstream{}}
	h.d.proxy.creds.readFile = func(string) ([]byte, error) {
		return []byte(`{"tokens":{"access_token":"fake-token"}}`), nil
	}
	h.d.proxy.client.Transport = h.up
	return h
}

func TestProxyAttributionWeeklyMissingUsage(t *testing.T) {
	h := requestHarness(t)
	h.up.handle = func(*http.Request, []byte) *http.Response {
		pct := 10 + 7*h.up.n()
		body := fmt.Sprintf("data: {\"type\":\"codex.rate_limits\",\"rate_limits\":{\"primary\":{\"window_minutes\":10080,\"used_percent\":%d}}}\n\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n", pct)
		return respond(200, map[string]string{"Content-Type": "text/event-stream"}, strings.NewReader(body))
	}
	for i := 1; i <= 4; i++ {
		resp, body := h.do("POST", "/responses", nil, `{"model":"gpt-5","input":"hi"}`)
		if resp.StatusCode == 200 {
			eventually(t, "accounting", func() bool {
				r, _ := h.d.quota.GetLease(h.leaseID)
				return r.TokenUsage.Requests == int64(h.up.n())
			})
		}
		if i == 1 && resp.StatusCode != 200 || i > 1 && (resp.StatusCode != 403 || !strings.Contains(body, "incomplete") || !strings.Contains(body, "--new")) {
			t.Errorf("attempt %d: HTTP %d %s", i, resp.StatusCode, body)
		}
	}
	r, _ := h.d.quota.GetLease(h.leaseID)
	raw := h.d.quota.FreshReading("codex")
	if h.up.n() != 1 || r.TokenUsage.Requests != 1 || r.TokenUsage.Incomplete != 1 || r.TokenUsage.Total() != 0 || r.UsedWeeklyPct != 0 || raw.SevenDay == nil || raw.SevenDay.UsedPct != 17 || raw.FiveHour != nil || r.MissingFiveHour != 0 {
		t.Fatalf("calls=%d usage=%+v estimated=%g state=%s account=%+v", h.up.n(), r.TokenUsage, r.UsedWeeklyPct, r.State, raw.SevenDay)
	}
}

func TestProxyAttributionCompactAndInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name, path, body  string
		incomplete, input int64
	}{
		{"interrupted", "/responses", "data: " + `{"type":"response.in_progress","response":{}}` + "\n\n", 1, 0},
		{"partial", "/responses", "data: " + `{"type":"response.incomplete","response":{"usage":{"input_tokens":11}}}` + "\n\n", 1, 11},
		{"compact missing", "/responses/compact", `{}`, 1, 0},
		{"compact zero", "/responses/compact", `{"usage":{"input_tokens":0,"output_tokens":0}}`, 0, 0},
		{"compact complete", "/responses/compact", `{"usage":{"input_tokens":3,"output_tokens":2}}`, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := requestHarness(t)
			h.up.handle = func(*http.Request, []byte) *http.Response {
				hdr := map[string]string{"X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Used-Percent": "20"}
				if tc.path == "/responses" {
					hdr["Content-Type"] = "text/event-stream"
				}
				return respond(200, hdr, strings.NewReader(tc.body))
			}
			resp, body := h.do("POST", tc.path, nil, `{"model":"gpt-5","input":"hi"}`)
			if resp.StatusCode != 200 {
				t.Fatalf("HTTP %d %s", resp.StatusCode, body)
			}
			q := h.d.quota
			eventually(t, "usage", func() bool { r, _ := q.GetLease(h.leaseID); return r.TokenUsage.Requests == 1 })
			r, _ := q.GetLease(h.leaseID)
			st := h.d.proxyLeaseStatus(r)
			if st.TokenUsage.Incomplete != tc.incomplete || st.TokenUsage.Input != tc.input || st.WeeklyCapPct != 5 || strings.Contains(q.proxyQuotaProblem(r), "--new") != (tc.incomplete > 0) {
				t.Fatalf("status=%+v problem=%q", st, q.proxyQuotaProblem(r))
			}
		})
	}
}

func TestQuotaAttributionRequestSplitRestart(t *testing.T) {
	c := newTestClock()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	load := func() *QuotaEngine {
		e, err := NewQuotaEngine(store, 25, WithQuotaClock(c.Now))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := load()
	for _, id := range []string{"a", "b", "chat"} {
		p := LeaseCreateParams{ID: id, PeerID: id, Agent: "codex", WeeklyCapPct: 25}
		if id != "chat" {
			p.Mode = protocol.ModeProxy
		}
		if _, err := e.CreateLease(p); err != nil {
			t.Fatal(err)
		}
	}
	sample := func(id string, usage protocol.TokenUsage, pct float64) LeaseRecord {
		t.Helper()
		w := &proxypolicy.Window{UsedPct: pct}
		if _, err := e.ingestProxy(id, proxyUsage{generation: usage.Requests > 0, usage: usage, deltaInput: usage.Input, windows: proxypolicy.Windows{FiveHour: w, SevenDay: w}}); err != nil {
			t.Fatal(err)
		}
		r, _ := e.GetLease(id)
		return r
	}
	metadata := protocol.TokenUsage{}
	missing := protocol.TokenUsage{Requests: 1, Incomplete: 1}
	complete := protocol.TokenUsage{Requests: 1, Input: 30}
	sample("a", metadata, 10)
	sample("a", protocol.TokenUsage{Requests: 1, Input: 10}, 10)
	sample("a", missing, 10)
	e = load()
	a, _ := e.GetLease("a")
	if !strings.Contains(e.proxyQuotaProblem(a), "--new") || a.PendingWeeklyCost != 10 || a.PendingWeeklyRequests != 1 || a.PendingFiveHourRequests != 1 {
		t.Errorf("lost mixed activity: %+v", a)
	}
	if _, err := e.IngestAdapterSample("chat", adapters.TelemetrySample{Turns: 1}); err != nil {
		t.Fatal(err)
	}
	sample("b", complete, 18)
	e = load()
	// Four active signals: two token weights split four points 1:3,
	// chat gets two and two remain unattributed for the incomplete request.
	for id, want := range map[string]float64{"a": 1, "b": 3, "chat": 2} {
		r, _ := e.GetLease(id)
		if r.UsedWeeklyPct != want || r.UsedFiveHourPct != want || r.PendingWeeklyRequests != 0 || r.PendingFiveHourRequests != 0 {
			t.Errorf("%s: %+v", id, r)
		}
	}
	sample("b", metadata, 18)
	sample("a", missing, 18)
	sample("b", metadata, 30)
	if b := sample("b", complete, 32); b.UsedWeeklyPct != 5 || b.UsedFiveHourPct != 5 || e.proxyQuotaProblem(b) != "" {
		t.Errorf("lender-only gap or stale request affected b: %+v", b)
	}
	a, _ = e.GetLease("a")
	if !strings.Contains(e.proxyQuotaProblem(a), "--new") {
		t.Error("metadata cleared incomplete usage")
	}
}

func TestQuotaAttributionRequestTiming(t *testing.T) {
	for _, tc := range []struct {
		name          string
		delay, stream time.Duration
		want          float64
	}{
		{"fresh", freshReadingAge - time.Nanosecond, 0, 2},
		{"boundary", freshReadingAge, 0, 2},
		{"stale", freshReadingAge + time.Nanosecond, 0, 0},
		{"long", time.Second, 2 * freshReadingAge, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClock()
			e, err := NewQuotaEngine(nil, 25, WithQuotaClock(c.Now))
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"a", "b"} {
				if _, err := e.CreateLease(LeaseCreateParams{ID: id, PeerID: id, Mode: protocol.ModeProxy, Agent: "codex"}); err != nil {
					t.Fatal(err)
				}
			}
			send := func(id string, start time.Time, pct float64, u protocol.TokenUsage) LeaseRecord {
				t.Helper()
				w := &proxypolicy.Window{UsedPct: pct}
				if _, err := e.ingestProxy(id, proxyUsage{generation: true, startedAt: start, usage: u, deltaInput: u.Input, windows: proxypolicy.Windows{FiveHour: w, SevenDay: w}}); err != nil {
					t.Fatal(err)
				}
				r, _ := e.GetLease(id)
				return r
			}
			first := c.Now()
			missing := protocol.TokenUsage{Requests: 1, Incomplete: 1}
			complete := protocol.TokenUsage{Requests: 1, Input: 12}
			if a := send("a", first, 10, missing); e.proxyQuotaProblem(a) != "" {
				t.Fatal("uncapped lease blocked")
			}
			c.Advance(tc.delay)
			start := c.Now()
			c.Advance(tc.stream)
			b := send("b", start, 14, complete)
			if b.UsedWeeklyPct != tc.want || b.UsedFiveHourPct != tc.want {
				t.Errorf("estimated=%g/%g want %g", b.UsedWeeklyPct, b.UsedFiveHourPct, tc.want)
			}
			send("a", first, 10, missing)
			if b = send("b", c.Now(), 14, complete); b.UsedWeeklyPct != tc.want || b.UsedFiveHourPct != tc.want {
				t.Error("replayed rebound")
			}
			if a := send("a", c.Now(), 80, missing); a.PauseCause != PauseLenderReserve || a.UsedWeeklyPct != 0 || a.UsedFiveHourPct != 0 {
				t.Errorf("request alone charged or reserve lost: %+v", a)
			}
		})
	}
}

func TestQuotaAttributionRequestResetDuringStream(t *testing.T) {
	c := newTestClock()
	e, err := NewQuotaEngine(nil, 25, WithQuotaClock(c.Now))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := e.CreateLease(LeaseCreateParams{ID: id, PeerID: id, Mode: protocol.ModeProxy, Agent: "codex", FiveHourCapPct: 20}); err != nil {
			t.Fatal(err)
		}
	}
	start := c.Now()
	reset := start.Add(time.Minute)
	send := func(id string, started time.Time, five, week float64, deadline time.Time, u protocol.TokenUsage) LeaseRecord {
		t.Helper()
		if _, err := e.ingestProxy(id, proxyUsage{generation: u.Requests > 0, usage: u, deltaInput: u.Input, startedAt: started, windows: proxypolicy.Windows{
			FiveHour: &proxypolicy.Window{UsedPct: five, ResetsAt: deadline}, SevenDay: &proxypolicy.Window{UsedPct: week},
		}}); err != nil {
			t.Fatal(err)
		}
		r, _ := e.GetLease(id)
		return r
	}
	send("a", start, 40, 10, reset, protocol.TokenUsage{})
	c.Advance(time.Minute)
	next := reset.Add(5 * time.Hour)
	a := send("a", start, 1, 10, next, protocol.TokenUsage{Requests: 1, Incomplete: 1, Input: 20})
	if a.PendingFiveHourRequests != 0 || a.PendingWeeklyRequests != 1 || a.UsedInputTokens != 20 || a.PendingWeeklyCost != 0 || !strings.Contains(e.proxyQuotaProblem(a), "--new") {
		t.Errorf("wrong rollover or partial count: %+v", a)
	}
	b := send("b", c.Now(), 5, 14, next, protocol.TokenUsage{Requests: 1, Input: 80})
	if b.UsedFiveHourPct != 4 || b.UsedWeeklyPct != 2 {
		t.Fatalf("window split: %+v", b)
	}
}

func TestProxyAttributionUpgrade(t *testing.T) {
	// Older records can carry an incomplete count without either pending
	// request counter. Never synthesize activity from historical totals.
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	legacy := LeaseRecord{ID: "legacy", PeerID: "p", Agent: "codex", Mode: protocol.ModeProxy,
		State: protocol.LeaseActive, WeeklyCapPct: 5, TokenUsage: protocol.TokenUsage{Requests: 4, Incomplete: 4}}
	if err := store.Save([]LeaseRecord{legacy}); err != nil {
		t.Fatal(err)
	}
	e, err := NewQuotaEngine(store, 25, WithQuotaClock(newTestClock().Now))
	if err != nil {
		t.Fatal(err)
	}
	r, _ := e.GetLease(legacy.ID)
	if !strings.Contains(e.proxyQuotaProblem(r), "--new") || r.PendingWeeklyRequests != 0 || r.UsedWeeklyPct != 0 {
		t.Fatalf("legacy incomplete lease: %+v", r)
	}
	r.Balance.Version = protocol.USDVersion
	if msg := e.proxyQuotaProblem(r); msg != "" {
		t.Fatal(msg)
	}
	r.Balance.Version = 0
	r.TokenUsage = protocol.TokenUsage{Legacy: true}
	if msg := e.proxyQuotaProblem(r); msg != "" {
		t.Fatal(msg)
	}
}

func TestQuotaChatRecoversMissingProxyWindows(t *testing.T) {
	e, err := NewQuotaEngine(nil, 25)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []LeaseCreateParams{
		{ID: "chat", PeerID: "a", Agent: "codex"},
		{ID: "proxy", PeerID: "b", Agent: "codex", Mode: protocol.ModeProxy, WeeklyCapPct: 10, FiveHourCapPct: 10},
	} {
		if _, err := e.CreateLease(p); err != nil {
			t.Fatal(err)
		}
	}
	observe := func(five, week *float64) {
		t.Helper()
		if _, err := e.IngestAdapterSample("chat", adapters.TelemetrySample{FiveHourUsedPct: five, SevenDayUsedPct: week}); err != nil {
			t.Fatal(err)
		}
	}
	pct := 10.0
	observe(&pct, &pct)
	for range 2 {
		if _, err := e.ingestProxy("proxy", proxyUsage{generation: true, usage: protocol.TokenUsage{Requests: 1, Input: 1}, deltaInput: 1}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(five, week uint8, blocked bool) {
		t.Helper()
		r, _ := e.GetLease("proxy")
		if r.MissingFiveHour != five || r.MissingWeekly != week || (e.proxyQuotaProblem(r) != "") != blocked {
			t.Fatalf("missing windows %d/%d, problem %q", r.MissingFiveHour, r.MissingWeekly, e.proxyQuotaProblem(r))
		}
	}
	check(2, 2, true)
	invalid := 101.0
	pct = 11
	observe(&invalid, &pct)
	check(2, 0, true)
	observe(&pct, nil)
	check(0, 0, false)
}
