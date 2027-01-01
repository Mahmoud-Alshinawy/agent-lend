package lender

import (
	"fmt"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func (e *QuotaEngine) windowsLocked(agent string) *agentWindowState {
	if agent == "" || agent == "claude" {
		return &e.agentWindowState
	}
	if e.agentWindows[agent] == nil {
		e.agentWindows[agent] = &agentWindowState{}
	}
	return e.agentWindows[agent]
}

type activityUnit uint8

// Saved leases hold this number; 1 and 3 were chat mode's turns and dollars.
const activityTokens activityUnit = 2

func (r *LeaseRecord) addActivity(unit activityUnit, weight float64, now time.Time) {
	if weight <= 0 || r.IsTerminal() {
		return
	}
	r.expireActivity(now)
	if r.PendingUnit != unit {
		// For example, a mid-turn event may precede the actual token count.
		// Replace the provisional signal rather than adding unlike units.
		r.PendingWeeklyCost, r.PendingFiveHourCost = 0, 0
		r.PendingUnit = unit
	}
	r.LastActivityAt = now
	r.PendingWeeklyCost += weight
	r.PendingFiveHourCost += weight
}

// Request-only activity is independent of measured weights. In-flight
// generations on the same lease can complete in either order.
func (r *LeaseRecord) addRequestActivity(now time.Time) {
	if r.IsTerminal() {
		return
	}
	r.expireActivity(now)
	r.LastActivityAt = now
	r.PendingWeeklyRequests++
	r.PendingFiveHourRequests++
}

// A delayed provider update can account for the last request. It cannot
// reliably identify a borrower after a long idle period.
func (r *LeaseRecord) expireActivity(now time.Time) {
	if r.LastActivityAt.IsZero() || now.Sub(r.LastActivityAt) > freshReadingAge {
		r.PendingWeeklyCost, r.PendingFiveHourCost = 0, 0
		r.PendingWeeklyRequests, r.PendingFiveHourRequests = 0, 0
	}
}

// addOwed notes what a generation should have used. Providers may show its use
// in its own reply, in a later one, or partly in each.
func (r *LeaseRecord) addOwed(pct float64, started, now time.Time) {
	if pct <= 0 || r.IsTerminal() {
		return
	}
	r.OwedFiveHourPct += pct
	r.OwedWeeklyPct += pct * planWeeklyShare
	r.MeasuredAt, r.lastStarted, r.lastPct = now, started, pct
}

func (r *LeaseRecord) owed(weekly bool) (*float64, float64) {
	if weekly {
		return &r.OwedWeeklyPct, planWeeklyShare
	}
	return &r.OwedFiveHourPct, 1
}

// measuredRecently reports whether the account's use since the last reading may
// include borrowed generations whose tokens were, or will be, counted.
func (e *QuotaEngine) measuredRecently(agent string, matches func(*LeaseRecord) bool, now time.Time) bool {
	for _, h := range e.holds[agent] {
		if h.endedAt.IsZero() {
			return true
		}
	}
	for _, l := range e.leases {
		if matches(l) && !l.MeasuredAt.IsZero() && now.Sub(l.MeasuredAt) <= freshReadingAge {
			return true
		}
	}
	return false
}

// claimLocked divides a rise of the window. direct goes to the leases by their
// pending activity; as the lender may have worked too, that takes a borrowed
// reading shortly after the last one. claim goes to them by what they owe, and
// is never more than that.
func (e *QuotaEngine) claimLocked(agent string, window *accountWindow, weekly, borrower bool, rise float64, baseline, started, now time.Time, matches func(*LeaseRecord) bool) (direct, claim, owedTotal float64) {
	recent := func(since time.Time) bool { return !since.IsZero() && started.Sub(since) <= freshReadingAge }
	if window.unclaimed > 0 && !recent(window.unclaimedSince) {
		window.unclaimed, window.unclaimedReady = 0, 0
	}
	if borrower && recent(baseline) {
		direct, rise = rise, 0
		carried := 0.0
		if !started.Before(window.unclaimedAt) {
			carried = window.unclaimed
		} else if !started.Before(window.unclaimedSince) {
			carried = min(window.unclaimedReady, window.unclaimed)
		}
		direct += carried
		window.unclaimed -= carried
	}
	for _, l := range e.leases {
		if matches(l) {
			owed, _ := l.owed(weekly)
			owedTotal += max(0, *owed)
		}
	}
	claim = min(owedTotal, rise+window.unclaimed)
	if borrower {
		// Movement while nothing was borrowed is not charged beyond that.
		window.unclaimed = max(0, min(window.unclaimed, rise+window.unclaimed-claim))
		window.unclaimedReady, window.unclaimedSince = window.unclaimed, now
		return direct, claim, owedTotal
	}
	if rise > 0 && window.unclaimed == 0 {
		window.unclaimedReady, window.unclaimedSince = 0, baseline
	}
	if rise > 0 {
		window.unclaimedAt = now
	}
	window.unclaimed += rise - claim
	if !e.measuredRecently(agent, matches, now) {
		window.unclaimed = 0
	}
	return direct, claim, owedTotal
}

func validPct(p float64) bool { return p >= 0 && p <= 100 }

func (e *QuotaEngine) accountLocked(agent string, windows proxypolicy.Windows, started, now time.Time, borrower bool) []QuotaTransition {
	ws := e.windowsLocked(agent)
	if started.IsZero() || started.After(now) {
		started = now
	}
	var transitions []QuotaTransition
	if w := windows.SevenDay; w != nil {
		transitions = append(transitions, e.applyWindowLocked(agent, ws, *w, true, borrower, started, now)...)
	}
	if w := windows.FiveHour; w != nil {
		transitions = append(transitions, e.applyWindowLocked(agent, ws, *w, false, borrower, started, now)...)
	}
	if agent == "claude" && !windows.Empty() {
		e.saveRateSnapshotLocked()
	}
	for _, l := range e.leases {
		if l.IsTerminal() || l.Balance.Version != 0 || leaseAgent(l) != agent {
			continue
		}
		var reason string
		switch {
		case l.WeeklyCapPct > 0 && l.UsedWeeklyPct >= l.WeeklyCapPct-1e-9:
			reason = fmt.Sprintf("weekly quota cap reached (%.1f%%/%.1f%%)", l.UsedWeeklyPct, l.WeeklyCapPct)
		case l.MaxTokens > 0 && (l.UsedInputTokens+l.UsedOutputTokens) >= l.MaxTokens:
			reason = fmt.Sprintf("token cap reached (%d/%d tokens)", l.UsedInputTokens+l.UsedOutputTokens, l.MaxTokens)
		}
		if reason != "" {
			transitions = append(transitions, e.expireLeaseLocked(l, now, reason))
		}
	}
	return append(transitions, e.clearChargeLocked(agent, now)...)
}

// applyWindowLocked handles account-wide readings. The account reserve uses raw
// high-water readings even when an increase cannot be attributed to any
// particular borrower.
func (e *QuotaEngine) applyWindowLocked(agent string, ws *agentWindowState, w proxypolicy.Window, weekly, borrower bool, started, now time.Time) []QuotaTransition {
	window, duration := &ws.fiveHour, 5*time.Hour
	if weekly {
		window, duration = &ws.sevenDay, 7*24*time.Hour
	}
	if !validPct(w.UsedPct) || (!w.ResetsAt.IsZero() && !w.ResetsAt.After(now)) {
		return nil
	}

	// Relative reset timestamps move between requests. A small change to
	// a future deadline must not reset the counter. A full-window shift
	// can mark a rollover before the local timer fires.
	previous := window.ResetsAt
	roll := !previous.IsZero() && !previous.After(now)
	// Without a deadline, require a full window since the last peak
	// and a new observation before accepting a lower value. Do not
	// advertise a guessed reset or resume a paused lease on time alone.
	if previous.IsZero() && !window.PeakAt.IsZero() && now.Sub(window.PeakAt) >= duration && w.UsedPct < window.UsedPct {
		roll = true
		previous = window.PeakAt.Add(duration)
	}
	if window.ResetsAt.After(now) {
		if !w.ResetsAt.IsZero() && window.ResetsAt.Sub(w.ResetsAt) >= duration-2*time.Second {
			return nil // late response from the previous window
		}
		if w.ResetsAt.Sub(window.ResetsAt) >= duration-2*time.Second {
			roll = true
		} else {
			w.ResetsAt = window.ResetsAt
		}
	}
	// Never sum repeated rises after a decrease, including when a provider
	// omitted the reset timestamp. A decrease alone does not prove a reset.
	rise := 0.0
	fresh := !window.known || roll
	baseline := window.ObservedAt
	if baseline.IsZero() {
		baseline = window.baselineSince
	}
	if !window.known || roll {
		window.UsedPct = w.UsedPct
		window.known = true
	} else if w.UsedPct > window.UsedPct {
		rise = w.UsedPct - window.UsedPct
		window.UsedPct = w.UsedPct
	}
	if w.UsedPct == window.UsedPct {
		window.PeakAt = now
	}
	window.ResetsAt, window.ObservedAt = w.ResetsAt, now
	if roll || started.After(window.asOf) {
		window.asOf = started
	}
	var transitions []QuotaTransition
	matches := func(l *LeaseRecord) bool {
		return !l.IsTerminal() && l.Balance.Version == 0 && leaseAgent(l) == agent
	}
	var delta, claim, owedTotal float64
	if fresh {
		window.unclaimed = 0
	} else {
		delta, claim, owedTotal = e.claimLocked(agent, window, weekly, borrower, rise, baseline, started, now, matches)
	}
	// A validated reading restores the same account window.
	// A weekly-only Codex plan need not supply 5h data unless a 5h cap
	// or a current reserve window still requires it.
	weeklyOnly := weekly && agent == "codex"
	if weeklyOnly {
		five := ws.fiveHour
		if five.ResetsAt.IsZero() {
			weeklyOnly = five.ObservedAt.IsZero() || now.Sub(five.ObservedAt) > freshReadingAge
		} else {
			weeklyOnly = !five.ResetsAt.After(now)
		}
	}
	pending := func(l *LeaseRecord) *float64 {
		if weekly {
			return &l.PendingWeeklyCost
		}
		return &l.PendingFiveHourCost
	}
	requests := func(l *LeaseRecord) *int64 {
		if weekly {
			return &l.PendingWeeklyRequests
		}
		return &l.PendingFiveHourRequests
	}
	// Partition the delta by the number of active leases in each unit
	// group, then split within a group by comparable weights. Units
	// can't be compared.
	type group struct {
		count int
		total float64
	}
	groups := make(map[activityUnit]group)
	active := 0
	for _, l := range e.leases {
		if !matches(l) {
			continue
		}
		if weekly {
			l.MissingWeekly = 0
		}
		if !weekly || (weeklyOnly && l.FiveHourCapPct == 0 && !l.FiveHourResetsAt.After(now)) {
			l.MissingFiveHour = 0
		}
		l.expireActivity(now)
		if fresh {
			// Only a generation of this window can still be owed in it.
			owed, share := l.owed(weekly)
			*owed = 0
			if !l.lastStarted.Before(previous) {
				*owed = l.lastPct * share
			}
		}
		settled := l.MeasuredAt.IsZero() || !started.Before(l.MeasuredAt.Add(planSettle))
		if roll || (rise > 0 && !borrower && window.unclaimed == 0 && settled) {
			// This reading accounts for all of the lease's activity. Do not
			// carry its pending weights into the next borrower split.
			*pending(l) = 0
			*requests(l) = 0
		}
		if roll {
			if weekly && l.StopAtWeeklyReset && l.CreatedAt.Before(previous) {
				transitions = append(transitions, e.expireLeaseLocked(l, now, "weekly quota reset reached"))
				continue
			}
			if !weekly {
				l.UsedFiveHourPct = 0
			}
		}
		// Count a lease once in the request group, even for retries.
		// Leave that group's share unattributed. A successful request
		// establishes activity but gives no measure of consumption.
		if n := requests(l); *n > 0 && delta > 0 {
			active++
			*n = 0
		}
		if weight := *pending(l); weight > 0 && delta > 0 {
			g := groups[l.PendingUnit]
			g.total += weight
			g.count++
			groups[l.PendingUnit] = g
			active++
		}
	}
	for _, l := range e.leases {
		if !matches(l) {
			continue
		}
		weight := pending(l)
		share := 0.0
		if g := groups[l.PendingUnit]; active > 0 && g.total > 0 && *weight > 0 {
			share = delta * (float64(g.count) / float64(active)) * (*weight / g.total)
			*weight = 0
			l.UpdatedAt = now
		}
		if !l.MeasuredAt.IsZero() {
			owed, _ := l.owed(weekly)
			if claim > 0 && *owed > 0 {
				share += claim * *owed / owedTotal
				l.UpdatedAt = now
			}
			*owed -= share
			// Forget what the provider did not show in time. Readings are
			// whole percents, so up to one may still come.
			if age := started.Sub(l.MeasuredAt); rise > 0 && age >= planSettle {
				*owed = min(*owed, 0)
			} else if age >= freshReadingAge {
				*owed = min(*owed, 1)
			}
		}
		if weekly {
			l.UsedWeeklyPct += share
			if l.StopAtWeeklyReset {
				l.UsedWeeklyPct = min(100, l.UsedWeeklyPct)
			}
			l.LastPct, l.LastResetsAt = window.UsedPct, window.ResetsAt
			continue
		}
		l.FiveHourResetsAt = window.ResetsAt
		l.UsedFiveHourPct = min(100, l.UsedFiveHourPct+share)
		if l.PauseCause == PauseUsageCredits {
			continue // a window does not decide this pause
		}
		cause, reason := e.fiveHourPauseLocked(l, window)
		if cause != PauseNone && (l.State != protocol.LeasePaused || l.PauseCause != cause) {
			l.State, l.PauseCause = protocol.LeasePaused, cause
		} else if cause == PauseNone && l.State == protocol.LeasePaused && (l.PauseCause == PauseLenderReserve || l.PauseCause == PauseFiveHourBurst) {
			l.State, l.PauseCause = protocol.LeaseActive, PauseNone
			reason = "5-hour window reset; lease resumed"
		} else {
			continue
		}
		l.UpdatedAt = now
		transitions = append(transitions, e.makeTransitionLocked(l, reason))
	}
	return transitions
}

// fiveHourPauseLocked says whether the 5h window pauses l, and why.
func (e *QuotaEngine) fiveHourPauseLocked(l *LeaseRecord, window *accountWindow) (PauseCause, string) {
	switch {
	case window.UsedPct >= e.fiveHourStopLocked(leaseAgent(l))-1e-9:
		return PauseLenderReserve, fmt.Sprintf("lender 5h safety reserve reached for %s (%.1f%% used, %d%% reserve)", leaseAgent(l), window.UsedPct, e.reserveLocked(leaseAgent(l)))
	case l.FiveHourCapPct > 0 && l.UsedFiveHourPct >= l.FiveHourCapPct-1e-9:
		return PauseFiveHourBurst, fmt.Sprintf("borrower 5h burst cap reached (%.1f%%/%.1f%%)", l.UsedFiveHourPct, l.FiveHourCapPct)
	}
	return PauseNone, ""
}

// finishSampleLocked commits all sample fields before dispatching callbacks.
// Called with e.mu locked, returns unlocked.
func (e *QuotaEngine) finishSampleLocked(transitions []QuotaTransition) ([]QuotaTransition, error) {
	err := e.persistLocked()
	cb := e.onChange
	e.mu.Unlock()
	if cb != nil {
		for _, tr := range transitions {
			cb(tr)
		}
	}
	return transitions, err
}
