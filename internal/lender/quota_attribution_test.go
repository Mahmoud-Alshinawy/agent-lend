package lender

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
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
			send := func(pct float64) LeaseRecord {
				t.Helper()
				_, err := e.ingestProxy("a", proxyUsage{generation: true, deltaInput: 1,
					windows: proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: pct, ResetsAt: at}}})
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
				if _, err := e.ingestProxy("a", proxyUsage{windows: proxypolicy.Windows{SevenDay: &proxypolicy.Window{UsedPct: 30, ResetsAt: reset}}}); err != nil {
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

// Without a deadline, 0 -> 70 -> 0 -> 70 used to produce a 140% lease.
// The late lower sample cannot identify a new window, or clear a reserve.
func TestQuotaFluctuationsUnknownDeadline(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			c := newTestClock()
			store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
			load := func() *QuotaEngine {
				t.Helper()
				e, err := NewQuotaEngine(store, 25, WithQuotaClock(c.Now))
				if err != nil {
					t.Fatal(err)
				}
				return e
			}
			e := load()
			if _, err := e.CreateLease(LeaseCreateParams{ID: "a", PeerID: "p", Mode: protocol.ModeProxy, Agent: agent, WeeklyCapPct: 80}); err != nil {
				t.Fatal(err)
			}
			send := func(pct float64, deadline time.Time) LeaseRecord {
				t.Helper()
				_, err := e.ingestProxy("a", proxyUsage{generation: true, deltaInput: 1, windows: proxypolicy.Windows{
					FiveHour: &proxypolicy.Window{UsedPct: pct, ResetsAt: deadline},
					SevenDay: &proxypolicy.Window{UsedPct: 20},
				}})
				if err != nil {
					t.Fatal(err)
				}
				r, _ := e.GetLease("a")
				return r
			}
			var unknown time.Time
			send(0, unknown)
			send(70, unknown)
			e = load()
			send(0, unknown)
			if r := send(70, unknown); r.UsedFiveHourPct != 70 || r.State != protocol.LeaseActive {
				t.Fatalf("same rise counted twice: %+v", r)
			}
			send(75, unknown)
			if r := send(1, unknown); r.PauseCause != PauseLenderReserve || r.UsedFiveHourPct != 75 {
				t.Fatalf("lower reading cleared reserve: %+v", r)
			}
			reset := c.Now().Add(time.Hour)
			send(75, reset)
			if r := send(75, reset.Add(time.Minute)); !r.FiveHourResetsAt.Equal(reset) || r.UsedFiveHourPct != 75 {
				t.Fatalf("moving deadline reset live quota: %+v", r)
			}
			c.Advance(time.Hour)
			e.CheckTimers()
			if r := send(4, reset.Add(5*time.Hour)); r.State != protocol.LeaseActive || r.UsedFiveHourPct != 0 {
				t.Fatalf("did not resume on new window: %+v", r)
			}
		})
	}
}

func TestQuotaDurableBorrowerSplit(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			c := newTestClock()
			store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
			load := func() *QuotaEngine {
				t.Helper()
				e, err := NewQuotaEngine(store, 25, WithQuotaClock(c.Now))
				if err != nil {
					t.Fatal(err)
				}
				return e
			}
			e := load()
			for _, id := range []string{"a", "b"} {
				if _, err := e.CreateLease(LeaseCreateParams{ID: id, PeerID: id, Mode: protocol.ModeProxy, Agent: agent, WeeklyCapPct: 5}); err != nil {
					t.Fatal(err)
				}
			}
			at := c.Now().Add(time.Hour)
			send := func(id string, n int64, pct float64) {
				t.Helper()
				w := &proxypolicy.Window{UsedPct: pct, ResetsAt: at}
				_, err := e.ingestProxy(id, proxyUsage{generation: n != 0, deltaInput: n, usage: protocol.TokenUsage{Input: n, Requests: 1}, windows: proxypolicy.Windows{FiveHour: w, SevenDay: w}})
				if err != nil {
					t.Fatal(err)
				}
			}
			send("a", 0, 50)
			send("a", 20, 50)
			e = load()
			send("b", 80, 51)
			e = load()
			send("a", 0, 51)
			a, _ := e.GetLease("a")
			b, _ := e.GetLease("b")
			if a.UsedFiveHourPct != 0.2 || b.UsedFiveHourPct != 0.8 || a.UsedWeeklyPct != 0.2 || b.UsedWeeklyPct != 0.8 || a.TokenUsage.Input != 20 || b.TokenUsage.Input != 80 {
				t.Fatalf("split after restart: a=%+v b=%+v", a, b)
			}
			// An account-only increase after the restart has no borrower.
			send("a", 0, 58)
			send("b", 10, 59)
			if b, _ = e.GetLease("b"); b.UsedWeeklyPct != 1.8 || b.State != protocol.LeaseActive {
				t.Fatalf("account-only gap charged to b: %+v", b)
			}
		})
	}
}

