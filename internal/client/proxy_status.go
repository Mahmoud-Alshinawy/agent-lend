package client

import (
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/agent-lend/agent-lend/internal/apiproxy"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// Badge is the borrowed-session marker shown in every display layer.
const Badge = "◈ BORROWED"

// ProxyStatus is what the borrower knows about a proxy lease, built only
// from the lender's lease messages.
type ProxyStatus struct {
	Routed   bool             `json:"routed,omitempty"`
	Balance  protocol.Balance `json:"balance,omitzero"`
	Provider string           `json:"provider,omitempty"`
	Mode     string           `json:"mode,omitempty"`
	Lender   string           `json:"lender"`
	Agent    string           `json:"agent"`
	// FiveHourPct is the lender's real 5-hour window utilization.
	FiveHourPct  float64   `json:"five_hour_pct"`
	HaveFiveHour bool      `json:"have_five_hour"`
	ResetsAt     time.Time `json:"resets_at,omitzero"`
	// CapPct is the lease's 5-hour cap (0 = none); UsedPct its share used.
	CapPct  float64 `json:"cap_pct,omitempty"`
	UsedPct float64 `json:"used_pct,omitempty"`
	Paused  bool    `json:"paused,omitempty"`
	Ended   bool    `json:"ended,omitempty"`
	Reason  string  `json:"reason,omitempty"`
}

// StatusBoard holds the current ProxyStatus and notifies watchers.
type StatusBoard struct {
	mu       sync.Mutex
	st       ProxyStatus
	watchers []func(ProxyStatus)
}

// NewStatusBoard starts a board for a lease.
func NewStatusBoard(lender, agent string) *StatusBoard {
	return &StatusBoard{st: ProxyStatus{Lender: CleanText(lender, 40), Agent: CleanText(agent, 20)}}
}

// Get returns a copy of the status.
func (b *StatusBoard) Get() ProxyStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st
}

// Watch registers fn, called (outside the lock) after every change.
func (b *StatusBoard) Watch(fn func(ProxyStatus)) {
	b.mu.Lock()
	b.watchers = append(b.watchers, fn)
	b.mu.Unlock()
}

func (b *StatusBoard) update(fn func(*ProxyStatus)) {
	b.mu.Lock()
	fn(&b.st)
	st := b.st
	ws := make([]func(ProxyStatus), len(b.watchers))
	copy(ws, b.watchers)
	b.mu.Unlock()
	for _, w := range ws {
		w(st)
	}
}

// ApplyLeaseStatus folds a lease.status / lease.usage payload in.
func (b *StatusBoard) ApplyLeaseStatus(s protocol.LeaseStatus) {
	b.update(func(st *ProxyStatus) {
		if s.Balance.Version == protocol.USDVersion && s.Balance.Sequence >= st.Balance.Sequence {
			st.Balance = s.Balance
			st.Provider = CleanText(s.Provider, 40)
			st.Mode = s.Mode
		}
		if s.FiveHourResetsAt != nil || s.FiveHourUtilization > 0 {
			st.FiveHourPct = s.FiveHourUtilization
			st.HaveFiveHour = true
		}
		if s.FiveHourResetsAt != nil {
			st.ResetsAt = *s.FiveHourResetsAt
		} else if s.ResetsAt != nil && s.State == protocol.LeasePaused {
			st.ResetsAt = *s.ResetsAt
		}
		st.CapPct = s.FiveHourCapPct
		st.UsedPct = s.UsedFiveHourPct
		st.Paused = s.State == protocol.LeasePaused
		if st.Paused {
			st.Reason = CleanText(s.Reason, 120)
		} else {
			st.Reason = ""
		}
		switch s.State {
		case protocol.LeaseRevoked, protocol.LeaseExpired, protocol.LeaseReleased:
			st.Ended = true
		}
	})
}

// ApplyPause folds a lease.pause message in.
func (b *StatusBoard) ApplyPause(p protocol.LeasePause) {
	b.update(func(st *ProxyStatus) {
		st.Paused = p.Paused
		if p.ResetsAt != nil && p.Paused {
			st.ResetsAt = *p.ResetsAt
		}
		if p.FiveHourUtilization > 0 {
			st.FiveHourPct, st.HaveFiveHour = p.FiveHourUtilization, true
		}
		if p.Paused {
			st.Reason = CleanText(p.Reason, 120)
		} else {
			st.Reason = ""
		}
	})
}

