package lender

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestValidateReservePct(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		pct     int
		wantErr bool
	}{
		{"zero rejected", 0, true},
		{"negative rejected", -10, true},
		{"hundred rejected", 100, true},
		{"above hundred rejected", 120, true},
		{"one allowed", 1, false},
		{"default 25 allowed", 25, false},
		{"ninety-nine allowed", 99, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateReservePct(tt.pct)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateReservePct(%d) err = %v, wantErr %v", tt.pct, err, tt.wantErr)
			}
		})
	}
}

func TestQuotaEngine_LenderReserveHardPauseAndAutoResume(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	fiveHourReset := now.Add(2 * time.Hour)
	weekReset := now.Add(5 * 24 * time.Hour)

	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	var transitions []QuotaTransition
	eng, err := NewQuotaEngine(store, 25,
		WithQuotaClock(func() time.Time { return now }),
		WithQuotaTransitionHandler(func(tr QuotaTransition) {
			transitions = append(transitions, tr)
		}),
	)
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}

	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-1", PeerID: "peer-1", WeeklyCapPct: 30}); err != nil {
		t.Fatalf("CreateLease 1: %v", err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-2", PeerID: "peer-2", WeeklyCapPct: 30}); err != nil {
		t.Fatalf("CreateLease 2: %v", err)
	}

	// Hit 75% 5h utilization -> 25% reserve breached -> BOTH leases paused account-wide.
	_, err = eng.IngestStatusLine("lease-1", "sess-1", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 0.50},
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 75.0, ResetsAt: FlexibleTime{fiveHourReset}},
			SevenDay: &RateLimitWindow{Utilization: 20.0, ResetsAt: FlexibleTime{weekReset}},
		},
	})
	if err != nil {
		t.Fatalf("IngestStatusLine: %v", err)
	}

	for _, id := range []string{"lease-1", "lease-2"} {
		rec, ok := eng.GetLease(id)
		if !ok {
			t.Fatalf("lease %s missing", id)
		}
		if rec.State != protocol.LeasePaused || rec.PauseCause != PauseLenderReserve {
			t.Fatalf("lease %s = (%s, %s), want (paused, lender_reserve)", id, rec.State, rec.PauseCause)
		}
	}
	if len(transitions) != 2 {
		t.Fatalf("expected 2 pause transitions, got %d", len(transitions))
	}
	if transitions[0].ResetsAt == nil || !transitions[0].ResetsAt.Equal(fiveHourReset) {
		t.Fatalf("pause transition ResetsAt = %v, want %v", transitions[0].ResetsAt, fiveHourReset)
	}

	bar := eng.FormatStatusBar("lease-1")
	if !strings.Contains(bar, "PAUSED (lender reserve)") || !strings.Contains(bar, "2h00m") {
		t.Fatalf("unexpected status bar: %q", bar)
	}

	// Advance clock past fiveHourReset -> CheckTimers auto-resumes both without popup.
	now = fiveHourReset.Add(time.Second)
	resumed := eng.CheckTimers()
	if len(resumed) != 2 {
		t.Fatalf("expected 2 resume transitions, got %d", len(resumed))
	}
	for _, id := range []string{"lease-1", "lease-2"} {
		rec, _ := eng.GetLease(id)
		if rec.State != protocol.LeaseActive {
			t.Fatalf("lease %s state after reset = %s, want active", id, rec.State)
		}
	}
}

