package lender

import (
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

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

	// Use the best observation available, without equating a dollar with
	// a token or a turn when other borrowers have different telemetry.
	switch {
	case deltaUSD > 0:
		rec.addActivity(activityCost, deltaUSD, now)
	case deltaIn > 0 || deltaOut > 0:
		rec.addActivity(activityTokens, float64(deltaIn)+float64(deltaOut), now)
	case deltaTurns > 0:
		rec.addActivity(activityTurns, float64(deltaTurns), now)
	}

	read := func(used *float64, reset *int64) *proxypolicy.Window {
		if used == nil {
			return nil
		}
		w := &proxypolicy.Window{UsedPct: *used}
		if reset != nil && *reset > 0 {
			w.ResetsAt = time.Unix(*reset, 0).UTC()
		}
		return w
	}
	windows := proxypolicy.Windows{
		FiveHour: read(sample.FiveHourUsedPct, sample.FiveHourResetsAt),
		SevenDay: read(sample.SevenDayUsedPct, sample.SevenDayResetsAt),
	}
	if !dirty && windows.Empty() {
		e.mu.Unlock()
		return nil, nil
	}
	return e.finishSampleLocked(e.accountLocked(agent, windows, now, now, true))
}

// leaseFiveHourUtilization is the lender's 5h usage for the lease's own
// agent: Claude's global window, or the agent's window from its telemetry.
// It is 0 until the agent has reported one.
func (e *QuotaEngine) leaseFiveHourUtilization(r *LeaseRecord) float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if isClaudeLease(r) {
		return e.fiveHour.UsedPct
	}
	if ws := e.agentWindows[leaseAgent(r)]; ws != nil {
		return ws.fiveHour.UsedPct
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
