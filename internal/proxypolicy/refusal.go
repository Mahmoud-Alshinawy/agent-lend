package proxypolicy

import (
	"fmt"
	"time"
)

// Refusal kinds, sent in protocol.HeaderRefusal.
const (
	RefusalReserve   = "reserve"   // lender's 5h window is at its reserve
	RefusalCap       = "cap"       // this lease's 5h cap is used up
	RefusalCredits   = "credits"   // the request could be charged to the lender's paid credits
	RefusalBusy      = "busy"      // too many requests in flight
	RefusalEnded     = "ended"     // lease revoked, released or expired
	RefusalForbidden = "forbidden" // method/path not allowlisted
	RefusalModel     = "model"     // model not allowed / body unreadable
	RefusalLogin     = "login"     // lender's own login needs attention
	RefusalUpstream  = "upstream"  // upstream unreachable
	RefusalLocal     = "local"     // borrower-side refusal
)

// RefusalMessage renders the message for a refusal that waits for a reset.
// Times are shown in now's location.
func RefusalMessage(kind string, resetsAt, now time.Time) string {
	until := "when the 5-hour window resets"
	if !resetsAt.IsZero() {
		at := resetsAt.In(now.Location())
		layout := "15:04"
		if at.Sub(now) > 20*time.Hour {
			layout = "Mon 15:04"
		}
		until = fmt.Sprintf("at %s (in %s)", at.Format(layout), Countdown(at.Sub(now)))
	}
	switch kind {
	case RefusalCap:
		return "agent-lend: this lease's 5h cap is used up; resumes " + until
	default:
		return "agent-lend: lender's 5h window is at its reserve; resumes " + until
	}
}

// Countdown formats a duration as "1h 12m", "45m" or "2d 3h".
func Countdown(d time.Duration) string {
	if d < time.Minute {
		return "under a minute"
	}
	d = d.Round(time.Minute)
	days := int(d / (24 * time.Hour))
	h := int(d/time.Hour) % 24
	m := int(d/time.Minute) % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, h)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	default:
		return fmt.Sprintf("%dm", m)
	}
}
