package lender

import (
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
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

// leaseFiveHourUtilization is the lender's 5h usage for the lease's own
// agent: Claude's global window, or the agent's own.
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
