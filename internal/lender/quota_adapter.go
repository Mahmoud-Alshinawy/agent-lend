package lender

import (
	"fmt"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// agentWindowState tracks 5h and 7d rate-limit windows for one non-Claude agent
// (e.g. "codex"), isolated from Claude's global windows and ratelimits.json.
type agentWindowState struct {
	fiveHourObservedAt, sevenDayObservedAt time.Time
	hasFiveHourBaseline                    bool
	lastFiveHourPct                        float64
	lastFiveHourResetsAt                   time.Time

	hasSevenDayBaseline  bool
	lastSevenDayPct      float64
	lastSevenDayResetsAt time.Time
}

func isClaudeLease(r *LeaseRecord) bool {
	return r.Agent == "" || r.Agent == "claude"
}

func leaseAgent(r *LeaseRecord) string {
	if r.Agent == "" {
		return "claude"
	}
	return r.Agent
}

// IngestAdapterSample feeds a third-party adapter TelemetrySample into QuotaEngine.
// Each agent's rate-limit windows are tracked independently so Codex usage never
// contaminates or pauses Claude leases (and vice versa). For agents without USD
// cost reporting (like Codex), token/turn deltas drive proportional % attribution.
func (e *QuotaEngine) IngestAdapterSample(leaseID string, sample adapters.TelemetrySample) ([]QuotaTransition, error) {
	return e.ingestAdapterSampleForSession(leaseID, leaseID, sample)
}

func (e *QuotaEngine) ingestAdapterSampleForSession(leaseID, sessionID string, sample adapters.TelemetrySample) ([]QuotaTransition, error) {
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
	agent := leaseAgent(rec)
	key := sessionID
	if key == "" {
		key = leaseID
	}

	dirty := false
	var deltaUSD float64
	if sample.TotalCostUSD != nil && *sample.TotalCostUSD >= 0 {
		prev := e.sessionLastCost[key]
		if *sample.TotalCostUSD > prev {
			deltaUSD = *sample.TotalCostUSD - prev
			e.sessionLastCost[key] = *sample.TotalCostUSD
			rec.UsedUSD += deltaUSD
			rec.UpdatedAt = now
			dirty = true
		}
	}

	var deltaTurns, deltaIn, deltaOut int64
	if sample.Turns > e.sessionMaxTurns[key] {
		deltaTurns = sample.Turns - e.sessionMaxTurns[key]
		e.sessionMaxTurns[key] = sample.Turns
		rec.UsedTurns += deltaTurns
		rec.UpdatedAt = now
		dirty = true
	}
	if sample.InputTokens > e.sessionMaxInTok[key] {
		deltaIn = sample.InputTokens - e.sessionMaxInTok[key]
		e.sessionMaxInTok[key] = sample.InputTokens
		rec.UsedInputTokens += deltaIn
		rec.UpdatedAt = now
		dirty = true
	}
	if sample.OutputTokens > e.sessionMaxOutTok[key] {
		deltaOut = sample.OutputTokens - e.sessionMaxOutTok[key]
		e.sessionMaxOutTok[key] = sample.OutputTokens
		rec.UsedOutputTokens += deltaOut
		rec.UpdatedAt = now
		dirty = true
	}

	// Accumulate pending activity for proportional % attribution.
	// Use USD delta when available; otherwise fall back to token or turn deltas
	// so agents without USD reporting (like Codex) still attribute 5h/weekly % caps.
	if !rec.IsTerminal() {
		activity := deltaUSD
		if activity == 0 {
			if tok := deltaIn + deltaOut; tok > 0 {
				activity = float64(tok)
			} else if deltaTurns > 0 {
				activity = float64(deltaTurns)
			}
		}
		if activity > 0 {
			e.pendingWeeklyAct[rec.ID] += activity
			e.pending5hAct[rec.ID] += activity
		}
	}

	var transitions []QuotaTransition

	ws := e.agentWindows[agent]
	if ws == nil {
		ws = &agentWindowState{}
		e.agentWindows[agent] = ws
	}

	// Process 7-day window isolated to leases of this agent.
	if sample.SevenDayUsedPct != nil {
		var resetsAt time.Time
		if sample.SevenDayResetsAt != nil && *sample.SevenDayResetsAt > 0 {
			resetsAt = time.Unix(*sample.SevenDayResetsAt, 0).UTC()
		}
		ws.sevenDayObservedAt = now
		transitions = append(transitions, e.applyAgentSevenDayLocked(agent, ws, *sample.SevenDayUsedPct, resetsAt, now)...)
		dirty = true
	}

	// Process 5-hour window isolated to leases of this agent.
	if sample.FiveHourUsedPct != nil {
		var resetsAt time.Time
		if sample.FiveHourResetsAt != nil && *sample.FiveHourResetsAt > 0 {
			resetsAt = time.Unix(*sample.FiveHourResetsAt, 0).UTC()
		}
		ws.fiveHourObservedAt = now
		transitions = append(transitions, e.applyAgentFiveHourLocked(agent, ws, *sample.FiveHourUsedPct, resetsAt, now)...)
		dirty = true
	}

	// Enforce weekly %, USD, turn, and token caps on leases of this agent.
	for _, l := range e.leases {
		if l.IsTerminal() || l.Balance.Version != 0 || leaseAgent(l) != agent {
			continue
		}
		switch {
		case l.WeeklyCapPct > 0 && l.UsedWeeklyPct >= l.WeeklyCapPct-1e-9:
			transitions = append(transitions, e.expireLeaseLocked(l, now, fmt.Sprintf("weekly quota cap reached (%.1f%%/%.1f%%)", l.UsedWeeklyPct, l.WeeklyCapPct)))
			dirty = true
		case l.MaxUSD > 0 && l.UsedUSD >= l.MaxUSD-1e-9:
			transitions = append(transitions, e.expireLeaseLocked(l, now, fmt.Sprintf("USD budget cap reached ($%.2f/$%.2f)", l.UsedUSD, l.MaxUSD)))
			dirty = true
		case l.MaxTurns > 0 && l.UsedTurns >= l.MaxTurns:
			transitions = append(transitions, e.expireLeaseLocked(l, now, fmt.Sprintf("turn cap reached (%d/%d turns)", l.UsedTurns, l.MaxTurns)))
			dirty = true
		case l.MaxTokens > 0 && (l.UsedInputTokens+l.UsedOutputTokens) >= l.MaxTokens:
			transitions = append(transitions, e.expireLeaseLocked(l, now, fmt.Sprintf("token cap reached (%d/%d tokens)", l.UsedInputTokens+l.UsedOutputTokens, l.MaxTokens)))
			dirty = true
		}
	}

	var saveErr error
	if dirty {
		saveErr = e.persistLocked()
	}
	cb := e.onChange
	e.mu.Unlock()

	if cb != nil {
		for _, tr := range transitions {
			cb(tr)
		}
	}
	return transitions, saveErr
}

// leaseFiveHourUtilization is the lender's 5h usage for the lease's own
// agent: Claude's global window, or the agent's window from its telemetry.
// It is 0 until the agent has reported one.
func (e *QuotaEngine) leaseFiveHourUtilization(r *LeaseRecord) float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if isClaudeLease(r) {
		return e.lastFiveHourPct
	}
	if ws := e.agentWindows[leaseAgent(r)]; ws != nil {
		return ws.lastFiveHourPct
	}
	return 0
}

