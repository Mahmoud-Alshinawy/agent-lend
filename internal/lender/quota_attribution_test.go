package lender

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/apiproxy"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestQuotaOutOfOrderFiveHour(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			clock := newTestClock()
			e, err := NewQuotaEngine(nil, 25, WithQuotaClock(clock.Now))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.CreateLease(LeaseCreateParams{ID: "a", PeerID: "p", Agent: agent, Mode: protocol.ModeProxy, FiveHourCapPct: 5}); err != nil {
				t.Fatal(err)
			}
			var at time.Time
			var tokens int64
			send := func(pct float64) LeaseRecord {
				t.Helper()
				tokens++
				_, err := e.ingestProxy("a", proxyUsage{generation: true, deltaInput: 1, cumInput: tokens,
					windows: apiproxy.Windows{FiveHour: &apiproxy.Window{UsedPct: pct, ResetsAt: at}}})
				if err != nil {
					t.Fatal(err)
				}
				r, _ := e.GetLease("a")
				return r
			}

			send(60)
			// Some accounts first supply a deadline without any change in usage.
			at = clock.Now().Add(time.Hour).Truncate(time.Second)
			if r := send(60); !r.FiveHourResetsAt.Equal(at) || !e.AgentReading(agent, 0).FiveHour.ResetsAt.Equal(at) {
				t.Errorf("missing delayed deadline on lease or account: %+v", r)
			}
			send(63)
			// A slower, older stream completes after a newer one.
			send(60)
			if r := send(63); r.UsedFiveHourPct != 3 || r.State != protocol.LeaseActive {
				t.Errorf("same increase counted twice: %+v", r)
			}
			send(75)
			if r := send(74); r.PauseCause != PauseLenderReserve || e.AgentReading(agent, 0).FiveHour.UsedPct != 75 {
				t.Errorf("late response cleared reserve: %+v", r)
			}
			clock.Advance(time.Hour)
			e.CheckTimers()
			at = at.Add(5 * time.Hour)
			if r := send(1); r.State != protocol.LeaseActive {
				t.Errorf("new window did not resume: %+v", r)
			}
		})
	}
}

