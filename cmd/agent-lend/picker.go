package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/agent-lend/agent-lend/internal/client"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/service"
)

var errPickCancelled = errors.New("cancelled")

// pick shows a numbered menu on stderr and asks the user to choose one entry.
// When defaultIdx >= 0, pressing Enter selects that 0-based index.
// When defaultIdx < 0 (destructive actions), pressing Enter or typing q cancels
// and returns errPickCancelled.
func (a *app) pick(header, promptText string, options []string, defaultIdx int) (int, error) {
	if len(options) == 0 {
		return -1, errors.New("nothing to choose from")
	}
	if header != "" {
		fmt.Fprintln(a.err, header)
	}
	for i, opt := range options {
		fmt.Fprintf(a.err, "  %d) %s\n", i+1, sanitizeMenuText(opt))
	}

	def := ""
	question := promptText
	if defaultIdx >= 0 && defaultIdx < len(options) {
		def = strconv.Itoa(defaultIdx + 1)
	} else {
		question = fmt.Sprintf("%s [1-%d, or q to cancel]", promptText, len(options))
	}

	for {
		ans, err := a.prompt(question, def)
		if err != nil {
			if defaultIdx < 0 && ans == "" && strings.Contains(err.Error(), "no answer") {
				return -1, errPickCancelled
			}
			return -1, err
		}
		ans = strings.TrimSpace(ans)
		if ans == "" {
			if defaultIdx >= 0 && defaultIdx < len(options) {
				return defaultIdx, nil
			}
			return -1, errPickCancelled
		}
		lower := strings.ToLower(ans)
		if lower == "q" || lower == "quit" || lower == "cancel" || lower == "n" {
			return -1, errPickCancelled
		}
		n, convErr := strconv.Atoi(ans)
		if convErr == nil && n >= 1 && n <= len(options) {
			return n - 1, nil
		}
		fmt.Fprintf(a.err, "Enter a number between 1 and %d (or q to cancel).\n", len(options))
	}
}

func sanitizeMenuText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	esc := false
	for _, r := range s {
		if esc {
			if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
				esc = false
			}
			continue
		}
		if r == 0x1b {
			esc = true
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func formatBorrowedOption(l client.BorrowedLease, tag bool) string {
	agent := l.EffectiveAgent()
	peer := l.PeerName
	if peer == "" {
		peer = l.PeerID
	}
	prefix := ""
	if tag {
		prefix = "[borrowed] "
	}
	var details []string
	if until := strings.TrimSpace(untilText(l.ExpiresAt)); until != "" {
		details = append(details, until)
	}
	if len(details) > 0 {
		return fmt.Sprintf("%s%s @ %s (%s)", prefix, agent, peer, strings.Join(details, ", "))
	}
	return fmt.Sprintf("%s%s @ %s", prefix, agent, peer)
}

func formatLentOption(l service.LeaseSummary, tag bool) string {
	agent := l.Agent
	if agent == "" {
		agent = "claude"
	}
	prefix := ""
	if tag {
		prefix = "[lent]     "
	}
	var details []string
	state := l.State
	if l.PauseCause != "" {
		state += " - " + l.PauseCause
	}
	if state != "" {
		details = append(details, state)
	}
	if l.WeeklyCapPct > 0 {
		details = append(details, fmt.Sprintf("wk %.1f%%/%.0f%%", l.UsedWeeklyPct, l.WeeklyCapPct))
	} else if l.UsedWeeklyPct > 0 {
		details = append(details, fmt.Sprintf("wk %.1f%%", l.UsedWeeklyPct))
	}
	if l.MaxUSD > 0 {
		details = append(details, fmt.Sprintf("$%.2f/$%.2f", l.UsedUSD, l.MaxUSD))
	} else if l.UsedUSD > 0 {
		details = append(details, fmt.Sprintf("$%.2f", l.UsedUSD))
	}
	if until := strings.TrimSpace(untilText(l.ExpiresAt)); until != "" {
		details = append(details, until)
	}
	if len(details) > 0 {
		return fmt.Sprintf("%s%s -> %s (%s)", prefix, agent, l.Peer, strings.Join(details, ", "))
	}
	return fmt.Sprintf("%s%s -> %s", prefix, agent, l.Peer)
}

func formatLenderOption(p config.Peer) string {
	addr := p.Endpoints.Tailscale
	if addr == "" {
		addr = p.Endpoints.LAN
	}
	if addr != "" {
		return fmt.Sprintf("%s (%s)", p.Name, addr)
	}
	return p.Name
}

// resolveOrPickLender resolves a lender by explicit name or default; when
// multiple lenders exist and interactive is true, it shows a quick picker
// instead of failing.
func (a *app) resolveOrPickLender(peersPath, name, fallback string, interactive bool) (config.Peer, error) {
	if name != "" || fallback != "" || !interactive {
		return client.FindLender(peersPath, name, fallback)
	}
	lenders, err := client.ListLenders(peersPath)
	if err != nil {
		return config.Peer{}, err
	}
	switch len(lenders) {
	case 0:
		return config.Peer{}, errors.New("no lender paired yet; run `agent-lend join` first")
	case 1:
		return lenders[0], nil
	default:
		opts := make([]string, len(lenders))
		for i, p := range lenders {
			opts[i] = formatLenderOption(p)
		}
		idx, err := a.pick("Paired lenders:", "Pick a lender", opts, 0)
		if err != nil {
			return config.Peer{}, err
		}
		return lenders[idx], nil
	}
}