// ApplyRevoke marks the lease ended.
func (b *StatusBoard) ApplyRevoke(reason string) {
	b.update(func(st *ProxyStatus) {
		st.Ended = true
		st.Paused = false
		st.Reason = CleanText(reason, 120)
	})
}

// ApplyRefusal records a pause learned from a 429 before lease.pause arrives.
func (b *StatusBoard) ApplyRefusal(kind string, resetsAt time.Time) {
	if kind != apiproxy.RefusalReserve && kind != apiproxy.RefusalCap {
		return
	}
	b.update(func(st *ProxyStatus) {
		st.Paused = true
		if !resetsAt.IsZero() {
			st.ResetsAt = resetsAt
		}
	})
}

// CleanText makes a lender-supplied string safe for a single terminal line:
// it goes through the Sanitizer, then every remaining control or format
// character (including bidi overrides) is dropped and the result is capped.
func CleanText(s string, maxRunes int) string {
	var sz Sanitizer
	out := string(sz.Filter(nil, []byte(s)))
	var b strings.Builder
	n := 0
	for _, r := range out {
		if r == '\t' || r == '\n' || r == '\r' {
			r = ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar && !strings.ContainsRune(s, r) {
			continue
		}
		if n >= maxRunes {
			b.WriteString("…")
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

func clock(t, now time.Time) string {
	t = t.In(now.Location())
	if t.Sub(now) > 20*time.Hour {
		return t.Format("Mon 15:04")
	}
	return t.Format("15:04")
}

// FormatStatusLine renders the one-line status shown by `_statusline` and
// the bottom bar: "◈ BORROWED from <lender> · 5h 42% · cap 10% · resets 14:30".
func FormatStatusLine(st ProxyStatus, now time.Time) string {
	if st.Balance.Version != 0 {
		if label := st.geminiState(); label != "" {
			return label
		}
		return Badge + " · " + USDStatus(st.Provider, st.Balance)
	}
	parts := []string{Badge}
	if st.Lender != "" {
		parts[0] += " from " + st.Lender
	}
	if st.HaveFiveHour {
		parts = append(parts, fmt.Sprintf("5h %.0f%%", st.FiveHourPct))
	}
	if st.CapPct > 0 {
		parts = append(parts, fmt.Sprintf("cap %.0f%%", st.CapPct))
	}
	switch {
	case st.Ended:
		parts = append(parts, "ENDED")
		if st.Reason != "" {
			parts = append(parts, st.Reason)
		}
	case st.Paused:
		p := "PAUSED"
		if !st.ResetsAt.IsZero() {
			p += fmt.Sprintf(" · resumes %s (in %s)", clock(st.ResetsAt, now), apiproxy.Countdown(st.ResetsAt.Sub(now)))
		}
		parts = append(parts, p)
	case !st.ResetsAt.IsZero() && st.ResetsAt.After(now):
		parts = append(parts, "resets "+clock(st.ResetsAt, now))
	}
	return strings.Join(parts, " · ")
}

// FormatTitle renders the window title: "◈ BORROWED · <agent> · 5h 42%".
func FormatTitle(st ProxyStatus, child string) string {
	if st.Balance.Version != 0 {
		if label := st.geminiState(); label != "" {
			return label
		}
		return Badge + " · " + USDStatus(st.Provider, st.Balance)
	}
	parts := []string{Badge}
	if st.Agent != "" {
		parts = append(parts, st.Agent)
	}
	if st.HaveFiveHour {
		parts = append(parts, fmt.Sprintf("5h %.0f%%", st.FiveHourPct))
	}
	if st.Paused {
		parts = append(parts, "PAUSED")
	}
	if c := CleanText(child, 60); c != "" {
		parts = append(parts, c)
	}
	return strings.Join(parts, " · ")
}

func (st ProxyStatus) geminiState() string {
	if st.Agent != "agy" || st.Balance.Exhausted() {
		return ""
	}
	if st.Ended {
		return Badge + " · Gemini · DISCONNECTED"
	}
	if !st.Routed {
		return Badge + " · Gemini · CONNECTING"
	}
	return ""
}