func TestQuotaRestartWithoutRateSnapshot(t *testing.T) {
	clock := newTestClock()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	load := func() *QuotaEngine {
		t.Helper()
		e, err := NewQuotaEngine(store, 25, WithQuotaClock(clock.Now))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := load()
	if _, err := e.CreateLease(LeaseCreateParams{ID: "a", PeerID: "p", Agent: "claude", FiveHourCapPct: 10}); err != nil {
		t.Fatal(err)
	}
	at := clock.Now().Add(time.Hour)
	send := func(pct, cost float64) LeaseRecord {
		t.Helper()
		_, err := e.IngestStatusLine("a", "s", StatusLinePayload{Cost: &StatusLineCost{TotalCostUSD: cost}, RateLimits: &RateLimits{FiveHour: &RateLimitWindow{Utilization: pct, ResetsAt: FlexibleTime{at}}}})
		if err != nil {
			t.Fatal(err)
		}
		r, _ := e.GetLease("a")
		return r
	}
	send(50, 0)
	send(52, 1)
	e = load()
	if r := send(52, 1); r.UsedFiveHourPct != 2 || r.State != protocol.LeaseActive {
		t.Fatalf("charged lender's prior usage to borrower: %+v", r)
	}
	if r := send(53, 2); r.UsedFiveHourPct != 3 {
		t.Fatalf("expected new usage from restored baseline: %+v", r)
	}
	if r := send(80, 3); r.PauseCause != PauseLenderReserve {
		t.Fatalf("reserve not enforced: %+v", r)
	}
}

func TestQuotaRestartStaleSnapshotAndReset(t *testing.T) {
	clock := newTestClock()
	dir := t.TempDir()
	store := NewLeaseStore(filepath.Join(dir, "leases.json"))
	load := func() *QuotaEngine {
		t.Helper()
		e, err := NewQuotaEngine(store, 25, WithQuotaClock(clock.Now), WithRateLimitSnapshot(filepath.Join(dir, "rates.json")))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	now := clock.Now()
	at := now.Add(time.Hour)
	e := load()
	_, err := e.IngestStatusLine("", "", StatusLinePayload{RateLimits: &RateLimits{
		SevenDay: &RateLimitWindow{Utilization: 10, ResetsAt: FlexibleTime{at}},
		FiveHour: &RateLimitWindow{Utilization: 30, ResetsAt: FlexibleTime{now.Add(time.Minute)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save([]LeaseRecord{
		{ID: "older", Agent: "claude", State: protocol.LeaseReleased, LastResetsAt: at, LastPct: 11},
		{ID: "current", Agent: "claude", State: protocol.LeaseActive, CreatedAt: now, LastResetsAt: at, LastPct: 40, FiveHourResetsAt: at, UsedFiveHourPct: 4, StopAtWeeklyReset: true},
		{ID: "roll", Agent: "claude", State: protocol.LeaseActive, CreatedAt: now, LastResetsAt: at, LastPct: 40, FiveHourResetsAt: at, UsedFiveHourPct: 3, UsedWeeklyPct: 2},
	}); err != nil {
		t.Fatal(err)
	}
	e = load()
	if r := e.Reading(0); r.FiveHour != nil || r.SevenDay != nil {
		t.Fatalf("stale windows presented as fresh: %+v", r)
	}
	if s := e.Snapshot(); s.SevenDayUtilization != 40 || !s.FiveHourResetsAt.Equal(at) {
		t.Fatalf("bad recovery: %+v", s)
	}
	_, err = e.IngestStatusLine("current", "s", StatusLinePayload{Cost: &StatusLineCost{TotalCostUSD: 1}, RateLimits: &RateLimits{
		SevenDay: &RateLimitWindow{Utilization: 41, ResetsAt: FlexibleTime{at}},
		FiveHour: &RateLimitWindow{Utilization: 52, ResetsAt: FlexibleTime{at}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := e.GetLease("current"); r.UsedWeeklyPct != 1 || r.UsedFiveHourPct != 4 {
		t.Fatalf("stale gap charged: %+v", r)
	}
	clock.Advance(2 * time.Hour)
	e = load()
	e.CheckTimers()
	if r, _ := e.GetLease("current"); r.State != protocol.LeaseExpired {
		t.Fatalf("weekly stop missed: %+v", r)
	}
	if r, _ := e.GetLease("roll"); r.State != protocol.LeaseActive || r.UsedFiveHourPct != 0 || r.UsedWeeklyPct != 2 {
		t.Fatalf("rollover: %+v", r)
	}
}

func TestQuotaLateWeeklyDeadline(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			clock := newTestClock()
			e, err := NewQuotaEngine(nil, 25, WithQuotaClock(clock.Now))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.CreateLease(LeaseCreateParams{ID: "a", Agent: agent, PeerID: "p", Mode: protocol.ModeProxy}); err != nil {
				t.Fatal(err)
			}
			at := clock.Now().Add(time.Hour).Truncate(time.Second)
			for _, reset := range []time.Time{{}, at} {
				if _, err := e.ingestProxy("a", proxyUsage{windows: apiproxy.Windows{SevenDay: &apiproxy.Window{UsedPct: 30, ResetsAt: reset}}}); err != nil {
					t.Fatal(err)
				}
			}
			if r, _ := e.GetLease("a"); !r.LastResetsAt.Equal(at) || !e.AgentReading(agent, 0).SevenDay.ResetsAt.Equal(at) {
				t.Fatalf("weekly deadline not adopted: %+v", r)
			}
			clock.Advance(time.Hour)
			e.CheckTimers()
			if r, _ := e.GetLease("a"); r.State != protocol.LeaseExpired {
				t.Fatalf("weekly reset ignored: %+v", r)
			}
		})
	}
}

func TestQuotaExpiredLeaseCannotSeedNewWeek(t *testing.T) {
	clock := newTestClock()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	e, err := NewQuotaEngine(store, 25, WithQuotaClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.CreateLease(LeaseCreateParams{ID: "old", PeerID: "p", Agent: "claude"}); err != nil {
		t.Fatal(err)
	}
	send := func(pct float64, reset time.Time) {
		t.Helper()
		if _, err := e.IngestStatusLine("", "", StatusLinePayload{RateLimits: &RateLimits{SevenDay: &RateLimitWindow{Utilization: pct, ResetsAt: FlexibleTime{reset}}}}); err != nil {
			t.Fatal(err)
		}
	}
	first := clock.Now().Add(time.Hour)
	send(80, first)
	clock.Advance(time.Hour)
	send(1, first.Add(7*24*time.Hour))
	if r, _ := e.GetLease("old"); r.State != protocol.LeaseExpired || !r.LastResetsAt.Equal(first) {
		t.Fatalf("wrong expired lease window %+v", r)
	}
	e, err = NewQuotaEngine(store, 25, WithQuotaClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	send(2, first.Add(7*24*time.Hour))
	if got := e.Snapshot().SevenDayUtilization; got != 2 {
		t.Fatalf("restored previous week's usage: %v", got)
	}
}
