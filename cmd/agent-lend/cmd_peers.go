package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/service"
)

func cmdPeers(ctx context.Context, a *app, args []string) error {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "-help") {
		printPeersHelp(a)
		return nil
	}
	if len(args) == 0 || args[0] == "list" || args[0] == "ls" {
		rest := args
		if len(rest) > 0 && (rest[0] == "list" || rest[0] == "ls") {
			rest = rest[1:]
		}
		return cmdPeersList(a, rest)
	}
	switch args[0] {
	case "remove", "rm", "unpair", "kick":
		return cmdPeersRemove(ctx, a, args[1:])
	case "trust":
		return cmdPeersTrust(a, args[1:])
	case "untrust":
		return cmdPeersUntrust(a, args[1:])
	default:
		return usagef("unknown peers subcommand %q (expected list, remove, trust, or untrust)", args[0])
	}
}

func printPeersHelp(a *app) {
	fmt.Fprintln(a.err, `Usage: agent-lend peers [subcommand]

Subcommands:
  list                  Show all paired lenders and borrowers (default)
  remove [name]         Unpair a lender or revoke a borrower (aliases: unpair, kick)
  trust [name]          Auto-approve lease requests from a trusted borrower
  untrust [name]        Require popup approval again for a borrower`)
}

func loadPeersOrEmpty(path string) (*config.PeerStore, error) {
	store, err := config.LoadPeers(path)
	if errors.Is(err, os.ErrNotExist) {
		return config.NewPeerStore(), nil
	}
	return store, err
}

func formatAutoApprove(p *config.AutoApprovePolicy) string {
	if p == nil || !p.Enabled {
		return "popup"
	}
	var parts []string
	if p.MaxHours > 0 {
		parts = append(parts, fmt.Sprintf("<=%gh", p.MaxHours))
	}
	if p.MaxFiveHourPct > 0 {
		parts = append(parts, fmt.Sprintf("5h<=%.0f%%", p.MaxFiveHourPct))
	}
	if p.MaxWeeklyPct > 0 {
		parts = append(parts, fmt.Sprintf("wk<=%.0f%%", p.MaxWeeklyPct))
	}
	if p.MaxUSD > 0 {
		parts = append(parts, fmt.Sprintf("<=$%.2f", p.MaxUSD))
	}
	if p.MaxTurns > 0 {
		parts = append(parts, fmt.Sprintf("<=%d turns", p.MaxTurns))
	}
	if len(p.AllowedAgents) > 0 {
		parts = append(parts, strings.Join(p.AllowedAgents, "/"))
	}
	if len(parts) == 0 {
		return "auto (any)"
	}
	return "auto (" + strings.Join(parts, ", ") + ")"
}

