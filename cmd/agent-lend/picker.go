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

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

var errPickCancelled = errors.New("cancelled")

// pick shows a menu and asks the user to choose one entry. On an interactive
// TTY it uses arrow-key navigation (↑/↓, j/k, 1-9, Enter, Esc/q); otherwise it
// falls back to a numbered line prompt. A piped stdin is never read: the menu
// opens on the controlling terminal instead, or fails if there is none.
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
	if a.stdinIsData() {
		t, err := a.controllingTerminal()
		if err != nil {
			return -1, err
		}
		return a.pickRawSome(t, header, options, disabled, defaultIdx)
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

func (a *app) pickRaw(t borrower.Terminal, header string, options []string, defaultIdx int) (int, error) {
	return a.pickRawSome(t, header, options, nil, defaultIdx)
}

func (a *app) pickRawSome(t borrower.Terminal, header string, options []string, disabled []bool, defaultIdx int) (int, error) {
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

	hint := "↑/↓ or 1-9 move, Enter select, q cancel"
	if len(clean) > 9 {
		hint = "↑/↓/PgUp/PgDn move, Enter select, q cancel"
	}
	title := strings.TrimSuffix(sanitizeMenuText(header), ":")
	if title == "" {
		title = "Select"
	}

	cols, rows := t.Size()
	maxWidth := int(cols)
	if maxWidth <= 0 {
		maxWidth = 80
	}
	maxRows := int(rows)
	if maxRows <= 0 {
		maxRows = 24
	}
	// Reserve 1 line for header; when scrolling is needed, reserve up to 2 lines
	// for scroll indicators (above/below).
	pageSize := len(display)
	if len(display) > maxRows-2 {
		pageSize = max(1, maxRows-4)
	}
	offset := 0
	ensureVisible := func() {
		if cursor < offset {
			offset = cursor
		}
		if cursor >= offset+pageSize {
			offset = cursor - pageSize + 1
		}
		maxOffset := max(0, len(display)-pageSize)
		if offset > maxOffset {
			offset = maxOffset
		}
		if offset < 0 {
			offset = 0
		}
	}
	ensureVisible()

	rowsDrawn := 0
	render := func() {
		ensureVisible()
		var b strings.Builder
		if rowsDrawn > 0 {
			fmt.Fprintf(&b, "\r\x1b[%dA\x1b[J", rowsDrawn)
		}
		headerLine := truncateMenuRunes(fmt.Sprintf("%s (%s)", title, hint), max(1, maxWidth-1))
		fmt.Fprintf(&b, "\x1b[1m%s\x1b[0m\r\n", headerLine)
		lines := 1
		if offset > 0 {
			fmt.Fprintf(&b, "    \x1b[2m▲ %d above\x1b[0m\r\n", offset)
			lines++
		}
		end := min(len(display), offset+pageSize)
		for i := offset; i < end; i++ {
			opt := display[i]
			prefix := fmt.Sprintf("%d) ", i+1)
			if destructive && i == len(clean) {
				prefix = "q) "
			}
			label := truncateMenuRunes(opt, max(1, maxWidth-len(prefix)-6))
			if isDisabled(disabled, i) {
				fmt.Fprintf(&b, "    \x1b[2m%s%s\x1b[0m\r\n", prefix, label)
				lines++
				continue
			}
			if i == cursor {
				fmt.Fprintf(&b, "  \x1b[1;36m› %s%s\x1b[0m\r\n", prefix, label)
			} else {
				fmt.Fprintf(&b, "    \x1b[2m%s\x1b[0m%s\r\n", prefix, label)
			}
			lines++
		}
		if below := len(display) - end; below > 0 {
			fmt.Fprintf(&b, "    \x1b[2m▼ %d below\x1b[0m\r\n", below)
			lines++
		}
		_, _ = io.WriteString(t, b.String())
		rowsDrawn = lines
	}
	clearMenu := func(chosen string) {
		if rowsDrawn > 0 {
			_, _ = fmt.Fprintf(t, "\r\x1b[%dA\x1b[J", rowsDrawn)
		}
		if chosen != "" {
			_, _ = fmt.Fprintf(t, "\x1b[2m%s ›\x1b[0m %s\r\n", title, chosen)
		}
	}

	movePage := func(delta int) {
		target := max(0, min(len(display)-1, cursor+delta))
		if !isDisabled(disabled, target) {
			cursor = target
			return
		}
		step := 1
		if delta < 0 {
			step = -1
		}
		for i := target; i >= 0 && i < len(display); i += step {
			if !isDisabled(disabled, i) {
				cursor = i
				return
			}
		}
		for i := target - step; i >= 0 && i < len(display); i -= step {
			if !isDisabled(disabled, i) {
				cursor = i
				return
			}
		}
	}

	read, err := newMenuReader(t)
	if err != nil {
		return -1, err
	}
	render()
	for {
		key, err := read(ctx)
		if err != nil {
			clearMenu("")
			if errors.Is(err, io.EOF) || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
				return -1, errPickCancelled
			}
			return -1, err
		}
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
		case "pgup":
			movePage(-pageSize)
			render()
		case "pgdn":
			movePage(pageSize)
			render()
		default:
			if len(clean) <= 9 && len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
				idx := int(key[0] - '1')
				if idx < len(clean) && !isDisabled(disabled, idx) {
					cursor = idx
					render()
				}
			}
		}
	}
}

func truncateMenuRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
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
func sanitizeMenuText(s string) string { return borrower.PlainText(s) }

