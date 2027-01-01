package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// cmdUse implements `agent-lend use [agent] [prompt]` (alias: `borrow`): it
// runs the borrower's own agent CLI on an active matching lease when possible,
// or on a new one when none exists, when it expired/was revoked, or when --new
// or any new-lease cap flag was explicitly passed. A prompt makes the CLI
// answer it once and exit.
func cmdUse(ctx context.Context, a *app, args []string) error {
	args, agentArgs, hasAgentArgs := splitAgentArgs(args)
	fs := a.flags("use", "[agent] [prompt] [-- agent args...]")
	peerName := fs.String("peer", "", "lender to use (default: borrower.default_peer)")
	peerID := fs.String("peer-id", "", "exact paired lender ID")
	prompt := fs.String("exec", "", "have the agent CLI answer this one prompt and exit")
	project := fs.String("project", "", "directory the agent CLI starts in (default: current directory)")
	model := fs.String("model", "", "model to request (default: the lender's choice)")
	agentFlag := fs.String("agent", "", "agent to run: claude, codex, opencode, agy (Gemini API)")
	provider := fs.String("provider", "", "OpenCode provider, or the fixed API provider for the selected source")
	sourceFlag := fs.String("source", "", "borrowing source: subscription (percentage caps) or api-key (USD budget)")
	weekly := fs.Float64("weekly", 0, "cap on the lender's weekly quota, in percent")
	fiveHour := fs.Float64("5h", 0, "cap on the lender's 5-hour quota, in percent")
	rawUSD := fs.String("usd", "", "metered borrowing budget in USD (minimum $0.01; incompatible with --5h, --weekly, --tokens and --allow-rollover)")
	tokens := fs.Int64("tokens", 0, "stop after this many input+output tokens (the last response can exceed the limit)")
	hours := fs.Float64("hours", 0, "lease length in hours (default: the lender's default)")
	rollover := fs.Bool("allow-rollover", false, "keep the lease across the lender's weekly reset")
	forceNew := fs.Bool("new", false, "request a fresh lease instead of resuming an active one")
	continueLast := fs.Bool("continue", false, "continue the named agent's latest local conversation (may include personal history shared with the lender)")
	bar := fs.Bool("bar", false, "always show agent-lend's bottom status bar")
	noBar := fs.Bool("no-bar", false, "never show agent-lend's bottom status bar")

	pos, err := parse(fs, args)
	if err != nil {
		return err
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	agentName := "claude"
	agentSpecified := false
	hasPrompt := explicit["exec"]
	if explicit["agent"] {
		if !isKnownAgent(*agentFlag) {
			return usagef("unsupported agent %q (expected claude, codex, opencode, agy, or antigravity)", *agentFlag)
		}
		agentName = strings.ToLower(strings.TrimSpace(*agentFlag))
		agentSpecified = true
	}

	switch len(pos) {
	case 0:
	case 1:
		if !explicit["agent"] && isKnownAgent(pos[0]) {
			agentName = strings.ToLower(strings.TrimSpace(pos[0]))
			agentSpecified = true
		} else {
			if explicit["exec"] {
				return usagef("cannot pass both --exec and a positional prompt")
			}
			*prompt, hasPrompt = pos[0], true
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
		agentSpecified = true
		*prompt, hasPrompt = pos[1], true
	default:
		return usagef("use takes at most [agent] [prompt]")
	}

	agentName = canonicalAgent(agentName)
	if hasPrompt && strings.TrimSpace(*prompt) == "" {
		return usagef("the prompt is empty")
	}
	if hasPrompt && hasAgentArgs {
		return usagef("pass either a prompt or arguments after --, not both. To combine them, give the prompt to the agent CLI itself (for example, agent-lend use claude -- -p PROMPT --model MODEL)")
	}
	namedAgent := agentSpecified
	if !agentSpecified && (explicit["provider"] || explicit["usd"] && !explicit["source"]) {
		agentName = "opencode"
		agentSpecified = true
	}
	if *continueLast {
		if !namedAgent || hasPrompt || hasAgentArgs {
			return usagef("--continue requires a named agent without a prompt or extra agent arguments (for example, agent-lend use claude --continue)")
		}
		agentArgs = continueArgs(agentName)
	}
	providerName := canonicalProvider(*provider)
	source, err := parseBorrowSource(agentName, providerName, *sourceFlag, explicit["source"])
	if err != nil {
		return err
	}
	if providerName != "" && source == "" && (agentName == "claude" || agentName == "codex") {
		return usagef("--provider for %s requires --source api-key", agentName)
	}
	if source == sourceSubscription && explicit["usd"] {
		return usagef("subscription borrowing uses percentage caps and does not accept --usd")
	}
	if source != "" {
		agentSpecified = true
	}
	hasLimit := hasAnyLeaseLimitFlag(explicit)
	wireAgent, fixedProvider := source.route(agentName)
	if wireAgent == openCodeGo && explicit["tokens"] {
		return usagef("OpenCode Go uses percentage caps with --5h and --weekly")
	}
	if fixedProvider != "" {
		providerName = fixedProvider
	}
	usesUSD := protocol.UsesUSD(wireAgent, protocol.ModeProxy)
	usd, budget, err := parseLeaseUSD(wireAgent, *rawUSD, explicit)
	if err != nil {
		return err
	}
	for name, v := range map[string]float64{"--weekly": *weekly, "--5h": *fiveHour} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
			return usagef("%s must be between 0 and 100", name)
		}
	}
	if math.IsNaN(*hours) || math.IsInf(*hours, 0) {
		return usagef("--hours must be a finite number")
	}
	if usd < 0 || *hours < 0 || *tokens < 0 {
		return usagef("--usd, --hours, and --tokens must not be negative")
	}

	if *bar && *noBar {
		return usagef("pass either --bar or --no-bar, not both")
	}

	env, err := a.newSessionEnv(*project)
	if err != nil {
		return err
	}

	wantsFresh := *forceNew
	for _, f := range []string{"weekly", "5h", "usd", "tokens", "hours", "allow-rollover", "provider"} {
		if f == "provider" && (usesUSD || wireAgent == openCodeGo) {
			continue
		}
		if explicit[f] {
			wantsFresh = true
			break
		}
	}

	if explicit["peer-id"] && (explicit["peer"] || *peerID == "") {
		return usagef("--peer-id requires a nonempty ID without --peer")
	}
	if explicit["usd"] && !usesUSD {
		return usagef("--usd caps need --source api-key for %s; subscription leases are capped with --5h, --weekly or --tokens", agentName)
	}
	switch {
	case explicit["peer-id"]:
		env.peer, err = borrower.FindLenderByID(env.paths.PeersPath(), *peerID)
	case *peerName != "":
		env.peer, err = borrower.FindLender(env.paths.PeersPath(), *peerName, "")
	case *continueLast || hasContinueEquivalentArg(agentName, agentSpecified, agentArgs):
		// A picker default can be accepted on EOF. Require an explicit
		// destination if more than one lender could receive history.
		env.peer, err = borrower.FindLender(env.paths.PeersPath(), "", "")
	}
	if err != nil {
		return err
	}
	// Piped input is for the agent CLI. Without a terminal to ask on, the run
	// is set up like a one-off prompt.
	ask := !hasPrompt && a.canAsk()
	if !ask && !hasPrompt && !hasLimit && !usesUSD {
		fmt.Fprintln(a.err, "No terminal to ask on. A new lease uses the lender's default length and no cap of its own. Set them with --hours, --5h, --weekly or --tokens.")
	}
	return a.useProxy(ctx, env, proxyRun{
		agent:          agentName,
		agentSpecified: agentSpecified,
		agentArgs:      agentArgs,
		prompt:         *prompt,
		wantsFresh:     wantsFresh,
		asks:           ask,
		interactive:    ask && (!hasLimit || usesUSD),
		pickSource:     ask && source == "" && !explicit["provider"] && !explicit["allow-rollover"] && !*continueLast && !hasLimit && a.canPick(),
		source:         source,
		bar:            *bar,
		noBar:          *noBar,
		req: protocol.LeaseRequest{
			Agent:          agentName,
			Provider:       providerName,
			WeeklyPct:      *weekly,
			FiveHourPct:    *fiveHour,
			MaxTokens:      *tokens,
			MaxUSD:         usd,
			Budget:         budget,
			MaxHours:       *hours,
			AllowRollover:  *rollover,
			RequestedModel: *model,
			WorkdirHint:    env.project,
		},
	})
}

