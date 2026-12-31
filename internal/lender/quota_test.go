package lender

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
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
	observe(t, eng, "lease-1", 1, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 75.0, ResetsAt: fiveHourReset},
		SevenDay: &proxypolicy.Window{UsedPct: 20.0, ResetsAt: weekReset},
	})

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
	observe(t, eng, "lease-burst", 0, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 20, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 10, ResetsAt: wkReset},
	})
	// Borrower uses tokens and 5h utilization jumps +10% (to 30%, well below 75% lender reserve).
	trs := observe(t, eng, "lease-burst", 1, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 30, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 12, ResetsAt: wkReset},
	})
	if len(trs) != 1 || trs[0].NewState != protocol.LeasePaused || trs[0].PauseCause != PauseFiveHourBurst {
		t.Fatalf("unexpected transitions: %+v", trs)
	}

	// 5h epoch rolls over -> resumes automatically and resets UsedFiveHourPct to 0.
	nextFHReset := fhReset.Add(5 * time.Hour)
	now = fhReset.Add(time.Minute)
	trs = observe(t, eng, "lease-burst", 0, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 2, ResetsAt: nextFHReset},
		SevenDay: &proxypolicy.Window{UsedPct: 12, ResetsAt: wkReset},
	})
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
	observe(t, eng, "lease-a", 0, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 10, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 10, ResetsAt: wkReset},
	})

	// Pure lender usage: weekly jumps 10% -> 15% while neither borrower uses tokens.
	observe(t, eng, "lease-a", 0, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 15, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 15, ResetsAt: wkReset},
	})
	if recA, _ := eng.GetLease("lease-a"); recA.UsedWeeklyPct != 0 {
		t.Fatalf("lender-only usage charged lease-a %.2f%%, want 0%%", recA.UsedWeeklyPct)
	}

	// Tick 1 (1-tick lag): lease-a uses 3 tokens, lease-b uses 1, but utilization hasn't updated yet (still 15%).
	observe(t, eng, "lease-a", 3, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 15, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 15, ResetsAt: wkReset},
	})
	observe(t, eng, "lease-b", 1, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 15, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 15, ResetsAt: wkReset},
	})

	// Tick 2: no new tokens on either lease, but utilization catches up +4.0% (15% -> 19%).
	// Accumulated pending use (3 vs 1) must attribute 3.0% to lease-a and 1.0% to lease-b (no free quota!).
	if _, err := eng.ingestProxy("lease-a", proxyUsage{borrowerObservation: true, windows: proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 19, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 19, ResetsAt: wkReset},
	}}); err != nil {
		t.Fatal(err)
	}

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
	observe(t, eng, "lease-roll", 0, proxypolicy.Windows{
		SevenDay: &proxypolicy.Window{UsedPct: 50, ResetsAt: wkReset1},
	})
	// Use 12% in epoch 1 (50 -> 62%).
	observe(t, eng, "lease-roll", 2, proxypolicy.Windows{
		SevenDay: &proxypolicy.Window{UsedPct: 62, ResetsAt: wkReset1},
	})

	// Weekly reset happens -> epoch 2 starts at 0% (resets_at advances to wkReset2).
	now = wkReset1.Add(time.Minute)
	observe(t, eng, "lease-roll", 0, proxypolicy.Windows{
		SevenDay: &proxypolicy.Window{UsedPct: 0, ResetsAt: wkReset2},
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
	trs := observe(t, eng, "lease-roll", 1, proxypolicy.Windows{
		SevenDay: &proxypolicy.Window{UsedPct: 8, ResetsAt: wkReset2},
	})
	recRoll, _ = eng.GetLease("lease-roll")
	if recRoll.State != protocol.LeaseExpired {
		t.Fatalf("lease-roll state = %s, want expired at 20%% cumulative cap (transitions=%+v)", recRoll.State, trs)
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
	observe(t, eng, "lease-no-reset", 0, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 20},
		SevenDay: &proxypolicy.Window{UsedPct: 10},
	})
	// Second sample also omits resets_at, uses a token, and utilization increases +5% weekly / +6% 5h.
	observe(t, eng, "lease-no-reset", 1, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 26},
		SevenDay: &proxypolicy.Window{UsedPct: 15},
	})

	rec, _ := eng.GetLease("lease-no-reset")
	if math.Abs(rec.UsedWeeklyPct-5.0) > 1e-6 {
		t.Fatalf("UsedWeeklyPct = %.2f, want 5.0", rec.UsedWeeklyPct)
	}
	if math.Abs(rec.UsedFiveHourPct-6.0) > 1e-6 {
		t.Fatalf("UsedFiveHourPct = %.2f, want 6.0", rec.UsedFiveHourPct)
	}
}

