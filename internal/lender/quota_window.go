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
	delta := 0.0
	accountAdvance := window.known && w.UsedPct > window.UsedPct
	if !window.known || roll {
		window.UsedPct = w.UsedPct
		window.known = true
	} else if w.UsedPct > window.UsedPct {
		baseline := window.ObservedAt
		if baseline.IsZero() {
			baseline = window.baselineSince
		}
		if borrower && !baseline.IsZero() && started.Sub(baseline) <= freshReadingAge {
			delta = w.UsedPct - window.UsedPct
		}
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
		if roll || (accountAdvance && !borrower) {
			// A lender-only observation advances the baseline independently.
			// Do not carry its pending weights into the next borrower split.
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