// cmdLend starts the lender daemon in the foreground, or reports cleanly if
// it is already running.
func cmdLend(ctx context.Context, a *app, args []string) error {
	if err := parseNoArgs(a.flags("lend", ""), args); err != nil {
		return err
	}
	paths, err := a.paths()
	if err == nil {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, callErr := daemon.Call(probeCtx, paths, daemon.ControlRequest{Op: daemon.OpStatus})
		cancel()
		if callErr == nil {
			fmt.Fprintln(a.out, "Lender daemon is already running. Use 'agent-lend status' or 'agent-lend invite'.")
			return nil
		}
	}
	return cmdDaemon(ctx, a, args)
}

// hasContinueEquivalentArg reports whether raw agent pass-through arguments
// request loading local conversation history (such as --continue, --resume,
// --session, --conversation, or `codex resume`), so EOF cannot silently pick
// a default lender when multiple lenders are paired.
func hasContinueEquivalentArg(agent string, specified bool, args []string) bool {
	checkClaude := !specified || agent == "claude"
	checkCodex := !specified || agent == "codex"
	checkOpenCode := !specified || agent == "opencode"
	checkAgy := !specified || agent == "agy"

	firstPos := ""
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			lower := strings.ToLower(arg)
			if checkCodex {
				if firstPos == "" && lower == "resume" {
					return true
				}
				if firstPos == "exec" && lower == "resume" {
					return true
				}
			}
			if firstPos == "" {
				firstPos = lower
			}
			continue
		}
		name, _, _ := strings.Cut(arg, "=")
		lower := strings.ToLower(name)
		switch lower {
		case "--continue", "-c":
			if checkClaude || checkOpenCode || checkAgy {
				return true
			}
		case "--resume", "-r":
			if checkClaude || (checkAgy && lower == "--resume") {
				return true
			}
		case "--fork-session", "--from-pr", "--teleport":
			if checkClaude {
				return true
			}
		case "--session", "-s":
			if checkOpenCode {
				return true
			}
		case "--conversation":
			if checkAgy {
				return true
			}
		default:
			// Bundled short flags like -cp, -cr, -cs.
			if strings.HasPrefix(lower, "-") && !strings.HasPrefix(lower, "--") && len(lower) > 2 {
				shorts := lower[1:]
				if (checkClaude || checkOpenCode || checkAgy) && strings.ContainsRune(shorts, 'c') {
					return true
				}
				if checkClaude && strings.ContainsRune(shorts, 'r') {
					return true
				}
				if checkOpenCode && strings.ContainsRune(shorts, 's') {
					return true
				}
			}
		}
	}
	return false
}

