package lender

import (
	"errors"
	"fmt"
	"strings"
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
	// resumeRoomPct is how far below the stop lines usage must be before
	// lending resumes after a charge.
	resumeRoomPct = 5
)

var errUsageCreditsInUse = errors.New("paid usage credits are in use")

// creditState is what is known about an account's paid credits. It is not
// saved: after a restart it is read again, and the leases it paused stay
// paused until then.
type creditState struct {
	credits proxypolicy.Credits
	at      time.Time
	onAt    time.Time // last seen on
	// inUseAt is when a reply last showed credits being charged. Zero once
	// lending may go on.
	inUseAt time.Time
	// charged holds the models that were charged although the plan had usage
	// left, with the time they may be tried again. No reading explains such a
	// charge, so none can clear it.
	charged map[string]time.Time
	// suspect is the model of the last charge, until a reading explains it, and
	// suspectReset the first reset of its limits after that.
	suspect      string
	suspectReset time.Time
}

func (e *QuotaEngine) creditsLocked(agent string) *creditState {
	if e.credits[agent] == nil {
		e.credits[agent] = &creditState{}
	}
	return e.credits[agent]
}

// hasUsageCredits reports whether an agent's plan can continue on paid credits.
func hasUsageCredits(agent string) bool { return agent == "claude" || agent == "codex" }

// creditsInUseReason says why everything stopped, for the borrower.
func creditsInUseReason(agent string) string {
	name := "Claude"
	if agent == "codex" {
		name = "Codex"
	}
	return "the lender's " + name + " plan has started using paid credits, which are not lent"
}

// ObserveCredits records what the provider said about paid credits in answer
// to a request sent at started. Credits being on never stops lending by
// itself; credits being charged does.
func (e *QuotaEngine) ObserveCredits(agent string, c proxypolicy.Credits, started time.Time) {
	if e == nil || c == proxypolicy.CreditsUnknown {
		return
	}
	e.mu.Lock()
	now := e.now().UTC()
	st := e.creditsLocked(agent)
	if started.IsZero() {
		started = now
	}
	if c == proxypolicy.CreditsOff && started.Before(st.onAt) {
		e.mu.Unlock() // asked before credits were last seen on
		return
	}
	st.credits, st.at = c, now
	switch c {
	case proxypolicy.CreditsOff:
		st.inUseAt, st.charged, st.suspect = time.Time{}, nil, ""
	case proxypolicy.CreditsInUse:
		st.onAt, st.inUseAt = now, now
	default:
		st.onAt = now
	}
	e.applyCreditsLocked(now, agent)
}

// noteCharged records which model's request was charged, for holdModelLocked.
func (e *QuotaEngine) noteCharged(agent, model string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.creditsLocked(agent)
	st.suspect, st.suspectReset = model, time.Time{}
	for _, l := range e.planLimitsLocked(agent, model, e.now().UTC()) {
		if l.current && l.used > l.line-resumeRoomPct {
			st.suspect = "" // the limit explains it
		}
		if l.current && !l.resetsAt.IsZero() && (st.suspectReset.IsZero() || l.resetsAt.Before(st.suspectReset)) {
			st.suspectReset = l.resetsAt
		}
	}
}

// holdModelLocked holds back a model that was charged although every limit
// that applies to it had room: the provider bills it to credits whatever is
// left, so trying again would cost money again. It runs with each reading
// after a charge; done means lending is about to resume.
func (e *QuotaEngine) holdModelLocked(agent string, st *creditState, now time.Time, done bool) {
	if st.suspect == "" {
		return
	}
	if !st.suspectReset.IsZero() && !st.suspectReset.After(now) {
		st.suspect = "" // a limit has reset since, so it may have been full
		return
	}
	for _, l := range e.planLimitsLocked(agent, st.suspect, now) {
		if l.current && l.used > l.line-resumeRoomPct {
			st.suspect = ""
			return
		}
	}
	if !done {
		return
	}
	until := now.Add(7 * 24 * time.Hour)
	if w := &e.windowsLocked(agent).sevenDay; w.current(now) && !w.ResetsAt.IsZero() {
		until = w.ResetsAt
	}
	if st.charged == nil {
		st.charged = map[string]time.Time{}
	}
	st.charged[st.suspect] = until
	st.suspect = ""
}

// SetAllowCredits applies the lender's allow_usage_credits setting.
func (e *QuotaEngine) SetAllowCredits(allow bool) {
	e.mu.Lock()
	if e.allowCredits == allow {
		e.mu.Unlock()
		return
	}
	e.allowCredits = allow
	e.applyCreditsLocked(e.now().UTC(), "claude", "codex")
}

// applyCreditsLocked pauses and resumes leases to match the credit states.
// Called with e.mu locked, returns unlocked.
func (e *QuotaEngine) applyCreditsLocked(now time.Time, agents ...string) {
	var transitions []QuotaTransition
	for _, agent := range agents {
		transitions = append(transitions, e.recheckPausesLocked(agent, now)...)
	}
	if len(transitions) == 0 {
		e.mu.Unlock()
		return
	}
	_, _ = e.finishSampleLocked(transitions)
}