func TestQuotaEngine_BorrowerFiveHourBurstCapPauseAndResume(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	fhReset := now.Add(3 * time.Hour)
	wkReset := now.Add(5 * 24 * time.Hour)

	eng, err := NewQuotaEngine(nil, 25, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{
		ID:             "lease-burst",
		PeerID:         "peer-1",
		WeeklyCapPct:   50,
		FiveHourCapPct: 10,
	}); err != nil {
		t.Fatalf("CreateLease: %v", err)
	}

	// Baseline tick at 20% 5h utilization.
	_, _ = eng.IngestStatusLine("lease-burst", "s1", StatusLinePayload{
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 20, ResetsAt: FlexibleTime{fhReset}},
			SevenDay: &RateLimitWindow{Utilization: 10, ResetsAt: FlexibleTime{wkReset}},
		},
	})
	// Borrower incurs cost and 5h utilization jumps +10% (to 30%, well below 75% lender reserve).
	trs, err := eng.IngestStatusLine("lease-burst", "s1", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 1.25},
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 30, ResetsAt: FlexibleTime{fhReset}},
			SevenDay: &RateLimitWindow{Utilization: 12, ResetsAt: FlexibleTime{wkReset}},
		},
	})
	if err != nil {
		t.Fatalf("IngestStatusLine: %v", err)
	}
	if len(trs) != 1 || trs[0].NewState != protocol.LeasePaused || trs[0].PauseCause != PauseFiveHourBurst {
		t.Fatalf("unexpected transitions: %+v", trs)
	}

	// 5h epoch rolls over -> resumes automatically and resets UsedFiveHourPct to 0.
	nextFHReset := fhReset.Add(5 * time.Hour)
	now = fhReset.Add(time.Minute)
	trs, err = eng.IngestStatusLine("lease-burst", "s1", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 1.25},
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 2, ResetsAt: FlexibleTime{nextFHReset}},
			SevenDay: &RateLimitWindow{Utilization: 12, ResetsAt: FlexibleTime{wkReset}},
		},
	})
	if err != nil {
		t.Fatalf("IngestStatusLine after reset: %v", err)
	}
	if len(trs) != 1 || trs[0].NewState != protocol.LeaseActive {
		t.Fatalf("expected resume transition, got %+v", trs)
	}
	rec, _ := eng.GetLease("lease-burst")
	if rec.UsedFiveHourPct != 0 {
		t.Fatalf("UsedFiveHourPct after 5h rollover = %.2f, want 0", rec.UsedFiveHourPct)
	}
}

func TestQuotaEngine_ConcurrentAttributionAndLagFix(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	fhReset := now.Add(4 * time.Hour)
	wkReset := now.Add(6 * 24 * time.Hour)

	eng, err := NewQuotaEngine(nil, 25, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}
	_, _ = eng.CreateLease(LeaseCreateParams{ID: "lease-a", PeerID: "peer-a", WeeklyCapPct: 50})
	_, _ = eng.CreateLease(LeaseCreateParams{ID: "lease-b", PeerID: "peer-b", WeeklyCapPct: 50})

	// Initial baseline: 10% weekly.
	_, _ = eng.IngestStatusLine("lease-a", "sa", StatusLinePayload{
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 10, ResetsAt: FlexibleTime{fhReset}},
			SevenDay: &RateLimitWindow{Utilization: 10, ResetsAt: FlexibleTime{wkReset}},
		},
	})

	// Pure lender usage: weekly jumps 10% -> 15% while neither borrower incurs cost.
	_, _ = eng.IngestStatusLine("lease-a", "sa", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 0},
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 15, ResetsAt: FlexibleTime{fhReset}},
			SevenDay: &RateLimitWindow{Utilization: 15, ResetsAt: FlexibleTime{wkReset}},
		},
	})
	if recA, _ := eng.GetLease("lease-a"); recA.UsedWeeklyPct != 0 {
		t.Fatalf("lender-only usage charged lease-a %.2f%%, want 0%%", recA.UsedWeeklyPct)
	}

	// Tick 1 (1-tick lag): lease-a incurs $3.00, lease-b incurs $1.00, but utilization hasn't updated yet (still 15%).
	_, _ = eng.IngestStatusLine("lease-a", "sa", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 3.00},
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 15, ResetsAt: FlexibleTime{fhReset}},
			SevenDay: &RateLimitWindow{Utilization: 15, ResetsAt: FlexibleTime{wkReset}},
		},
	})
	_, _ = eng.IngestStatusLine("lease-b", "sb", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 1.00},
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 15, ResetsAt: FlexibleTime{fhReset}},
			SevenDay: &RateLimitWindow{Utilization: 15, ResetsAt: FlexibleTime{wkReset}},
		},
	})

	// Tick 2: no new cost on either session, but utilization catches up +4.0% (15% -> 19%).
	// Accumulated pending cost ($3 vs $1) must attribute 3.0% to lease-a and 1.0% to lease-b (no free quota!).
	_, _ = eng.IngestStatusLine("lease-a", "sa", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 3.00},
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 19, ResetsAt: FlexibleTime{fhReset}},
			SevenDay: &RateLimitWindow{Utilization: 19, ResetsAt: FlexibleTime{wkReset}},
		},
	})

	recA, _ := eng.GetLease("lease-a")
	recB, _ := eng.GetLease("lease-b")
	if math.Abs(recA.UsedWeeklyPct-3.0) > 1e-6 {
		t.Fatalf("lease-a UsedWeeklyPct = %.4f, want 3.0", recA.UsedWeeklyPct)
	}
	if math.Abs(recB.UsedWeeklyPct-1.0) > 1e-6 {
		t.Fatalf("lease-b UsedWeeklyPct = %.4f, want 1.0", recB.UsedWeeklyPct)
	}
	if recA.PendingWeeklyCost != 0 || recB.PendingWeeklyCost != 0 {
		t.Fatalf("pending costs not cleared after attribution: a=%.2f b=%.2f", recA.PendingWeeklyCost, recB.PendingWeeklyCost)
	}
}

