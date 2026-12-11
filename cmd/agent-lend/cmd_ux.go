package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/client"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/service"
)

func isKnownAgent(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude", "codex", "opencode", "agy", "antigravity":
		return true
	default:
		return false
	}
}

func canonicalAgent(name string) string {
	a := strings.ToLower(strings.TrimSpace(name))
	if a == "" {
		return "claude"
	}
	if a == "antigravity" {
		return "agy"
	}
	return a
}

// cmdUse implements `agent-lend use [agent] [prompt]` (alias: `borrow`):
// resumes an active matching lease for (peer, agent) when possible, or requests
// a new lease automatically when none exists, when it expired/was revoked, or
// when --new or any new-lease cap flag was explicitly passed.
func cmdUse(ctx context.Context, a *app, args []string) error {
	fs := a.flags("use", "[agent] [prompt]")
	sf := addSessionFlags(fs)
	agentFlag := fs.String("agent", "", "agent to run: claude, codex, opencode, agy (experimental)")
	provider := fs.String("provider", "", "provider for opencode (must be in lender's allowed_opencode_providers)")
	weekly := fs.Float64("weekly", 0, "cap on the lender's weekly quota, in percent")
	fiveHour := fs.Float64("5h", 0, "cap on the lender's 5-hour quota, in percent")
	usd := fs.Float64("usd", 0, "cap in US dollars (API-key lenders or OpenCode)")
	turns := fs.Int64("turns", 0, "cap on total turns")
	tokens := fs.Int64("tokens", 0, "cap on total input+output tokens")
	hours := fs.Float64("hours", 0, "lease length in hours (default: the lender's default)")
	rollover := fs.Bool("allow-rollover", false, "keep the lease across the lender's weekly reset")
	private := fs.Bool("private", false, "ask the lender to keep the conversation only in the lease workspace")
	forceNew := fs.Bool("new", false, "request a fresh lease instead of resuming an active one")

	pos, err := parse(fs, args)
	if err != nil {
		return err
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	agentName := "claude"
	if explicit["agent"] {
		if !isKnownAgent(*agentFlag) {
			return usagef("unsupported agent %q (expected claude, codex, opencode, agy, or antigravity)", *agentFlag)
		}
		agentName = strings.ToLower(strings.TrimSpace(*agentFlag))
	}

	switch len(pos) {
	case 0:
	case 1:
		if !explicit["agent"] && isKnownAgent(pos[0]) {
			agentName = strings.ToLower(strings.TrimSpace(pos[0]))
		} else {
			if explicit["exec"] {
				return usagef("cannot pass both --exec and a positional prompt")
			}
			*sf.exec = pos[0]
		}
	case 2:
		if explicit["agent"] {
			return usagef("cannot pass both --agent and a positional agent %q", pos[0])
		}
		if !isKnownAgent(pos[0]) {
			return usagef("unsupported agent %q (expected claude, codex, opencode, agy, or antigravity)", pos[0])
		}
		if explicit["exec"] {
			return usagef("cannot pass both --exec and a positional prompt")
		}
		agentName = strings.ToLower(strings.TrimSpace(pos[0]))
		*sf.exec = pos[1]
	default:
		return usagef("use takes at most [agent] [prompt]")
	}

	for name, v := range map[string]float64{"--weekly": *weekly, "--5h": *fiveHour} {
		if v < 0 || v > 100 {
			return usagef("%s must be between 0 and 100", name)
		}
	}
	if *usd < 0 || *hours < 0 || *turns < 0 || *tokens < 0 {
		return usagef("--usd, --hours, --turns, and --tokens must not be negative")
	}

	env, err := a.sessionEnv(sf)
	if err != nil {
		return err
	}
	conn, err := client.Connect(ctx, env.peer, a.dialOptions(env.bcfg))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	wantsFresh := *forceNew
	for _, f := range []string{"weekly", "5h", "usd", "turns", "tokens", "hours", "allow-rollover", "private", "provider"} {
		if explicit[f] {
			wantsFresh = true
			break
		}
	}

	if !wantsFresh {
		if existing, ok, err := env.book.LatestForAgent(env.peer.ID, agentName); err == nil && ok {
			st, stErr := conn.LeaseStatus(ctx, existing.LeaseID)
			if stErr == nil && (st.State == protocol.LeaseActive || st.State == protocol.LeasePaused) {
				env.sessionID = existing.SessionID
				return a.runSession(ctx, conn, env, existing.LeaseID, sf)
			}
			// Stale lease on lender; remove from local book and request a fresh one.
			_ = env.book.Remove(existing.LeaseID)
		}
	}

	fmt.Fprintf(a.err, "Waiting for %s to approve the %s lease...\n", env.peer.Name, canonicalAgent(agentName))
	approval, err := conn.RequestLease(ctx, protocol.LeaseRequest{
		Agent:          agentName,
		Provider:       strings.TrimSpace(*provider),
		WeeklyPct:      *weekly,
		FiveHourPct:    *fiveHour,
		MaxUSD:         *usd,
		MaxTurns:       *turns,
		MaxTokens:      *tokens,
		MaxHours:       *hours,
		AllowRollover:  *rollover,
		Private:        *private,
		RequestedModel: *sf.model,
		WorkdirHint:    env.project,
	})
	if err != nil {
		return err
	}
	if err := env.book.Add(client.BorrowedLease{
		LeaseID:   approval.LeaseID,
		PeerID:    env.peer.ID,
		PeerName:  env.peer.Name,
		Agent:     canonicalAgent(approval.Agent),
		GrantedAt: time.Now().UTC(),
		ExpiresAt: approval.ExpiresAt,
	}); err != nil {
		return err
	}
	fmt.Fprintf(a.err, "Lease %s approved%s.\n", approval.LeaseID, untilText(approval.ExpiresAt))
	return a.runSession(ctx, conn, env, approval.LeaseID, sf)
}

// cmdLend starts the lender daemon in the foreground, or reports cleanly if
// it is already running.
func cmdLend(ctx context.Context, a *app, args []string) error {
	for _, arg := range args {
		if arg == "-h" || arg == "--help" || arg == "-help" {
			return cmdDaemon(ctx, a, args)
		}
		if arg == "--" {
			break
		}
	}
	paths, err := a.paths()
	if err == nil {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, callErr := service.Call(probeCtx, paths, service.ControlRequest{Op: service.OpStatus})
		cancel()
		if callErr == nil {
			fmt.Fprintln(a.out, "Lender daemon is already running. Use 'agent-lend status' or 'agent-lend invite'.")
			return nil
		}
	}
	return cmdDaemon(ctx, a, args)
}

// cmdStop ends a lease: with no ID it releases the latest borrowed lease;
// with an ID it releases it as borrower if found in LeaseBook, otherwise
// revokes it via the local lender daemon.
func cmdStop(ctx context.Context, a *app, args []string) error {
	fs := a.flags("stop", "[lease-id]")
	_ = fs.String("peer", "", "lender the borrowed lease is from")
	_ = fs.Bool("summary", false, "ask the lender for a written summary in the open session's handoff")
	_ = fs.String("reason", "", "reason shown to the borrower when revoking as lender")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("stop takes at most one lease id")
	}
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if explicit["reason"] && (explicit["peer"] || explicit["summary"]) {
		return usagef("--reason cannot be combined with --peer or --summary")
	}
	if explicit["reason"] {
		return cmdRevoke(ctx, a, args)
	}
	if len(pos) == 0 || explicit["peer"] || explicit["summary"] {
		return cmdRelease(ctx, a, args)
	}
	paths, err := a.resolvePaths()
	if err == nil {
		book := client.NewLeaseBook(paths.DataDir)
		if _, ok, _ := book.Find(pos[0]); ok {
			return cmdRelease(ctx, a, args)
		}
	}
	return cmdRevoke(ctx, a, args)
}

// suggestCommand returns the closest command name or alias within Levenshtein
// distance <= 2, or "" if none is close enough.
func suggestCommand(input string) string {
	input = strings.ToLower(strings.TrimSpace(input))
	if input == "" {
		return ""
	}
	best := ""
	bestDist := 3
	for _, c := range commands() {
		if c.hidden {
			continue
		}
		candidates := append([]string{c.name}, c.aliases...)
		for _, cand := range candidates {
			d := levenshtein(input, cand)
			if d < bestDist {
				bestDist = d
				best = cand
			}
		}
	}
	return best
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}
