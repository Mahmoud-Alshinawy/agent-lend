package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
)

func activeLentLeases(ctx context.Context, paths config.Paths) ([]daemon.LeaseSummary, error) {
	resp, err := daemon.Call(ctx, paths, daemon.ControlRequest{Op: daemon.OpStatus})
	if err != nil {
		return nil, err
	}
	if resp.Status == nil {
		return nil, nil
	}
	var out []daemon.LeaseSummary
	for _, l := range resp.Status.Leases {
		if l.State == "active" || l.State == "paused" {
			out = append(out, l)
		}
	}
	return out, nil
}

func revokeLease(ctx context.Context, a *app, paths config.Paths, leaseID, reason string) error {
	resp, err := daemon.Call(ctx, paths, daemon.ControlRequest{Op: daemon.OpRevoke, LeaseID: leaseID, Reason: reason})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Revoked lease %s (%s).\n", resp.Lease.ID, resp.Lease.Peer)
	return nil
}

func cmdRevoke(ctx context.Context, a *app, args []string) error {
	fs := a.flags("revoke", "[lease-id]")
	reason := fs.String("reason", "", "reason shown to the borrower")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("revoke takes at most one lease id")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		return revokeLease(ctx, a, paths, pos[0], *reason)
	}
	active, err := activeLentLeases(ctx, paths)
	if err != nil {
		return err
	}
	switch len(active) {
	case 0:
		return errors.New("no active lent leases to revoke")
	case 1:
		return revokeLease(ctx, a, paths, active[0].ID, *reason)
	default:
		opts := make([]string, len(active))
		for i, l := range active {
			opts[i] = formatLentOption(l, false)
		}
		idx, err := a.pick("Active lent leases:", "Pick a lease to revoke", opts, -1)
		if err != nil {
			return err
		}
		return revokeLease(ctx, a, paths, active[idx].ID, *reason)
	}
}

type statusReport struct {
	Borrowed []borrower.BorrowedLease `json:"borrowed"`
	Lender   *daemon.DaemonStatus     `json:"lender"`
}

func cmdStatus(ctx context.Context, a *app, args []string) error {
	fs := a.flags("status", "")
	asJSON := fs.Bool("json", false, "print machine-readable JSON")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	borrowed, err := borrower.NewLeaseBook(paths.DataDir).List()
	if err != nil {
		return err
	}
	report := statusReport{Borrowed: []borrower.BorrowedLease{}}
	now := time.Now()
	for _, l := range borrowed {
		if !l.Expired(now) {
			report.Borrowed = append(report.Borrowed, l)
		}
	}
	resp, err := daemon.Call(ctx, paths, daemon.ControlRequest{Op: daemon.OpStatus})
	switch {
	case err == nil:
		report.Lender = resp.Status
	case !errors.Is(err, daemon.ErrDaemonNotRunning):
		return err
	}

	if *asJSON {
		enc := json.NewEncoder(a.out)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}

	w := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "Borrowing:")
	if len(report.Borrowed) == 0 {
		fmt.Fprintln(w, "  no active leases")
	}
	for _, l := range report.Borrowed {
		if l.Balance.Version != 0 {
			fmt.Fprintf(w, "  %s\t%s (last known)\n", sanitizeMenuText(l.LeaseID), formatBorrowedOption(l, false))
			continue
		}
		fmt.Fprintf(w, "  %s\t%s\tfrom %s\t%s\n", sanitizeMenuText(l.LeaseID), sanitizeMenuText(l.EffectiveAgent()), sanitizeMenuText(l.PeerName), untilText(l.ExpiresAt))
	}
	fmt.Fprintln(w)
	if report.Lender == nil {
		fmt.Fprintln(w, "Lending: daemon not running")
		return w.Flush()
	}
	st := report.Lender
	account := func(pct float64, known bool) string {
		if !known {
			return "awaiting fresh usage"
		}
		return fmt.Sprintf("%.0f%% used", pct)
	}
	fmt.Fprintf(w, "Lending as %s on %s: Claude 5h %s, weekly %s, reserve %d%%\n",
		st.Name, st.Addr, account(st.FiveHourPct, st.FiveHourKnown), account(st.WeeklyPct, st.WeeklyKnown), st.ReservePct)
	for _, note := range st.CreditNotes {
		fmt.Fprintf(w, "  %s\n", note)
	}
	if len(st.Leases) == 0 {
		fmt.Fprintln(w, "  no leases")
	}
	for _, l := range st.Leases {
		fmt.Fprintf(w, "  %s\t%s\n", l.ID, formatLentOption(l, false))
	}
	return w.Flush()
}
