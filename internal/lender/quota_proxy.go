package lender

import (
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/apiproxy"
)

const codexWeeklyOnlyHint = "Codex reported weekly usage but no current 5-hour quota. Request a new lease with --weekly and no --5h."

// proxyUsage is what one proxied response told us.
type proxyUsage struct {
	generation bool
	windows    apiproxy.Windows
	// Cumulative tokens of the lease's proxied requests so far (the
	// engine tracks per-session maxima and attributes deltas).
	cumInput, cumOutput int64
	// Delta tokens of this request, used as the attribution weight for
	// Claude's account-wide windows.
	deltaInput, deltaOutput int64
}

// ingestProxy feeds one proxied response into the quota engine. Claude
// leases use the account-wide Claude windows (and the ratelimits snapshot);
// other agents use their own isolated windows, exactly as chat mode does.
func (e *QuotaEngine) ingestProxy(leaseID string, u proxyUsage) ([]QuotaTransition, error) {
	e.mu.Lock()
	rec, ok := e.leases[leaseID]
	if !ok {
		e.mu.Unlock()
		return nil, ErrLeaseNotFound
	}
	now := e.now().UTC()
	// A long-running stream can finish after its window reset. A relative
	// reset timestamp can drift across adjacent seconds between requests.
	// A missing timestamp does not invalidate a known, current deadline.
	valid := func(w *apiproxy.Window, previous time.Time) *apiproxy.Window {
		if w != nil && !w.ResetsAt.IsZero() && !now.Before(w.ResetsAt) {
			return nil
		}
		if w != nil && previous.After(now) && (w.ResetsAt.IsZero() || w.ResetsAt.Sub(previous).Abs() <= 2*time.Second) {
			copy := *w
			copy.ResetsAt = previous
			return &copy
		}
		return w
	}
	u.windows.FiveHour = valid(u.windows.FiveHour, rec.FiveHourResetsAt)
	u.windows.SevenDay = valid(u.windows.SevenDay, rec.LastResetsAt)
	if u.generation {
		if u.windows.FiveHour == nil && rec.MissingFiveHour < 2 {
			rec.MissingFiveHour++
		}
		if rec.WeeklyCapPct > 0 && u.windows.SevenDay == nil && rec.MissingWeekly < 2 {
			rec.MissingWeekly++
		}
	}
	// A weekly reading can also recover a weekly-only Codex lease after a
	// partial response. Never clear an explicit cap or ignore a known live
	// 5h reserve window, even if its provider omitted the reset timestamp.
	weeklyOnly := rec.Agent == "codex" && u.windows.SevenDay != nil
	if ws := e.agentWindows["codex"]; weeklyOnly && ws != nil {
		if ws.lastFiveHourResetsAt.IsZero() {
			weeklyOnly = ws.fiveHourObservedAt.IsZero() || now.Sub(ws.fiveHourObservedAt) > freshReadingAge
		} else {
			weeklyOnly = !ws.lastFiveHourResetsAt.After(now)
		}
	}
	for _, l := range e.leases {
		if l.IsTerminal() || leaseAgent(l) != leaseAgent(rec) {
			continue
		}
		if u.windows.FiveHour != nil || (weeklyOnly && l.FiveHourCapPct == 0 && !l.FiveHourResetsAt.After(now)) {
			l.MissingFiveHour = 0
		}
		if u.windows.SevenDay != nil {
			l.MissingWeekly = 0
		}
	}
	claude := isClaudeLease(rec)
	if claude {
		rec.UsedInputTokens += u.deltaInput
		rec.UsedOutputTokens += u.deltaOutput
		if act := float64(u.deltaInput + u.deltaOutput); act > 0 && !rec.IsTerminal() {
			// Tokens are the attribution weight; only ratios between
			// leases matter when a window delta is shared out.
			rec.PendingWeeklyCost += act
			rec.PendingFiveHourCost += act
		}
		rec.UpdatedAt = now
	}
	if u.windows.Empty() && (claude || (u.deltaInput == 0 && u.deltaOutput == 0)) {
		err := e.persistLocked()
		e.mu.Unlock()
		return nil, err
	}
	e.mu.Unlock()
	if claude {
		rl := &RateLimits{}
		if w := u.windows.FiveHour; w != nil {
			rl.FiveHour = &RateLimitWindow{Utilization: w.UsedPct, ResetsAt: FlexibleTime{w.ResetsAt}}
		}
		if w := u.windows.SevenDay; w != nil {
			rl.SevenDay = &RateLimitWindow{Utilization: w.UsedPct, ResetsAt: FlexibleTime{w.ResetsAt}}
		}
		return e.IngestStatusLine(leaseID, "proxy:"+leaseID, StatusLinePayload{RateLimits: rl})
	}

	s := adapters.TelemetrySample{InputTokens: u.cumInput, OutputTokens: u.cumOutput}
	if w := u.windows.FiveHour; w != nil {
		pct, at := w.UsedPct, w.ResetsAt.Unix()
		s.FiveHourUsedPct, s.FiveHourResetsAt = &pct, &at
	}
	if w := u.windows.SevenDay; w != nil {
		pct, at := w.UsedPct, w.ResetsAt.Unix()
		s.SevenDayUsedPct, s.SevenDayResetsAt = &pct, &at
	}
	return e.ingestAdapterSampleForSession(leaseID, "proxy:"+leaseID, s)
}

// proxyQuotaProblem tolerates a single partial generation response only
// while that same account window is still fresh. A new reading (including
// from a metadata request) clears the block without requiring a new lease.
func (e *QuotaEngine) proxyQuotaProblem(r LeaseRecord) string {
	current := e.AgentReading(leaseAgent(&r), freshReadingAge)
	if current.SevenDay != nil && current.SevenDay.UsedPct >= 100 {
		return "the lender's weekly quota has been used up; wait for the weekly reset"
	}
	var window string
	switch {
	case r.MissingFiveHour >= 2 || r.MissingFiveHour > 0 && current.FiveHour == nil:
		if r.Agent == "codex" && r.FiveHourCapPct > 0 && current.FiveHour == nil && current.SevenDay != nil {
			return codexWeeklyOnlyHint
		}
		window = "5-hour"
	case r.MissingWeekly >= 2 || r.MissingWeekly > 0 && current.SevenDay == nil:
		window = "weekly"
	default:
		return ""
	}
	return "missing " + window + " quota data; further generation blocked until the lender receives a fresh reading. Check the lender's plan and quota availability."
}
