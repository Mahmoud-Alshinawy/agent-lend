package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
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
	args, agentArgs, hasAgentArgs := splitAgentArgs(args)
	fs := a.flags("use", "[agent] [prompt] [-- agent args...]")
	sf := addSessionFlags(fs)
	peerID := fs.String("peer-id", "", "exact paired lender ID for a native session")
	agentFlag := fs.String("agent", "", "agent to run: claude, codex, opencode, agy (Gemini API, experimental with --chat)")
	provider := fs.String("provider", "", "OpenCode provider, or the fixed API provider for the selected source")
	sourceFlag := fs.String("source", "", "native borrowing source: subscription (percentage caps) or api-key (USD budget)")
	weekly := fs.Float64("weekly", 0, "cap on the lender's weekly quota, in percent")
	fiveHour := fs.Float64("5h", 0, "cap on the lender's 5-hour quota, in percent")
	rawUSD := fs.String("usd", "", "metered borrowing budget in USD (minimum $0.01; incompatible with --5h, --weekly, --tokens, --turns and --allow-rollover)")
	turns := fs.Int64("turns", 0, "cap on total turns")
	tokens := fs.Int64("tokens", 0, "stop after this many input+output tokens (the last response can exceed the limit)")
	hours := fs.Float64("hours", 0, "lease length in hours (default: the lender's default)")
	rollover := fs.Bool("allow-rollover", false, "keep the lease across the lender's weekly reset")
	private := fs.Bool("private", false, "ask the lender to keep the conversation only in the lease workspace")
	forceNew := fs.Bool("new", false, "request a fresh lease instead of resuming an active one")
	continueLast := fs.Bool("continue", false, "continue the named agent's latest local conversation (may include personal history shared with the lender)")
	chat := fs.Bool("chat", false, "run the lender's agent headless in agent-lend's chat (experimental for agy)")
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
		agentSpecified = true
		*sf.exec = pos[1]
	default:
		return usagef("use takes at most [agent] [prompt]")
	}

	agentName = canonicalAgent(agentName)
	if agentName == "agy" && !*chat && *sf.exec != "" {
		return usagef("use --chat for subscription chat or -- -p PROMPT for native Gemini API borrowing")
	}
	mode := protocol.ModeChat
	if !*chat && *sf.exec == "" {
		mode = protocol.ModeProxy
	}
	namedAgent := agentSpecified
	if !agentSpecified && (explicit["provider"] || mode == protocol.ModeProxy && explicit["usd"] && !explicit["source"]) {
		agentName = "opencode"
		agentSpecified = true
	}
	if *continueLast {
		if !namedAgent || mode != protocol.ModeProxy || hasAgentArgs || explicit["exec"] {
			return usagef("--continue requires a native agent without a prompt, --chat or extra agent arguments (for example, agent-lend use claude --continue)")
		}
		agentArgs = continueArgs(agentName)
	}
	providerName := canonicalProvider(*provider)
	source, err := parseBorrowSource(agentName, mode, providerName, *sourceFlag, explicit["source"])
	if err != nil {
		return err
	}
	if mode == protocol.ModeProxy && providerName != "" && source == "" && (agentName == "claude" || agentName == "codex") {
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
	if wireAgent == openCodeGo && (explicit["tokens"] || explicit["turns"]) {
		return usagef("OpenCode Go uses percentage caps with --5h and --weekly")
	}
	if fixedProvider != "" {
		providerName = fixedProvider
	}
	usesUSD := protocol.UsesUSD(wireAgent, mode)
	usd, budget, err := parseLeaseUSD(wireAgent, mode, *rawUSD, explicit)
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
	if usd < 0 || *hours < 0 || *turns < 0 || *tokens < 0 {
		return usagef("--usd, --hours, --turns, and --tokens must not be negative")
	}

	if *bar && *noBar {
		return usagef("pass either --bar or --no-bar, not both")
	}

	env, err := a.baseSessionEnv(sf)
	if err != nil {
		return err
	}

	wantsFresh := *forceNew
	for _, f := range []string{"weekly", "5h", "usd", "turns", "tokens", "hours", "allow-rollover", "private", "provider"} {
		if f == "provider" && (usesUSD || wireAgent == openCodeGo) {
			continue
		}
		if explicit[f] {
			wantsFresh = true
			break
		}
	}

	// Proxy mode is the default: the borrower's own agent CLI talks to the
	// lender's account. --chat and one-shot prompts use the chat.
	proxy := !*chat && *sf.exec == "" && (!agentSpecified || proxyCapable(agentName))

	if explicit["peer-id"] && (!proxy || explicit["peer"] || *peerID == "") {
		return usagef("--peer-id requires a nonempty ID in native mode without --peer")
	}
	if !proxy && hasAgentArgs {
		return usagef("arguments after -- go to the agent CLI, which only runs in proxy mode (without --chat or a prompt)")
	}
	if proxy {
		if explicit["usd"] && !usesUSD && (agentName == "claude" || agentName == "codex") {
			return usagef("--usd caps need --chat or --source api-key for native %s borrowing", agentName)
		}
		for _, f := range []string{"usd", "turns"} {
			if explicit[f] && !usesUSD {
				return usagef("--%s caps need --chat; proxy leases are capped with --5h, --weekly or --tokens", f)
			}
		}
		switch {
		case explicit["peer-id"]:
			env.peer, err = client.FindLenderByID(env.paths.PeersPath(), *peerID)
		case *sf.peer != "":
			env.peer, err = client.FindLender(env.paths.PeersPath(), *sf.peer, "")
		case *continueLast || hasContinueEquivalentArg(agentName, agentSpecified, agentArgs):
			// A picker default can be accepted on EOF. Require an explicit
			// destination if more than one lender could receive history.
			env.peer, err = client.FindLender(env.paths.PeersPath(), "", "")
		}
		if err != nil {
			return err
		}
		return a.useProxy(ctx, env, proxyRun{
			agent:          agentName,
			agentSpecified: agentSpecified,
			agentArgs:      agentArgs,
			wantsFresh:     wantsFresh,
			interactive:    !hasLimit || usesUSD,
			pickSource:     source == "" && !explicit["provider"] && !explicit["allow-rollover"] && !*continueLast && !hasLimit && a.canUseRawPicker(),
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
				Private:        *private,
				RequestedModel: *sf.model,
				WorkdirHint:    env.project,
			},
		})
	}

	if !wantsFresh {
		filterPeerID := ""
		if *sf.peer != "" {
			peer, err := client.FindLender(env.paths.PeersPath(), *sf.peer, "")
			if err != nil {
				return err
			}
			filterPeerID = peer.ID
		}
		filterAgent := ""
		if agentSpecified {
			filterAgent = agentName
		}
		candidates, err := env.book.Active(filterPeerID, filterAgent)
		candidates = chatLeases(candidates)
		if providerName != "" {
			filtered := candidates[:0]
			for _, l := range candidates {
				if strings.EqualFold(l.Provider, providerName) {
					filtered = append(filtered, l)
				}
			}
			candidates = filtered
		}
		if err == nil && len(candidates) > 0 {
			chosen, err := a.chooseSession(env.paths.PeersPath(), *sf.peer, candidates, *sf.exec == "")
			if err != nil {
				return err
			}
			if chosen != nil {
				peer, pErr := client.FindLender(env.paths.PeersPath(), chosen.PeerID, "")
				if pErr != nil {
					// Orphaned lease for an unpaired lender; remove it cleanly.
					_ = env.book.Remove(chosen.LeaseID)
				} else {
					conn, cErr := client.Connect(ctx, peer, a.dialOptions(env.bcfg))
					if cErr != nil {
						return cErr
					}
					st, stErr := conn.LeaseStatus(ctx, chosen.LeaseID)
					if stErr == nil && (st.State == protocol.LeaseActive || st.State == protocol.LeasePaused) {
						defer func() { _ = conn.Close() }()
						env.peer = peer
						env.sessionID = chosen.SessionID
						return a.runSession(ctx, conn, env, chosen.LeaseID, sf)
					}
					_ = conn.Close()
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if stErr != nil && !strings.Contains(strings.ToLower(stErr.Error()), "lease not found") {
						return stErr
					}
					// Stale lease on lender; remove from local book and request a fresh one.
					_ = env.book.Remove(chosen.LeaseID)
					fmt.Fprintf(a.err, "Previous %s lease on %s has ended; starting a new one.\n", sanitizeMenuText(chosen.EffectiveAgent()), sanitizeMenuText(peer.Name))
					if !agentSpecified {
						agentName = chosen.EffectiveAgent()
					}
				}
			}
		}
	}

	peer, err := a.resolveOrPickLender(env.paths.PeersPath(), *sf.peer, env.bcfg.DefaultPeer, *sf.exec == "")
	if err != nil {
		return err
	}
	env.peer = peer

	req := protocol.LeaseRequest{
		Agent:          agentName,
		Provider:       providerName,
		WeeklyPct:      *weekly,
		FiveHourPct:    *fiveHour,
		MaxUSD:         usd,
		Budget:         budget,
		MaxTurns:       *turns,
		MaxTokens:      *tokens,
		MaxHours:       *hours,
		AllowRollover:  *rollover,
		Private:        *private,
		RequestedModel: *sf.model,
		WorkdirHint:    env.project,
	}
	conn, err := client.Connect(ctx, env.peer, a.dialOptions(env.bcfg))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	interactive := *sf.exec == "" && (!hasAnyLeaseLimitFlag(explicit) || protocol.UsesUSD(agentName, mode))
	if err := a.prepareLease(ctx, conn, env.peer.Name, &req, agentSpecified, interactive); err != nil {
		return err
	}

	a.waitingForApproval(req, env.peer.Name)
	approval, err := conn.RequestLease(ctx, req)
	if err != nil {
		return err
	}
	if err := env.book.Add(client.BorrowedLease{
		LeaseID:   approval.LeaseID,
		PeerID:    env.peer.ID,
		PeerName:  env.peer.Name,
		Agent:     canonicalAgent(approval.Agent),
		Provider:  req.Provider,
		Balance:   protocol.Balance{Version: approval.USDVersion, Limit: approval.Budget},
		GrantedAt: time.Now().UTC(),
		ExpiresAt: approval.ExpiresAt,
	}); err != nil {
		return err
	}
	fmt.Fprintf(a.err, "Lease %s approved%s.\n", sanitizeMenuText(approval.LeaseID), untilText(approval.ExpiresAt))
	a.adoptLeaseModel(sf, approval)
	return a.runSession(ctx, conn, env, approval.LeaseID, sf)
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
		_, callErr := service.Call(probeCtx, paths, service.ControlRequest{Op: service.OpStatus})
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
	summary := fs.Bool("summary", false, "ask the lender for a written summary in the open session's handoff")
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
	if explicit["reason"] && (explicit["peer"] || explicit["summary"]) {
		return usagef("--reason cannot be combined with --peer or --summary")
	}
	if len(pos) == 1 {
		if explicit["reason"] {
			return cmdRevoke(ctx, a, args)
		}
		if explicit["peer"] || explicit["summary"] {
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

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	book := client.NewLeaseBook(paths.DataDir)

	type stopItem struct {
		borrowed *client.BorrowedLease
		lent     *service.LeaseSummary
	}
	var items []stopItem
	hasBorrowed, hasLent := false, false

	if !explicit["reason"] {
		filterPeerID := ""
		if *peerName != "" {
			peer, err := client.FindLender(paths.PeersPath(), *peerName, "")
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

	if !explicit["peer"] && !explicit["summary"] {
		lent, err := activeLentLeases(ctx, paths)
		switch {
		case err == nil:
			for i := range lent {
				l := lent[i]
				items = append(items, stopItem{lent: &l})
				hasLent = true
			}
		case !errors.Is(err, service.ErrDaemonNotRunning):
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
		return releaseBorrowedLease(ctx, a, paths, bcfg, book, *chosen.borrowed, *summary)
	}
	return revokeLease(ctx, a, paths, chosen.lent.ID, *reason)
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

// chatLeases drops leases that require the native CLI.
func chatLeases(in []client.BorrowedLease) []client.BorrowedLease {
	out := in[:0:0]
	for _, l := range in {
		if !l.IsProxy() && !(l.EffectiveAgent() == "opencode" && (isOpenCodeGo(l.Provider) || isOpenCodeZen(l.Provider))) {
			out = append(out, l)
		}
	}
	return out
}
