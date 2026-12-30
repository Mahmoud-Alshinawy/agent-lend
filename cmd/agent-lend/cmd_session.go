package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/mcp"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func (a *app) dialOptions(b config.BorrowerConfig) borrower.DialOptions {
	o := a.dial
	if o.Timeout == 0 {
		o.Timeout = b.ConnectTimeout.Std()
	}
	o.PreferTailscale = o.PreferTailscale || b.PreferTailscale
	return o
}

// sessionFlags are shared by request and open.
type sessionFlags struct {
	peer    *string
	allow   listFlag
	exec    *string
	mode    *string
	project *string
	model   *string
}

func addSessionFlags(fs *flag.FlagSet) *sessionFlags {
	sf := &sessionFlags{
		peer:    fs.String("peer", "", "lender to use (default: borrower.default_peer)"),
		exec:    fs.String("exec", "", "run this one prompt and exit instead of opening a chat"),
		mode:    fs.String("mode", string(gate.ModeAsk), "tool approval: ask, allowlist or auto"),
		project: fs.String("project", "", "project directory Claude works in (default: current directory)"),
		model:   fs.String("model", "", "model to request (default: the lender's choice)"),
	}
	fs.Var(&sf.allow, "allow", "extra directory the tools may use (repeatable)")
	return sf
}

