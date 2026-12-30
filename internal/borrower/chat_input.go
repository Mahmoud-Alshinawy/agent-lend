package borrower

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	promptText   = "you › "
	contText     = "   … "
	pasteOn      = "\x1b[?2004h"
	pasteOff     = "\x1b[?2004l"
	pasteStart   = "\x1b[200~"
	pasteEnd     = "\x1b[201~"
	statusWait   = 5 * time.Second
	exitHintText = "(Press Ctrl+C again to exit, or type /exit.)"
)

const helpText = `Local commands (never sent to the lender):
  /exit                    leave; the lease stays and ` + "`agent-lend use`" + ` picks the conversation up again
  /status                  show the lease, time left, usage, mode, and model
  /model [name|default]    show or switch the model for the next turn (e.g. /model opus)
  /mode [ask|allowlist|auto]  show or switch local tool approval mode
  /new                     start a new conversation
  /help                    show this help
Ctrl+C stops a running reply; pressing it twice at an empty prompt exits.
End a line with \ to continue on the next line. Start a message with // to send a literal /.`

// lineEditor is the REPL's input line. It keeps bytes until they form
// complete characters and escape sequences.
type lineEditor struct {
	buf     []rune
	pending []byte // an incomplete UTF-8 character or escape sequence
	paste   bool
}

type keyKind int

const (
	keyNone keyKind = iota
	keyEnter
	keyCtrlC
	keyCtrlD
	keyRedraw
	keyEdit
)

// feed applies input bytes and returns the keys that need the REPL's
// attention, in order. Text and editing keys change buf directly.
func (e *lineEditor) feed(p []byte, onKey func(keyKind) bool) {
	data := append(e.pending, p...)
	e.pending = nil
	for len(data) > 0 {
		b := data[0]
		if b == 0x1b {
			n, complete := escapeLen(data)
			if !complete {
				e.pending = append([]byte(nil), data...)
				return
			}
			switch string(data[:n]) {
			case pasteStart:
				e.paste = true
			case pasteEnd:
				e.paste = false
			}
			data = data[n:]
			continue
		}
		if e.paste {
			r, n := utf8.DecodeRune(data)
			if r == utf8.RuneError && n <= 1 && !utf8.FullRune(data) {
				e.pending = append([]byte(nil), data...)
				return
			}
			data = data[n:]
			switch {
			case r == '\r':
				if len(data) > 0 && data[0] == '\n' {
					data = data[1:]
				}
				e.buf = append(e.buf, '\n')
			case r == '\n' || r == '\t':
				e.buf = append(e.buf, r)
			case r < 0x20 || r == 0x7f || r == utf8.RuneError:
			default:
				e.buf = append(e.buf, r)
			}
			if !onKey(keyEdit) {
				return
			}
			continue
		}
		key := keyNone
		switch b {
		case '\r', '\n':
			key = keyEnter
			data = data[1:]
			if b == '\r' && len(data) > 0 && data[0] == '\n' {
				data = data[1:]
			}
		case 0x03:
			key, data = keyCtrlC, data[1:]
		case 0x04:
			key, data = keyCtrlD, data[1:]
		case 0x0c:
			key, data = keyRedraw, data[1:]
		case 0x7f, 0x08:
			if len(e.buf) > 0 {
				e.buf = e.buf[:len(e.buf)-1]
			}
			key, data = keyEdit, data[1:]
		case 0x15: // Ctrl+U clears the input
			e.buf = e.buf[:0]
			key, data = keyEdit, data[1:]
		case 0x17: // Ctrl+W deletes the last word
			e.deleteWord()
			key, data = keyEdit, data[1:]
		case '\t':
			e.buf = append(e.buf, ' ')
			key, data = keyEdit, data[1:]
		default:
			if b < 0x20 {
				data = data[1:]
				continue
			}
			r, n := utf8.DecodeRune(data)
			if r == utf8.RuneError && n <= 1 && !utf8.FullRune(data) {
				e.pending = append([]byte(nil), data...)
				return
			}
			data = data[n:]
			if r != utf8.RuneError {
				e.buf = append(e.buf, r)
			}
			key = keyEdit
		}
		if !onKey(key) {
			return
		}
	}
}

