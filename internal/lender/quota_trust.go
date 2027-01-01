package lender

import (
	"errors"
	"fmt"
	"time"
)

// errOverTrustLimit means the lender has to be asked.
var errOverTrustLimit = errors.New("over the auto-approve limit")

// errTooManyLeases is the errOverTrustLimit for a borrower that got too many
// leases without asking.
var errTooManyLeases = fmt.Errorf("%w: too many leases", errOverTrustLimit)

const (
	// minTrustRoomPct is the smallest rest of a percentage limit worth a lease.
	minTrustRoomPct = 1.0
	// trustHoursSlack absorbs the time between granting two leases.
	trustHoursSlack = time.Minute

	// maxAutoLeases is how many leases one borrower can get within
	// autoLeaseWindow before the lender is asked again.
	maxAutoLeases   = 30
	autoLeaseWindow = 10 * time.Minute
	// maxCountedLeases caps one borrower's automatic leases that have to be kept,
	// because they run or still count towards its limits.
	maxCountedLeases = 1000
)

// trustRoomLocked decides whether a lease fits what the rule lets this borrower
// have without asking, together with the leases it already got that way:
//
//   - A running lease counts with its whole cap, because it may still use it.
//     Percentages are counted per agent, since each agent is another account.
//   - A lease that ended counts with what it used, while the account window it
//     used is still running. Otherwise a borrower could end and renew leases to
//     use the limit again and again.
//   - Time counts what running leases have left, for all agents together.
//
// After an ended lease used part of a limit, the next one gets what remains, so
// renewing keeps working without a dialog until the limit is used up. The
// returned caps are the ones to grant.
func (e *QuotaEngine) trustRoomLocked(p LeaseCreateParams, agent string, now time.Time) (fiveHour, weekly float64, ok bool) {
	// r.AutoApproved leases that do not count here can be forgotten: see
	// countsTowardsTrust.
	rule := p.AutoApproveRule
	var left time.Duration
	if p.ExpiresAt != nil {
		left = p.ExpiresAt.Sub(now)
	}
	var five, week struct{ running, ended float64 }
	for _, r := range e.leases {
		if r.PeerID != p.PeerID || !r.AutoApproved {
			continue
		}
		running := !r.IsTerminal() && (r.ExpiresAt == nil || now.Before(*r.ExpiresAt))
		if running && r.ExpiresAt != nil {
			left += r.ExpiresAt.Sub(now)
		}
		if leaseAgent(r) != agent {
			continue
		}
		if running {
			five.running += runningPct(r.FiveHourCapPct, r.UsedFiveHourPct)
			week.running += runningPct(r.WeeklyCapPct, r.UsedWeeklyPct)
			continue
		}
		if windowRunning(r, r.FiveHourResetsAt, 5*time.Hour, now) {
			five.ended += endedPct(r, r.FiveHourCapPct, r.UsedFiveHourPct)
		}
		if windowRunning(r, r.LastResetsAt, 7*24*time.Hour, now) {
			week.ended += endedPct(r, r.WeeklyCapPct, r.UsedWeeklyPct)
		}
	}
	if rule.MaxHours > 0 && (left-trustHoursSlack).Hours() > rule.MaxHours {
		return 0, 0, false
	}
	fiveHour, fiveOK := trustPct(rule.MaxFiveHourPct, p.FiveHourCapPct, five.running, five.ended)
	weekly, weekOK := trustPct(rule.MaxWeeklyPct, p.WeeklyCapPct, week.running, week.ended)
	return fiveHour, weekly, fiveOK && weekOK
}

// countsTowardsTrust reports whether trustRoomLocked still needs the ended
// lease r. A rule can change, so this does not depend on its limits.
func countsTowardsTrust(r *LeaseRecord, now time.Time) bool {
	return r.AutoApproved &&
		(windowRunning(r, r.FiveHourResetsAt, 5*time.Hour, now) && endedPct(r, r.FiveHourCapPct, r.UsedFiveHourPct) > 0 ||
			windowRunning(r, r.LastResetsAt, 7*24*time.Hour, now) && endedPct(r, r.WeeklyCapPct, r.UsedWeeklyPct) > 0)
}

// TooManyLeases reports whether the lender has to be asked before this borrower
// gets another lease, because it got so many lately.
func (e *QuotaEngine) TooManyLeases(peerID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tooManyLeasesLocked(peerID, e.now().UTC())
}

func (e *QuotaEngine) tooManyLeasesLocked(peerID string, now time.Time) bool {
	recent, counted := 0, 0
	for _, r := range e.leases {
		if r.PeerID != peerID {
			continue
		}
		if now.Sub(r.CreatedAt) < autoLeaseWindow {
			recent++
		}
		if r.AutoApproved && (!r.IsTerminal() || countsTowardsTrust(r, now)) {
			counted++
		}
	}
	return recent >= maxAutoLeases || counted >= maxCountedLeases
}

// trustPct fits a requested cap into a limit (0 means none).
func trustPct(limit, want, running, ended float64) (granted float64, ok bool) {
	if limit <= 0 {
		return want, true
	}
	if running+want > limit+1e-9 {
		return 0, false
	}
	room := limit - running - ended
	// A granted cap of 0 would mean no cap at all.
	if room <= 0 || room < min(want, minTrustRoomPct) {
		return 0, false
	}
	return min(want, room), true
}

func runningPct(limit, used float64) float64 {
	if limit <= 0 {
		return 100
	}
	return max(limit, used)
}

func endedPct(r *LeaseRecord, limit, used float64) float64 {
	if limit > 0 && r.TokenUsage.Incomplete > 0 {
		// Some of its use could not be measured.
		return max(limit, used)
	}
	return used
}

// windowRunning reports whether the account window an ended lease used has not
// reset yet. Without a known reset it is taken to last its full length.
func windowRunning(r *LeaseRecord, resetsAt time.Time, length time.Duration, now time.Time) bool {
	if !resetsAt.IsZero() {
		return now.Before(resetsAt)
	}
	return now.Before(r.ended().Add(length))
}