// cmdStop ends a lease: with an ID it releases it as borrower if found in
// LeaseBook or revokes it via the local lender daemon; with no ID it lists
// active borrowed and lent leases and stops the only one or shows a quick
// picker when multiple are active.
func cmdStop(ctx context.Context, a *app, args []string) error {
	fs := a.flags("stop", "[lease-id]")
	peerName := fs.String("peer", "", "lender the borrowed lease is from")
	reason := fs.String("reason", "", "reason shown to the borrower when revoking as lender")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("stop takes at most one lease id")
	}
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if explicit["reason"] && explicit["peer"] {
		return usagef("--reason cannot be combined with --peer")
	}
	if len(pos) == 1 {
		if explicit["reason"] {
			return cmdRevoke(ctx, a, args)
		}
		if explicit["peer"] {
			return cmdRelease(ctx, a, args)
		}
		paths, err := a.resolvePaths()
		if err == nil {
			book := borrower.NewLeaseBook(paths.DataDir)
			if _, ok, _ := book.Find(pos[0]); ok {
				return cmdRelease(ctx, a, args)
			}
		}
		return cmdRevoke(ctx, a, args)
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	book := borrower.NewLeaseBook(paths.DataDir)

	type stopItem struct {
		borrowed *borrower.BorrowedLease
		lent     *daemon.LeaseSummary
	}
	var items []stopItem
	hasBorrowed, hasLent := false, false

	if !explicit["reason"] {
		filterPeerID := ""
		if *peerName != "" {
			peer, err := borrower.FindLender(paths.PeersPath(), *peerName, "")
			if err != nil {
				return err
			}
			filterPeerID = peer.ID
		}
		borrowed, err := book.Active(filterPeerID, "")
		if err != nil {
			return err
		}
		for i := range borrowed {
			l := borrowed[i]
			items = append(items, stopItem{borrowed: &l})
			hasBorrowed = true
		}
	}

	if !explicit["peer"] {
		lent, err := activeLentLeases(ctx, paths)
		switch {
		case err == nil:
			for i := range lent {
				l := lent[i]
				items = append(items, stopItem{lent: &l})
				hasLent = true
			}
		case !errors.Is(err, daemon.ErrDaemonNotRunning):
			return err
		}
	}

	if len(items) == 0 {
		return errors.New("no active leases to stop")
	}

	chosen := items[0]
	if len(items) > 1 {
		tag := hasBorrowed && hasLent
		opts := make([]string, len(items))
		for i, it := range items {
			if it.borrowed != nil {
				opts[i] = formatBorrowedOption(*it.borrowed, tag)
			} else {
				opts[i] = formatLentOption(*it.lent, tag)
			}
		}
		idx, err := a.pick("Active leases:", "Pick a lease to stop", opts, -1)
		if err != nil {
			return err
		}
		chosen = items[idx]
	}

	if chosen.borrowed != nil {
		return releaseBorrowedLease(ctx, a, paths, bcfg, book, *chosen.borrowed)
	}
	return revokeLease(ctx, a, paths, chosen.lent.ID, *reason)
}