func TestQuotaEngine_CodexAttributionAndClaudeIsolation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	fhReset := now.Add(4 * time.Hour)
	wkReset := now.Add(72 * time.Hour)

	eng, err := NewQuotaEngine(nil, 25, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-claude", PeerID: "p1", Agent: "claude", WeeklyCapPct: 30}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-codex", PeerID: "p2", Agent: "codex", WeeklyCapPct: 10, FiveHourCapPct: 50}); err != nil {
		t.Fatal(err)
	}

	// Baseline for Codex (20% 5h, 15% 7d).
	observe(t, eng, "lease-codex", 0, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 20, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 15, ResetsAt: wkReset},
	})

	// Codex uses tokens and hits 80% 5h (inside 25% reserve) + 20% 7d (+5% weekly).
	observe(t, eng, "lease-codex", 700, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 80, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 20, ResetsAt: wkReset},
	})

	codexRec, _ := eng.GetLease("lease-codex")
	if codexRec.State != protocol.LeasePaused || codexRec.PauseCause != PauseLenderReserve {
		t.Fatalf("codex lease = (%s, %s), want (paused, lender_reserve)", codexRec.State, codexRec.PauseCause)
	}
	if codexRec.UsedWeeklyPct < 4.9 {
		t.Fatalf("codex UsedWeeklyPct = %.2f, want ~5.0 (attributed from tokens)", codexRec.UsedWeeklyPct)
	}

	// Claude lease and Claude's global snapshot MUST be completely unaffected.
	claudeRec, _ := eng.GetLease("lease-claude")
	if claudeRec.State != protocol.LeaseActive || claudeRec.UsedWeeklyPct != 0 {
		t.Fatalf("claude lease contaminated by codex telemetry: %+v", claudeRec)
	}
	if snap := eng.Snapshot(); snap.FiveHourUtilization != 0 {
		t.Fatalf("claude global FiveHourUtilization = %.2f, want 0", snap.FiveHourUtilization)
	}

	// Another Codex tick (+5% weekly -> 10% total) hits Codex WeeklyCapPct=10% -> expires Codex.
	observe(t, eng, "lease-codex", 700, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 80, ResetsAt: fhReset},
		SevenDay: &proxypolicy.Window{UsedPct: 25, ResetsAt: wkReset},
	})
	codexRec, _ = eng.GetLease("lease-codex")
	if codexRec.State != protocol.LeaseExpired {
		t.Fatalf("codex lease after hitting 10%% weekly cap = %s, want expired", codexRec.State)
	}
	claudeRec, _ = eng.GetLease("lease-claude")
	if claudeRec.State != protocol.LeaseActive {
		t.Fatalf("claude lease state = %s, want active", claudeRec.State)
	}
}

func TestQuotaEngine_ClaudeResetDoesNotAffectCodexLease(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	eng, err := NewQuotaEngine(nil, 25, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-claude", PeerID: "p1", Agent: "claude"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-codex", PeerID: "p2", Agent: "codex"}); err != nil {
		t.Fatal(err)
	}
	// Pause Codex via Codex's own 5h reserve breach.
	observe(t, eng, "lease-codex", 0, proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 80, ResetsAt: now.Add(2 * time.Hour)}})
	if rec, _ := eng.GetLease("lease-codex"); rec.State != protocol.LeasePaused {
		t.Fatalf("codex state = %s, want paused", rec.State)
	}
	// Claude reports low 5h usage and rolls over its weekly window; Codex must stay paused (not resumed or expired).
	observe(t, eng, "lease-claude", 0, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 10, ResetsAt: now.Add(time.Hour)},
		SevenDay: &proxypolicy.Window{UsedPct: 20, ResetsAt: now.Add(24 * time.Hour)},
	})
	observe(t, eng, "lease-claude", 0, proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 15, ResetsAt: now.Add(time.Hour)},
		SevenDay: &proxypolicy.Window{UsedPct: 1, ResetsAt: now.Add(8 * 24 * time.Hour)},
	})
	if rec, _ := eng.GetLease("lease-claude"); rec.State != protocol.LeaseExpired {
		t.Fatalf("claude state after weekly reset = %s, want expired", rec.State)
	}
	if rec, _ := eng.GetLease("lease-codex"); rec.State != protocol.LeasePaused {
		t.Fatalf("codex state after claude weekly reset + low 5h = %s, want paused", rec.State)
	}
}
