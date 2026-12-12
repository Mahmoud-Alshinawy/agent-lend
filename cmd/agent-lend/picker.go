package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/client"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/service"
)

var errPickCancelled = errors.New("cancelled")

// pick shows a menu and asks the user to choose one entry. On an interactive
// TTY it uses arrow-key navigation (↑/↓, j/k, 1-9, Enter, Esc/q); otherwise it
// falls back to a numbered line prompt on stdin.
// When defaultIdx >= 0, pressing Enter in line mode selects that 0-based index.
// When defaultIdx < 0 (destructive actions), pressing Enter in line mode or
// typing q cancels and returns errPickCancelled.
func (a *app) pick(header, promptText string, options []string, defaultIdx int) (int, error) {
	return a.pickSome(header, promptText, options, nil, defaultIdx)
}

// pickSome is pick with some entries shown but not selectable: disabled[i]
// marks options[i]. Disabled entries are dimmed, the cursor skips them and
// choosing one by number is refused.
func (a *app) pickSome(header, promptText string, options []string, disabled []bool, defaultIdx int) (int, error) {
	if len(options) == 0 {
		return -1, errors.New("nothing to choose from")
	}
	if disabled != nil && len(disabled) != len(options) {
		return -1, errors.New("picker: disabled must match options")
	}
	if disabled != nil && !slices.Contains(disabled, false) {
		return -1, errors.New("nothing to choose from")
	}
	if a.canUseRawPicker() {
		return a.pickRawSome(a.terminal(), header, options, disabled, defaultIdx)
	}
	return a.pickLineSome(header, promptText, options, disabled, defaultIdx)
}

func isDisabled(disabled []bool, i int) bool {
	return i >= 0 && i < len(disabled) && disabled[i]
}

func (a *app) canUseRawPicker() bool {
	if a.in != os.Stdin || a.terminal == nil {
		return false
	}
	t := a.terminal()
	return t != nil && t.IsTerminal()
}

func (a *app) pickRaw(t client.Terminal, header string, options []string, defaultIdx int) (int, error) {
	return a.pickRawSome(t, header, options, nil, defaultIdx)
}

func (a *app) pickRawSome(t client.Terminal, header string, options []string, disabled []bool, defaultIdx int) (int, error) {
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	restore, err := t.MakeRaw()
	if err != nil {
		return a.pickLineSome(header, "Pick an option", options, disabled, defaultIdx)
	}
	defer func() { _ = restore() }()

	destructive := defaultIdx < 0
	clean := make([]string, len(options))
	for i, opt := range options {
		clean[i] = sanitizeMenuText(opt)
	}
	display := append([]string(nil), clean...)
	cursor := 0
	if destructive {
		display = append(display, "Cancel")
		cursor = len(display) - 1
	} else if defaultIdx >= 0 && defaultIdx < len(clean) {
		cursor = defaultIdx
	}
	// move steps the cursor by dir, skipping disabled entries.
	move := func(dir int) {
		for range display {
			cursor = (cursor + dir + len(display)) % len(display)
			if !isDisabled(disabled, cursor) {
				return
			}
		}
	}
	if isDisabled(disabled, cursor) {
		move(1)
	}

	hint := "↑/↓ move, Enter select, q cancel"
	title := strings.TrimSuffix(sanitizeMenuText(header), ":")
	if title == "" {
		title = "Select"
	}

	cols, _ := t.Size()
	maxWidth := int(cols)
	if maxWidth <= 0 {
		maxWidth = 80
	}

	rowsDrawn := 0
	render := func() {
		var b strings.Builder
		if rowsDrawn > 0 {
			fmt.Fprintf(&b, "\r\x1b[%dA\x1b[J", rowsDrawn)
		}
		headerLine := truncateMenuRunes(fmt.Sprintf("%s (%s)", title, hint), maxWidth-1)
		fmt.Fprintf(&b, "\x1b[1m%s\x1b[0m\r\n", headerLine)
		for i, opt := range display {
			prefix := fmt.Sprintf("%d) ", i+1)
			if destructive && i == len(clean) {
				prefix = "q) "
			}
			label := truncateMenuRunes(opt, maxWidth-len(prefix)-6)
			if isDisabled(disabled, i) {
				fmt.Fprintf(&b, "    \x1b[2m%s%s\x1b[0m\r\n", prefix, label)
				continue
			}
			if i == cursor {
				fmt.Fprintf(&b, "  \x1b[1;36m› %s%s\x1b[0m\r\n", prefix, label)
			} else {
				fmt.Fprintf(&b, "    \x1b[2m%s\x1b[0m%s\r\n", prefix, label)
			}
		}
		_, _ = io.WriteString(t, b.String())
		rowsDrawn = len(display) + 1
	}
	clearMenu := func(chosen string) {
		if rowsDrawn > 0 {
			_, _ = fmt.Fprintf(t, "\r\x1b[%dA\x1b[J", rowsDrawn)
		}
		if chosen != "" {
			_, _ = fmt.Fprintf(t, "\x1b[2m%s ›\x1b[0m %s\r\n", title, chosen)
		}
	}

	readDone := make(chan struct{})
	defer close(readDone)
	keys := make(chan []byte, 4)
	go func() {
		buf := make([]byte, 16)
		for {
			n, rerr := t.Read(buf)
			if n > 0 {
				cp := append([]byte(nil), buf[:n]...)
				select {
				case keys <- cp:
				case <-readDone:
					return
				case <-ctx.Done():
					return
				}
			}
			if rerr != nil {
				close(keys)
				return
			}
		}
	}()

	render()
	for {
		select {
		case <-ctx.Done():
			clearMenu("")
			return -1, ctx.Err()
		case data, ok := <-keys:
			if !ok {
				clearMenu("")
				return -1, errPickCancelled
			}
			for len(data) > 0 {
				var key string
				key, data = consumeKey(data)
				switch key {
				case "\r", "\n":
					if destructive && cursor == len(clean) {
						clearMenu("")
						return -1, errPickCancelled
					}
					clearMenu(clean[cursor])
					return cursor, nil
				case "\x03", "\x04", "q", "Q", "esc":
					clearMenu("")
					return -1, errPickCancelled
				case "up", "k", "K":
					move(-1)
					render()
				case "down", "j", "J":
					move(1)
					render()
				default:
					if len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
						idx := int(key[0] - '1')
						if idx < len(clean) && !isDisabled(disabled, idx) {
							if destructive {
								cursor = idx
								render()
							} else {
								clearMenu(clean[idx])
								return idx, nil
							}
						}
					}
				}
			}
		}
	}
}