func (e *lineEditor) deleteWord() {
	i := len(e.buf)
	for i > 0 && (e.buf[i-1] == ' ' || e.buf[i-1] == '\n') {
		i--
	}
	for i > 0 && e.buf[i-1] != ' ' && e.buf[i-1] != '\n' {
		i--
	}
	e.buf = e.buf[:i]
}

// escapeLen returns the length of the escape sequence at the start of p,
// and false when more bytes are needed.
func escapeLen(p []byte) (int, bool) {
	if len(p) < 2 {
		return 0, false
	}
	switch p[1] {
	case '[':
		for i := 2; i < len(p); i++ {
			if p[i] >= 0x40 && p[i] <= 0x7e {
				return i + 1, true
			}
			if i > 64 {
				return i + 1, true
			}
		}
		return 0, false
	case 'O':
		if len(p) < 3 {
			return 0, false
		}
		return 3, true
	}
	return 2, true
}

// runREPL is the interactive chat in raw mode.
func (s *session) runREPL(ctx context.Context) error {
	restore, err := s.t.MakeRaw()
	if err != nil {
		return fmt.Errorf("raw mode: %w", err)
	}
	defer func() { _ = restore() }()
	s.r = newRenderer(s.t, true, true)
	s.r.raw(titlePush + s.title() + pasteOn)
	defer func() { _, _ = io.WriteString(s.t, pasteOff+titlePop) }()

	if s.res.Resumed {
		s.r.dim("Continuing your earlier conversation. /new starts a fresh one.")
	} else if s.ack.ConversationLost != "" {
		s.r.notice(capitalize(s.ack.ConversationLost) + ".")
	}
	s.r.dim("Type /help for local commands.")

	keys := make(chan []byte, 16)
	s.goSafe(func() {
		defer close(keys)
		buf := make([]byte, 4096)
		for {
			n, err := s.t.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				select {
				case keys <- chunk:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	})

	ui := &replUI{s: s}
	ui.show()
	resizes := s.t.Resizes(ctx)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case p := <-s.panic:
			panic(p)
		case <-ctx.Done():
			ui.hide()
			if s.turnID != "" {
				s.ch.interrupt(s.turnID)
			}
			s.res.Disconnected = true
			return ctx.Err()
		case _, ok := <-resizes:
			if !ok {
				resizes = nil
				continue
			}
			if ui.shown {
				ui.redraw()
			}
		case <-tick.C:
			if s.turnID == "" {
				ui.refreshBanner()
			}
		case chunk, ok := <-keys:
			if !ok {
				ui.hide()
				s.res.Disconnected = true
				return nil
			}
			if quit := ui.keys(ctx, chunk); quit {
				ui.hide()
				s.res.Disconnected = true
				return nil
			}
		case env, ok := <-s.ch.events:
			if !ok {
				ui.hide()
				return errors.New("lost the connection to the lender")
			}
			ui.hide()
			done := s.handleREPLEnvelope(env)
			if done {
				return nil
			}
			ui.show()
		}
	}
}

func (s *session) handleREPLEnvelope(env protocol.Envelope) bool {
	if env.Type == protocol.MsgTurnEvent {
		if ev, err := protocol.DecodePayload[protocol.TurnEvent](env); err == nil {
			switch ev.Kind {
			case protocol.TurnPaused:
				e := ev
				s.paused = &e
				s.r.raw(s.title())
				if s.turnID != "" && ev.TurnID == "" {
					s.r.endLine()
				}
				return false
			case protocol.TurnResumed:
				s.paused = nil
				s.r.raw(s.title())
				s.r.good("▶ Resumed")
				return false
			}
		}
	}
	return s.handleChatEnvelope(env)
}

func (s *session) title() string {
	t := sessionTitle(s.opts.PeerName, s.ack.Agent, s.g.ProjectDir())
	if s.paused != nil {
		t = sessionTitleWithTag("[PAUSED]", s.opts.PeerName, s.ack.Agent, s.g.ProjectDir())
	}
	return t
}

// replUI draws the input area: the pause banner (while paused) and the
// prompt with the line being typed. It is hidden while a turn streams.
type replUI struct {
	s         *session
	ed        lineEditor
	shown     bool
	rows      int    // screen rows the drawn area spans
	banner    string // banner text as drawn
	usageLine string // usage bar text as drawn
	hint      string // one-off notice above the prompt (the exit hint)
	ctrlC     bool   // Ctrl+C was pressed once at an empty prompt
	lastCol   int
}