// recheckPausesLocked fits the account's leases to a changed credit state,
// which decides both the credits pause and the five-hour stop line.
func (e *QuotaEngine) recheckPausesLocked(agent string, now time.Time) []QuotaTransition {
	var transitions []QuotaTransition
	five := &e.windowsLocked(agent).fiveHour
	for _, l := range e.leases {
		if l.IsTerminal() || l.Balance.Version != 0 || leaseAgent(l) != agent {
			continue
		}
		state, cause, reason := l.State, l.PauseCause, ""
		switch {
		case e.creditsBlockLocked(agent):
			state, cause, reason = protocol.LeasePaused, PauseUsageCredits, creditsInUseReason(agent)
		case five.current(now):
			if cause, reason = e.fiveHourPauseLocked(l, five); cause != PauseNone {
				state = protocol.LeasePaused
			} else {
				state, reason = protocol.LeaseActive, "the lender's plan has included usage left; lease resumed"
			}
		case cause == PauseUsageCredits:
			state, cause, reason = protocol.LeaseActive, PauseNone, "paid credits are no longer in use; lease resumed"
		}
		if state == l.State && cause == l.PauseCause {
			continue
		}
		l.State, l.PauseCause, l.UpdatedAt = state, cause, now
		transitions = append(transitions, e.makeTransitionLocked(l, reason))
	}
	return transitions
}

// clearChargeLocked resumes the account once a reading requested after the
// charge shows its limits reset or safely below the stop lines.
func (e *QuotaEngine) clearChargeLocked(agent string, now time.Time) []QuotaTransition {
	st := e.credits[agent]
	if st == nil || st.inUseAt.IsZero() {
		return nil
	}
	e.holdModelLocked(agent, st, now, false)
	for _, l := range e.planLimitsLocked(agent, "", now) {
		if !l.current || !l.asOf.After(st.inUseAt) || l.used > l.line-resumeRoomPct {
			return nil
		}
	}
	e.holdModelLocked(agent, st, now, true)
	st.inUseAt = time.Time{}
	return e.recheckPausesLocked(agent, now)
}

func (e *QuotaEngine) creditsBlockLocked(agent string) bool {
	st := e.credits[agent]
	return !e.allowCredits && st != nil && !st.inUseAt.IsZero()
}

// CreditsBlock reports whether the account's lending is stopped because a
// reply showed paid credits being charged.
func (e *QuotaEngine) CreditsBlock(agent string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.creditsBlockLocked(agent)
}

// planOnlyLocked reports whether the account may still reach paid credits as
// far as was last known, so borrowers get the plan-only stop lines.
func (e *QuotaEngine) planOnlyLocked(agent string) bool {
	st := e.credits[agent]
	return hasUsageCredits(agent) && !e.allowCredits && (st == nil || st.credits != proxypolicy.CreditsOff)
}

// planGuardedLocked is planOnlyLocked for starting a request, where an old
// "off" does not count.
func (e *QuotaEngine) planGuardedLocked(agent string, now time.Time) bool {
	if !hasUsageCredits(agent) || e.allowCredits {
		return false
	}
	trust := creditsTrustAge
	if e.nearLimitLocked(agent, now) {
		trust = freshReadingAge
	}
	return e.planOnlyLocked(agent) || now.Sub(e.credits[agent].at) > trust
}

// PlanNote tells the lender what borrowers can spend, or "" if the plan can't
// be charged.
func (e *QuotaEngine) PlanNote(agent string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.credits[agent]
	on := st != nil && st.credits != proxypolicy.CreditsUnknown && st.credits != proxypolicy.CreditsOff
	switch {
	case e.allowCredits && on && hasUsageCredits(agent):
		return "Paid credits are on and you allow lending them: borrowers can cost you money."
	case !e.planOnlyLocked(agent):
		return ""
	}
	if e.creditsBlockLocked(agent) {
		return "Paid credits were charged, so lending is paused until the plan's limits have reset."
	}
	state := "Paid credits are on."
	if !on {
		state = "Could not check whether paid credits are on."
	}
	return fmt.Sprintf("%s Borrowers can use only your plan's included usage; lending stops at %g%% of the 5-hour limit and %g%% of the weekly limit, and earlier for very large requests.",
		state, e.fiveHourStopLocked(agent), e.weeklyStopLocked(agent))
}

// CreditNotes are the plan notes of the accounts that have paid credits on.
func (e *QuotaEngine) CreditNotes() []string {
	var notes []string
	for _, a := range []struct{ agent, name string }{{"claude", "Claude"}, {"codex", "Codex"}} {
		e.mu.Lock()
		st := e.credits[a.agent]
		on := st != nil && (st.credits == proxypolicy.CreditsOn || st.credits == proxypolicy.CreditsInUse || !st.inUseAt.IsZero())
		e.mu.Unlock()
		if note := e.PlanNote(a.agent); on && note != "" {
			notes = append(notes, a.name+": "+note)
		}
	}
	return notes
}

// creditsStale reports whether the credit state is older than maxAge.
func (e *QuotaEngine) creditsStale(agent string, maxAge time.Duration) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.credits[agent]
	return st == nil || e.now().Sub(st.at) > maxAge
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

// fiveHourStopLocked is where lending stops in the five-hour window.
func (e *QuotaEngine) fiveHourStopLocked(agent string) float64 {
	return float64(100 - e.reserveLocked(agent))
}

// reserveLocked is the reserve in force: the lender's, or the plan-only margin
// if that is larger.
func (e *QuotaEngine) reserveLocked(agent string) int {
	if e.planOnlyLocked(agent) {
		return max(e.reservePct, planFiveHourMargin)
	}
	return e.reservePct
}

func (e *QuotaEngine) weeklyStopLocked(agent string) float64 {
	if e.planOnlyLocked(agent) {
		return planWeeklyStop
	}
	return weeklyStopPct
}

// Reserve is the five-hour reserve in force for agent.
func (e *QuotaEngine) Reserve(agent string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reserveLocked(agent)
}

func (e *QuotaEngine) weeklyStop(agent string) float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.weeklyStopLocked(agent)
}

func limitName(family string) string {
	if family == "" {
		return "weekly"
	}
	return "weekly " + strings.ToUpper(family[:1]) + family[1:]
}
