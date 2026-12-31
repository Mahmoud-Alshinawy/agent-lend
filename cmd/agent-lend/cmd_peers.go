package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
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
  remove [name|id]      Unpair a friend both ways, or one entry by ID (aliases: unpair, kick)
  trust [name]          Auto-approve a borrower's leases, up to limits on all of them together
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
		// Saved by a version with chat mode. No request can meet it now.
		return fmt.Sprintf("popup (the rule's cap of %d turns can't be enforced any more)", p.MaxTurns)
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

	// A name means the friend, so every record of that machine goes. An ID or a
	// menu entry means one direction.
	var targets []config.Peer
	if len(pos) == 1 {
		if targets, err = config.FindPeers(active, pos[0]); err != nil {
			return err
		}
		if len(targets) == 0 {
			return fmt.Errorf("no paired peer named %q", pos[0])
		}
		if first := targets[0]; first.ID != pos[0] {
			for _, p := range active {
				if p.SameMachine(first) && !slices.ContainsFunc(targets, func(t config.Peer) bool { return t.ID == p.ID }) {
					targets = append(targets, p)
				}
			}
		}
	} else {
		opts := make([]string, len(active))
		for i, p := range active {
			opts[i] = fmt.Sprintf("[%s] %s", p.Role, peerLabel(p, active))
		}
		idx, err := a.pick("Paired peers:", "Pick a peer to remove", opts, -1)
		if err != nil {
			return err
		}
		targets = active[idx : idx+1]
	}

	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	for _, target := range targets {
		notified, err := removePeer(ctx, paths, target, *reason, a.dialOptions(bcfg))
		if err != nil {
			return err
		}
		if target.Role == config.RoleBorrower {
			fmt.Fprintf(a.out, "Removed borrower %s (access revoked).\n", sanitizeMenuText(target.Name))
			continue
		}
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
		return false, config.UpdatePeers(paths.PeersPath(), func(store *config.PeerStore) (bool, error) {
			return store.Remove(target.ID), nil
		})
	}
	// It may have paired again, with a new token, since the caller read it.
	if cur, err := borrower.FindLenderByID(paths.PeersPath(), target.ID); err == nil {
		target = cur
	}
	if err := borrower.ForgetLender(paths, target); err != nil {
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
	_, err := daemon.Call(ctx, paths, daemon.ControlRequest{
		Op:     daemon.OpRevokePeer,
		PeerID: target.ID,
		Reason: reason,
	})
	if err != nil && !errors.Is(err, daemon.ErrDaemonNotRunning) {
		return err
	}
	return nil
}

func cmdPeersTrust(a *app, args []string) error {
	fs := a.flags("peers trust", "[name]")
	maxHours := fs.Float64("hours", 0, "maximum hours left on all auto-approved leases together (0 = no cap)")
	max5h := fs.Float64("5h", 0, "maximum 5-hour quota % per agent for all auto-approved leases together; ended ones count what they used until the window resets (0 = no cap)")
	maxWeekly := fs.Float64("weekly", 0, "maximum weekly quota % per agent, counted like --5h (0 = no cap)")
	maxUSD := fs.Float64("usd", 0, "maximum USD budget to auto-approve (0 = no cap)")
	var agents listFlag
	fs.Var(&agents, "agents", "comma-separated allowed agents (default: any)")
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
		found, err := config.FindPeers(borrowers, pos[0])
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return fmt.Errorf("no paired borrower named %q", pos[0])
		}
		target = found[0]
	} else if len(borrowers) == 1 {
		target = borrowers[0]
	} else {
		opts := make([]string, len(borrowers))
		for i, p := range borrowers {
			opts[i] = fmt.Sprintf("%s (%s)", peerLabel(p, borrowers), formatAutoApprove(p.AutoApprove))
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
		AllowedAgents:  []string(agents),
	}
	if !hasAnyLeaseLimitFlag(explicit) && !explicit["agents"] {
		idx, err := a.pick(fmt.Sprintf("Auto-approve rule for %s:", target.Name), "Pick trust limit", []string{
			"Up to 2 hours, 10% 5-hour cap (Recommended)",
			"Up to 4 hours, 20% 5-hour cap",
			"Up to 8 hours, 30% 5-hour cap",
			"Any request (no cap)",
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

	cur, err := setAutoApprove(paths, target.ID, policy)
	if err != nil {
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
	var borrowers, trusted []config.Peer
	for _, p := range store.Peers {
		if p.Role != config.RoleBorrower || p.Revoked {
			continue
		}
		borrowers = append(borrowers, p)
		if p.AutoApprove != nil && p.AutoApprove.Enabled {
			trusted = append(trusted, p)
		}
	}
	if len(trusted) == 0 {
		return errors.New("no borrowers currently have auto-approve enabled")
	}

	var target config.Peer
	if len(pos) == 1 {
		// Look among all borrowers: a name that also fits an untrusted one is
		// still ambiguous.
		found, err := config.FindPeers(borrowers, pos[0])
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return fmt.Errorf("no paired borrower named %q", pos[0])
		}
		target = found[0]
		if target.AutoApprove == nil || !target.AutoApprove.Enabled {
			return fmt.Errorf("borrower %q does not have auto-approve enabled", pos[0])
		}
	} else if len(trusted) == 1 {
		target = trusted[0]
	} else {
		opts := make([]string, len(trusted))
		for i, p := range trusted {
			opts[i] = fmt.Sprintf("%s (%s)", peerLabel(p, borrowers), formatAutoApprove(p.AutoApprove))
		}
		idx, err := a.pick("Trusted borrowers:", "Pick a borrower to untrust", opts, -1)
		if err != nil {
			return err
		}
		target = trusted[idx]
	}

	cur, err := setAutoApprove(paths, target.ID, nil)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Disabled auto-approve for %s (popup approval required).\n", sanitizeMenuText(cur.Name))
	return nil
}

// peerLabel is a peer's name for a menu, with its ID when another peer in
// the same role reads the same. Older versions saved such names.
func peerLabel(p config.Peer, among []config.Peer) string {
	name := sanitizeMenuText(p.Name)
	for _, q := range among {
		if q.ID != p.ID && q.Role == p.Role && config.SamePeerName(q.Name, p.Name) {
			return fmt.Sprintf("%s [%s]", name, p.ID)
		}
	}
	return name
}

// setAutoApprove saves a borrower's auto-approve rule (nil means ask every
// time). The daemon rereads peers.json for each request, so it applies at once.
func setAutoApprove(paths config.Paths, id string, policy *config.AutoApprovePolicy) (config.Peer, error) {
	var cur config.Peer
	err := config.UpdatePeers(paths.PeersPath(), func(store *config.PeerStore) (bool, error) {
		var ok bool
		cur, ok = store.GetByID(id)
		if !ok || cur.Revoked || cur.Role != config.RoleBorrower {
			return false, fmt.Errorf("no active paired borrower with ID %q", id)
		}
		cur.AutoApprove = policy
		return true, store.Upsert(cur)
	})
	return cur, err
}
