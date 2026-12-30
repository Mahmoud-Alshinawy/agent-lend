package borrower

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

// mergeUsage updates dst with any non-empty fields from src.
func mergeUsage(dst *protocol.TurnEvent, src protocol.TurnEvent) *protocol.TurnEvent {
	if dst == nil {
		cp := src
		return &cp
	}
	if src.Balance.Version != 0 && src.Balance.Sequence >= dst.Balance.Sequence {
		dst.Balance = src.Balance
		dst.Provider = src.Provider
	}
	if src.FiveHourPct != nil {
		v := *src.FiveHourPct
		dst.FiveHourPct = &v
	}
	if src.WeeklyPct != nil {
		v := *src.WeeklyPct
		dst.WeeklyPct = &v
	}
	if src.CostUSD != nil {
		v := *src.CostUSD
		dst.CostUSD = &v
	}
	if src.UsedFiveHourPct != nil {
		v := *src.UsedFiveHourPct
		dst.UsedFiveHourPct = &v
	}
	if src.FiveHourCapPct != nil {
		v := *src.FiveHourCapPct
		dst.FiveHourCapPct = &v
	}
	if src.UsedWeeklyPct != nil {
		v := *src.UsedWeeklyPct
		dst.UsedWeeklyPct = &v
	}
	if src.WeeklyCapPct != nil {
		v := *src.WeeklyCapPct
		dst.WeeklyCapPct = &v
	}
	if src.UsedUSD != nil {
		v := *src.UsedUSD
		dst.UsedUSD = &v
	}
	if src.MaxUSD != nil {
		v := *src.MaxUSD
		dst.MaxUSD = &v
	}
	if src.UsedTurns > dst.UsedTurns {
		dst.UsedTurns = src.UsedTurns
	}
	if src.MaxTurns > 0 {
		dst.MaxTurns = src.MaxTurns
	}
	if src.UsedTokens > dst.UsedTokens {
		dst.UsedTokens = src.UsedTokens
	}
	if src.MaxTokens > 0 {
		dst.MaxTokens = src.MaxTokens
	}
	if src.ExpiresAt != nil {
		t := *src.ExpiresAt
		dst.ExpiresAt = &t
	}
	if src.ResetsAt != nil {
		t := *src.ResetsAt
		dst.ResetsAt = &t
	}
	return dst
}

const borrowedBadge = "◈ BORROWED"

// formatUsageBar builds a compact single-line usage bar clamped to maxCols-1 runes.
// Example: "◈ BORROWED · claude @ mahmoud · 5h 2.4%/10% · wk 0.8% · $0.14 · 3 turns · 48m left"
func formatUsageBar(agent, peerName string, ev *protocol.TurnEvent, now time.Time, maxCols int) string {
	if agent == "" {
		agent = "claude"
	}
	header := stripControls(agent)
	if peerName != "" {
		header += " @ " + stripControls(peerName)
	}
	parts := []string{borrowedBadge, header}

	if ev != nil && ev.Balance.Version != 0 {
		parts = []string{borrowedBadge, USDStatus(ev.Provider, ev.Balance)}
	} else if ev != nil {
		if ev.FiveHourCapPct != nil && *ev.FiveHourCapPct > 0 {
			used := 0.0
			if ev.UsedFiveHourPct != nil {
				used = *ev.UsedFiveHourPct
			}
			parts = append(parts, fmt.Sprintf("5h %.1f%%/%.0f%%", used, *ev.FiveHourCapPct))
		} else if ev.UsedFiveHourPct != nil && *ev.UsedFiveHourPct > 0 {
			parts = append(parts, fmt.Sprintf("5h %.1f%%", *ev.UsedFiveHourPct))
		}

		if ev.WeeklyCapPct != nil && *ev.WeeklyCapPct > 0 {
			used := 0.0
			if ev.UsedWeeklyPct != nil {
				used = *ev.UsedWeeklyPct
			}
			parts = append(parts, fmt.Sprintf("wk %.1f%%/%.0f%%", used, *ev.WeeklyCapPct))
		} else if ev.UsedWeeklyPct != nil && *ev.UsedWeeklyPct > 0 {
			parts = append(parts, fmt.Sprintf("wk %.1f%%", *ev.UsedWeeklyPct))
		}

		if ev.MaxUSD != nil && *ev.MaxUSD > 0 {
			used := 0.0
			if ev.UsedUSD != nil {
				used = *ev.UsedUSD
			}
			parts = append(parts, fmt.Sprintf("$%.2f/$%.2f", used, *ev.MaxUSD))
		} else if ev.UsedUSD != nil && *ev.UsedUSD > 0 {
			parts = append(parts, fmt.Sprintf("$%.2f", *ev.UsedUSD))
		}

		if ev.MaxTokens > 0 {
			parts = append(parts, fmt.Sprintf("%s/%s tok", formatCompactTokens(ev.UsedTokens), formatCompactTokens(ev.MaxTokens)))
		} else if ev.UsedTokens > 0 {
			parts = append(parts, fmt.Sprintf("%s tok", formatCompactTokens(ev.UsedTokens)))
		}

		if ev.MaxTurns > 0 {
			parts = append(parts, fmt.Sprintf("%d/%d turns", ev.UsedTurns, ev.MaxTurns))
		} else if ev.UsedTurns > 0 {
			if ev.UsedTurns == 1 {
				parts = append(parts, "1 turn")
			} else {
				parts = append(parts, fmt.Sprintf("%d turns", ev.UsedTurns))
			}
		}

		if ev.ExpiresAt != nil {
			rem := ev.ExpiresAt.Sub(now)
			if rem > 0 {
				parts = append(parts, strings.TrimPrefix(countdown(rem), "in ")+" left")
			}
		}
	}

	line := strings.Join(parts, " · ")
	if maxCols > 1 {
		line = truncateRunes(line, maxCols-1)
	}
	return line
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

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes-1 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteRune('…')
	return b.String()
}
