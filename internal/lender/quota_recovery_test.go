package lender

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func recoveryEngine(t *testing.T, store *LeaseStore, clock *testClock, path string) *QuotaEngine {
	t.Helper()
	e, err := NewQuotaEngine(store, 25, WithQuotaClock(clock.Now), WithRateLimitSnapshot(path))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func recoveryLease(t *testing.T, e *QuotaEngine, id, agent string) LeaseRecord {
	t.Helper()
	r, err := e.CreateLease(LeaseCreateParams{ID: id, PeerID: "p", Agent: agent, Mode: protocol.ModeProxy})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func recoverySample(t *testing.T, e *QuotaEngine, id string, w proxypolicy.Windows) LeaseRecord {
	t.Helper()
	if _, err := e.ingestProxy(id, proxyUsage{generation: true, deltaInput: 1, windows: w}); err != nil {
		t.Fatal(err)
	}
	r, _ := e.GetLease(id)
	return r
}

func TestRecoveryEndedLease(t *testing.T) {
	for _, agent := range []string{"codex", "claude"} {
		t.Run(agent, func(t *testing.T) {
			clock := newTestClock()
			store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
			e := recoveryEngine(t, store, clock, "")
			recoveryLease(t, e, "a", agent)
			at := clock.Now().Add(time.Hour)
			recoverySample(t, e, "a", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 10, ResetsAt: at}, SevenDay: &proxypolicy.Window{UsedPct: 95, ResetsAt: at}})
			if _, err := e.ReleaseLease("a", "done"); err != nil {
				t.Fatal(err)
			}
			clock.Advance(2 * time.Hour)
			e.CheckTimers()
			recoveryLease(t, e, "b", agent)
			if r := recoverySample(t, e, "b", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 80}, SevenDay: &proxypolicy.Window{UsedPct: 2}}); r.PauseCause != PauseLenderReserve {
				t.Fatal(r)
			}
			for _, id := range []string{"c", "d"} {
				if id == "d" {
					f, err := store.load()
					if err != nil {
						t.Fatal(err)
					}
					slices.Reverse(f.Leases)
					if err := store.save(f); err != nil {
						t.Fatal(err)
					}
				}
				e = recoveryEngine(t, store, clock, "")
				reading := e.FreshReading(agent)
				if reason, _ := e.noQuotaReason(reading); reason == "" {
					t.Error("approval missed reserve")
				}
				if reading.SevenDay == nil || reading.SevenDay.UsedPct != 2 {
					t.Error("restored old week")
				}
				recoveryLease(t, e, id, agent)
				p := &apiProxy{d: &Server{quota: e}}
				if r, blocked := p.admit(id); !blocked || r.status != 429 {
					t.Errorf("%s admitted after restart", id)
				}
			}
		})
	}
}

func TestRecoveryUntimedWeekly(t *testing.T) {
	for _, agent := range []string{"codex", "claude"} {
		t.Run(agent, func(t *testing.T) {
			clock := newTestClock()
			store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
			at := clock.Now().Add(48 * time.Hour)
			if err := store.Save([]LeaseRecord{{ID: "a", Agent: agent, PeerID: "p", State: protocol.LeaseActive, LastPct: 10, LastResetsAt: at, WeeklyCapPct: 5, UpdatedAt: clock.Now()}}); err != nil {
				t.Fatal(err)
			}
			clock.Advance(8 * time.Hour)
			e := recoveryEngine(t, store, clock, "")
			for i, pct := range []float64{30, 32, 32} {
				r := recoverySample(t, e, "a", proxypolicy.Windows{SevenDay: &proxypolicy.Window{UsedPct: pct, ResetsAt: at}})
				if r.State != protocol.LeaseActive || r.UsedWeeklyPct != pct-30 {
					t.Fatalf("sample %d: %s, charged %g", i, r.State, r.UsedWeeklyPct)
				}
			}
		})
	}
}