func (u *replUI) cols() int {
	c, _ := u.s.t.Size()
	if c == 0 {
		return 80
	}
	return int(c)
}

// area renders the input area and how many rows it spans.
func (u *replUI) area() (string, int) {
	cols := u.cols()
	var b strings.Builder
	rows := 0
	addLine := func(text string, style string) {
		clean := stripControls(text)
		if style != "" {
			b.WriteString("\x1b[" + style + "m" + clean + "\x1b[0m\r\n")
		} else {
			b.WriteString(clean + "\r\n")
		}
		rows += rowsFor(clean, cols)
	}
	if u.s.paused != nil {
		u.banner = pauseLine(u.s.paused, u.s.opts.Now())
		addLine(u.banner, "33")
	}
	if u.hint != "" {
		addLine(u.hint, "2")
	}
	u.usageLine = formatUsageBar(u.s.ack.Agent, u.s.opts.PeerName, u.s.usage, u.s.opts.Now(), cols)
	if u.usageLine != "" {
		if rest, ok := strings.CutPrefix(u.usageLine, borrowedBadge); ok {
			b.WriteString("\x1b[1;36m" + borrowedBadge + "\x1b[0m\x1b[2m" + rest + "\x1b[0m\r\n")
			rows += rowsFor(u.usageLine, cols)
		} else {
			addLine(u.usageLine, "2")
		}
	}
	lines := strings.Split(string(u.ed.buf), "\n")
	for i, l := range lines {
		prefix := contText
		if i == 0 {
			prefix = promptText
		}
		text := prefix + stripControls(l)
		b.WriteString("\x1b[1m" + prefix + "\x1b[0m" + stripControls(l))
		if i < len(lines)-1 {
			b.WriteString("\r\n")
			rows += rowsFor(text, cols)
		} else if n := utf8.RuneCountInString(text); n > 0 {
			// VT terminals defer wrap at exact column boundary until another glyph arrives.
			rows += (n - 1) / cols
		}
	}
	return b.String(), rows
}

func rowsFor(text string, cols int) int {
	n := utf8.RuneCountInString(text)
	if n == 0 {
		return 1
	}
	return (n + cols - 1) / cols
}

func (u *replUI) show() {
	if u.shown || u.s.turnID != "" {
		return
	}
	u.s.r.endLine()
	text, rows := u.area()
	u.s.r.raw(text)
	u.rows = rows
	u.shown = true
}

// hide erases the input area so other output can take its place.
func (u *replUI) hide() {
	if !u.shown {
		return
	}
	seq := "\r"
	if u.rows > 0 {
		seq += fmt.Sprintf("\x1b[%dA", u.rows)
	}
	u.s.r.raw(seq + "\x1b[J")
	u.shown = false
	u.s.r.bol = true
}

func (u *replUI) redraw() {
	u.hide()
	u.show()
}

func (u *replUI) refreshBanner() {
	if !u.shown {
		return
	}
	now := u.s.opts.Now()
	changed := false
	if u.s.paused != nil && pauseLine(u.s.paused, now) != u.banner {
		changed = true
	}
	if formatUsageBar(u.s.ack.Agent, u.s.opts.PeerName, u.s.usage, now, u.cols()) != u.usageLine {
		changed = true
	}
	if changed {
		u.redraw()
	}
}

