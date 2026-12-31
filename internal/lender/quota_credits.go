package lender

import (
	"errors"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const (
	// weeklyStopPct is where lending stops in the weekly window. The rest
	// absorbs the requests already running when a reading arrives: up to
	// proxypolicy.MaxInFlight per lease, each reported only once it is served.
	weeklyStopPct = 95
	// nearLimitPct is where an account's generations go one at a time, so each
	// sees what the one before it used.
	nearLimitPct = 90
	// creditsTrustAge is how long "credits are off" outlives failing checks,
	// away from a limit. Near one it is freshReadingAge.
	creditsTrustAge = 15 * time.Minute
)

var errUsageCreditsOn = errors.New("paid usage credits are on")

// creditState is the last known answer to whether an account can spend paid
// credits. It is not saved: after a restart it is read again, and the leases
// it paused stay paused until then.
type creditState struct {
	credits proxypolicy.Credits // never CreditsUnknown
	at      time.Time
	onAt    time.Time // last seen on
}

// hasUsageCredits reports whether an agent's plan can continue on paid credits.
func hasUsageCredits(agent string) bool { return agent == "claude" || agent == "codex" }

// creditsOnReason says why nothing is lent, for the borrower.
func creditsOnReason(agent string) string {
	if agent == "codex" {
		return "the lender's Codex account has paid credits"
	}
	return "the lender's paid Claude usage credits are on"
}

// ObserveCredits records what the provider said about paid credits in answer
// to a request sent at started, and pauses or resumes the account's leases.
func (e *QuotaEngine) ObserveCredits(agent string, c proxypolicy.Credits, started time.Time) {
	if e == nil || c == proxypolicy.CreditsUnknown {
		return
	}
	e.mu.Lock()
	now := e.now().UTC()
	st := e.credits[agent]
	if st == nil {
		st = &creditState{}
		e.credits[agent] = st
	}
	if started.IsZero() {
		started = now
	}
	if c == proxypolicy.CreditsOff && started.Before(st.onAt) {
		e.mu.Unlock() // asked before credits were last seen on
		return
	}
	st.credits, st.at = c, now
	if c != proxypolicy.CreditsOff {
		st.onAt = now
	}
	e.applyCreditsLocked(now)
}

// SetAllowCredits applies the lender's allow_usage_credits setting.
func (e *QuotaEngine) SetAllowCredits(allow bool) {
	e.mu.Lock()
	if e.allowCredits == allow {
		e.mu.Unlock()
		return
	}
	e.allowCredits = allow
	e.applyCreditsLocked(e.now().UTC())
}

// applyCreditsLocked pauses and resumes leases to match the credit states.
// Called with e.mu locked, returns unlocked.
func (e *QuotaEngine) applyCreditsLocked(now time.Time) {
	var transitions []QuotaTransition
	for _, l := range e.leases {
		if l.IsTerminal() || l.Balance.Version != 0 {
			continue
		}
		agent := leaseAgent(l)
		paused, st := l.PauseCause == PauseUsageCredits, e.credits[agent]
		reason := ""
		switch {
		case !paused && e.creditsBlockLocked(agent):
			l.State, l.PauseCause = protocol.LeasePaused, PauseUsageCredits
			reason = creditsOnReason(agent)
		case paused && (e.allowCredits || st != nil && st.credits == proxypolicy.CreditsOff):
			l.State, l.PauseCause = protocol.LeaseActive, PauseNone
			reason = "paid credits no longer block lending; lease resumed"
			// The window kept moving during the pause.
			if five := &e.windowsLocked(agent).fiveHour; five.current(now) {
				if cause, why := e.fiveHourPauseLocked(l, five); cause != PauseNone {
					l.State, l.PauseCause, reason = protocol.LeasePaused, cause, why
				}
			}
		default:
			continue
		}
		l.UpdatedAt = now
		transitions = append(transitions, e.makeTransitionLocked(l, reason))
	}
	if len(transitions) == 0 {
		e.mu.Unlock()
		return
	}
	_, _ = e.finishSampleLocked(transitions)
}

func (e *QuotaEngine) creditsBlockLocked(agent string) bool {
	st := e.credits[agent]
	return !e.allowCredits && st != nil && st.credits != proxypolicy.CreditsOff
}

// CreditsBlock reports whether the agent can't be lent because of paid credits.
func (e *QuotaEngine) CreditsBlock(agent string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.creditsBlockLocked(agent)
}

// allowedCredits reports whether borrowers can spend the account's credits.
func (e *QuotaEngine) allowedCredits(agent string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.credits[agent]
	return e.allowCredits && st != nil && st.credits != proxypolicy.CreditsOff
}

// creditsStale reports whether the credit state is older than maxAge.
func (e *QuotaEngine) creditsStale(agent string, maxAge time.Duration) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.credits[agent]
	return st == nil || e.now().Sub(st.at) > maxAge
}

// creditsProblem decides whether a generation may run without a recent answer
// about paid credits. One failed check must not stop lending, so an earlier
// "off" counts for a while, and with no answer at all the plan's own usage must
// be known and away from its limits. Otherwise the request might be charged.
func (e *QuotaEngine) creditsProblem(agent string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.allowCredits || !hasUsageCredits(agent) {
		return ""
	}
	now := e.now().UTC()
	near, trust := e.nearLimitLocked(agent, now), creditsTrustAge
	if near {
		trust = freshReadingAge
	}
	if st := e.credits[agent]; st != nil {
		if st.credits != proxypolicy.CreditsOff {
			return creditsOnReason(agent)
		}
		if now.Sub(st.at) <= trust {
			return ""
		}
	}
	ws := e.windowsLocked(agent)
	fresh := func(w *accountWindow) bool {
		return w.current(now) && !w.ObservedAt.IsZero() && now.Sub(w.ObservedAt) <= freshReadingAge
	}
	five, week := fresh(&ws.fiveHour), fresh(&ws.sevenDay)
	// Some Codex plans have only one window.
	if !near && (five && week || agent == "codex" && (five || week)) {
		return ""
	}
	return "could not check whether this request would be charged to the lender's paid credits; try again in a minute"
}

// current reports whether the window's usage still applies. Usage only rises
// until the reset, so an old reading remains a lower bound.
func (w *accountWindow) current(now time.Time) bool {
	return w.known && (w.ResetsAt.IsZero() || w.ResetsAt.After(now))
}

func (e *QuotaEngine) nearLimitLocked(agent string, now time.Time) bool {
	ws := e.windowsLocked(agent)
	near := func(w *accountWindow) bool { return w.current(now) && w.UsedPct >= nearLimitPct }
	return near(&ws.fiveHour) || near(&ws.sevenDay)
}

func (e *QuotaEngine) nearLimit(agent string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.nearLimitLocked(agent, e.now().UTC())
}

// weeklyUsed is the account's weekly usage as far as it is known, or 0.
// Without a reset time only a fresh reading counts, because nothing else would
// ever clear it.
func (e *QuotaEngine) weeklyUsed(agent string) float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now().UTC()
	w := &e.windowsLocked(agent).sevenDay
	if !w.current(now) || w.ResetsAt.IsZero() && now.Sub(w.ObservedAt) > freshReadingAge {
		return 0
	}
	return w.UsedPct
}