func TestRecoveryProxy(t *testing.T) {
	reg, err := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewCodex(), res: installed("codex")})
	if err != nil {
		t.Fatal(err)
	}
	h := &proxyHarness{chatHarness: newChatHarness(t, harnessOpts{adapters: reg, lease: protocol.LeaseRequest{Agent: "codex", Mode: protocol.ModeProxy, MaxHours: 24}})}
	p := h.d.proxy
	p.creds.readFile = func(string) ([]byte, error) { return []byte(`{"tokens":{"access_token":"fake-token"}}`), nil }
	var probes atomic.Int32
	p.creds.run = func(_ context.Context, c refreshCmd) ([]byte, error) {
		if !strings.Contains(string(c.stdin), `"method":"account/rateLimits/read"`) || !slices.Equal(c.args, []string{"app-server"}) {
			t.Error("unexpected command")
			return nil, fmt.Errorf("wrong command")
		}
		n := probes.Add(1)
		pct, mins := "10", 300
		var reset any = h.clock.Now().Add(time.Hour).Unix()
		switch n {
		case 1:
			return nil, fmt.Errorf("offline")
		case 2:
			mins = 10080
		case 3:
			pct = "null"
		case 4:
			pct = "101"
		case 5:
			reset = h.clock.Now().Add(-time.Hour).Unix()
		case 6:
			h.clock.Advance(6 * time.Minute) // delayed low response is stale
		case 7:
			pct = "85"
			reset = nil
		}
		encoded, err := json.Marshal(reset)
		if err != nil {
			return nil, err
		}
		out := fmt.Sprintf(`{"id":2,"result":{"rateLimits":{"limitId":"codex","primary":{"windowDurationMins":%d,"usedPercent":%s,"resetsAt":%s}}}}`, mins, pct, encoded)
		return []byte(out), nil
	}
	up := &fakeUpstream{handle: func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{"X-Codex-Primary-Window-Minutes": "300", "X-Codex-Primary-Used-Percent": "80"}, strings.NewReader("{}"))
	}}
	p.client.Transport = up
	send := func(want int) {
		t.Helper()
		resp, b := h.do("POST", "/responses", nil, `{"model":"gpt-5","input":"hi"}`)
		if resp.StatusCode != want {
			t.Fatalf("want %d got %d %s", want, resp.StatusCode, b)
		}
	}
	send(200)
	eventually(t, "reserve pause", func() bool { r, _ := h.d.quota.GetLease(h.leaseID); return r.PauseCause == PauseLenderReserve })
	h.clock.Advance(6 * time.Hour)
	h.d.quota.CheckTimers()
	for i := 1; i <= 7; i++ {
		resp, _ := h.do("GET", "/models", nil, "")
		if resp.StatusCode != 429 || up.n() != 1 || probes.Load() != int32(i) {
			t.Fatalf("metadata status %d, upstream %d, reads %d", resp.StatusCode, up.n(), probes.Load())
		}
		if i != 6 {
			send(429)
			if up.n() != 1 || probes.Load() != int32(i) {
				t.Fatal("generation or repeated probe during pause")
			}
			if i == 7 {
				if w := h.d.quota.AgentReading("codex", 0).FiveHour; w == nil || w.UsedPct != 85 {
					t.Fatal("high reading lost")
				}
				h.clock.Advance(6 * time.Hour)
			} else {
				h.clock.Advance(6 * time.Minute)
			}
		}
	}
	// A retry can trigger the fixed account read but must never forward
	// the generation that arrived while paused, even on a fresh low.
	send(429)
	if up.n() != 1 || probes.Load() != 8 {
		t.Fatal("triggering generation reached upstream or failed to refresh")
	}
	if r, _ := h.d.quota.GetLease(h.leaseID); r.State != protocol.LeaseActive || r.TokenUsage.Requests != 1 {
		t.Fatalf("after low reading: %s, requests %d", r.State, r.TokenUsage.Requests)
	}
	send(200)
	if up.n() != 2 {
		t.Fatal("no generation after recovery")
	}
}

func TestRecoverySplitWrite(t *testing.T) {
	clock := newTestClock()
	dir := t.TempDir()
	store := NewLeaseStore(filepath.Join(dir, "leases.json"))
	path := filepath.Join(dir, "rates.json")
	e := recoveryEngine(t, store, clock, path)
	recoveryLease(t, e, "a", "claude")
	at := clock.Now().Add(time.Hour)
	recoverySample(t, e, "a", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 10, ResetsAt: at}, SevenDay: &proxypolicy.Window{UsedPct: 90, ResetsAt: at}})
	before, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Hour)
	e.CheckTimers()
	recoveryLease(t, e, "b", "claude")
	recoverySample(t, e, "b", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 80}, SevenDay: &proxypolicy.Window{UsedPct: 1}})
	// Crash after writing the standalone Claude snapshot, before leases.json.
	if err := store.save(before); err != nil {
		t.Fatal(err)
	}
	e = recoveryEngine(t, store, clock, path)
	e.CheckTimers()
	if r := e.FreshReading("claude"); r.FiveHour == nil || r.FiveHour.UsedPct != 80 || r.SevenDay == nil || r.SevenDay.UsedPct != 1 {
		t.Fatal("old lease displaced new snapshot")
	}
}

