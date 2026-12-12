package lender

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func pf(v float64) *float64 { return &v }
func pi(v int64) *int64     { return &v }

// agy reports 5h and weekly windows through `agy usage`, so the reserve and
// the 5h cap pause an agy lease until the window resets, as for Claude.
func TestQuotaEngine_AgyReservePausesUntilReset(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	reset := now.Add(2*time.Hour + 27*time.Minute)
	weeklyReset := now.Add(96 * time.Hour)
	eng, err := NewQuotaEngine(nil, 20, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []LeaseCreateParams{
		{ID: "lease-agy", PeerID: "p1", Agent: "agy"},
		{ID: "lease-claude", PeerID: "p2", Agent: "claude"},
	} {
		if _, err := eng.CreateLease(p); err != nil {
			t.Fatal(err)
		}
	}
	sample := func(fiveHour float64, resetsAt time.Time) adapters.TelemetrySample {
		return adapters.TelemetrySample{FiveHourUsedPct: pf(fiveHour), FiveHourResetsAt: pi(resetsAt.Unix()), SevenDayUsedPct: pf(40), SevenDayResetsAt: pi(weeklyReset.Unix())}
	}

	if trs, _ := eng.IngestAdapterSample("lease-agy", sample(70, reset)); len(trs) != 0 {
		t.Fatalf("70%% is outside the 20%% reserve, got %+v", trs)
	}
	trs, _ := eng.IngestAdapterSample("lease-agy", sample(81, reset))
	if len(trs) != 1 {
		t.Fatalf("transitions = %+v", trs)
	}
	tr := trs[0]
	if tr.LeaseID != "lease-agy" || tr.NewState != protocol.LeasePaused || tr.PauseCause != PauseLenderReserve {
		t.Fatalf("transition = %+v", tr)
	}
	if tr.ResetsAt == nil || !tr.ResetsAt.Equal(reset) {
		t.Fatalf("pause must carry the 5h reset for the resume timer, got %v", tr.ResetsAt)
	}
	if !strings.Contains(tr.Reason, "reserve") || !strings.Contains(tr.Reason, "agy") {
		t.Fatalf("reason = %q", tr.Reason)
	}
	if rec, _ := eng.GetLease("lease-claude"); rec.State != protocol.LeaseActive {
		t.Fatalf("a Claude lease must not pause on agy's window, got %s", rec.State)
	}

	// The reserve pauses the lease; it does not end it.
	if rec, _ := eng.GetLease("lease-agy"); rec.State != protocol.LeasePaused || rec.IsTerminal() {
		t.Fatalf("lease state = %s", rec.State)
	}

	// The window resets: the next poll resumes the lease.
	now = reset.Add(time.Minute)
	trs, _ = eng.IngestAdapterSample("lease-agy", sample(2, reset.Add(5*time.Hour)))
	if len(trs) != 1 || trs[0].NewState != protocol.LeaseActive {
		t.Fatalf("after reset: %+v", trs)
	}
}

func TestQuotaEngine_AgyFiveHourCapPauses(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)
	reset := now.Add(3 * time.Hour)
	eng, err := NewQuotaEngine(nil, 20, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-agy", PeerID: "p1", Agent: "agy", FiveHourCapPct: 5}); err != nil {
		t.Fatal(err)
	}
	poll := func(pct float64) []QuotaTransition {
		trs, _ := eng.ingestAdapterSampleForSession("lease-agy", "inst-1", adapters.TelemetrySample{FiveHourUsedPct: pf(pct), FiveHourResetsAt: pi(reset.Unix())})
		return trs
	}
	poll(30) // baseline
	// The hook counts a turn as it starts, so a mid-turn poll is attributed.
	_, _ = eng.ingestAdapterSampleForSession("lease-agy", "inst-1", adapters.TelemetrySample{Turns: 1})
	if trs := poll(33); len(trs) != 0 {
		t.Fatalf("3%% of a 5%% cap: %+v", trs)
	}
	_, _ = eng.ingestAdapterSampleForSession("lease-agy", "inst-1", adapters.TelemetrySample{Turns: 1, InputTokens: 10489, OutputTokens: 26})
	trs := poll(36)
	if len(trs) != 1 || trs[0].NewState != protocol.LeasePaused || trs[0].PauseCause != PauseFiveHourBurst {
		t.Fatalf("transitions = %+v", trs)
	}
	if trs[0].ResetsAt == nil || !trs[0].ResetsAt.Equal(reset) {
		t.Fatalf("resets at = %v", trs[0].ResetsAt)
	}
	rec, _ := eng.GetLease("lease-agy")
	if rec.UsedFiveHourPct < 5.9 || rec.UsedFiveHourPct > 6.1 {
		t.Fatalf("used 5h = %.2f, want 6", rec.UsedFiveHourPct)
	}
}

type fakeProber struct {
	stubAdapter
	sample adapters.TelemetrySample
	err    error
	model  string
}

func (f *fakeProber) ProbeUsage(_ context.Context, model string) (adapters.TelemetrySample, error) {
	f.model = model
	return f.sample, f.err
}

func TestAdapterNoQuotaReason(t *testing.T) {
	t.Parallel()
	eng, err := NewQuotaEngine(nil, 20)
	if err != nil {
		t.Fatal(err)
	}
	reset := time.Now().Add(90 * time.Minute).Truncate(time.Second).UTC()
	tests := []struct {
		name       string
		ad         adapters.Adapter
		wantReason string
		wantReset  bool
	}{
		{"window has room", &fakeProber{sample: adapters.TelemetrySample{FiveHourUsedPct: pf(70), SevenDayUsedPct: pf(98)}}, "", false},
		{"inside the 5h reserve", &fakeProber{sample: adapters.TelemetrySample{FiveHourUsedPct: pf(80), FiveHourResetsAt: pi(reset.Unix())}}, "no quota to lend until " + reset.Local().Format("15:04"), true},
		{"weekly used up", &fakeProber{sample: adapters.TelemetrySample{SevenDayUsedPct: pf(100), SevenDayResetsAt: pi(reset.Unix())}}, "weekly limit reached", true},
		{"quota unreadable", &fakeProber{err: errors.New("signed out")}, "couldn't read", false},
		{"agent without windows", &stubAdapter{name: "opencode"}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, resetsAt := adapterNoQuotaReason(context.Background(), eng, tt.ad, "gemini-4-neon-low")
			if tt.wantReason == "" {
				if reason != "" {
					t.Fatalf("reason = %q", reason)
				}
				return
			}
			if !strings.Contains(reason, tt.wantReason) {
				t.Fatalf("reason = %q, want %q", reason, tt.wantReason)
			}
			if tt.wantReset != (resetsAt != nil && resetsAt.Equal(reset)) {
				t.Fatalf("resetsAt = %v", resetsAt)
			}
		})
	}
	p := &fakeProber{sample: adapters.TelemetrySample{FiveHourUsedPct: pf(1)}}
	adapterNoQuotaReason(context.Background(), eng, p, "gemini-4-neon-low")
	if p.model != "gemini-4-neon-low" {
		t.Fatalf("probe model = %q", p.model)
	}
}