func cmdRequest(ctx context.Context, a *app, args []string) error {
	fs := a.flags("request", "")
	sf := addSessionFlags(fs)
	agent := fs.String("agent", "claude", "agent to run: claude, codex, opencode, agy (experimental)")
	provider := fs.String("provider", "", "provider for opencode (must be in lender's allowed_opencode_providers)")
	weekly := fs.Float64("weekly", 0, "cap on the lender's weekly quota, in percent")
	fiveHour := fs.Float64("5h", 0, "cap on the lender's 5-hour quota, in percent")
	rawUSD := fs.String("usd", "", "USD budget, required for new OpenCode leases (minimum $0.01; incompatible with --5h, --weekly, --tokens, --turns and --allow-rollover)")
	turns := fs.Int64("turns", 0, "cap on total turns")
	tokens := fs.Int64("tokens", 0, "cap on total input+output tokens")
	hours := fs.Float64("hours", 0, "lease length in hours (default: the lender's default)")
	rollover := fs.Bool("allow-rollover", false, "keep the lease across the lender's weekly reset")
	private := fs.Bool("private", false, "ask the lender to keep the conversation only in the lease workspace")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	agentName := strings.ToLower(strings.TrimSpace(*agent))
	switch agentName {
	case "claude", "codex", "opencode", "agy", "antigravity":
	default:
		return usagef("unsupported agent %q (expected claude, codex, opencode, agy, or antigravity)", *agent)
	}
	mode := protocol.ModeChat
	if !explicit["agent"] && explicit["provider"] {
		agentName = "opencode"
		explicit["agent"] = true
	}
	usd, budget, err := parseLeaseUSD(agentName, mode, *rawUSD, explicit)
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

	env, err := a.sessionEnv(sf)
	if err != nil {
		return err
	}

	req := protocol.LeaseRequest{
		Agent:          agentName,
		Provider:       canonicalProvider(*provider),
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
	conn, err := borrower.Connect(ctx, env.peer, a.dialOptions(env.bcfg))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	interactive := *sf.exec == "" && (!hasAnyLeaseLimitFlag(explicit) || protocol.UsesUSD(agentName, mode))
	if err := a.prepareLease(ctx, conn, env.peer.Name, &req, explicit["agent"], interactive); err != nil {
		return err
	}

	a.waitingForApproval(req, env.peer.Name)
	approval, err := conn.RequestLease(ctx, req)
	if err != nil {
		return err
	}
	if err := env.book.Add(borrower.BorrowedLease{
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

func cmdOpen(ctx context.Context, a *app, args []string) error {
	fs := a.flags("open", "")
	sf := addSessionFlags(fs)
	leaseID := fs.String("lease", "", "lease to use (default: your newest lease from this lender)")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	env, err := a.sessionEnv(sf)
	if err != nil {
		return err
	}
	id := *leaseID
	if id == "" {
		active, err := env.book.Active(env.peer.ID, "")
		if err != nil {
			return err
		}
		active = chatLeases(active)
		switch {
		case len(active) == 0:
			return fmt.Errorf("no active lease from %s; run `agent-lend use` first", env.peer.Name)
		case len(active) == 1 || *sf.exec != "":
			id = active[0].LeaseID
		default:
			opts := make([]string, len(active))
			for i, l := range active {
				opts[i] = formatBorrowedOption(l, false)
			}
			idx, err := a.pick("Active sessions:", "Pick a session", opts, 0)
			if err != nil {
				return err
			}
			id = active[idx].LeaseID
		}
	}
	// Re-attach to the lease's last session so its conversation carries on.
	if l, ok, err := env.book.Find(id); err == nil && ok {
		if l.IsProxy() {
			if cmd := proxyResumeCommand(l); cmd != "" {
				return fmt.Errorf("native lease: resume with %s", cmd)
			}
			return errors.New("native lease: use the same borrower agent, lender and source to resume")
		}
		if l.EffectiveAgent() == "opencode" && (isOpenCodeZen(l.Provider) || isOpenCodeGo(l.Provider)) {
			return errors.New("OpenCode Console and Go require native mode")
		}
		env.sessionID = l.SessionID
	}
	conn, err := borrower.Connect(ctx, env.peer, a.dialOptions(env.bcfg))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return a.runSession(ctx, conn, env, id, sf)
}

type sessionEnv struct {
	paths   config.Paths
	bcfg    config.BorrowerConfig
	peer    config.Peer
	book    *borrower.LeaseBook
	project string
	mode    gate.Mode
	// sessionID re-attaches to an earlier session of the lease.
	sessionID string
	// historyID links a continued history entry across lease refreshes.
	historyID string
}

func (a *app) baseSessionEnv(sf *sessionFlags) (sessionEnv, error) {
	var env sessionEnv
	mode, err := gate.ParseMode(*sf.mode)
	if err != nil {
		return env, usageError{err.Error()}
	}
	env.mode = mode
	env.project = *sf.project
	if env.project == "" {
		if env.project, err = os.Getwd(); err != nil {
			return env, err
		}
	}
	if env.paths, err = a.resolvePaths(); err != nil {
		return env, err
	}
	if env.bcfg, err = loadBorrower(env.paths); err != nil {
		return env, err
	}
	env.book = borrower.NewLeaseBook(env.paths.DataDir)
	return env, nil
}

func (a *app) sessionEnv(sf *sessionFlags) (sessionEnv, error) {
	env, err := a.baseSessionEnv(sf)
	if err != nil {
		return env, err
	}
	if env.peer, err = a.resolveOrPickLender(env.paths.PeersPath(), *sf.peer, env.bcfg.DefaultPeer, *sf.exec == ""); err != nil {
		return env, err
	}
	return env, nil
}

func mcpOptions() mcp.Options { return mcp.Options{Version: version} }

func (a *app) runSession(ctx context.Context, conn *borrower.Conn, env sessionEnv, leaseID string, sf *sessionFlags) error {
	if *sf.exec == "" {
		fmt.Fprintf(a.err, "Connected to %s via %s. Type /exit to leave, /help for commands.\n", env.peer.Name, conn.Endpoint())
	}
	paths := env.paths
	sessionID := env.sessionID
	if *sf.exec != "" {
		// A one-off run gets its own conversation.
		sessionID = ""
	}
	if l, ok, _ := env.book.Find(leaseID); ok && protocol.UsesUSD(l.Agent, l.Mode) {
		st, err := conn.LeaseStatus(ctx, leaseID)
		if err != nil {
			return err
		}
		if st.Balance.Version != protocol.USDVersion || st.Balance.Limit != l.Balance.Limit || !strings.EqualFold(st.Provider, l.Provider) {
			return errors.New("incompatible USD lease; request a new lease with --new")
		}
		board := borrower.NewStatusBoard(l.PeerName, l.Agent)
		board.ApplyLeaseStatus(st)
		defer func() {
			a.printProxySummary(ctx, conn, l, board, borrower.ProxyStats{})
			_ = env.book.SetBalance(leaseID, board.Get().Balance)
		}()
	}
	startedAt := time.Now().UTC()
	hb := borrower.NewHistoryBook(paths.DataDir)
	leaseRec, hasLease, _ := env.book.Find(leaseID)
	histEntry := borrower.BorrowedSession{
		ID:             env.historyID,
		Agent:          leaseRec.EffectiveAgent(),
		Provider:       leaseRec.Provider,
		Mode:           protocol.ModeChat,
		PeerID:         env.peer.ID,
		PeerName:       env.peer.Name,
		LeaseID:        leaseID,
		Model:          firstNonEmpty(*sf.model, leaseRec.Model),
		WorkingDir:     env.project,
		StartedAt:      startedAt,
		LastUsedAt:     startedAt,
		LeaseExpiresAt: leaseRec.ExpiresAt,
		LeaseState:     "active",
		AgentSessionID: sessionID,
		ResumeKind:     borrower.ResumeLeaseOnly,
	}
	if histEntry.Agent == "claude" {
		histEntry.ResumeKind = borrower.ResumeChatSession
	}
	if !hasLease {
		histEntry.Agent = "claude"
		histEntry.ResumeKind = borrower.ResumeChatSession
	}

	res, err := borrower.RunSession(ctx, conn, borrower.SessionOptions{
		LeaseID:   leaseID,
		PeerName:  env.peer.Name,
		SessionID: sessionID,
		OnSession: func(id string) {
			if *sf.exec == "" {
				_ = env.book.SetSession(leaseID, id)
				histEntry.AgentSessionID = id
				histEntry.LastUsedAt = time.Now().UTC()
				if saved, uErr := hb.Upsert(histEntry); uErr == nil {
					histEntry = saved
				}
			}
		},
		ProjectDir:   env.project,
		AllowDirs:    sf.allow,
		Mode:         env.mode,
		Approver:     a.approver,
		AuditLogPath: paths.AuditLogPath(),
		AppPaths:     &paths,
		MCP:          mcpOptions(),
		ExecPrompt:   *sf.exec,
		Model:        *sf.model,
		Terminal:     a.terminal(),
	})
	if *sf.exec == "" {
		finishedAt := time.Now().UTC()
		histEntry.LastUsedAt = finishedAt
		if err != nil || (!res.Disconnected && (res.Reason != "" || res.Handoff != "")) {
			histEntry.LeaseState = "ended"
			histEntry.EndedAt = &finishedAt
		}
		_, _ = hb.Upsert(histEntry)
	}
	if err != nil {
		return err
	}
	switch {
	case res.Disconnected && *sf.exec == "":
		fmt.Fprintf(a.err, "Left the session. Lease %s is still active; `agent-lend use` continues the conversation.\n", sanitizeMenuText(leaseID))
	case res.Handoff != "":
		// The handoff notice already said why the session ended.
	case res.Reason != "":
		fmt.Fprintf(a.err, "Session ended: %s\n", sanitizeMenuText(res.Reason))
	}
	if res.ExitCode != 0 {
		return exitStatus{res.ExitCode}
	}
	return nil
}

func untilText(t *time.Time) string {
	if t == nil {
		return ""
	}
	return " until " + t.Local().Format("Mon 15:04")
}

func releaseBorrowedLease(ctx context.Context, a *app, paths config.Paths, bcfg config.BorrowerConfig, book *borrower.LeaseBook, lease borrower.BorrowedLease, summary bool) error {
	notified, err := releaseLeaseQuietly(ctx, a, paths, bcfg, book, lease, "released by borrower", summary)
	if err != nil {
		return err
	}
	if !notified {
		fmt.Fprintf(a.out, "Released lease %s here. The lender is offline; its side ends when the lease expires.\n", sanitizeMenuText(lease.LeaseID))
		return nil
	}
	fmt.Fprintf(a.out, "Released lease %s.\n", sanitizeMenuText(lease.LeaseID))
	return nil
}

// releaseLeaseQuietly ends a borrowed lease on its lender and forgets it here.
func releaseLeaseQuietly(ctx context.Context, a *app, paths config.Paths, bcfg config.BorrowerConfig, book *borrower.LeaseBook, lease borrower.BorrowedLease, reason string, summary bool) (notified bool, err error) {
	forget := func() error {
		if err := book.Remove(lease.LeaseID); err != nil {
			return err
		}
		_ = borrower.NewHistoryBook(paths.DataDir).MarkLeaseEnded(lease.LeaseID, time.Now())
		return nil
	}
	peer, err := borrower.FindLender(paths.PeersPath(), lease.PeerID, "")
	if err != nil {
		return false, err
	}
	conn, err := borrower.Connect(ctx, peer, a.dialOptions(bcfg))
	if err != nil {
		if errors.Is(err, borrower.ErrLenderUnreachable) {
			// An offline lender must not trap a lease here. Its side ends
			// on its own when the lease expires.
			return false, forget()
		}
		return false, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.ReleaseLease(ctx, lease.LeaseID, reason, summary); err != nil {
		return false, err
	}
	return true, forget()
}

func cmdRelease(ctx context.Context, a *app, args []string) error {
	fs := a.flags("release", "[lease-id]")
	peerName := fs.String("peer", "", "lender the lease is from")
	summary := fs.Bool("summary", false, "ask the lender for a written summary in the open session's handoff")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("release takes at most one lease id")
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

	var lease borrower.BorrowedLease
	if len(pos) == 1 {
		var ok bool
		lease, ok, err = book.Find(pos[0])
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("no matching lease to release")
		}
	} else {
		filterPeerID := ""
		if *peerName != "" {
			peer, err := borrower.FindLender(paths.PeersPath(), *peerName, "")
			if err != nil {
				return err
			}
			filterPeerID = peer.ID
		}
		active, err := book.Active(filterPeerID, "")
		if err != nil {
			return err
		}
		switch len(active) {
		case 0:
			return errors.New("no matching lease to release")
		case 1:
			lease = active[0]
		default:
			opts := make([]string, len(active))
			for i, l := range active {
				opts[i] = formatBorrowedOption(l, false)
			}
			idx, err := a.pick("Active borrowed leases:", "Pick a lease to release", opts, -1)
			if err != nil {
				return err
			}
			lease = active[idx]
		}
	}
	return releaseBorrowedLease(ctx, a, paths, bcfg, book, lease, *summary)
}
