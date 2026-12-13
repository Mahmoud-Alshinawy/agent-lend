package lender

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/apiproxy"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestCodexWeeklyProxyFollowups(t *testing.T) {
	t.Parallel()
	reg, err := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewCodex(), res: installed("codex")})
	if err != nil {
		t.Fatal(err)
	}
	h := &proxyHarness{chatHarness: newChatHarness(t, harnessOpts{
		adapters: reg, lease: protocol.LeaseRequest{Agent: "codex", Mode: protocol.ModeProxy, WeeklyPct: 10},
	})}
	h.d.proxy.creds.readFile = func(string) ([]byte, error) {
		return []byte(`{"tokens":{"access_token":"fake-token"}}`), nil
	}
	h.d.proxy.client.Transport = &fakeUpstream{handle: func(*http.Request, []byte) *http.Response {
		body := `data: {"type":"codex.rate_limits","rate_limits":{"primary":{"window_minutes":10080,"used_percent":52},"secondary":null}}

data: {"type":"response.completed","response":{"usage":{"input_tokens":7,"output_tokens":9}}}

`
		return respond(200, map[string]string{"Content-Type": "text/event-stream"}, strings.NewReader(body))
	}}
	for n := 1; n <= 4; n++ {
		resp, body := h.do("POST", "/responses", nil, `{"model":"gpt-5","input":"hi"}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("generation %d: HTTP %d: %s", n, resp.StatusCode, body)
		}
		eventually(t, fmt.Sprintf("generation %d accounting", n), func() bool {
			rec, _ := h.d.quota.GetLease(h.leaseID)
			return rec.UsedInputTokens == int64(n*7) && rec.MissingFiveHour == 0 && rec.MissingWeekly == 0
		})
	}
}

func TestCodexProxyWindowDiscovery(t *testing.T) {
	t.Parallel()
	reg, err := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewCodex(), res: installed("codex")})
	if err != nil {
		t.Fatal(err)
	}
	h := newChatHarness(t, harnessOpts{adapters: reg, noLease: true})
	checkOffer := func(want bool) {
		t.Helper()
		if err := h.conn.ctrl.WriteMessage(protocol.MsgAgentsList, "list", protocol.AgentsListRequest{}); err != nil {
			t.Fatal(err)
		}
		resp, err := protocol.DecodePayload[protocol.AgentsListResponse](h.conn.next(protocol.MsgAgentsListResponse))
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range resp.Agents {
			if a.Name == "codex" && a.Available {
				if a.CodexFiveHour != want {
					t.Fatalf("5h offered = %v, want %v", a.CodexFiveHour, want)
				}
				return
			}
		}
		t.Fatalf("Codex unavailable: %+v", resp)
	}
	request := func(id string, five float64) protocol.LeaseApproval {
		return h.conn.requestLease(protocol.LeaseRequest{RequestID: id, Agent: "codex", Mode: protocol.ModeProxy, WeeklyPct: 10, FiveHourPct: five})
	}
	q := h.d.quota
	checkOffer(false)
	// A cold start alone does not veto explicit caps. A weekly-only
	// response must not silently remove the 5h cap on that lease.
	cold := request("cold", 20)
	if !cold.Approved {
		t.Fatal(cold.Reason)
	}
	week := &apiproxy.Window{UsedPct: 52, ResetsAt: h.clock.Now().Add(24 * time.Hour)}
	sample := func(id string, five *apiproxy.Window, generation bool) string {
		t.Helper()
		if _, err := q.ingestProxy(id, proxyUsage{generation: generation, windows: apiproxy.Windows{SevenDay: week, FiveHour: five}}); err != nil {
			t.Fatal(err)
		}
		rec, _ := q.GetLease(id)
		return q.proxyQuotaProblem(rec)
	}
	if msg := sample(cold.LeaseID, nil, true); !strings.Contains(msg, "--weekly") {
		t.Fatalf("5h not enforced: %q", msg)
	}
	checkOffer(false)
	if a := request("unsupported", 20); a.Approved || !strings.Contains(a.Reason, "--weekly") {
		t.Fatalf("5h should be refused before approval: %+v", a)
	}
	weekly := request("weekly", 0)
	if !weekly.Approved {
		t.Fatal(weekly.Reason)
	}
	if _, err := q.ingestProxy(weekly.LeaseID, proxyUsage{generation: true}); err != nil {
		t.Fatal(err)
	}
	if r, _ := q.GetLease(weekly.LeaseID); q.proxyQuotaProblem(r) == "" {
		t.Fatal("missing telemetry allowed generation")
	}
	if msg := sample(weekly.LeaseID, nil, false); msg != "" {
		t.Fatalf("weekly-only metadata didn't recover lease: %s", msg)
	}
	if r, _ := q.GetLease(cold.LeaseID); q.proxyQuotaProblem(r) == "" {
		t.Fatal("weekly-only metadata bypassed an explicit 5h cap")
	}
	for range 4 {
		if msg := sample(weekly.LeaseID, nil, true); msg != "" {
			t.Fatal(msg)
		}
	}
	// Metadata can restore an existing lease and change the offer without
	// waiting for binary detection to refresh.
	five := &apiproxy.Window{UsedPct: 20, ResetsAt: h.clock.Now().Add(time.Hour)}
	if msg := sample(cold.LeaseID, five, false); msg != "" {
		t.Fatal(msg)
	}
	checkOffer(true)
	if a := request("supported", 20); !a.Approved {
		t.Fatal(a.Reason)
	}
	h.clock.Advance(freshReadingAge + time.Second)
	checkOffer(false)
	if msg := sample(weekly.LeaseID, nil, true); !strings.Contains(msg, "5-hour") {
		t.Fatalf("missing reading bypassed a live 5h window: %q", msg)
	}
	if msg := sample(weekly.LeaseID, nil, false); !strings.Contains(msg, "5-hour") {
		t.Fatalf("weekly-only metadata bypassed a live 5h window: %q", msg)
	}
	h.clock.Advance(time.Hour)
	q.CheckTimers()
	if msg := sample(weekly.LeaseID, nil, false); msg != "" {
		t.Fatalf("weekly-only metadata after 5h reset: %s", msg)
	}
	for range 3 {
		if msg := sample(weekly.LeaseID, nil, true); msg != "" {
			t.Fatalf("expired 5h broke weekly-only lease: %s", msg)
		}
	}
}

func TestProxyQuotaWindowsAndEnforcement(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			c := newTestClock()
			e, err := NewQuotaEngine(nil, 25, WithQuotaClock(c.Now))
			if err != nil {
				t.Fatal(err)
			}
			create := func(id string) {
				t.Helper()
				if _, err := e.CreateLease(LeaseCreateParams{ID: id, Agent: agent, PeerID: "peer", Mode: protocol.ModeProxy, FiveHourCapPct: 10, WeeklyCapPct: 15}); err != nil {
					t.Fatal(err)
				}
			}
			create("lease")
			at := c.Now().Add(time.Hour).Truncate(time.Second)
			five := &apiproxy.Window{UsedPct: 20, ResetsAt: at}
			week := &apiproxy.Window{UsedPct: 41, ResetsAt: at}
			var n int64
			sample := func(f, w *apiproxy.Window, generation bool) LeaseRecord {
				t.Helper()
				if generation {
					n++
				}
				_, err := e.ingestProxy("lease", proxyUsage{generation: generation, windows: apiproxy.Windows{FiveHour: f, SevenDay: w}, cumInput: n, deltaInput: 1})
				if err != nil {
					t.Fatal(err)
				}
				rec, _ := e.GetLease("lease")
				return rec
			}
			if msg := e.proxyQuotaProblem(sample(nil, nil, false)); msg != "" {
				t.Fatalf("unmetered metadata: %s", msg)
			}
			if msg := e.proxyQuotaProblem(sample(nil, week, true)); !strings.Contains(msg, "5-hour") {
				t.Fatalf("missing required window: %s", msg)
			}
			if msg := e.proxyQuotaProblem(sample(five, nil, false)); msg != "" {
				t.Fatalf("recovery: %s", msg)
			}
			if msg := e.proxyQuotaProblem(sample(five, nil, true)); msg != "" {
				t.Fatalf("fresh baseline: %s", msg)
			}
			if msg := e.proxyQuotaProblem(sample(five, nil, true)); !strings.Contains(msg, "weekly") {
				t.Fatalf("repeated partial responses: %s", msg)
			}
			five.UsedPct = 23
			week.UsedPct = 43
			rec := sample(five, week, true)
			if rec.UsedWeeklyPct != 2 || rec.UsedFiveHourPct != 3 || e.proxyQuotaProblem(rec) != "" {
				t.Fatalf("lease deltas: %+v", rec)
			}
			other := "claude"
			if agent == "claude" {
				other = "codex"
			}
			if r := e.AgentReading(other, freshReadingAge); r.FiveHour != nil || r.SevenDay != nil {
				t.Fatalf("crossed agents: %+v", r)
			}
			c.Advance(freshReadingAge + time.Second)
			if r := e.AgentReading(agent, freshReadingAge); r.FiveHour != nil || r.SevenDay != nil {
				t.Fatal("stale approval data")
			}
			if msg := e.proxyQuotaProblem(sample(five, nil, true)); !strings.Contains(msg, "weekly") {
				t.Fatalf("stale baseline: %s", msg)
			}
			five.UsedPct = 30
			if rec := sample(five, week, true); rec.PauseCause != PauseFiveHourBurst {
				t.Fatalf("burst: %+v", rec)
			}
			five.UsedPct = 80
			if rec := sample(five, week, true); rec.PauseCause != PauseLenderReserve {
				t.Fatalf("reserve: %+v", rec)
			}
			c.Advance(time.Hour)
			e.CheckTimers()
			if rec, _ := e.GetLease("lease"); rec.State != protocol.LeaseExpired {
				t.Fatalf("weekly reset: %+v", rec)
			}
			create("new")
			e.CheckTimers()
			if rec, _ := e.GetLease("new"); rec.State != protocol.LeaseActive {
				t.Fatalf("inherited expired window: %+v", rec)
			}
		})
	}
}

func TestProxyMissingQuotaBlocksFurtherGeneration(t *testing.T) {
	h := newProxyHarness(t, nil)
	body := borrowerBody("claude-haiku-4-5")
	run := func(path string, status int) {
		t.Helper()
		resp, got := h.do("POST", path, borrowerHeaders, body)
		if resp.StatusCode != status {
			t.Fatalf("got %d %s", resp.StatusCode, got)
		}
	}
	run("/v1/messages", 200)
	eventually(t, "generation without telemetry", func() bool { rec, _ := h.d.quota.GetLease(h.leaseID); return rec.MissingFiveHour > 0 })
	run("/v1/messages", 403)
	if h.up.n() != 1 {
		t.Fatal("unmetered request reached provider")
	}
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "0.21"}, strings.NewReader("{}"))
	}
	run("/v1/messages/count_tokens", 200)
	eventually(t, "metadata recovery", func() bool { rec, _ := h.d.quota.GetLease(h.leaseID); return rec.MissingFiveHour == 0 })
	run("/v1/messages", 200)
}
