package lender

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/apiproxy"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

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