func formatBorrowedOption(l borrower.BorrowedLease, tag bool) string {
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
	if l.Balance.Version != 0 {
		details = append(details, borrower.USDStatus(l.Provider, l.Balance))
	} else if l.IsProxy() && l.Provider == openCodeGo {
		details = append(details, "OpenCode Go subscription")
	}
	if until := strings.TrimSpace(untilText(l.ExpiresAt)); until != "" {
		details = append(details, until)
	}
	if len(details) > 0 {
		return fmt.Sprintf("%s%s @ %s (%s)", prefix, agent, peer, strings.Join(details, ", "))
	}
	return fmt.Sprintf("%s%s @ %s", prefix, agent, peer)
}

func formatLentOption(l daemon.LeaseSummary, tag bool) string {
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
	if l.Proxy {
		status := borrower.ProxyStatus{TokenUsage: l.TokenUsage, MaxTokens: l.MaxTokens, CapPct: l.FiveHourCapPct, WeeklyCapPct: l.WeeklyCapPct}
		if status.GenerationBlocked() && (l.State == string(protocol.LeaseActive) || l.State == string(protocol.LeasePaused)) {
			details = append(details, "generation blocked")
		}
		if l.TokenUsage.Incomplete > 0 {
			// An unchanged estimate can hide account movement we could not attribute.
			l.FiveHourKnown = l.FiveHourKnown && l.UsedFiveHourPct > 0
			l.WeeklyKnown = l.WeeklyKnown && l.UsedWeeklyPct > 0
		}
	}
	if progress := borrower.TokenProgress(l.TokenUsage, l.MaxTokens); l.Proxy && progress != "" {
		details = append(details, progress)
	}
	if l.Proxy && (l.UsedFiveHourPct > 0 || l.UsedWeeklyPct > 0) {
		details = append(details, "estimated usage")
	}
	if l.FiveHourCapPct > 0 || l.UsedFiveHourPct > 0 || l.FiveHourKnown || (l.Proxy && agent == "claude") {
		details = append(details, borrower.LeaseWindowText("5h", l.UsedFiveHourPct, l.FiveHourCapPct, !l.Proxy || l.FiveHourKnown || l.UsedFiveHourPct > 0, l.TokenUsage.Requests > 0))
	}
	if l.WeeklyCapPct > 0 || l.UsedWeeklyPct > 0 || l.WeeklyKnown {
		details = append(details, borrower.LeaseWindowText("wk", l.UsedWeeklyPct, l.WeeklyCapPct, !l.Proxy || l.WeeklyKnown || l.UsedWeeklyPct > 0, l.TokenUsage.Requests > 0))
	}
	if l.Balance.Version != 0 {
		details = append(details, borrower.USDStatus(l.Provider, l.Balance), l.Balance.Source())
	} else if l.MaxUSD > 0 {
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
	if name != "" || !interactive {
		return borrower.FindLender(peersPath, name, fallback)
	}
	lenders, err := borrower.ListLenders(peersPath)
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
		preferred := 0
		for i, p := range lenders {
			opts[i] = formatLenderOption(p)
			if fallback != "" && (p.ID == fallback || strings.EqualFold(p.Name, fallback)) {
				preferred = i
				opts[i] += " (default)"
			}
		}
		idx, err := a.pick("Paired lenders:", "Pick a lender", opts, preferred)
		if err != nil {
			return config.Peer{}, err
		}
		return lenders[idx], nil
	}
}

func hasAnyLeaseLimitFlag(explicit map[string]bool) bool {
	for _, f := range []string{"hours", "5h", "weekly", "usd", "tokens"} {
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

	if protocol.UsesUSD(agent, req.Mode) {
		if agent == "opencode" && isOpenCodeZen(req.Provider) {
			fmt.Fprintln(a.err, "OpenCode Console (Zen) requires at least $0.22 available per generation request.")
		}
		return a.pickUSD(req)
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

	ag, _ := lendable.find(agent)
	if agent == "codex" && !ag.CodexFiveHour {
		fmt.Fprintln(a.err, "No confirmed Codex 5-hour reading. Choose a weekly cap for this lease.")
		return a.pickWeeklyCap(req, true)
	}
	if err := a.pickFiveHourCap(req); err != nil {
		return err
	}
	return a.pickWeeklyCap(req, false)
}

func (a *app) pickFiveHourCap(req *protocol.LeaseRequest) error {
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

	return nil
}

func (a *app) pickWeeklyCap(req *protocol.LeaseRequest, required bool) error {
	weekPresets := []float64{0, 5, 10, 20}
	options := []string{"No weekly cap", "5%", "10%", "20%", "Custom %..."}
	if required {
		weekPresets, options = weekPresets[1:], options[1:]
	}
	wIdx, err := a.pick("Weekly quota cap:", "Pick weekly cap", options, 0)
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

// chooseSession returns nil to start a new session. Even one lease needs a
// choice if it would otherwise hide another paired lender.
func (a *app) chooseSession(path, peer string, leases []borrower.BorrowedLease, interactive bool) (*borrower.BorrowedLease, error) {
	if len(leases) == 0 {
		return nil, nil
	}
	if !interactive {
		return &leases[0], nil
	}
	if len(leases) == 1 {
		if peer != "" {
			return &leases[0], nil
		}
		lenders, err := borrower.ListLenders(path)
		if err != nil {
			return nil, err
		}
		if len(lenders) < 2 {
			return &leases[0], nil
		}
	}
	opts := make([]string, 0, len(leases)+1)
	for _, l := range leases {
		opts = append(opts, formatBorrowedOption(l, false))
	}
	opts = append(opts, "Start a new session...")
	idx, err := a.pick("Active sessions:", "Pick a session", opts, 0)
	if err != nil || idx == len(leases) {
		return nil, err
	}
	return &leases[idx], nil
}