func TestQuotaEngine_WeeklyResetRolloverPolicies(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	wkReset1 := now.Add(24 * time.Hour)
	wkReset2 := wkReset1.Add(7 * 24 * time.Hour)

	eng, err := NewQuotaEngine(nil, 25, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}

	// Default lease: stop_at_weekly_reset = true.
	_, _ = eng.CreateLease(LeaseCreateParams{ID: "lease-stop", PeerID: "p1", WeeklyCapPct: 20, AllowRollover: false})
	// Rollover lease: stop_at_weekly_reset = false.
	_, _ = eng.CreateLease(LeaseCreateParams{ID: "lease-roll", PeerID: "p2", WeeklyCapPct: 20, AllowRollover: true})

	// Baseline in epoch 1 at 50%.
	_, _ = eng.IngestStatusLine("lease-roll", "sr", StatusLinePayload{
		RateLimits: &RateLimits{SevenDay: &RateLimitWindow{Utilization: 50, ResetsAt: FlexibleTime{wkReset1}}},
	})
	// Use 12% in epoch 1 (50 -> 62%).
	_, _ = eng.IngestStatusLine("lease-roll", "sr", StatusLinePayload{
		Cost:       &StatusLineCost{TotalCostUSD: 2.0},
		RateLimits: &RateLimits{SevenDay: &RateLimitWindow{Utilization: 62, ResetsAt: FlexibleTime{wkReset1}}},
	})

	// Weekly reset happens -> epoch 2 starts at 0% (resets_at advances to wkReset2).
	now = wkReset1.Add(time.Minute)
	_, _ = eng.IngestStatusLine("lease-roll", "sr", StatusLinePayload{
		Cost:       &StatusLineCost{TotalCostUSD: 2.0},
		RateLimits: &RateLimits{SevenDay: &RateLimitWindow{Utilization: 0, ResetsAt: FlexibleTime{wkReset2}}},
	})

	recStop, _ := eng.GetLease("lease-stop")
	if recStop.State != protocol.LeaseExpired {
		t.Fatalf("lease-stop state = %s, want expired on weekly reset", recStop.State)
	}

	recRoll, _ := eng.GetLease("lease-roll")
	if recRoll.State != protocol.LeaseActive {
		t.Fatalf("lease-roll state = %s, want active after rollover", recRoll.State)
	}
	if math.Abs(recRoll.UsedWeeklyPct-12.0) > 1e-6 || recRoll.LastPct != 0 {
		t.Fatalf("lease-roll after rollover: UsedWeeklyPct=%.2f LastPct=%.2f, want 12.0 and 0.0", recRoll.UsedWeeklyPct, recRoll.LastPct)
	}

	// Using 8% more in epoch 2 hits the 20% monotonic cap (12% + 8% = 20%) and ends lease-roll.
	trs, _ := eng.IngestStatusLine("lease-roll", "sr", StatusLinePayload{
		Cost:       &StatusLineCost{TotalCostUSD: 3.5},
		RateLimits: &RateLimits{SevenDay: &RateLimitWindow{Utilization: 8, ResetsAt: FlexibleTime{wkReset2}}},
	})
	recRoll, _ = eng.GetLease("lease-roll")
	if recRoll.State != protocol.LeaseExpired {
		t.Fatalf("lease-roll state = %s, want expired at 20%% cumulative cap (transitions=%+v)", recRoll.State, trs)
	}
}