// keys handles typed input; it reports whether the borrower is leaving.
func (u *replUI) keys(ctx context.Context, chunk []byte) bool {
	s := u.s
	if s.turnID != "" {
		// Only Ctrl+C means anything while a reply streams.
		for _, b := range chunk {
			if b == 0x03 {
				s.ch.interrupt(s.turnID)
				s.r.dim("^C")
				break
			}
		}
		return false
	}
	quit := false
	u.ed.feed(chunk, func(k keyKind) bool {
		if k != keyCtrlC && k != keyNone && u.ctrlC {
			u.ctrlC = false
			u.hint = ""
			u.redraw()
		}
		switch k {
		case keyEdit:
			u.redraw()
		case keyRedraw:
			u.s.r.raw("\x1b[H\x1b[2J")
			u.shown = false
			u.show()
		case keyCtrlD:
			if len(u.ed.buf) == 0 {
				quit = true
				return false
			}
		case keyCtrlC:
			if len(u.ed.buf) > 0 {
				u.ed.buf = u.ed.buf[:0]
				u.redraw()
				return true
			}
			if u.ctrlC {
				quit = true
				return false
			}
			u.ctrlC = true
			u.hint = exitHintText
			u.redraw()
		case keyEnter:
			text := string(u.ed.buf)
			if strings.HasSuffix(text, "\\") {
				u.ed.buf = append(u.ed.buf[:len(u.ed.buf)-1], '\n')
				u.redraw()
				return true
			}
			u.ed.buf = u.ed.buf[:0]
			u.hide()
			u.echo(text)
			if s.submit(ctx, text) {
				quit = true
				return false
			}
			if s.turnID != "" {
				// The rest of this input arrived while the turn started.
				return false
			}
			u.show()
		}
		return true
	})
	return quit
}

// echo leaves the submitted text on screen above the reply.
func (u *replUI) echo(text string) {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		prefix := contText
		if i == 0 {
			prefix = promptText
		}
		u.s.r.raw("\x1b[1m" + prefix + "\x1b[0m" + stripControls(l) + "\r\n")
	}
	u.s.r.bol = true
}

// submit handles one entered message: a local command or a turn. It
// reports whether the borrower is leaving.
func (s *session) submit(ctx context.Context, text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") {
		fields := strings.Fields(trimmed)
		cmd := fields[0]
		arg := ""
		if len(fields) > 1 {
			arg = strings.TrimSpace(strings.TrimPrefix(trimmed, cmd))
		}
		switch cmd {
		case "/exit", "/quit":
			return true
		case "/status":
			s.showStatus(ctx)
			return false
		case "/mode":
			s.handleModeCommand(arg)
			return false
		case "/model":
			s.handleModelCommand(arg)
			return false
		case "/help":
			for _, l := range strings.Split(helpText, "\n") {
				s.r.line(l)
			}
			return false
		}
		if s.paused != nil {
			s.r.notice(pauseLine(s.paused, s.opts.Now()))
			return false
		}
		switch cmd {
		case "/new":
			s.ch.startNewConversation()
			s.r.dim("Your next message starts a new conversation.")
		default:
			s.r.errorLine(fmt.Sprintf("Unknown command %s. Commands run here, not on the lender; type /help. To send a message that starts with /, type //.", cmd))
		}
		return false
	}
	if strings.HasPrefix(trimmed, "//") {
		i := strings.Index(text, "//")
		text = text[:i] + text[i+1:]
	}
	if s.paused != nil {
		s.r.notice(pauseLine(s.paused, s.opts.Now()))
		return false
	}
	if len(text) > protocol.MaxPromptBytes {
		s.r.errorLine(fmt.Sprintf("Message is too long (%d KB); the limit is %d KB. Nothing was sent.", len(text)/1024, protocol.MaxPromptBytes/1024))
		return false
	}
	id, err := s.ch.startTurn(text)
	if err != nil {
		s.r.errorLine("Could not send the message: " + err.Error())
		return false
	}
	s.turnID = id
	s.turnFailed = false
	return false
}

func (s *session) handleModeCommand(arg string) {
	if arg == "" {
		s.r.line(fmt.Sprintf("Tool approval mode: %s (options: ask, allowlist, auto)", s.g.Mode()))
		return
	}
	m, err := gate.ParseMode(arg)
	if err != nil {
		s.r.errorLine(err.Error())
		return
	}
	if err := s.g.SetMode(m); err != nil {
		s.r.errorLine(err.Error())
		return
	}
	s.r.good(fmt.Sprintf("Tool approval mode switched to %s.", m))
}