func (e *QuotaEngine) expireLeaseLocked(l *LeaseRecord, now time.Time, reason string) QuotaTransition {
	l.State = protocol.LeaseExpired
	l.PauseCause = PauseNone
	l.UpdatedAt = now
	ended := now
	l.EndedAt = &ended
	return e.makeTransitionLocked(l, reason)
}

func (e *QuotaEngine) applyAgentSevenDayLocked(agent string, ws *agentWindowState, util float64, resetsAt, now time.Time) []QuotaTransition {
	var transitions []QuotaTransition
	if !ws.hasSevenDayBaseline || (ws.lastSevenDayResetsAt.IsZero() && !resetsAt.IsZero()) {
		if !ws.hasSevenDayBaseline {
			ws.lastSevenDayPct = util
		}
		ws.hasSevenDayBaseline = true
		ws.lastSevenDayResetsAt = resetsAt
		for _, l := range e.leases {
			if !l.IsTerminal() && l.Balance.Version == 0 && leaseAgent(l) == agent && l.LastResetsAt.IsZero() {
				l.LastResetsAt = resetsAt
				l.LastPct = ws.lastSevenDayPct
			}
		}
	}

	if !resetsAt.IsZero() && !ws.lastSevenDayResetsAt.IsZero() && resetsAt.After(ws.lastSevenDayResetsAt) {
		for _, l := range e.leases {
			if l.IsTerminal() || l.Balance.Version != 0 || leaseAgent(l) != agent {
				continue
			}
			if l.StopAtWeeklyReset && l.CreatedAt.Before(ws.lastSevenDayResetsAt) {
				l.LastResetsAt = resetsAt
				transitions = append(transitions, e.expireLeaseLocked(l, now, "weekly quota reset reached"))
			} else {
				l.LastPct = 0
				l.LastResetsAt = resetsAt
				l.UpdatedAt = now
			}
		}
		ws.lastSevenDayPct = 0
		ws.lastSevenDayResetsAt = resetsAt
	}

	deltaPct := util - ws.lastSevenDayPct
	if deltaPct > 0 {
		ws.lastSevenDayPct = util
		var totalAct float64
		for _, l := range e.leases {
			if !l.IsTerminal() && l.Balance.Version == 0 && leaseAgent(l) == agent && e.pendingWeeklyAct[l.ID] > 0 {
				totalAct += e.pendingWeeklyAct[l.ID]
			}
		}
		for _, l := range e.leases {
			if l.IsTerminal() || l.Balance.Version != 0 || leaseAgent(l) != agent {
				continue
			}
			if totalAct > 0 && e.pendingWeeklyAct[l.ID] > 0 {
				l.UsedWeeklyPct += deltaPct * (e.pendingWeeklyAct[l.ID] / totalAct)
				e.pendingWeeklyAct[l.ID] = 0
				l.UpdatedAt = now
			}
			l.LastPct = util
			if !resetsAt.IsZero() {
				l.LastResetsAt = resetsAt
			}
		}
	}
	return transitions
}