func TestQuotaEngine_USDFallbackForAPIKeyLender(t *testing.T) {
	t.Parallel()

	storePath := filepath.Join(t.TempDir(), "leases.json")
	store := NewLeaseStore(storePath)
	eng, err := NewQuotaEngine(store, 25)
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}
	_, _ = eng.CreateLease(LeaseCreateParams{ID: "lease-usd", PeerID: "p1", MaxUSD: 5.0})

	// rate_limits is nil (API-key lender).
	_, _ = eng.IngestStatusLine("lease-usd", "s1", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 3.25},
	})
	if rec, _ := eng.GetLease("lease-usd"); rec.State != protocol.LeaseActive {
		t.Fatalf("expected active at $3.25/$5.00, got %s", rec.State)
	}

	_, _ = eng.IngestStatusLine("lease-usd", "s1", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 5.10},
	})
	if rec, _ := eng.GetLease("lease-usd"); rec.State != protocol.LeaseExpired {
		t.Fatalf("expected expired at $5.10/$5.00, got %s", rec.State)
	}

	// Reload from leases.json and verify persisted numeric metadata.
	reloaded, err := NewQuotaEngine(NewLeaseStore(storePath), 25)
	if err != nil {
		t.Fatalf("reload QuotaEngine: %v", err)
	}
	rec, ok := reloaded.GetLease("lease-usd")
	if !ok || rec.State != protocol.LeaseExpired || math.Abs(rec.UsedUSD-5.10) > 1e-6 {
		t.Fatalf("reloaded lease mismatch: %+v (ok=%v)", rec, ok)
	}
}

func TestQuotaEngine_OmittedResetsAtStillAttributesDeltas(t *testing.T) {
	t.Parallel()

	eng, err := NewQuotaEngine(nil, 25)
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}
	_, _ = eng.CreateLease(LeaseCreateParams{ID: "lease-no-reset", PeerID: "p1", WeeklyCapPct: 20, FiveHourCapPct: 15})

	// First sample omits resets_at (zero time) -> establishes baseline at 10% weekly / 20% 5h.
	_, _ = eng.IngestStatusLine("lease-no-reset", "s1", StatusLinePayload{
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 20},
			SevenDay: &RateLimitWindow{Utilization: 10},
		},
	})
	// Second sample also omits resets_at, incurs cost, and utilization increases +5% weekly / +6% 5h.
	_, _ = eng.IngestStatusLine("lease-no-reset", "s1", StatusLinePayload{
		Cost: &StatusLineCost{TotalCostUSD: 1.0},
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 26},
			SevenDay: &RateLimitWindow{Utilization: 15},
		},
	})

	rec, _ := eng.GetLease("lease-no-reset")
	if math.Abs(rec.UsedWeeklyPct-5.0) > 1e-6 {
		t.Fatalf("UsedWeeklyPct = %.2f, want 5.0", rec.UsedWeeklyPct)
	}
	if math.Abs(rec.UsedFiveHourPct-6.0) > 1e-6 {
		t.Fatalf("UsedFiveHourPct = %.2f, want 6.0", rec.UsedFiveHourPct)
	}
}

func TestQuotaEngine_RecordTurn(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	eng, err := NewQuotaEngine(nil, 25, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-claude-turns", PeerID: "p1", Agent: "claude", MaxTurns: 2}); err != nil {
		t.Fatalf("CreateLease: %v", err)
	}
	trs, err := eng.RecordTurn("lease-claude-turns")
	if err != nil {
		t.Fatalf("RecordTurn 1: %v", err)
	}
	if len(trs) != 0 {
		t.Fatalf("turn 1 transitions = %+v, want none", trs)
	}
	rec, _ := eng.GetLease("lease-claude-turns")
	if rec.UsedTurns != 1 || rec.State != protocol.LeaseActive {
		t.Fatalf("after turn 1: UsedTurns=%d State=%s", rec.UsedTurns, rec.State)
	}
	trs, err = eng.RecordTurn("lease-claude-turns")
	if err != nil {
		t.Fatalf("RecordTurn 2: %v", err)
	}
	if len(trs) != 1 || trs[0].NewState != protocol.LeaseExpired {
		t.Fatalf("turn 2 transitions = %+v, want expired", trs)
	}
	rec, _ = eng.GetLease("lease-claude-turns")
	if rec.UsedTurns != 2 || rec.State != protocol.LeaseExpired {
		t.Fatalf("after turn 2: UsedTurns=%d State=%s", rec.UsedTurns, rec.State)
	}
}
