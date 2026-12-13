package lender

import (
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
)

// rateSnapshotFile holds the last rate-limit readings (both windows and
// their reset times) in the lender data dir.
const rateSnapshotFile = "ratelimits.json"

// freshReadingAge is how old a reading may be and still decide a lease
// request without probing.
const freshReadingAge = 5 * time.Minute

type windowSnapshot struct {
	UsedPct    float64   `json:"used_pct"`
	ResetsAt   time.Time `json:"resets_at"`
	ObservedAt time.Time `json:"observed_at"`
}

type rateSnapshotDoc struct {
	FiveHour *windowSnapshot `json:"five_hour,omitempty"`
	SevenDay *windowSnapshot `json:"seven_day,omitempty"`
}

// UsageReading is the account's latest known usage. A nil window is unknown.
type UsageReading struct {
	FiveHour *windowSnapshot
	SevenDay *windowSnapshot
}

func (e *QuotaEngine) saveRateSnapshotLocked() {
	if e.snapshotPath == "" {
		return
	}
	var doc rateSnapshotDoc
	if !e.fiveHourObservedAt.IsZero() {
		doc.FiveHour = &windowSnapshot{UsedPct: e.lastFiveHourPct, ResetsAt: e.lastFiveHourResetsAt, ObservedAt: e.fiveHourObservedAt}
	}
	if !e.sevenDayObservedAt.IsZero() {
		doc.SevenDay = &windowSnapshot{UsedPct: e.lastSevenDayPct, ResetsAt: e.lastSevenDayResetsAt, ObservedAt: e.sevenDayObservedAt}
	}
	_ = config.WriteJSONAtomic(e.snapshotPath, doc)
}

// loadRateSnapshot seeds the engine from the saved readings. A window whose
// reset time already passed is dropped: after clock skew or a long downtime
// it describes a window that no longer exists, not a pause.
func (e *QuotaEngine) loadRateSnapshot() {
	if e.snapshotPath == "" {
		return
	}
	var doc rateSnapshotDoc
	if config.ReadJSON(e.snapshotPath, &doc) != nil {
		return
	}
	now := e.now().UTC()
	if w := doc.FiveHour; w != nil && now.Before(w.ResetsAt) {
		e.hasFiveHourBaseline = true
		e.lastFiveHourPct = w.UsedPct
		e.lastFiveHourResetsAt = w.ResetsAt
		e.fiveHourObservedAt = w.ObservedAt
	}
	if w := doc.SevenDay; w != nil && now.Before(w.ResetsAt) {
		e.hasSevenDayBaseline = true
		e.lastSevenDayPct = w.UsedPct
		e.lastSevenDayResetsAt = w.ResetsAt
		e.sevenDayObservedAt = w.ObservedAt
	}
}

// restoreLeaseWindows reconciles the account snapshot with persisted leases
// at startup. Old deadlines are retained to recognize a rollover.
func (e *QuotaEngine) restoreLeaseWindows(rec *LeaseRecord) {
	if !isClaudeLease(rec) {
		return
	}
	// Older or ended leases can have a lower reading for the same
	// weekly window. Never replay that gap against the next borrower.
	if !rec.LastResetsAt.IsZero() && (rec.LastResetsAt.After(e.lastSevenDayResetsAt) ||
		(rec.LastResetsAt.Equal(e.lastSevenDayResetsAt) && rec.LastPct > e.lastSevenDayPct)) {
		e.sevenDayObservedAt = time.Time{}
		e.lastSevenDayResetsAt = rec.LastResetsAt
		e.lastSevenDayPct = rec.LastPct
		e.hasSevenDayBaseline = true
	}
	// The lease stores the 5h deadline but no account percentage.
	// Only loadRateSnapshot can restore a valid 5h baseline.
	if rec.FiveHourResetsAt.After(e.lastFiveHourResetsAt) {
		e.lastFiveHourResetsAt = rec.FiveHourResetsAt
		e.fiveHourObservedAt = time.Time{}
		e.hasFiveHourBaseline = false
		e.lastFiveHourPct = 0
	}
}

// Reading returns the latest usage whose window has not reset, observed no
// earlier than maxAge ago (maxAge <= 0 accepts any age).
func (e *QuotaEngine) Reading(maxAge time.Duration) UsageReading {
	return e.AgentReading("claude", maxAge)
}

// FreshReading applies the same staleness rule in status screens and approvals.
func (e *QuotaEngine) FreshReading(agent string) UsageReading {
	return e.AgentReading(agent, freshReadingAge)
}

// AgentReading returns only current observations for the selected account.
func (e *QuotaEngine) AgentReading(agent string, maxAge time.Duration) UsageReading {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now().UTC()
	usable := func(observed, resets time.Time) bool {
		if observed.IsZero() || (!resets.IsZero() && !now.Before(resets)) {
			return false
		}
		return maxAge <= 0 || now.Sub(observed) <= maxAge
	}
	var r UsageReading
	if agent != "" && agent != "claude" {
		if ws := e.agentWindows[agent]; ws != nil {
			if usable(ws.fiveHourObservedAt, ws.lastFiveHourResetsAt) {
				r.FiveHour = &windowSnapshot{UsedPct: ws.lastFiveHourPct, ResetsAt: ws.lastFiveHourResetsAt, ObservedAt: ws.fiveHourObservedAt}
			}
			if usable(ws.sevenDayObservedAt, ws.lastSevenDayResetsAt) {
				r.SevenDay = &windowSnapshot{UsedPct: ws.lastSevenDayPct, ResetsAt: ws.lastSevenDayResetsAt, ObservedAt: ws.sevenDayObservedAt}
			}
		}
		return r
	}
	if usable(e.fiveHourObservedAt, e.lastFiveHourResetsAt) {
		r.FiveHour = &windowSnapshot{UsedPct: e.lastFiveHourPct, ResetsAt: e.lastFiveHourResetsAt, ObservedAt: e.fiveHourObservedAt}
	}
	if usable(e.sevenDayObservedAt, e.lastSevenDayResetsAt) {
		r.SevenDay = &windowSnapshot{UsedPct: e.lastSevenDayPct, ResetsAt: e.lastSevenDayResetsAt, ObservedAt: e.sevenDayObservedAt}
	}
	return r
}

// noQuotaReason explains why the lender cannot lend right now, or returns
// "" when the reading leaves room. It refuses inside the 5h reserve and when
// the weekly window is used up.
func (e *QuotaEngine) noQuotaReason(r UsageReading) (string, *time.Time) {
	if w := r.FiveHour; w != nil && w.UsedPct >= float64(100-e.ReservePct())-1e-9 {
		return "Lender has no quota to lend until " + clockTime(w.ResetsAt) + ".", timePtr(w.ResetsAt)
	}
	if w := r.SevenDay; w != nil && w.UsedPct >= 100-1e-9 {
		return "Lender has no quota to lend until " + clockTime(w.ResetsAt) + " (weekly limit reached).", timePtr(w.ResetsAt)
	}
	return "", nil
}

func clockTime(t time.Time) string {
	if t.IsZero() {
		return "the limit resets"
	}
	local := t.Local()
	if time.Until(local) > 20*time.Hour {
		return local.Format("Mon 15:04")
	}
	return local.Format("15:04")
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