func (e *QuotaEngine) applyAgentFiveHourLocked(agent string, ws *agentWindowState, util float64, resetsAt, now time.Time) []QuotaTransition {
	var transitions []QuotaTransition
	// A delayed deadline completes the existing baseline without resetting it.
	if !ws.hasFiveHourBaseline || (ws.lastFiveHourResetsAt.IsZero() && !resetsAt.IsZero()) {
		if !ws.hasFiveHourBaseline {
			ws.hasFiveHourBaseline = true
			ws.lastFiveHourPct = util
		}
		ws.lastFiveHourResetsAt = resetsAt
		for _, l := range e.leases {
			if !l.IsTerminal() && l.Balance.Version == 0 && leaseAgent(l) == agent {
				l.FiveHourResetsAt = resetsAt
			}
		}
	} else if !resetsAt.IsZero() && !ws.lastFiveHourResetsAt.IsZero() && resetsAt.After(ws.lastFiveHourResetsAt) {
		ws.lastFiveHourPct = 0
		ws.lastFiveHourResetsAt = resetsAt
		for _, l := range e.leases {
			if l.IsTerminal() || l.Balance.Version != 0 || leaseAgent(l) != agent {
				continue
			}
			l.UsedFiveHourPct = 0
			e.pending5hAct[l.ID] = 0
			l.FiveHourResetsAt = resetsAt
			if l.State == protocol.LeasePaused && (l.PauseCause == PauseLenderReserve || l.PauseCause == PauseFiveHourBurst) {
				l.State = protocol.LeaseActive
				l.PauseCause = PauseNone
				l.UpdatedAt = now
				transitions = append(transitions, e.makeTransitionLocked(l, "5-hour window reset; lease resumed"))
			}
		}
	}

	util = fiveHourReading(ws.lastFiveHourPct, util, ws.lastFiveHourResetsAt, now)
	deltaFH := util - ws.lastFiveHourPct
	ws.lastFiveHourPct = util
	if deltaFH > 0 {
		var totalAct float64
		for _, l := range e.leases {
			if !l.IsTerminal() && l.Balance.Version == 0 && leaseAgent(l) == agent && e.pending5hAct[l.ID] > 0 {
				totalAct += e.pending5hAct[l.ID]
			}
		}
		for _, l := range e.leases {
			if l.IsTerminal() || l.Balance.Version != 0 || leaseAgent(l) != agent {
				continue
			}
			if totalAct > 0 && e.pending5hAct[l.ID] > 0 {
				l.UsedFiveHourPct += deltaFH * (e.pending5hAct[l.ID] / totalAct)
				e.pending5hAct[l.ID] = 0
				l.UpdatedAt = now
			}
			if !resetsAt.IsZero() {
				l.FiveHourResetsAt = resetsAt
			}
		}
	}

	// Enforce lender 5h safety reserve ONLY on leases of this agent.
	reserveBreached := ws.lastFiveHourPct >= float64(100-e.reservePct)-1e-9
	if reserveBreached {
		reason := fmt.Sprintf("lender 5h safety reserve reached for %s (%.1f%% used, %d%% reserve)", agent, ws.lastFiveHourPct, e.reservePct)
		for _, l := range e.leases {
			if l.IsTerminal() || l.Balance.Version != 0 || leaseAgent(l) != agent {
				continue
			}
			if !resetsAt.IsZero() {
				l.FiveHourResetsAt = resetsAt
			}
			if l.State == protocol.LeaseActive || (l.State == protocol.LeasePaused && l.PauseCause != PauseLenderReserve) {
				l.State = protocol.LeasePaused
				l.PauseCause = PauseLenderReserve
				l.UpdatedAt = now
				tr := e.makeTransitionLocked(l, reason)
				tr.FiveHourUtilization = ws.lastFiveHourPct
				transitions = append(transitions, tr)
			}
		}
		return transitions
	}

	// Enforce per-lease 5h burst cap and resume cleared reserve pauses for this agent.
	for _, l := range e.leases {
		if l.IsTerminal() || l.Balance.Version != 0 || leaseAgent(l) != agent {
			continue
		}
		if l.FiveHourCapPct > 0 && l.UsedFiveHourPct >= l.FiveHourCapPct-1e-9 {
			if l.State != protocol.LeasePaused || l.PauseCause != PauseFiveHourBurst {
				l.State = protocol.LeasePaused
				l.PauseCause = PauseFiveHourBurst
				l.UpdatedAt = now
				tr := e.makeTransitionLocked(l, fmt.Sprintf("borrower 5h burst cap reached (%.1f%%/%.1f%%)", l.UsedFiveHourPct, l.FiveHourCapPct))
				tr.FiveHourUtilization = ws.lastFiveHourPct
				transitions = append(transitions, tr)
			}
			continue
		}
		if l.State == protocol.LeasePaused && l.PauseCause == PauseLenderReserve {
			l.State = protocol.LeaseActive
			l.PauseCause = PauseNone
			l.UpdatedAt = now
			tr := e.makeTransitionLocked(l, "lender 5h reserve cleared; lease resumed")
			tr.FiveHourUtilization = ws.lastFiveHourPct
			transitions = append(transitions, tr)
		}
	}
	return transitions
}