func (s *session) handleModelCommand(arg string) {
	if arg == "" {
		cur := s.ch.currentModel()
		if cur == "" {
			cur = "lender default"
		}
		s.r.line("Current model: " + cur)
		if len(s.ack.AllowedModels) > 0 {
			s.r.dim("Allowed by lender: " + strings.Join(s.ack.AllowedModels, ", "))
		} else {
			s.r.dim("Switch with e.g. /model sonnet, /model opus, /model haiku, or /model default")
		}
		return
	}
	if strings.EqualFold(arg, "default") {
		s.ch.setModel("default")
		s.r.good("Model reset to lender default for the next turn.")
		return
	}
	if strings.HasPrefix(arg, "-") || strings.ContainsAny(arg, " \t\r\n") {
		s.r.errorLine("Invalid model name: must be a single token without spaces or a leading '-'.")
		return
	}
	if len(s.ack.AllowedModels) > 0 {
		allowed := false
		for _, m := range s.ack.AllowedModels {
			if strings.EqualFold(strings.TrimSpace(m), arg) {
				allowed = true
				break
			}
		}
		if !allowed {
			s.r.errorLine(fmt.Sprintf("Model %q is not in the lender's allowed list (%s).", arg, strings.Join(s.ack.AllowedModels, ", ")))
			return
		}
	}
	s.ch.setModel(arg)
	s.r.good(fmt.Sprintf("Model switched to %s for the next turn.", arg))
}

func (s *session) showStatus(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, statusWait)
	defer cancel()
	st, err := s.ch.c.LeaseStatus(ctx, s.opts.LeaseID)
	if err != nil {
		s.r.errorLine("Could not get the lease status: " + err.Error())
		return
	}
	now := s.opts.Now()
	s.r.line(fmt.Sprintf("Lease %s from %s: %s", st.LeaseID, s.opts.PeerName, st.State))
	if st.ExpiresAt != nil {
		s.r.line(fmt.Sprintf("  Time left: %s (until %s)", strings.TrimPrefix(countdown(st.ExpiresAt.Sub(now)), "in "), st.ExpiresAt.Local().Format("Mon 15:04")))
	}
	if st.Balance.Version != 0 {
		s.r.line(USDStatus(st.Provider, st.Balance) + " · " + st.Balance.Source())
		return
	}
	s.r.line(fmt.Sprintf("  Lender 5-hour usage: %.0f%% (the lender keeps %d%% in reserve)", st.FiveHourUtilization, st.ReservePct))
	if st.FiveHourCapPct > 0 {
		s.r.line(fmt.Sprintf("  5-hour quota used by this lease: %.1f%% / %.0f%%", st.UsedFiveHourPct, st.FiveHourCapPct))
	} else if st.UsedFiveHourPct > 0 {
		s.r.line(fmt.Sprintf("  5-hour quota used by this lease: %.1f%%", st.UsedFiveHourPct))
	}
	if st.WeeklyCapPct > 0 {
		s.r.line(fmt.Sprintf("  Weekly quota used by this lease: %.1f%% / %.0f%%", st.UsedWeeklyPct, st.WeeklyCapPct))
	} else {
		s.r.line(fmt.Sprintf("  Weekly quota used by this lease: %.1f%%", st.UsedWeeklyPct))
	}
	if st.MaxUSD > 0 {
		s.r.line(fmt.Sprintf("  Cost used by this lease: $%.2f / $%.2f", st.UsedUSD, st.MaxUSD))
	} else if st.UsedUSD > 0 {
		s.r.line(fmt.Sprintf("  Cost used by this lease: $%.2f", st.UsedUSD))
	}
	if st.MaxTokens > 0 {
		s.r.line(fmt.Sprintf("  Tokens used: %s / %s", formatCompactTokens(st.UsedTokens), formatCompactTokens(st.MaxTokens)))
	} else if st.UsedTokens > 0 {
		s.r.line(fmt.Sprintf("  Tokens used: %s", formatCompactTokens(st.UsedTokens)))
	}
	if st.MaxTurns > 0 {
		s.r.line(fmt.Sprintf("  Turns used: %d / %d", st.UsedTurns, st.MaxTurns))
	} else if st.UsedTurns > 0 {
		s.r.line(fmt.Sprintf("  Turns used: %d", st.UsedTurns))
	}
	curModel := s.ch.currentModel()
	if curModel == "" {
		curModel = "lender default"
	}
	s.r.line(fmt.Sprintf("  Model: %s  |  Tool mode: %s", curModel, s.g.Mode()))
	if s.paused != nil {
		s.r.notice("  " + pauseLine(s.paused, now))
	}
	s.r.line(fmt.Sprintf("  Sessions open on this lease: %d", st.ActiveSessions))
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	r, n := utf8.DecodeRuneInString(s)
	return strings.ToUpper(string(r)) + s[n:]
}
