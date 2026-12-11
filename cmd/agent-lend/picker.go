package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/agent-lend/agent-lend/internal/client"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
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

func hasAnyLeaseLimitFlag(explicit map[string]bool) bool {
	for _, f := range []string{"hours", "5h", "weekly", "usd", "turns", "tokens"} {
		if explicit[f] {
			return true
		}
	}
	return false
}

// pickLeaseRequest walks the user through picking an agent (if not already
// specified), duration in hours, and quota cap so they never have to memorize
// flags like --hours, --5h, or --weekly.
func (a *app) pickLeaseRequest(req *protocol.LeaseRequest, agentSpecified bool) error {
	if !agentSpecified {
		agents := []string{"claude", "codex", "opencode", "agy"}
		idx, err := a.pick("Agent:", "Pick an agent", []string{
			"claude",
			"codex",
			"opencode",
			"agy (experimental)",
		}, 0)
		if err != nil {
			return err
		}
		req.Agent = agents[idx]
	}

	agent := canonicalAgent(req.Agent)
	if agent == "opencode" && req.Provider == "" {
		prov, err := a.prompt("OpenCode provider (e.g. openrouter/anthropic)", "")
		if err != nil {
			return err
		}
		if strings.EqualFold(prov, "q") || strings.EqualFold(prov, "cancel") {
			return errPickCancelled
		}
		req.Provider = strings.TrimSpace(prov)
	}

	// Duration (hours).
	hourPresets := []float64{1, 2, 4, 8, 0}
	dIdx, err := a.pick("Duration:", "Pick duration", []string{
		"1 hour",
		"2 hours",
		"4 hours",
		"8 hours",
		"Lender default",
		"Custom hours...",
	}, 0)
	if err != nil {
		return err
	}
	if dIdx < len(hourPresets) {
		req.MaxHours = hourPresets[dIdx]
	} else {
		h, err := a.promptFloat("Duration in hours (e.g. 0.5, 3, 24)", 0, 720, false)
		if err != nil {
			return err
		}
		req.MaxHours = h
	}

	// Quota caps tailored to the chosen agent.
	switch agent {
	case "claude", "codex":
		fivePresets := []float64{10, 20, 30, 0}
		fIdx, err := a.pick("5-hour quota cap:", "Pick 5-hour cap", []string{
			"10%",
			"20%",
			"30%",
			"No 5-hour cap",
			"Custom %...",
		}, 0)
		if err != nil {
			return err
		}
		if fIdx < len(fivePresets) {
			req.FiveHourPct = fivePresets[fIdx]
		} else {
			pct, err := a.promptFloat("5-hour quota cap % (1-100)", 0, 100, false)
			if err != nil {
				return err
			}
			req.FiveHourPct = pct
		}

		weekPresets := []float64{0, 5, 10, 20}
		wIdx, err := a.pick("Weekly quota cap:", "Pick weekly cap", []string{
			"No weekly cap",
			"5%",
			"10%",
			"20%",
			"Custom %...",
		}, 0)
		if err != nil {
			return err
		}
		if wIdx < len(weekPresets) {
			req.WeeklyPct = weekPresets[wIdx]
		} else {
			pct, err := a.promptFloat("Weekly quota cap % (1-100)", 0, 100, false)
			if err != nil {
				return err
			}
			req.WeeklyPct = pct
		}

	case "opencode":
		usdPresets := []float64{2, 5, 10, 0}
		uIdx, err := a.pick("Budget cap (USD):", "Pick budget cap", []string{
			"$2",
			"$5",
			"$10",
			"No USD cap",
			"Custom $...",
		}, 0)
		if err != nil {
			return err
		}
		if uIdx < len(usdPresets) {
			req.MaxUSD = usdPresets[uIdx]
		} else {
			usd, err := a.promptFloat("Budget cap in USD (e.g. 3.50)", 0, 10000, false)
			if err != nil {
				return err
			}
			req.MaxUSD = usd
		}

	case "agy":
		turnPresets := []int64{10, 25, 50, 0}
		tIdx, err := a.pick("Turn cap:", "Pick turn cap", []string{
			"10 turns",
			"25 turns",
			"50 turns",
			"No turn cap",
			"Custom turns...",
		}, 0)
		if err != nil {
			return err
		}
		if tIdx < len(turnPresets) {
			req.MaxTurns = turnPresets[tIdx]
		} else {
			turns, err := a.promptInt("Turn cap (e.g. 15)", 1, 10000)
			if err != nil {
				return err
			}
			req.MaxTurns = turns
		}
	}

	return nil
}

func (a *app) promptFloat(question string, minVal, maxVal float64, allowZero bool) (float64, error) {
	for {
		ans, err := a.prompt(question, "")
		if err != nil {
			return 0, err
		}
		lower := strings.ToLower(strings.TrimSpace(ans))
		if lower == "q" || lower == "quit" || lower == "cancel" {
			return 0, errPickCancelled
		}
		cleaned := strings.TrimSpace(strings.TrimPrefix(strings.TrimSuffix(ans, "%"), "$"))
		v, convErr := strconv.ParseFloat(cleaned, 64)
		if convErr == nil && v <= maxVal && (v > minVal || (allowZero && v == 0)) {
			return v, nil
		}
		fmt.Fprintf(a.err, "Enter a number greater than %.0f and at most %.0f (or q to cancel).\n", minVal, maxVal)
	}
}

func (a *app) promptInt(question string, minVal, maxVal int64) (int64, error) {
	for {
		ans, err := a.prompt(question, "")
		if err != nil {
			return 0, err
		}
		lower := strings.ToLower(strings.TrimSpace(ans))
		if lower == "q" || lower == "quit" || lower == "cancel" {
			return 0, errPickCancelled
		}
		v, convErr := strconv.ParseInt(strings.TrimSpace(ans), 10, 64)
		if convErr == nil && v >= minVal && v <= maxVal {
			return v, nil
		}
		fmt.Fprintf(a.err, "Enter a whole number between %d and %d (or q to cancel).\n", minVal, maxVal)
	}
}
