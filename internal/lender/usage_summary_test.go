package lender

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func newSummaryQuota(t *testing.T, now time.Time) *QuotaEngine {
	t.Helper()
	q, err := NewQuotaEngine(NewLeaseStore(filepath.Join(t.TempDir(), "leases.json")), 30)
	if err != nil {
		t.Fatal(err)
	}
	q.now = func() time.Time { return now }
	return q
}

func setWindows(q *QuotaEngine, agent string, fiveHour, weekly float64, observed, fiveReset, weeklyReset time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	ws := q.windowsLocked(agent)
	ws.fiveHour.windowSnapshot = windowSnapshot{UsedPct: fiveHour, ResetsAt: fiveReset, ObservedAt: observed}
	ws.fiveHour.known = true
	ws.sevenDay.windowSnapshot = windowSnapshot{UsedPct: weekly, ResetsAt: weeklyReset, ObservedAt: observed}
	ws.sevenDay.known = true
}

func summaryCatalog() []AgentAvailability {
	pct := 12.5
	return []AgentAvailability{
		{LendableAgent: protocol.LendableAgent{Name: "claude", Available: true}},
		{LendableAgent: protocol.LendableAgent{Name: "codex", Available: true}},
		{LendableAgent: protocol.LendableAgent{Name: protocol.AgentOpenCodeGo, Available: true}},
		{LendableAgent: protocol.LendableAgent{Name: "opencode", Available: true}},
		{LendableAgent: protocol.LendableAgent{Name: "agy", Available: true, Models: []protocol.LendableModel{{ID: "m", FiveHourPct: &pct, WeeklyPct: &pct}}}},
		{LendableAgent: protocol.LendableAgent{Name: "claude", Available: false}},
	}
}

func TestApplyUsageSharing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	q := newSummaryQuota(t, now)
	observed := now.Add(-time.Minute)
	setWindows(q, "claude", 41, 63, observed, now.Add(2*time.Hour), now.Add(72*time.Hour))
	setWindows(q, "codex", 7, 9, observed, now.Add(3*time.Hour), now.Add(96*time.Hour))

	t.Run("on by default", func(t *testing.T) {
		list := summaryCatalog()
		applyUsageSharing(list, config.DefaultLenderConfig(), q)
		c := list[0].Usage
		if c == nil || *c.FiveHourPct != 41 || *c.WeeklyPct != 63 || c.ReservePct != 30 ||
			!c.FiveHourResetsAt.Equal(now.Add(2*time.Hour)) || !c.WeeklyResetsAt.Equal(now.Add(72*time.Hour)) || !c.ObservedAt.Equal(observed) {
			t.Fatalf("claude usage = %+v", c)
		}
		if x := list[1].Usage; x == nil || *x.FiveHourPct != 7 || *x.WeeklyPct != 9 {
			t.Errorf("codex usage = %+v", x)
		}
		// No reading yet: a summary that only carries the reserve.
		if g := list[2].Usage; g == nil || g.FiveHourPct != nil || g.WeeklyPct != nil || g.ObservedAt != nil || g.ReservePct != 30 {
			t.Errorf("opencode-go usage = %+v", g)
		}
		if list[3].Usage != nil || list[4].Usage != nil || list[5].Usage != nil {
			t.Errorf("usage on USD/unavailable agents: %+v %+v %+v", list[3].Usage, list[4].Usage, list[5].Usage)
		}
		if list[4].Models[0].FiveHourPct == nil {
			t.Error("model percentages were stripped while sharing is on")
		}
	})

	t.Run("off strips usage and model percentages", func(t *testing.T) {
		cfg := config.DefaultLenderConfig()
		off := false
		cfg.ShareUsageSummary = &off
		list := summaryCatalog()
		list[0].Usage = &protocol.AgentUsageSummary{ReservePct: 1}
		applyUsageSharing(list, cfg, q)
		for _, a := range list {
			if a.Usage != nil {
				t.Errorf("%s usage = %+v, want none", a.Name, a.Usage)
			}
		}
		if m := list[4].Models[0]; m.FiveHourPct != nil || m.WeeklyPct != nil || m.ID != "m" {
			t.Errorf("model = %+v, want percentages stripped", m)
		}
	})

	t.Run("stale readings are not shared", func(t *testing.T) {
		q2 := newSummaryQuota(t, now)
		setWindows(q2, "claude", 50, 50, now.Add(-24*time.Hour), now.Add(time.Hour), now.Add(48*time.Hour))
		list := summaryCatalog()
		applyUsageSharing(list, config.DefaultLenderConfig(), q2)
		if u := list[0].Usage; u == nil || u.FiveHourPct != nil || u.WeeklyPct != nil {
			t.Errorf("stale usage = %+v", u)
		}
	})
}

func TestSharesUsageSummaryDefaultAndPolicyReload(t *testing.T) {
	t.Parallel()
	if !(config.LenderConfig{}).SharesUsageSummary() {
		t.Error("nil share_usage_summary should share")
	}
	tmp := t.TempDir()
	path := filepath.Join(tmp, "lender.json")
	cfg := config.DefaultLenderConfig()
	if err := config.SaveLenderConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: cfg, configPath: path}
	if !d.policyConfig().SharesUsageSummary() {
		t.Error("default policy should share usage")
	}
	off := false
	cfg.ShareUsageSummary = &off
	if err := config.SaveLenderConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	if d.policyConfig().SharesUsageSummary() {
		t.Error("config set lender.share_usage_summary false should apply without restart")
	}
}
