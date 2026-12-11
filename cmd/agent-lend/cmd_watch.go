package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/service"
)

func cmdWatch(ctx context.Context, a *app, args []string) error {
	fs := a.flags("watch", "")
	once := fs.Bool("once", false, "print one dashboard snapshot and exit")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}

	fetch := func() (*service.DaemonStatus, error) {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp, err := service.Call(pctx, paths, service.ControlRequest{Op: service.OpStatus})
		if err != nil {
			return nil, err
		}
		return resp.Status, nil
	}

	st, err := fetch()
	if err != nil {
		return err
	}
	if *once || !a.canUseRawPicker() {
		fmt.Fprint(a.out, renderWatchScreen(st, 0, "", "", false, time.Now()))
		return nil
	}

	t := a.terminal()
	restore, err := t.MakeRaw()
	if err != nil {
		fmt.Fprint(a.out, renderWatchScreen(st, 0, "", "", false, time.Now()))
		return nil
	}
	// Enter alternate screen and hide cursor; restore cleanly on exit.
	_, _ = fmt.Fprint(a.out, "\x1b[?1049h\x1b[?25l")
	defer func() {
		_, _ = fmt.Fprint(a.out, "\x1b[?25h\x1b[?1049l")
		_ = restore()
	}()

	keys := make(chan []byte, 16)
	go func() {
		buf := make([]byte, 16)
		for {
			n, rerr := t.Read(buf)
			if n > 0 {
				cp := append([]byte(nil), buf[:n]...)
				select {
				case keys <- cp:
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

	cursor := 0
	notice := ""
	confirmRevokeID := ""
	confirmLabel := ""

	redraw := func() {
		active := activeWatchLeases(st)
		if len(active) == 0 {
			cursor = 0
		} else if cursor >= len(active) {
			cursor = len(active) - 1
		}
		frame := "\x1b[H\x1b[2J" + strings.ReplaceAll(renderWatchScreen(st, cursor, notice, confirmLabel, true, time.Now()), "\n", "\r\n")
		_, _ = fmt.Fprint(a.out, frame)
	}

	redraw()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if next, ferr := fetch(); ferr == nil {
				st = next
			} else {
				notice = "Daemon unreachable: " + ferr.Error()
			}
			redraw()
		case data, ok := <-keys:
			if !ok {
				return nil
			}
			if confirmRevokeID != "" {
				if data[0] == 'y' || data[0] == 'Y' {
					rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
					resp, rerr := service.Call(rctx, paths, service.ControlRequest{
						Op:      service.OpRevoke,
						LeaseID: confirmRevokeID,
						Reason:  "revoked from lender dashboard",
					})
					cancel()
					if rerr != nil {
						notice = "Revoke failed: " + rerr.Error()
					} else {
						notice = fmt.Sprintf("Revoked lease for %s.", resp.Lease.Peer)
					}
					if next, ferr := fetch(); ferr == nil {
						st = next
					}
				} else {
					notice = "Revoke cancelled."
				}
				confirmRevokeID = ""
				confirmLabel = ""
				redraw()
				continue
			}

			switch {
			case data[0] == 'q' || data[0] == 'Q' || data[0] == 0x03 || data[0] == 0x04:
				return nil
			case data[0] == 0x1b && len(data) >= 3 && (data[1] == '[' || data[1] == 'O'):
				active := activeWatchLeases(st)
				if len(active) > 0 {
					switch data[2] {
					case 'A':
						cursor = (cursor - 1 + len(active)) % len(active)
					case 'B':
						cursor = (cursor + 1) % len(active)
					}
				}
				redraw()
			case data[0] == 'k' || data[0] == 'K':
				if active := activeWatchLeases(st); len(active) > 0 {
					cursor = (cursor - 1 + len(active)) % len(active)
				}
				redraw()
			case data[0] == 'j' || data[0] == 'J':
				if active := activeWatchLeases(st); len(active) > 0 {
					cursor = (cursor + 1) % len(active)
				}
				redraw()
			case data[0] == 'r' || data[0] == 'R':
				active := activeWatchLeases(st)
				if len(active) == 0 {
					notice = "No active lease to revoke."
				} else {
					sel := active[cursor]
					confirmRevokeID = sel.ID
					confirmLabel = formatLentOption(sel, false)
					notice = ""
				}
				redraw()
			case data[0] == 'i' || data[0] == 'I':
				ictx, cancel := context.WithTimeout(ctx, 5*time.Second)
				resp, ierr := service.Call(ictx, paths, service.ControlRequest{Op: service.OpPair})
				cancel()
				if ierr != nil {
					notice = "Invite failed: " + ierr.Error()
				} else if resp.Pair != nil {
					tok := encodeInviteToken(resp.Pair)
					notice = fmt.Sprintf("Invite ready (until %s) — Code: %s  |  Run: agent-lend join %s",
						resp.Pair.ExpiresAt.Local().Format("15:04"), resp.Pair.Code, tok)
				}
				redraw()
			}
		}
	}
}

func activeWatchLeases(st *service.DaemonStatus) []service.LeaseSummary {
	if st == nil {
		return nil
	}
	var out []service.LeaseSummary
	for _, l := range st.Leases {
		if l.State == "active" || l.State == "paused" {
			out = append(out, l)
		}
	}
	return out
}

func renderWatchScreen(st *service.DaemonStatus, cursor int, notice, confirmLabel string, interactive bool, now time.Time) string {
	var b strings.Builder
	if st == nil {
		b.WriteString("Lender daemon status unavailable.\n")
		return b.String()
	}
	fmt.Fprintf(&b, "\x1b[1magent-lend watch\x1b[0m  —  %s (%s)   \x1b[2m%s\x1b[0m\n\n",
		sanitizeMenuText(st.Name), sanitizeMenuText(st.Addr), now.Format("15:04:05"))

	fhReset := ""
	if st.FiveHourResetsAt != nil {
		if rem := st.FiveHourResetsAt.Sub(now); rem > 0 {
			fhReset = fmt.Sprintf(", resets in %s", shortDur(rem))
		}
	}
	fmt.Fprintf(&b, "  5-hour quota: %s %3.0f%%  (reserve %d%%%s)\n", quotaMeter(st.FiveHourPct, 20), st.FiveHourPct, st.ReservePct, fhReset)
	fmt.Fprintf(&b, "  Weekly quota: %s %3.0f%%\n\n", quotaMeter(st.WeeklyPct, 20), st.WeeklyPct)

	active := activeWatchLeases(st)
	var ended []service.LeaseSummary
	for _, l := range st.Leases {
		if l.State != "active" && l.State != "paused" {
			ended = append(ended, l)
		}
	}

	b.WriteString("\x1b[1mActive Leases:\x1b[0m\n")
	if len(active) == 0 {
		b.WriteString("  \x1b[2mNo active leases right now.\x1b[0m\n")
	} else {
		for i, l := range active {
			line := formatLentOption(l, false)
			if interactive && i == cursor {
				fmt.Fprintf(&b, "  \x1b[1;36m› %s\x1b[0m\n", line)
			} else {
				fmt.Fprintf(&b, "    %s\n", line)
			}
		}
	}

	if len(ended) > 0 {
		b.WriteString("\n\x1b[2mRecent Ended Leases:\x1b[0m\n")
		start := 0
		if len(ended) > 5 {
			start = len(ended) - 5
		}
		for _, l := range ended[start:] {
			fmt.Fprintf(&b, "  \x1b[2m  %s\x1b[0m\n", formatLentOption(l, false))
		}
	}

	if confirmLabel != "" {
		fmt.Fprintf(&b, "\n\x1b[1;33mRevoke %s? Press [y] to confirm, any other key to cancel.\x1b[0m\n", confirmLabel)
	} else if notice != "" {
		fmt.Fprintf(&b, "\n\x1b[36m%s\x1b[0m\n", sanitizeMenuText(notice))
	}

	if interactive {
		b.WriteString("\n\x1b[2m[↑/↓] select   [r] revoke selected   [i] new invite   [q] quit\x1b[0m\n")
	}
	return b.String()
}

func quotaMeter(pct float64, width int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := int((pct/100)*float64(width) + 0.5)
	if filled > width {
		filled = width
	}
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
}

func shortDur(d time.Duration) string {
	d = d.Round(time.Minute)
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	if h > 0 {
		return fmt.Sprintf("%dh%dm", h, m)
	}
	if m <= 0 {
		return "<1m"
	}
	return fmt.Sprintf("%dm", m)
}
