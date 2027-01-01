package lender

import (
	"fmt"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// rateSnapshotFile holds the last rate-limit readings (both windows and
// their reset times) in the lender data dir.
const rateSnapshotFile = "ratelimits.json"

// freshReadingAge is how old a reading may be and still decide a lease
// request without probing.
const freshReadingAge = 5 * time.Minute

// agentWindowState tracks the account high-water marks, isolated by agent.
type agentWindowState struct {
	fiveHour, sevenDay accountWindow
	models             map[string]modelLimit // by family, see quota_plan.go
}

type accountWindow struct {
	windowSnapshot
	known bool
	// A dated snapshot can bound the age of a higher legacy high-water
	// mark for attribution, without presenting that mark as a live reading.
	baselineSince time.Time
	// asOf is when the request that brought the last reading was sent. Usage
	// from before it is included. ObservedAt can be a whole reply later.
	asOf time.Time
	// unclaimed is a rise seen by probes that the borrowed tokens did not
	// explain. Like a rise without a probe in between, the next borrowed
	// generation is charged for it, if it starts soon enough after
	// unclaimedSince, the reading before the rise.
	// unclaimedReady is the part that was there when a generation last ended.
	unclaimed, unclaimedReady   float64
	unclaimedSince, unclaimedAt time.Time
}

type windowSnapshot struct {
	PeakAt     time.Time `json:"peak_at,omitzero"`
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
	_ = config.WriteJSONAtomic(e.snapshotPath, e.snapshot())
}

func (ws *agentWindowState) snapshot() rateSnapshotDoc {
	var doc rateSnapshotDoc
	if !ws.fiveHour.ObservedAt.IsZero() {
		doc.FiveHour = &ws.fiveHour.windowSnapshot
	}
	if !ws.sevenDay.ObservedAt.IsZero() {
		doc.SevenDay = &ws.sevenDay.windowSnapshot
	}
	return doc
}

// The separate Claude snapshot may be one write ahead of the lease store.
// Merge each window independently before dropping expired observations.
func (e *QuotaEngine) loadRateSnapshot(now time.Time) {
	if e.snapshotPath == "" {
		return
	}
	var doc rateSnapshotDoc
	if config.ReadJSON(e.snapshotPath, &doc) != nil {
		return
	}
	e.agentWindowState.restoreSnapshot(doc, now)
}

func (ws *agentWindowState) restoreSnapshot(doc rateSnapshotDoc, now time.Time) {
	restore := func(dst *accountWindow, src *windowSnapshot) {
		if src == nil || !validPct(src.UsedPct) || src.ObservedAt.IsZero() || src.ObservedAt.After(now) ||
			src.ObservedAt.Before(dst.ObservedAt) ||
			(!src.ResetsAt.IsZero() && !src.ResetsAt.After(src.ObservedAt)) ||
			(src.ObservedAt.Equal(dst.ObservedAt) && src.UsedPct < dst.UsedPct) {
			return
		}
		dst.windowSnapshot, dst.known = *src, true
		if dst.PeakAt.IsZero() || dst.PeakAt.After(dst.ObservedAt) {
			dst.PeakAt = dst.ObservedAt
		}
	}
	restore(&ws.fiveHour, doc.FiveHour)
	restore(&ws.sevenDay, doc.SevenDay)
}

func (rec *LeaseRecord) restoresQuota(now time.Time) bool {
	return rec.Balance.Version == 0 && !rec.IsTerminal() &&
		(rec.ExpiresAt == nil || rec.ExpiresAt.After(now)) &&
		(!rec.StopAtWeeklyReset || rec.LastResetsAt.IsZero() || rec.LastResetsAt.After(now))
}

// Account observations take precedence over lease copies. In particular a
// reset date orders windows, not observations. A lease cannot date a later
// undated reading, even if its own reset date is still in the future.
func (q *QuotaEngine) restoreLeaseWindows(rec *LeaseRecord, stored rateSnapshotDoc, now time.Time) {
	ws := q.windowsLocked(leaseAgent(rec))
	week, five := &ws.sevenDay, &ws.fiveHour
	if stored.SevenDay == nil && validPct(rec.LastPct) && rec.LastResetsAt.After(now) {
		// Legacy lease-only files lack an observation time. Use the largest
		// same-window value to avoid replaying a rise, never UpdatedAt.
		if week.ObservedAt.IsZero() && week.baselineSince.IsZero() && rec.LastResetsAt.After(week.ResetsAt) {
			*week = accountWindow{known: true, windowSnapshot: windowSnapshot{UsedPct: rec.LastPct, ResetsAt: rec.LastResetsAt}}
		} else if rec.LastResetsAt.Equal(week.ResetsAt) && rec.LastPct > week.UsedPct {
			if !week.ObservedAt.IsZero() {
				week.baselineSince = week.ObservedAt
			}
			week.UsedPct, week.ObservedAt = rec.LastPct, time.Time{}
		}
	}
	if stored.FiveHour == nil && rec.FiveHourResetsAt.After(now) && rec.FiveHourResetsAt.After(five.ResetsAt) &&
		(five.ObservedAt.IsZero() || (!five.ResetsAt.IsZero() && five.UsedPct < q.fiveHourStopLocked(leaseAgent(rec))-1e-9)) {
		// A legacy lease can supply a deadline, never a 5h percentage.
		*five = accountWindow{windowSnapshot: windowSnapshot{ResetsAt: rec.FiveHourResetsAt}}
	}
}

// Select the newest observation before discarding expired windows. Otherwise
// an older undated peak from the other file can survive a confirmed reset.
func (ws *agentWindowState) dropExpired(now time.Time) {
	for _, w := range []*accountWindow{&ws.fiveHour, &ws.sevenDay} {
		if !w.ResetsAt.IsZero() && !w.ResetsAt.After(now) {
			*w = accountWindow{}
		}
	}
}

func (w accountWindow) rolledSince(old *windowSnapshot, duration time.Duration) bool {
	if old == nil || !w.ObservedAt.After(old.ObservedAt) {
		return false
	}
	if !old.ResetsAt.IsZero() {
		return !old.ResetsAt.After(w.ObservedAt) || w.ResetsAt.Sub(old.ResetsAt) >= duration-2*time.Second
	}
	peak := old.PeakAt
	if peak.IsZero() {
		peak = old.ObservedAt
	}
	return !peak.IsZero() && w.ObservedAt.Sub(peak) >= duration && w.UsedPct < old.UsedPct
}

func (q *QuotaEngine) reconcileLease(rec *LeaseRecord, stored rateSnapshotDoc, now time.Time) {
	ws := q.windowsLocked(leaseAgent(rec))
	week, five := &ws.sevenDay, &ws.fiveHour
	if !week.ObservedAt.IsZero() && (rec.LastResetsAt.IsZero() || rec.LastResetsAt.After(now)) {
		if week.rolledSince(stored.SevenDay, 7*24*time.Hour) {
			rec.PendingWeeklyCost, rec.PendingWeeklyRequests, rec.OwedWeeklyPct = 0, 0, 0
			if rec.StopAtWeeklyReset {
				q.expireLeaseLocked(rec, now, "weekly quota reset reached")
				return
			}
		}
		rec.LastPct, rec.LastResetsAt = week.UsedPct, week.ResetsAt
	}
	if five.ObservedAt.IsZero() {
		return
	}
	// Claude's separate snapshot may have reached disk before the lease
	// transaction. Do not let a stale lease timer release the new reserve.
	expired := !five.ResetsAt.IsZero() && !five.ResetsAt.After(now)
	if expired || five.rolledSince(stored.FiveHour, 5*time.Hour) ||
		(!rec.FiveHourResetsAt.IsZero() && !rec.FiveHourResetsAt.After(five.ObservedAt)) {
		rec.UsedFiveHourPct, rec.PendingFiveHourCost = 0, 0
		rec.PendingFiveHourRequests = 0
		if rec.State == protocol.LeasePaused && (rec.PauseCause == PauseLenderReserve || rec.PauseCause == PauseFiveHourBurst) {
			rec.State, rec.PauseCause = protocol.LeaseActive, PauseNone
		}
	}
	if expired {
		rec.FiveHourResetsAt = time.Time{}
		return
	}
	rec.FiveHourResetsAt = five.ResetsAt
	if five.UsedPct >= q.fiveHourStopLocked(leaseAgent(rec))-1e-9 && rec.PauseCause != PauseUsageCredits {
		rec.State, rec.PauseCause = protocol.LeasePaused, PauseLenderReserve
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
	read := func(w accountWindow) *windowSnapshot {
		if w.ObservedAt.IsZero() || (!w.ResetsAt.IsZero() && !now.Before(w.ResetsAt)) || (maxAge > 0 && now.Sub(w.ObservedAt) > maxAge) {
			return nil
		}
		return &w.windowSnapshot
	}
	ws := &e.agentWindowState
	if agent != "" && agent != "claude" {
		ws = e.agentWindows[agent]
		if ws == nil {
			return UsageReading{}
		}
	}
	return UsageReading{FiveHour: read(ws.fiveHour), SevenDay: read(ws.sevenDay)}
}

// noQuotaReason explains why the lender cannot lend right now, or returns
// "" when the reading leaves room. It refuses inside the 5h reserve and inside
// the weekly margin.
func (e *QuotaEngine) noQuotaReason(agent string, r UsageReading) (string, *time.Time) {
	if w := r.FiveHour; w != nil && w.UsedPct >= float64(100-e.Reserve(agent))-1e-9 {
		return "Lender has no quota to lend until " + clockTime(w.ResetsAt) + ".", timePtr(w.ResetsAt)
	}
	if w, stop := r.SevenDay, e.weeklyStop(agent); w != nil && w.UsedPct >= stop-1e-9 {
		limit := "weekly limit reached"
		if w.UsedPct < 100-1e-9 {
			limit = fmt.Sprintf("lending stops at %g%% of the weekly limit", stop)
		}
		return "Lender has no quota to lend until " + clockTime(w.ResetsAt) + " (" + limit + ").", timePtr(w.ResetsAt)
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
