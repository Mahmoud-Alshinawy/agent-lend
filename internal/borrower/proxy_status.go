package borrower

import (
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// Badge is the borrowed-session marker shown in every display layer.
const Badge = "◈ BORROWED"

// ProxyStatus is what the borrower knows about a proxy lease, built only
// from the lender's lease messages.
type ProxyStatus struct {
	TokenUsage protocol.TokenUsage `json:"token_usage,omitzero"`
	MaxTokens  int64               `json:"max_tokens,omitempty"`
	Routed     bool                `json:"routed,omitempty"`
	Balance    protocol.Balance    `json:"balance,omitzero"`
	Provider   string              `json:"provider,omitempty"`
	Mode       string              `json:"mode,omitempty"`
	Lender     string              `json:"lender"`
	Agent      string              `json:"agent"`
	// FiveHourPct is the lender's real 5-hour window utilization.
	FiveHourPct  float64   `json:"five_hour_pct"`
	HaveFiveHour bool      `json:"have_five_hour"`
	ResetsAt     time.Time `json:"resets_at,omitzero"`
	// CapPct is the lease's 5-hour cap (0 = none); UsedPct its share used.
	CapPct         float64   `json:"cap_pct,omitempty"`
	UsedPct        float64   `json:"used_pct,omitempty"`
	HaveWeekly     bool      `json:"have_weekly,omitempty"`
	WeeklyCapPct   float64   `json:"weekly_cap_pct,omitempty"`
	UsedWeeklyPct  float64   `json:"used_weekly_pct,omitempty"`
	WeeklyResetsAt time.Time `json:"weekly_resets_at,omitzero"`
	Paused         bool      `json:"paused,omitempty"`
	Ended          bool      `json:"ended,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	// Reconnecting means the numbers are from before the connection dropped.
	Reconnecting bool `json:"reconnecting,omitempty"`
}

const reconnecting = "RECONNECTING"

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
		// Beta.4 sent only a cumulative count. Never turn that into an
		// input count or let an old push replace an equally precise split.
		u, prev := s.TokenUsage, st.TokenUsage
		// An older subscription snapshot can also erase the percentage
		// caps that explain why the current generation is blocked.
		if u.Sequence < prev.Sequence {
			return
		}
		if u == (protocol.TokenUsage{}) && s.UsedTokens > 0 {
			u.Legacy, u.Aggregate = true, s.UsedTokens
		}
		if u.Requests >= prev.Requests &&
			u.Total() >= prev.Total() && u.Incomplete >= prev.Incomplete &&
			(u.Aggregate == 0 || prev.Aggregate > 0 || u.Total() > prev.Total()) {
			st.TokenUsage = u
			if s.MaxTokens > 0 {
				st.MaxTokens = s.MaxTokens
			}
		}
		st.FiveHourPct = s.FiveHourUtilization
		st.HaveFiveHour = s.FiveHourKnown || s.FiveHourResetsAt != nil || s.FiveHourUtilization > 0
		st.HaveWeekly = s.WeeklyKnown
		st.WeeklyCapPct, st.UsedWeeklyPct = s.WeeklyCapPct, s.UsedWeeklyPct
		st.WeeklyResetsAt = time.Time{}
		if s.WeeklyResetsAt != nil {
			st.WeeklyResetsAt = *s.WeeklyResetsAt
		}
		st.ResetsAt = time.Time{}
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
		if LeaseEnded(s.State) {
			st.Ended = true
		}
	})
}

// ApplyConnection records that the connection dropped, or is back.
func (b *StatusBoard) ApplyConnection(up bool) {
	b.update(func(st *ProxyStatus) { st.Reconnecting = !up && !st.Ended })
}

// ApplyPause folds a lease.pause message in.
func (b *StatusBoard) ApplyPause(p protocol.LeasePause) {
	b.update(func(st *ProxyStatus) {
		st.Paused = p.Paused
		if !p.Paused && !st.ResetsAt.After(time.Now()) {
			st.HaveFiveHour = false
			st.ResetsAt = time.Time{}
			st.UsedPct = 0
		}
		if p.Paused {
			// Without a time, an earlier reset is not when this pause ends.
			st.ResetsAt = time.Time{}
			if p.ResetsAt != nil {
				st.ResetsAt = *p.ResetsAt
			}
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
		st.Reconnecting = false
		st.Reason = CleanText(reason, 120)
	})
}

// ApplyRefusal records a pause learned from a 429 before lease.pause arrives.
func (b *StatusBoard) ApplyRefusal(kind string, resetsAt time.Time) {
	if kind != proxypolicy.RefusalReserve && kind != proxypolicy.RefusalCap {
		return
	}
	b.update(func(st *ProxyStatus) {
		st.Paused = true
		st.Reason = "lender reserve"
		if kind == proxypolicy.RefusalCap {
			st.Reason = "lease 5h cap"
		}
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

// LeaseWindowText labels attributed usage separately from account usage.
// A missing reading is not evidence that the borrower has spent 0%.
func LeaseWindowText(label string, used, cap float64, known, hasRequests bool) string {
	value := "pending"
	if known && used == 0 && hasRequests {
		value = "no change"
	} else if known {
		value = fmt.Sprintf("%.1f%%", used)
		if used > 0 && used < 0.05 {
			value = "<0.1%"
		}
	}
	if cap > 0 {
		value += fmt.Sprintf("/%g%%", cap)
	}
	return label + " " + value
}

// FormatStatusLine renders both the Claude status line and the proxy bar.
func FormatStatusLine(st ProxyStatus, now time.Time) string {
	if st.Balance.Version != 0 {
		if label := st.geminiState(); label != "" {
			return label
		}
		return Badge + " · " + st.connection() + USDStatus(st.Provider, st.Balance)
	}
	parts := []string{Badge}
	if st.Lender != "" {
		parts[0] += " from " + st.Lender
	}
	if st.Reconnecting {
		parts = append(parts, reconnecting)
	}
	five := st.HaveFiveHour && (st.ResetsAt.IsZero() || st.ResetsAt.After(now))
	weekly := st.HaveWeekly && (st.WeeklyResetsAt.IsZero() || st.WeeklyResetsAt.After(now))
	pause := "PAUSED"
	if st.Paused && !st.Ended {
		if st.Reason != "" {
			pause += " · " + CleanText(st.Reason, 80)
		}
		if st.ResetsAt.After(now) {
			pause += fmt.Sprintf(" · resumes %s (in %s)", clock(st.ResetsAt, now), proxypolicy.Countdown(st.ResetsAt.Sub(now)))
		}
		if st.Reason != "" {
			parts = append(parts, pause)
		}
	}
	if tokens := TokenProgress(st.TokenUsage, st.MaxTokens); tokens != "" {
		parts = append(parts, tokens)
	}
	if st.GenerationBlocked() {
		parts = append(parts, "blocked · request a new lease (--new)")
	}
	window := func(label string, used, cap float64, known bool) string {
		if used == 0 && (st.TokenUsage.Incomplete > 0 || st.TokenUsage.Pending) {
			known = false
		}
		return LeaseWindowText(label, used, cap, known, st.TokenUsage.Requests > 0)
	}
	if st.UsedPct > 0 || st.UsedWeeklyPct > 0 {
		parts = append(parts, "est.")
	}
	if five || st.CapPct > 0 || st.UsedPct > 0 || (!weekly && (st.Agent == "claude" || st.Agent == "codex" && st.WeeklyCapPct == 0)) {
		parts = append(parts, window("5h", st.UsedPct, st.CapPct, five))
	}
	if weekly || st.WeeklyCapPct > 0 || st.UsedWeeklyPct > 0 {
		parts = append(parts, window("wk", st.UsedWeeklyPct, st.WeeklyCapPct, weekly || st.UsedWeeklyPct > 0))
	}
	if five && !st.Paused && !st.Ended {
		parts = append(parts, fmt.Sprintf("lender 5h %.0f%%", st.FiveHourPct))
	}
	switch {
	case st.Ended:
		parts = append(parts, "ENDED")
		if st.Reason != "" {
			parts = append(parts, st.Reason)
		}
	case st.Paused:
		if st.Reason == "" {
			parts = append(parts, pause)
		}
	case !st.ResetsAt.IsZero() && st.ResetsAt.After(now):
		parts = append(parts, "resets "+clock(st.ResetsAt, now))
	}
	return strings.Join(parts, " · ")
}

// FormatTitle labels the account window explicitly.
func FormatTitle(st ProxyStatus, child string) string {
	if st.Balance.Version != 0 {
		if label := st.geminiState(); label != "" {
			return label
		}
		return Badge + " · " + st.connection() + USDStatus(st.Provider, st.Balance)
	}
	parts := []string{Badge}
	if st.Agent != "" {
		parts = append(parts, st.Agent)
	}
	if st.Reconnecting {
		parts = append(parts, reconnecting)
	}
	if st.HaveFiveHour {
		parts = append(parts, fmt.Sprintf("lender 5h %.0f%%", st.FiveHourPct))
	}
	if st.Paused {
		if st.Reason == "" {
			parts = append(parts, "PAUSED")
		}
	}
	if c := CleanText(child, 60); c != "" {
		parts = append(parts, c)
	}
	return strings.Join(parts, " · ")
}

func (st ProxyStatus) connection() string {
	if st.Reconnecting {
		return reconnecting + " · "
	}
	return ""
}

func (st ProxyStatus) geminiState() string {
	if st.Agent != "agy" || st.Balance.Exhausted() {
		return ""
	}
	if st.Ended {
		return Badge + " · Gemini · DISCONNECTED"
	}
	if st.Reconnecting {
		return Badge + " · Gemini · " + reconnecting
	}
	if !st.Routed {
		return Badge + " · Gemini · CONNECTING"
	}
	return ""
}