// consumeKey parses one keystroke or escape sequence from raw terminal input.
func consumeKey(data []byte) (string, []byte) {
	if len(data) == 0 {
		return "", nil
	}
	if data[0] != 0x1b {
		return string(data[:1]), data[1:]
	}
	if len(data) == 1 {
		return "esc", nil
	}
	switch data[1] {
	case '[':
		end := 2
		for end < len(data) && (data[end] < 0x40 || data[end] > 0x7e) {
			end++
		}
		if end >= len(data) {
			return "", nil
		}
		final := data[end]
		rest := data[end+1:]
		if end == 2 {
			switch final {
			case 'A':
				return "up", rest
			case 'B':
				return "down", rest
			}
		}
		return "", rest
	case 'O':
		if len(data) < 3 {
			return "", nil
		}
		switch data[2] {
		case 'A':
			return "up", data[3:]
		case 'B':
			return "down", data[3:]
		}
		return "", data[3:]
	default:
		return "", data[2:]
	}
}

func truncateMenuRunes(s string, maxRunes int) string {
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

func (a *app) pickLine(header, promptText string, options []string, defaultIdx int) (int, error) {
	return a.pickLineSome(header, promptText, options, nil, defaultIdx)
}

func (a *app) pickLineSome(header, promptText string, options []string, disabled []bool, defaultIdx int) (int, error) {
	if header != "" {
		fmt.Fprintln(a.err, header)
	}
	for i, opt := range options {
		if isDisabled(disabled, i) {
			fmt.Fprintf(a.err, "  -) %s\n", sanitizeMenuText(opt))
			continue
		}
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
		if convErr == nil && isDisabled(disabled, n-1) {
			fmt.Fprintln(a.err, "That option isn't available; pick another.")
			continue
		}
		if convErr == nil && n >= 1 && n <= len(options) {
			return n - 1, nil
		}
		fmt.Fprintf(a.err, "Enter a number between 1 and %d (or q to cancel).\n", len(options))
	}
}

// sanitizeMenuText strips terminal escapes and control characters from
// untrusted text before it is shown in a menu.
func sanitizeMenuText(s string) string { return client.PlainText(s) }

func formatBorrowedOption(l client.BorrowedLease, tag bool) string {
	agent := sanitizeMenuText(l.EffectiveAgent())
	peer := l.PeerName
	if peer == "" {
		peer = l.PeerID
	}
	peer = sanitizeMenuText(peer)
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
	agent := sanitizeMenuText(l.Agent)
	if agent == "" {
		agent = "claude"
	}
	peer := sanitizeMenuText(l.Peer)
	prefix := ""
	if tag {
		prefix = "[lent]     "
	}
	var details []string
	state := sanitizeMenuText(l.State)
	if l.PauseCause != "" {
		state += " - " + sanitizeMenuText(l.PauseCause)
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
		return fmt.Sprintf("%s%s -> %s (%s)", prefix, agent, peer, strings.Join(details, ", "))
	}
	return fmt.Sprintf("%s%s -> %s", prefix, agent, peer)
}

func formatLenderOption(p config.Peer) string {
	name := sanitizeMenuText(p.Name)
	addr := p.Endpoints.Tailscale
	if addr == "" {
		addr = p.Endpoints.LAN
	}
	addr = sanitizeMenuText(addr)
	if addr != "" {
		return fmt.Sprintf("%s (%s)", name, addr)
	}
	return name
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
	return a.pickLeaseRequestFrom(req, agentSpecified, nil)
}

// pickLeaseRequestFrom is pickLeaseRequest offering only what the lender can
// lend. A nil lendable (a lender too old to say) offers every agent.
func (a *app) pickLeaseRequestFrom(req *protocol.LeaseRequest, agentSpecified bool, lendable lendableAgents) error {
	if !agentSpecified {
		if err := a.pickAgent(req, lendable); err != nil {
			return err
		}
	}

	agent := canonicalAgent(req.Agent)
	if agent == "opencode" && req.Provider == "" {
		if err := a.pickOpenCodeProvider(req, lendable); err != nil {
			return err
		}
	}

	if agent == "agy" && req.RequestedModel == "" {
		if err := a.pickAgyModel(req, lendable); err != nil {
			return err
		}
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

	// Quota caps tailored to the chosen agent: a % of the agent's own
	// windows where it reports them, otherwise a budget, token or turn cap.
	if agentHasPercentWindows(agent) {
		return a.pickPercentCaps(req)
	}
	return a.pickBudgetCap(req)
}

// agentHasPercentWindows reports whether the agent's quota comes in 5h and
// weekly windows (claude, codex, agy) rather than as cost or tokens.
func agentHasPercentWindows(agent string) bool {
	if agent == "claude" {
		return true
	}
	ad, ok := adapters.DefaultRegistry().Lookup(agent)
	return ok && ad.Limits().HasPercentWindows()
}

func (a *app) pickPercentCaps(req *protocol.LeaseRequest) error {
	fivePresets := []float64{10, 20, 30, 0}
	fIdx, err := a.pick("Usage cap (% of 5h window):", "Pick 5-hour cap", []string{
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
	return nil
}

func (a *app) pickBudgetCap(req *protocol.LeaseRequest) error {
	kind := 1 // proxy leases count tokens only
	if req.Mode != protocol.ModeProxy {
		var err error
		kind, err = a.pick("Cap type:", "Pick cap type", []string{
			"Budget (USD)",
			"Tokens",
			"Turns",
		}, 0)
		if err != nil {
			return err
		}
	}
	switch kind {
	case 0:
		usdPresets := []float64{2, 5, 10}
		uIdx, err := a.pick("Budget cap (USD):", "Pick budget cap", []string{
			"$2",
			"$5",
			"$10",
			"Custom $...",
		}, 0)
		if err != nil {
			return err
		}
		if uIdx < len(usdPresets) {
			req.MaxUSD = usdPresets[uIdx]
			return nil
		}
		usd, err := a.promptFloat("Budget cap in USD (e.g. 3.50)", 0, 10000, false)
		if err != nil {
			return err
		}
		req.MaxUSD = usd
	case 1:
		tokPresets := []int64{100_000, 500_000, 1_000_000}
		tIdx, err := a.pick("Token cap:", "Pick token cap", []string{
			"100k tokens",
			"500k tokens",
			"1M tokens",
			"Custom tokens...",
		}, 0)
		if err != nil {
			return err
		}
		if tIdx < len(tokPresets) {
			req.MaxTokens = tokPresets[tIdx]
			return nil
		}
		n, err := a.promptInt("Token cap (e.g. 250000)", 1, 1_000_000_000)
		if err != nil {
			return err
		}
		req.MaxTokens = n
	default:
		turnPresets := []int64{10, 25, 50}
		tIdx, err := a.pick("Turn cap:", "Pick turn cap", []string{
			"10 turns",
			"25 turns",
			"50 turns",
			"Custom turns...",
		}, 0)
		if err != nil {
			return err
		}
		if tIdx < len(turnPresets) {
			req.MaxTurns = turnPresets[tIdx]
			return nil
		}
		turns, err := a.promptInt("Turn cap (e.g. 15)", 1, 10000)
		if err != nil {
			return err
		}
		req.MaxTurns = turns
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