func cmdPeersList(a *app, args []string) error {
	if err := parseNoArgs(a.flags("peers list", ""), args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	store, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	var lenders, borrowers []config.Peer
	for _, p := range store.Peers {
		if p.Revoked {
			continue
		}
		if p.Role == config.RoleLender {
			lenders = append(lenders, p)
		} else {
			borrowers = append(borrowers, p)
		}
	}
	w := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "Paired Borrowers (can borrow from you):")
	if len(borrowers) == 0 {
		fmt.Fprintln(w, "  none (run `agent-lend invite` to pair someone)")
	}
	for _, p := range borrowers {
		seen := "never"
		if !p.LastSeenAt.IsZero() {
			seen = p.LastSeenAt.Local().Format("Mon 15:04")
		}
		fmt.Fprintf(w, "  %s\t%s\tlast seen %s\n", sanitizeMenuText(p.Name), formatAutoApprove(p.AutoApprove), seen)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Paired Lenders (you can borrow from):")
	if len(lenders) == 0 {
		fmt.Fprintln(w, "  none (run `agent-lend join` to pair with a lender)")
	}
	for _, p := range lenders {
		addr := p.Endpoints.Tailscale
		if addr == "" {
			addr = p.Endpoints.LAN
		}
		fmt.Fprintf(w, "  %s\t%s\n", sanitizeMenuText(p.Name), sanitizeMenuText(addr))
	}
	return w.Flush()
}

func cmdPeersRemove(ctx context.Context, a *app, args []string) error {
	fs := a.flags("peers remove", "[name]")
	reason := fs.String("reason", "", "reason shown if revoking active borrower leases")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("peers remove takes at most one peer name")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	store, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	var active []config.Peer
	for _, p := range store.Peers {
		if !p.Revoked {
			active = append(active, p)
		}
	}
	if len(active) == 0 {
		return errors.New("no paired peers to remove")
	}

	var target config.Peer
	if len(pos) == 1 {
		var matches []config.Peer
		for _, p := range active {
			if p.ID == pos[0] {
				matches = []config.Peer{p}
				break
			}
			if strings.EqualFold(p.Name, pos[0]) {
				matches = append(matches, p)
			}
		}
		switch len(matches) {
		case 0:
			return fmt.Errorf("no paired peer named %q", pos[0])
		case 1:
			target = matches[0]
		default:
			opts := make([]string, len(matches))
			for i, p := range matches {
				opts[i] = fmt.Sprintf("[%s] %s (%s)", p.Role, sanitizeMenuText(p.Name), p.ID)
			}
			idx, err := a.pick("Multiple peers match "+sanitizeMenuText(pos[0])+":", "Pick a peer to remove", opts, -1)
			if err != nil {
				return err
			}
			target = matches[idx]
		}
	} else {
		opts := make([]string, len(active))
		for i, p := range active {
			opts[i] = fmt.Sprintf("[%s] %s", p.Role, sanitizeMenuText(p.Name))
		}
		idx, err := a.pick("Paired peers:", "Pick a peer to remove", opts, -1)
		if err != nil {
			return err
		}
		target = active[idx]
	}

	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	notified, err := removePeer(ctx, paths, target, *reason, a.dialOptions(bcfg))
	if err != nil {
		return err
	}
	if target.Role == config.RoleBorrower {
		fmt.Fprintf(a.out, "Removed borrower %s (access revoked).\n", sanitizeMenuText(target.Name))
	} else {
		fmt.Fprintf(a.out, "Unpaired lender %s.\n", sanitizeMenuText(target.Name))
		if !notified {
			fmt.Fprintln(a.out, "It could not be told yet; agent-lend will keep trying while the lender service runs here.")
		}
	}
	return nil
}

// removeNotifyTimeout bounds telling a lender it was removed; a lender that
// does not answer in time is told later by the daemon.
const removeNotifyTimeout = 6 * time.Second

// removePeer ends one direction of a pairing on both machines. A borrower is
// revoked (through the daemon when it runs, so its leases end now) and
// deleted; its machine drops us when it next checks in. A lender is
// forgotten here and told to forget this machine, now or once reachable;
// notified reports which.
func removePeer(ctx context.Context, paths config.Paths, target config.Peer, reason string, opts borrower.DialOptions) (notified bool, err error) {
	if target.Role == config.RoleBorrower {
		if err := revokeBorrower(ctx, paths, target, reason); err != nil {
			return false, err
		}
		fresh, err := loadPeersOrEmpty(paths.PeersPath())
		if err != nil {
			return false, err
		}
		fresh.Remove(target.ID)
		return false, config.SavePeers(paths.PeersPath(), fresh)
	}
	if err := borrower.ForgetLender(paths, target.ID); err != nil {
		return false, err
	}
	nctx, cancel := context.WithTimeout(ctx, removeNotifyTimeout)
	defer cancel()
	if borrower.NotifyUnpaired(nctx, target, opts) == nil {
		return true, nil
	}
	return false, borrower.QueueUnpair(paths, target)
}

// revokeBorrower asks a running daemon to end a borrower's leases and drop
// its live connections. With no daemon running there is nothing live to end.
func revokeBorrower(ctx context.Context, paths config.Paths, target config.Peer, reason string) error {
	_, err := service.Call(ctx, paths, service.ControlRequest{
		Op:     service.OpRevokePeer,
		PeerID: target.ID,
		Reason: reason,
	})
	if err != nil && !errors.Is(err, service.ErrDaemonNotRunning) {
		return err
	}
	return nil
}

func cmdPeersTrust(a *app, args []string) error {
	fs := a.flags("peers trust", "[name]")
	maxHours := fs.Float64("hours", 0, "maximum lease hours to auto-approve (0 = no cap)")
	max5h := fs.Float64("5h", 0, "maximum 5-hour quota % to auto-approve (0 = no cap)")
	maxWeekly := fs.Float64("weekly", 0, "maximum weekly quota % to auto-approve (0 = no cap)")
	maxUSD := fs.Float64("usd", 0, "maximum USD budget to auto-approve (0 = no cap)")
	maxTurns := fs.Int64("turns", 0, "maximum turns to auto-approve (0 = no cap)")
	var agents listFlag
	fs.Var(&agents, "agents", "comma-separated allowed agents (default: any non-experimental)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("peers trust takes at most one borrower name")
	}
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	store, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	var borrowers []config.Peer
	for _, p := range store.Peers {
		if p.Role == config.RoleBorrower && !p.Revoked {
			borrowers = append(borrowers, p)
		}
	}
	if len(borrowers) == 0 {
		return errors.New("no paired borrowers yet (run `agent-lend invite` first)")
	}

	var target config.Peer
	if len(pos) == 1 {
		found := false
		for _, p := range borrowers {
			if strings.EqualFold(p.Name, pos[0]) || p.ID == pos[0] {
				target = p
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("no paired borrower named %q", pos[0])
		}
	} else if len(borrowers) == 1 {
		target = borrowers[0]
	} else {
		opts := make([]string, len(borrowers))
		for i, p := range borrowers {
			opts[i] = fmt.Sprintf("%s (%s)", p.Name, formatAutoApprove(p.AutoApprove))
		}
		idx, err := a.pick("Paired borrowers:", "Pick a borrower to trust", opts, 0)
		if err != nil {
			return err
		}
		target = borrowers[idx]
	}

	policy := &config.AutoApprovePolicy{
		Enabled:        true,
		MaxHours:       *maxHours,
		MaxFiveHourPct: *max5h,
		MaxWeeklyPct:   *maxWeekly,
		MaxUSD:         *maxUSD,
		MaxTurns:       *maxTurns,
		AllowedAgents:  []string(agents),
	}
	if !hasAnyLeaseLimitFlag(explicit) && !explicit["agents"] {
		idx, err := a.pick(fmt.Sprintf("Auto-approve rule for %s:", target.Name), "Pick trust limit", []string{
			"Up to 2 hours, 10% 5-hour cap (Recommended)",
			"Up to 4 hours, 20% 5-hour cap",
			"Up to 8 hours, 30% 5-hour cap",
			"Any non-experimental request (no cap)",
			"Custom limits...",
		}, 0)
		if err != nil {
			return err
		}
		switch idx {
		case 0:
			policy.MaxHours, policy.MaxFiveHourPct = 2, 10
		case 1:
			policy.MaxHours, policy.MaxFiveHourPct = 4, 20
		case 2:
			policy.MaxHours, policy.MaxFiveHourPct = 8, 30
		case 3:
		case 4:
			h, err := a.promptFloat("Max hours to auto-approve (0 = unlimited)", 0, 720, true)
			if err != nil {
				return err
			}
			fh, err := a.promptFloat("Max 5-hour % to auto-approve (0 = unlimited)", 0, 100, true)
			if err != nil {
				return err
			}
			wk, err := a.promptFloat("Max weekly % to auto-approve (0 = unlimited)", 0, 100, true)
			if err != nil {
				return err
			}
			policy.MaxHours, policy.MaxFiveHourPct, policy.MaxWeeklyPct = h, fh, wk
		}
	}
	if err := policy.Validate(); err != nil {
		return usageError{err.Error()}
	}

	// Reload peers.json right before saving so interactive wait doesn't overwrite concurrent changes.
	fresh, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	cur, ok := fresh.GetByID(target.ID)
	if !ok || cur.Revoked {
		return fmt.Errorf("borrower %q is no longer active", target.Name)
	}
	cur.AutoApprove = policy
	if err := fresh.Upsert(cur); err != nil {
		return err
	}
	if err := config.SavePeers(paths.PeersPath(), fresh); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Trusted %s: %s (active immediately).\n", sanitizeMenuText(cur.Name), formatAutoApprove(policy))
	return nil
}

func cmdPeersUntrust(a *app, args []string) error {
	pos, err := parse(a.flags("peers untrust", "[name]"), args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("peers untrust takes at most one borrower name")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	store, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	var trusted []config.Peer
	for _, p := range store.Peers {
		if p.Role == config.RoleBorrower && !p.Revoked && p.AutoApprove != nil && p.AutoApprove.Enabled {
			trusted = append(trusted, p)
		}
	}
	if len(trusted) == 0 {
		return errors.New("no borrowers currently have auto-approve enabled")
	}

	var target config.Peer
	if len(pos) == 1 {
		found := false
		for _, p := range trusted {
			if strings.EqualFold(p.Name, pos[0]) || p.ID == pos[0] {
				target = p
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("borrower %q does not have auto-approve enabled", pos[0])
		}
	} else if len(trusted) == 1 {
		target = trusted[0]
	} else {
		opts := make([]string, len(trusted))
		for i, p := range trusted {
			opts[i] = fmt.Sprintf("%s (%s)", p.Name, formatAutoApprove(p.AutoApprove))
		}
		idx, err := a.pick("Trusted borrowers:", "Pick a borrower to untrust", opts, -1)
		if err != nil {
			return err
		}
		target = trusted[idx]
	}

	fresh, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	cur, ok := fresh.GetByID(target.ID)
	if !ok || cur.Revoked {
		return fmt.Errorf("borrower %q is no longer active", target.Name)
	}
	cur.AutoApprove = nil
	if err := fresh.Upsert(cur); err != nil {
		return err
	}
	if err := config.SavePeers(paths.PeersPath(), fresh); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Disabled auto-approve for %s (popup approval required).\n", sanitizeMenuText(cur.Name))
	return nil
}