func TestRecoveryExistingLeaseSplitWrite(t *testing.T) {
	clock := newTestClock()
	dir := t.TempDir()
	store := NewLeaseStore(filepath.Join(dir, "leases.json"))
	path := filepath.Join(dir, "rates.json")
	e := recoveryEngine(t, store, clock, path)
	recoveryLease(t, e, "a", "claude")
	recoverySample(t, e, "a", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 10}})
	before, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	recoverySample(t, e, "a", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 80}})
	if err := store.save(before); err != nil {
		t.Fatal(err)
	}
	e = recoveryEngine(t, store, clock, path)
	if r, _ := e.GetLease("a"); r.PauseCause != PauseLenderReserve {
		t.Fatal("active lease bypasses newer standalone reserve")
	}
}

func TestRecoveryNewWindowSplitWrite(t *testing.T) {
	clock := newTestClock()
	dir := t.TempDir()
	store := NewLeaseStore(filepath.Join(dir, "leases.json"))
	path := filepath.Join(dir, "rates.json")
	e := recoveryEngine(t, store, clock, path)
	recoveryLease(t, e, "a", "claude")
	recoverySample(t, e, "a", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 70}})
	recoverySample(t, e, "a", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 80}})
	before, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(6 * time.Hour)
	recoverySample(t, e, "a", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 2, ResetsAt: clock.Now().Add(time.Hour)}})
	if err := store.save(before); err != nil {
		t.Fatal(err)
	}
	for _, delay := range []time.Duration{0, 2 * time.Hour} {
		clock.Advance(delay)
		e = recoveryEngine(t, store, clock, path)
		if r, _ := e.GetLease("a"); r.State != protocol.LeaseActive || r.UsedFiveHourPct != 0 {
			t.Errorf("after %v: inherited %s and %g from prior window", delay, r.State, r.UsedFiveHourPct)
		}
		if w := e.AgentReading("claude", 0).FiveHour; w != nil && w.UsedPct == 80 {
			t.Error("expired newer snapshot resurrected old peak")
		}
	}
}

func TestRecoveryCodexBucket(t *testing.T) {
	now := newTestClock().Now()
	const low = `{"primary":{"windowDurationMins":300,"usedPercent":1}}`
	for _, byID := range []string{`{}`, `{"other":` + low + `}`, `{"codex":{"limitId":"other","primary":{"windowDurationMins":300,"usedPercent":1}}}`} {
		raw := []byte(`{"id":2,"result":{"rateLimits":` + low + `,"rateLimitsByLimitId":` + byID + `}}`)
		if !codexAccountWindows(raw, now).Empty() {
			t.Errorf("trusted wrong bucket %s", byID)
		}
	}
	raw := []byte(`{"id":2,"result":{"rateLimits":` + low + `,"rateLimitsByLimitId":{"codex":{"secondary":{"windowDurationMins":300,"usedPercent":87},"primary":{"windowDurationMins":10080,"usedPercent":19}}}}}`)
	w := codexAccountWindows(raw, now)
	if w.FiveHour == nil || w.FiveHour.UsedPct != 87 || w.SevenDay == nil || w.SevenDay.UsedPct != 19 {
		t.Fatal("wrong bucket or window mapping")
	}
}

func TestRecoveryWeeklySplitWrite(t *testing.T) {
	clock := newTestClock()
	dir := t.TempDir()
	store := NewLeaseStore(filepath.Join(dir, "leases.json"))
	path := filepath.Join(dir, "rates.json")
	e := recoveryEngine(t, store, clock, path)
	recoveryLease(t, e, "stop", "claude")
	if _, err := e.CreateLease(LeaseCreateParams{ID: "roll", PeerID: "p", Agent: "claude", Mode: protocol.ModeProxy, AllowRollover: true}); err != nil {
		t.Fatal(err)
	}
	recoverySample(t, e, "roll", proxypolicy.Windows{SevenDay: &proxypolicy.Window{UsedPct: 90}})
	before, err := store.load()
	if err != nil {
		t.Fatal(err)
	}
	for i := range before.Leases {
		before.Leases[i].PendingWeeklyRequests = 1
	}
	clock.Advance(8 * 24 * time.Hour)
	recoverySample(t, e, "roll", proxypolicy.Windows{SevenDay: &proxypolicy.Window{UsedPct: 1}})
	if err := store.save(before); err != nil {
		t.Fatal(err)
	}
	e = recoveryEngine(t, store, clock, path)
	if r, _ := e.GetLease("stop"); r.State != protocol.LeaseExpired {
		t.Fatal("weekly stop missed")
	}
	if r, _ := e.GetLease("roll"); r.State != protocol.LeaseActive || r.LastPct != 1 || r.PendingWeeklyRequests != 0 || r.PendingWeeklyCost != 0 {
		t.Fatalf("rollover: state %s last %g pending %d/%g", r.State, r.LastPct, r.PendingWeeklyRequests, r.PendingWeeklyCost)
	}
}
