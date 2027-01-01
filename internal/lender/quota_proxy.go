package lender

import (
	"fmt"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const codexWeeklyOnlyHint = "Codex reported weekly usage but no current 5-hour quota. Request a new lease with --weekly and no --5h."

// proxyUsage is what one proxied response told us.
type proxyUsage struct {
	generation bool
	recovery   bool
	// A Go preflight can pick up usage published after its previous postflight.
	borrowerObservation bool
	windows             proxypolicy.Windows
	startedAt           time.Time
	usage               protocol.TokenUsage
	// Per-response totals from the lender's scanner.
	deltaInput, deltaOutput int64
	// pct estimates what it used of a five-hour window, or 0 if unknown.
	pct float64
}

// ingestProxy feeds one proxied response into the quota engine. Claude
// leases use the account-wide Claude windows (and the ratelimits snapshot);
// other agents use their own isolated windows.
func (e *QuotaEngine) ingestProxy(leaseID string, u proxyUsage) ([]QuotaTransition, error) {
	e.mu.Lock()
	rec, ok := e.leases[leaseID]
	if !ok {
		e.mu.Unlock()
		return nil, ErrLeaseNotFound
	}
	if rec.Balance.Version != 0 {
		e.mu.Unlock()
		return nil, nil
	}
	now := e.now().UTC()
	// A long-running stream can finish after its window reset. A relative
	// reset timestamp can drift across adjacent seconds between requests.
	// A missing timestamp does not invalidate a known, current deadline.
	valid := func(w *proxypolicy.Window, previous time.Time, duration time.Duration) *proxypolicy.Window {
		if w != nil && (!validPct(w.UsedPct) || (!w.ResetsAt.IsZero() && !now.Before(w.ResetsAt))) {
			return nil
		}
		if w != nil && !w.ResetsAt.IsZero() && previous.Sub(w.ResetsAt) >= duration-2*time.Second {
			return nil
		}
		return w
	}
	ws := e.windowsLocked(leaseAgent(rec))
	if u.recovery && (!canRecoverCodex(rec) || ws.fiveHour.ObservedAt.After(u.startedAt) ||
		now.Sub(u.startedAt) > freshReadingAge || now.Before(u.startedAt)) {
		e.mu.Unlock()
		return nil, nil
	}
	u.windows.FiveHour = valid(u.windows.FiveHour, ws.fiveHour.ResetsAt, 5*time.Hour)
	u.windows.SevenDay = valid(u.windows.SevenDay, ws.sevenDay.ResetsAt, 7*24*time.Hour)
	if u.generation {
		if u.windows.FiveHour == nil && rec.MissingFiveHour < 2 {
			rec.MissingFiveHour++
		}
		if rec.WeeklyCapPct > 0 && u.windows.SevenDay == nil && rec.MissingWeekly < 2 {
			rec.MissingWeekly++
		}
		rec.TokenUsage.Add(u.usage)
		rec.UsedInputTokens += u.deltaInput
		rec.UsedOutputTokens += u.deltaOutput
		rec.UpdatedAt = now
		if u.usage.Incomplete > 0 {
			// Keep partial counters above, but don't compare a fragment
			// with a complete generation when splitting account movement.
			rec.addRequestActivity(now)
		} else {
			rec.addActivity(activityTokens, float64(u.deltaInput)+float64(u.deltaOutput), now)
			rec.addOwed(u.pct, u.startedAt, now)
		}
	}
	trs := e.accountLocked(leaseAgent(rec), u.windows, u.startedAt, now, u.generation || u.borrowerObservation)
	return e.finishSampleLocked(trs)
}

// Metadata can recover a missing account window. It cannot recover a
// particular generation's missing consumption, even after reconnect.
func (e *QuotaEngine) proxyQuotaProblem(r LeaseRecord) string {
	if r.Balance.Version == 0 && (r.WeeklyCapPct > 0 || r.FiveHourCapPct > 0) && r.TokenUsage.Incomplete > 0 {
		return "incomplete generation usage; some account movement cannot be attributed to this lease. Generation blocked. Request a new lease with --new for lender approval."
	}
	current := e.AgentReading(leaseAgent(&r), freshReadingAge)
	if used := e.weeklyUsed(leaseAgent(&r)); used >= 100 {
		return "the lender's weekly quota has been used up; wait for the weekly reset"
	} else if stop := e.weeklyStop(leaseAgent(&r)); used >= stop-1e-9 {
		return fmt.Sprintf("the lender's weekly quota is almost used up, and lending stops at %g%%; wait for the weekly reset", stop)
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
