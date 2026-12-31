package borrower

import (
	"fmt"
	"strings"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

// GenerationBlocked reports unresolved accounting on capped subscriptions.
func (st ProxyStatus) GenerationBlocked() bool {
	u := st.TokenUsage
	return u.Pending && !u.InFlight || u.Incomplete > 0 && (st.MaxTokens > 0 || st.CapPct > 0 || st.WeeklyCapPct > 0)
}

// TokenProgress is shared by the borrower bar and lender dashboard.
func TokenProgress(u protocol.TokenUsage, limit int64) string {
	if u.Requests == 0 && !u.Legacy && !u.Pending && limit == 0 {
		return ""
	}
	amount := formatCompactTokens(u.Total())
	if limit > 0 {
		amount += "/" + formatCompactTokens(limit)
	}
	switch {
	case u.Pending && u.InFlight:
		return amount + " tok · in flight"
	case u.Pending:
		return amount + " tok · usage unconfirmed"
	case u.Incomplete > 0:
		if u.Input+u.Output == 0 {
			return "token usage unavailable"
		}
		return amount + " tok (partial)"
	}
	return amount + " tok"
}

// TokenReport describes the entire lease, across all resumed sessions.
func TokenReport(st ProxyStatus) string {
	u := st.TokenUsage
	if u.Requests == 0 && !u.Legacy && !u.Pending {
		return ""
	}
	var b strings.Builder
	if u.Aggregate > 0 {
		fmt.Fprintf(&b, "  Lease total: %d tokens (breakdown unavailable).\n", u.Aggregate)
	} else if u.Input+u.Output > 0 || u.Requests > u.Incomplete {
		fmt.Fprintf(&b, "  Lease total: %d input", u.Input)
		if u.Legacy {
			b.WriteString(" (earlier cache breakdown unavailable)")
		} else if u.Cached > 0 || u.CacheWrite > 0 {
			fmt.Fprintf(&b, " (%d fresh, %d cached, %d cache writes)", u.Input-u.Cached-u.CacheWrite, u.Cached, u.CacheWrite)
		}
		fmt.Fprintf(&b, ", %d output", u.Output)
		if u.Reasoning > 0 && !u.Legacy {
			fmt.Fprintf(&b, " (includes %d reasoning)", u.Reasoning)
		}
		b.WriteString(".\n")
	}
	if u.Incomplete > 0 {
		fmt.Fprintf(&b, "  Incomplete token data for %d requests. Totals may be low.\n", u.Incomplete)
	}
	if u.Pending && u.InFlight {
		b.WriteString("  A token-limited request is in flight.\n")
	} else if u.Pending {
		b.WriteString("  A token-limited request is still unconfirmed.\n")
	}
	if st.GenerationBlocked() {
		b.WriteString("  Generation blocked by unconfirmed usage. Request a new lease with --new for lender approval.\n")
	}
	if st.MaxTokens > 0 {
		b.WriteString("  Input is estimated from encoded text. Provider overhead can push final usage over the limit.\n")
	}
	if st.WeeklyCapPct > 0 || st.CapPct > 0 {
		b.WriteString("  Usage and caps are shares of the full account quota. Other account activity can affect the estimate.\n")
	}
	return b.String()
}

func formatCompactTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}