func TestQuotaIdleGapAndLongGeneration(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			c := newTestClock()
			e, err := NewQuotaEngine(nil, 25, WithQuotaClock(c.Now))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = e.CreateLease(LeaseCreateParams{ID: "a", PeerID: "p", Mode: protocol.ModeProxy, Agent: agent, WeeklyCapPct: 5}); err != nil {
				t.Fatal(err)
			}
			reset := c.Now().Add(2 * time.Hour)
			send := func(start time.Time, five, week float64) LeaseRecord {
				t.Helper()
				_, err := e.ingestProxy("a", proxyUsage{generation: true, startedAt: start, deltaInput: 10, windows: proxypolicy.Windows{
					FiveHour: &proxypolicy.Window{UsedPct: five, ResetsAt: reset},
					SevenDay: &proxypolicy.Window{UsedPct: week, ResetsAt: reset},
				}})
				if err != nil {
					t.Fatal(err)
				}
				r, _ := e.GetLease("a")
				return r
			}
			send(c.Now(), 30, 30)
			c.Advance(15 * time.Minute)
			if r := send(c.Now(), 40, 35); r.UsedWeeklyPct != 0 || r.UsedFiveHourPct != 0 || r.State != protocol.LeaseActive {
				t.Fatalf("idle movement charged to new task: %+v", r)
			}
			start := c.Now()
			c.Advance(15 * time.Minute)
			if r := send(start, 42, 37); r.UsedWeeklyPct != 2 || r.UsedFiveHourPct != 2 {
				t.Fatalf("long generation mistaken for idle gap: %+v", r)
			}
			c.Advance(15 * time.Minute)
			if r := send(c.Now(), 75, 50); r.PauseCause != PauseLenderReserve || r.UsedWeeklyPct != 2 || r.UsedFiveHourPct != 2 {
				t.Fatalf("reserve must use live account reading: %+v", r)
			}
		})
	}
}

func TestQuotaNoGuessedPauseTime(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			c := newTestClock()
			store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
			e, err := NewQuotaEngine(store, 25, WithQuotaClock(c.Now))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = e.CreateLease(LeaseCreateParams{ID: "a", PeerID: "p", Mode: protocol.ModeProxy, Agent: agent}); err != nil {
				t.Fatal(err)
			}
			weekly := c.Now().Add(48 * time.Hour)
			send := func(used float64) []QuotaTransition {
				t.Helper()
				trs, err := e.ingestProxy("a", proxyUsage{windows: proxypolicy.Windows{
					FiveHour: &proxypolicy.Window{UsedPct: used},
					SevenDay: &proxypolicy.Window{UsedPct: 20, ResetsAt: weekly},
				}})
				if err != nil {
					t.Fatal(err)
				}
				return trs
			}
			if got := send(80); len(got) != 1 || got[0].ResetsAt != nil || got[0].PauseCause != PauseLenderReserve {
				t.Fatalf("5h pause advertised a guessed deadline: %+v", got)
			}
			c.Advance(4 * time.Hour)
			if got := send(1); len(got) != 0 {
				t.Fatalf("early dip released reserve: %+v", got)
			}
			e, err = NewQuotaEngine(store, 25, WithQuotaClock(c.Now))
			if err != nil {
				t.Fatal(err)
			}
			c.Advance(2 * time.Hour)
			if got := e.CheckTimers(); len(got) != 0 {
				t.Fatalf("resumed without fresh data: %+v", got)
			}
			if got := send(2); len(got) != 1 || got[0].NewState != protocol.LeaseActive {
				t.Fatalf("new low reading after 6h stuck: %+v", got)
			}
		})
	}
}

