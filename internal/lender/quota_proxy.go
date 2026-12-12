package lender

import (
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/apiproxy"
)

// proxyUsage is what one proxied response told us.
type proxyUsage struct {
	windows apiproxy.Windows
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
	claude := isClaudeLease(rec)
	if claude {
		now := e.now().UTC()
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
	e.mu.Unlock()

	if claude {
		if u.windows.Empty() {
			e.mu.Lock()
			err := e.persistLocked()
			e.mu.Unlock()
			return nil, err
		}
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

// agentWindow returns the lender's latest 5-hour reading for an agent.
func (e *QuotaEngine) agentWindow(agent string) (pct float64, resetsAt time.Time, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if agent == "" || agent == "claude" {
		return e.lastFiveHourPct, e.lastFiveHourResetsAt, e.hasFiveHourBaseline
	}
	if ws := e.agentWindows[agent]; ws != nil {
		return ws.lastFiveHourPct, ws.lastFiveHourResetsAt, ws.hasFiveHourBaseline
	}
	return 0, time.Time{}, false
}