func TestQuotaImpossibleLegacyTotals(t *testing.T) {
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	if err := store.Save([]LeaseRecord{
		{ID: "a", Agent: "claude", State: protocol.LeaseActive, UsedFiveHourPct: 140, UsedWeeklyPct: 121, StopAtWeeklyReset: true},
		{ID: "b", Agent: "codex", State: protocol.LeasePaused, UsedFiveHourPct: 143, UsedWeeklyPct: 130, PauseCause: PauseLenderReserve},
	}); err != nil {
		t.Fatal(err)
	}
	e, err := NewQuotaEngine(store, 25)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := e.GetLease("a")
	b, _ := e.GetLease("b")
	if a.UsedFiveHourPct != 100 || b.UsedFiveHourPct != 100 || a.UsedWeeklyPct != 100 || b.UsedWeeklyPct != 130 || b.PauseCause != PauseLenderReserve {
		t.Fatalf("legacy correction affected safety reserve or rollover: %+v %+v", a, b)
	}
}

func TestQuotaLatePreviousEpochCannotPauseOrRecoverTelemetry(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			c := newTestClock()
			e, err := NewQuotaEngine(nil, 25, WithQuotaClock(c.Now))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = e.CreateLease(LeaseCreateParams{ID: "a", PeerID: "p", Mode: protocol.ModeProxy, Agent: agent, FiveHourCapPct: 10}); err != nil {
				t.Fatal(err)
			}
			send := func(pct float64, at time.Time) LeaseRecord {
				t.Helper()
				if _, err := e.ingestProxy("a", proxyUsage{generation: true, deltaInput: 1, windows: proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: pct, ResetsAt: at}}}); err != nil {
					t.Fatal(err)
				}
				r, _ := e.GetLease("a")
				return r
			}
			first := c.Now().Add(time.Hour)
			send(80, first)
			if r := send(1, first.Add(5*time.Hour)); r.State != protocol.LeaseActive {
				t.Fatalf("advance did not clear pause: %+v", r)
			}
			if r := send(87, first); r.State != protocol.LeaseActive || r.UsedFiveHourPct != 0 || r.MissingFiveHour != 1 {
				t.Fatalf("accepted previous epoch: %+v", r)
			}
			if r := send(170, first.Add(5*time.Hour)); r.State != protocol.LeaseActive || r.UsedFiveHourPct != 0 || r.MissingFiveHour != 2 {
				t.Fatalf("accepted invalid data: %+v", r)
			}
		})
	}
}

func TestQuotaMixedChatAndProxyActivity(t *testing.T) {
	c := newTestClock()
	e, err := NewQuotaEngine(nil, 25, WithQuotaClock(c.Now))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"chat", "proxy-a", "proxy-b"} {
		p := LeaseCreateParams{ID: id, PeerID: id, Agent: "claude", WeeklyCapPct: 12}
		if id != "chat" {
			p.Mode = protocol.ModeProxy
		}
		if _, err = e.CreateLease(p); err != nil {
			t.Fatal(err)
		}
	}
	sample := func(id string, n int64, pct float64) {
		t.Helper()
		w := &proxypolicy.Window{UsedPct: pct}
		if _, err := e.ingestProxy(id, proxyUsage{generation: n != 0, deltaInput: n, windows: proxypolicy.Windows{FiveHour: w, SevenDay: w}}); err != nil {
			t.Fatal(err)
		}
	}
	sample("proxy-a", 0, 10)
	if _, err = e.IngestStatusLine("chat", "session", StatusLinePayload{Cost: &StatusLineCost{TotalCostUSD: 0.1}}); err != nil {
		t.Fatal(err)
	}
	sample("proxy-a", 10000, 10)
	sample("proxy-b", 30000, 16)
	// One third of each increase for the chat lease, then the two token
	// leases divide their remaining four points in a 1:3 ratio.
	for id, want := range map[string]float64{"chat": 2, "proxy-a": 1, "proxy-b": 3} {
		r, _ := e.GetLease(id)
		if r.UsedWeeklyPct != want || r.UsedFiveHourPct != want {
			t.Errorf("%s: weekly=%v five=%v want=%v", id, r.UsedWeeklyPct, r.UsedFiveHourPct, want)
		}
	}
}
