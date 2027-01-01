package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// splitAgentArgs splits argv at the first "--": what follows goes to the
// agent CLI untouched.
func splitAgentArgs(args []string) (own, agent []string, found bool) {
	for i, a := range args {
		if a == "--" {
			return args[:i:i], append([]string(nil), args[i+1:]...), true
		}
	}
	return args, nil, false
}

// continueArgs is opt-in. Resuming a lease alone must never load a personal
// conversation and forward it through the lender.
func continueArgs(agent string) []string {
	if agent == "codex" {
		return []string{"resume", "--last"}
	}
	return []string{"--continue"}
}

// proxyAgents are the agents whose real CLI runs on the borrower.
func proxyCapable(agent string) bool {
	switch agent {
	case "claude", "codex", "opencode", "agy":
		return true
	}
	return false
}

// errLenderTooOld is the one answer for lenders without proxy mode.
func errLenderTooOld(lender string) error {
	return fmt.Errorf("%s's agent-lend is too old for proxy mode: the lender needs to update agent-lend", sanitizeMenuText(lender))
}

// proxyRun is the parsed state of a proxy-mode `use`.
type proxyRun struct {
	agent          string
	agentSpecified bool
	agentArgs      []string
	// prompt makes this a one-off run: nothing is asked on the terminal and the
	// agent CLI answers it without its own UI.
	prompt string
	// asks is set when there is a terminal for choosing a lease or lender.
	asks           bool
	req            protocol.LeaseRequest
	wantsFresh     bool
	interactive    bool
	pickSource     bool
	source         borrowSource
	bar, noBar     bool
	historyID      string
	historySession string
}

// args are the arguments for the agent CLI, which for a one-off run depend on
// the agent whose lease was picked.
func (r proxyRun) args(agent string) []string {
	if r.prompt != "" {
		return promptArgs(agent, r.prompt)
	}
	return append([]string(nil), r.agentArgs...)
}

// passesText reports whether the agent CLI must be started without a .cmd file.
func (r proxyRun) passesText() bool {
	return r.prompt != "" || borrower.PassesText(r.agentArgs)
}

// promptArgs runs one prompt with an agent's own non-interactive command. The
// prompt can't be read as a flag or subcommand: it follows "--", or for agy,
// which has no "--", is joined to its flag. Permission flags are never added,
// so the CLI allows what the borrower's own settings allow.
func promptArgs(agent, prompt string) []string {
	switch agent {
	case "codex":
		return []string{"exec", "--", prompt}
	case "opencode":
		return []string{"run", "--", prompt}
	case "agy":
		if strings.HasPrefix(prompt, "-") {
			// agy refuses a prompt that looks like one of its flags.
			prompt = " " + prompt
		}
		return []string{"--print=" + prompt}
	default:
		return []string{"--print", "--", prompt}
	}
}

// useProxy creates or resumes a proxy lease and runs the agent CLI.
func (a *app) useProxy(ctx context.Context, env sessionEnv, r proxyRun) error {
	if r.agent == "opencode" {
		if err := borrower.ValidateOpenCodeArgs(r.agentArgs); err != nil {
			return err
		}
	}
	if r.agentSpecified {
		if err := a.checkAgentCLI(r.agent, r); err != nil {
			return err
		}
	}

	var (
		conn  *borrower.Conn
		lease borrower.BorrowedLease
		st    protocol.LeaseStatus
		err   error
	)
	if !r.wantsFresh {
		conn, lease, st, err = a.resumeProxyLease(ctx, env, r)
		if err != nil {
			return err
		}
		if conn == nil && lease.LeaseID != "" {
			// A stale lease can only be replaced on its own lender and source.
			env.peer, err = borrower.FindLenderByID(env.paths.PeersPath(), lease.PeerID)
			if err != nil {
				return err
			}
			r.agent, r.agentSpecified = lease.EffectiveAgent(), true
			r.source, _ = borrowedSource(lease)
			r.req.Agent, r.req.Provider = r.agent, lease.Provider
			r.pickSource = false
		}
	}
	if conn == nil {
		peer := env.peer
		if peer.ID == "" {
			peer, err = a.resolveOrPickLender(env.paths.PeersPath(), "", env.bcfg.DefaultPeer, r.asks)
			if err != nil {
				return err
			}
			env.peer = peer
		}
		conn, lease, st, err = a.acquireProxyLease(ctx, env, peer, r, a.waitingForApproval)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.err, "Lease %s approved%s.\n", sanitizeMenuText(lease.LeaseID), untilText(lease.ExpiresAt))
	}
	defer func() { _ = conn.Close() }()
	return a.runProxy(ctx, conn, env, lease, st, r)
}

// acquireProxyLease connects to peer and requests a new proxy-mode lease,
// verifying the granted billing source and saving it in the lease book.
// waiting runs once the request is about to be sent for approval.
func (a *app) acquireProxyLease(ctx context.Context, env sessionEnv, peer config.Peer, r proxyRun, waiting func(protocol.LeaseRequest, string)) (*borrower.Conn, borrower.BorrowedLease, protocol.LeaseStatus, error) {
	var none borrower.BorrowedLease
	conn, err := borrower.Connect(ctx, peer, a.dialOptions(env.bcfg))
	if err != nil {
		return nil, none, protocol.LeaseStatus{}, err
	}
	fail := func(err error) error {
		_ = conn.Close()
		return err
	}
	agent, req, err := a.prepareProxyRequest(ctx, conn, peer.Name, r)
	if err != nil {
		return nil, none, protocol.LeaseStatus{}, fail(err)
	}
	if !r.agentSpecified {
		if agent == "opencode" {
			if err := borrower.ValidateOpenCodeArgs(r.agentArgs); err != nil {
				return nil, none, protocol.LeaseStatus{}, fail(err)
			}
		}
		if err := a.checkAgentCLI(agent, r); err != nil {
			return nil, none, protocol.LeaseStatus{}, fail(err)
		}
	}
	if agent == "agy" {
		if err := a.prepareAgyProxy(ctx, &req, r.args(agent)); err != nil {
			return nil, none, protocol.LeaseStatus{}, fail(err)
		}
	}
	waiting(req, peer.Name)
	approval, err := conn.RequestLease(ctx, req)
	if err != nil {
		return nil, none, protocol.LeaseStatus{}, fail(err)
	}
	if approval.Mode != protocol.ModeProxy {
		// An old lender granted a chat lease: give it back.
		_ = conn.ReleaseLease(ctx, approval.LeaseID, "proxy mode unsupported")
		return nil, none, protocol.LeaseStatus{}, fail(errLenderTooOld(peer.Name))
	}
	nativePaidProvider := req.Agent == "opencode" && agent != req.Agent
	if canonicalAgent(approval.Agent) != req.Agent || approval.USDVersion != req.USDVersion ||
		approval.Budget != req.Budget || req.Agent == openCodeGo && req.RequestedModel != "" && approval.Model != req.RequestedModel ||
		nativePaidProvider && strings.TrimSpace(approval.Model) == "" {
		_ = conn.ReleaseLease(ctx, approval.LeaseID, "unexpected billing source")
		return nil, none, protocol.LeaseStatus{}, fail(errProxyBilling)
	}
	lease := borrower.BorrowedLease{
		LeaseID:   approval.LeaseID,
		PeerID:    peer.ID,
		PeerName:  peer.Name,
		Agent:     agent,
		GrantedAt: time.Now().UTC(),
		ExpiresAt: approval.ExpiresAt,
		Mode:      protocol.ModeProxy,
		Provider:  req.Provider,
		Model:     approval.Model,
		Balance:   protocol.Balance{Version: approval.USDVersion, Limit: approval.Budget},
		// Models pin the CLI to what the lender allows.
		AllowedModels: approval.AllowedModels,
	}
	st, err := conn.LeaseStatus(ctx, lease.LeaseID)
	if err == nil {
		err = validateProxyBilling(lease, st)
	}
	if err != nil {
		_ = conn.ReleaseLease(ctx, lease.LeaseID, "could not verify billing source")
		return nil, none, protocol.LeaseStatus{}, fail(err)
	}
	if err := env.book.Add(lease); err != nil {
		_ = conn.ReleaseLease(ctx, lease.LeaseID, "could not save lease")
		return nil, none, protocol.LeaseStatus{}, fail(err)
	}
	return conn, lease, st, nil
}

// checkAgentCLI fails before the lender is asked if the agent CLI is missing or
// can't be given this run's prompt.
func (a *app) checkAgentCLI(agent string, r proxyRun) error {
	path, err := a.findCLI(agent)
	if err != nil {
		return a.notInstalled(agent)
	}
	if r.passesText() {
		_, err = borrower.WithoutShim(borrower.LaunchSpec{Path: path})
	}
	return err
}

func (a *app) notInstalled(agent string) error {
	fmt.Fprintf(a.err, "%s is not installed on this machine. Install it with:\n  %s\n", agent, borrower.InstallHint(agent))
	return exitStatus{1}
}

// proxySupported checks the lender's agents.list for proxy mode.
func proxySupported(l lendableAgents, lender, agent, provider string) error {
	if l == nil {
		return errLenderTooOld(lender)
	}
	ag, ok := l.find(agent)
	if !ok {
		return fmt.Errorf("%s: lender doesn't offer this agent", agent)
	}
	if !containsFold(ag.Modes, protocol.ModeProxy) {
		if len(ag.Modes) == 0 {
			return errLenderTooOld(lender)
		}
		return fmt.Errorf("%s can't lend %s; its agent-lend offers only chat mode, which was removed", sanitizeMenuText(lender), agent)
	}
	if agent == "opencode" && !containsFold(ag.ProxyProviders, provider) {
		return fmt.Errorf("opencode provider %q has no proxy endpoint on %s", sanitizeMenuText(provider), sanitizeMenuText(lender))
	}
	return nil
}

func containsFold(list []string, want string) bool {
	for _, s := range list {
		if strings.EqualFold(s, want) {
			return true
		}
	}
	return false
}

// resumeProxyLease reconnects to the selected active proxy lease.
func (a *app) resumeProxyLease(ctx context.Context, env sessionEnv, r proxyRun) (*borrower.Conn, borrower.BorrowedLease, protocol.LeaseStatus, error) {
	var noStatus protocol.LeaseStatus
	peerID := env.peer.ID
	agent := ""
	if r.agentSpecified {
		agent = r.agent
	}
	candidates, err := env.book.Active(peerID, agent)
	if err != nil {
		return nil, borrower.BorrowedLease{}, noStatus, err
	}
	eligible := candidates[:0]
	for _, l := range candidates {
		if !r.matchesLease(l) {
			continue
		}
		if !r.agentSpecified {
			if _, err := borrower.FindAgentCLI(l.EffectiveAgent()); err != nil {
				continue
			}
		}
		eligible = append(eligible, l)
	}
	chosen, err := a.chooseSession(env.paths.PeersPath(), peerID, eligible, r.asks)
	if err != nil || chosen == nil {
		return nil, borrower.BorrowedLease{}, noStatus, err
	}
	l := *chosen
	if !r.agentSpecified {
		if err := a.checkAgentCLI(l.EffectiveAgent(), r); err != nil {
			return nil, borrower.BorrowedLease{}, noStatus, err
		}
	}
	peer, err := borrower.FindLenderByID(env.paths.PeersPath(), l.PeerID)
	if err != nil {
		return nil, borrower.BorrowedLease{}, noStatus, err
	}
	l.PeerName = peer.Name
	conn, err := borrower.Connect(ctx, peer, a.dialOptions(env.bcfg))
	if err != nil {
		return nil, borrower.BorrowedLease{}, noStatus, err
	}
	st, err := conn.LeaseStatus(ctx, l.LeaseID)
	if err == nil && (st.State == protocol.LeaseActive || st.State == protocol.LeasePaused) {
		if err := validateProxyBilling(l, st); err != nil {
			_ = conn.Close()
			return nil, borrower.BorrowedLease{}, noStatus, err
		}
		fmt.Fprintf(a.err, "Resuming %s lease %s on %s.\n", l.EffectiveAgent(), sanitizeMenuText(l.LeaseID), sanitizeMenuText(peer.Name))
		return conn, l, st, nil
	}
	_ = conn.Close()
	if ctx.Err() != nil {
		return nil, borrower.BorrowedLease{}, noStatus, ctx.Err()
	}
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "lease not found") {
		return nil, borrower.BorrowedLease{}, noStatus, err
	}
	_ = env.book.Remove(l.LeaseID)
	fmt.Fprintf(a.err, "Previous %s lease on %s has ended; starting a new one.\n", l.EffectiveAgent(), sanitizeMenuText(peer.Name))
	return nil, l, noStatus, nil
}

func (r proxyRun) matchesLease(l borrower.BorrowedLease) bool {
	if !l.IsProxy() || r.agentSpecified && r.agent != l.EffectiveAgent() ||
		r.req.Provider != "" && !strings.EqualFold(l.Provider, r.req.Provider) {
		return false
	}
	want := r.source
	if want == "" {
		want = defaultBorrowSource(l.EffectiveAgent())
	}
	have, ok := borrowedSource(l)
	return ok && have == want
}

var errProxyBilling = errors.New("lender lease billing source does not match the requested source")

func validateProxyBilling(l borrower.BorrowedLease, st protocol.LeaseStatus) error {
	source, ok := borrowedSource(l)
	if !ok {
		return errProxyBilling
	}
	wireAgent, _ := source.route(l.EffectiveAgent())
	if canonicalAgent(st.Agent) != wireAgent || !strings.EqualFold(st.Provider, l.Provider) ||
		st.Balance.Version != l.Balance.Version || st.Balance.Limit != l.Balance.Limit {
		return errProxyBilling
	}
	if source == sourceSubscription && (st.MaxUSD != 0 || st.Balance != (protocol.Balance{})) {
		return errProxyBilling
	}
	if st.Mode != protocol.ModeProxy && (st.Mode != "" || wireAgent == openCodeGo || source == sourceAPIKey) {
		return errProxyBilling
	}
	return nil
}

// runProxy starts the loopback proxy and runs the agent CLI on a lease.
func (a *app) runProxy(ctx context.Context, conn *borrower.Conn, env sessionEnv, lease borrower.BorrowedLease, st protocol.LeaseStatus, r proxyRun) error {
	agent := lease.EffectiveAgent()
	board := borrower.NewStatusBoard(lease.PeerName, agent)
	board.ApplyLeaseStatus(st)
	if st.ExpiresAt != nil {
		lease.ExpiresAt = st.ExpiresAt
	}
	if board.Get().Ended || lease.Expired(time.Now()) {
		return errors.New("lease has ended")
	}

	launchAgent := agent
	if agent == "opencode" && lease.Provider == openCodeGo {
		launchAgent = openCodeGo
	}
	if agent == "agy" {
		if err := borrower.CheckAgy(ctx); err != nil {
			return err
		}
	}
	if r.req.RequestedModel == "" && (agent == "opencode" || lease.Balance.Version != 0 && agent != "agy") {
		r.req.RequestedModel = lease.Model
	}
	wire, err := borrower.LaunchWire(launchAgent, lease.Provider)
	if err != nil {
		return err
	}
	link, err := a.linkLender(conn, env, lease)
	if err != nil {
		return err
	}
	defer func() { _ = link.Close() }()
	px, err := borrower.StartLocalProxy(borrower.LocalProxyOptions{Link: link, LeaseID: lease.LeaseID, Agent: launchAgent, Wire: wire, Board: board})
	if err != nil {
		return err
	}
	defer func() { _ = px.Close() }()

	evCtx, stopEvents := context.WithCancel(ctx)
	defer stopEvents()
	go followLeaseEvents(evCtx, link, lease.LeaseID, board)

	self, _ := os.Executable()
	cwd := env.project
	agentArgs := r.args(agent)
	recordHistory := true
	sessionID := r.historySession
	resumeKind := ""
	if sessionID != "" {
		resumeKind = borrower.ResumeSessionID
	}
	switch agent {
	case "claude":
		recOK, inject, existing, kind := claudeSessionMode(agentArgs)
		recordHistory = recOK
		if inject {
			if uuid, err := borrower.NewUUIDv4(); err == nil {
				agentArgs = append([]string{"--session-id", uuid}, agentArgs...)
				sessionID = uuid
				resumeKind = borrower.ResumeSessionID
			}
		} else {
			if existing != "" {
				sessionID = existing
			}
			if kind != "" {
				resumeKind = kind
			}
		}
	case "opencode":
		if id := extractFlagArg(agentArgs, "--session", "-s"); id != "" {
			sessionID = id
			resumeKind = borrower.ResumeSessionID
		}
	case "agy":
		if id := extractFlagArg(agentArgs, "--conversation", "--resume"); id != "" {
			sessionID = id
			resumeKind = borrower.ResumeSessionID
		}
	}

	params := borrower.LaunchParams{
		Agent:         launchAgent,
		Provider:      lease.Provider,
		ProxyURL:      px.URL(),
		Secret:        px.Secret(),
		StatusAddr:    px.Addr(),
		StatusKey:     px.StatusKey(),
		SelfExe:       self,
		LenderName:    lease.PeerName,
		AgentArgs:     agentArgs,
		AllowedModels: lease.AllowedModels,
		Model:         r.req.RequestedModel,
		LeaseModel:    lease.Model,
		StateDir:      env.paths.DataDir,
		Cwd:           cwd,
		BaseEnv:       os.Environ(),
	}
	if agent == "claude" {
		params.StatusLine = borrower.DecideClaudeStatusLine(cwd, agentArgs, os.Getenv)
	}
	spec, err := borrower.BuildLaunch(params)
	if errors.Is(err, borrower.ErrAgentNotInstalled) {
		return a.notInstalled(agent)
	}
	if err != nil {
		return err
	}
	if spec.Wire != wire {
		return errProxyBilling
	}
	if r.passesText() {
		if spec, err = borrower.WithoutShim(spec); err != nil {
			return err
		}
	}

	// A one-off run prints an answer, so there is no screen to keep a bar on.
	showBar := !spec.NativeStatus && r.prompt == ""
	if r.bar {
		showBar = true
	}
	if r.noBar {
		showBar = false
	}
	term := borrower.StdTerminal()
	a.printProxyBanner(lease, board.Get(), px, spec, showBar && term.IsTerminal())

	startedAt := time.Now().UTC()
	hb := borrower.NewHistoryBook(env.paths.DataDir)
	source, _ := borrowedSource(lease)
	histEntry := borrower.BorrowedSession{
		ID:             firstNonEmpty(r.historyID, env.historyID),
		Agent:          agent,
		Provider:       lease.Provider,
		Source:         string(source),
		Mode:           protocol.ModeProxy,
		PeerID:         lease.PeerID,
		PeerName:       lease.PeerName,
		LeaseID:        lease.LeaseID,
		Model:          firstNonEmpty(r.req.RequestedModel, lease.Model),
		WorkingDir:     cwd,
		StartedAt:      startedAt,
		LastUsedAt:     startedAt,
		LeaseExpiresAt: lease.ExpiresAt,
		LeaseState:     "active",
		AgentSessionID: sessionID,
		ResumeKind:     resumeKind,
	}
	if recordHistory {
		if saved, err := hb.Upsert(histEntry); err == nil {
			histEntry = saved
		}
	}

	code, runErr := borrower.RunWrapped(ctx, borrower.WrapOptions{
		Term:  term,
		Spec:  spec,
		Dir:   cwd,
		Board: board,
		Bar:   showBar,
	})
	stopEvents()
	stats := px.Stats()
	a.printProxySummary(ctx, link.Conn(), lease, board, stats)
	finalStatus := board.Get()
	if finalStatus.Balance.Version != 0 {
		_ = env.book.SetBalance(lease.LeaseID, finalStatus.Balance)
	}
	if recordHistory {
		finishedAt := time.Now().UTC()
		histEntry.LastUsedAt = finishedAt
		histEntry.LeaseExpiresAt = lease.ExpiresAt
		if finalStatus.Ended || lease.Expired(finishedAt) {
			histEntry.LeaseState = "ended"
			histEntry.EndedAt = &finishedAt
		}
		histEntry.Usage = borrower.SessionUsage{
			Requests:     stats.Requests,
			InputTokens:  stats.InputTokens,
			OutputTokens: stats.OutputTokens,
			UsedUSD:      finalStatus.Balance.Spent().Float64(),
			FiveHourPct:  finalStatus.UsedPct,
			WeeklyPct:    finalStatus.UsedWeeklyPct,
		}
		switch agent {
		case "codex":
			if captured := borrower.CaptureCodexRollout(envLookup(spec.Env, "CODEX_HOME"), startedAt); captured != "" {
				histEntry.AgentSessionID = captured
				histEntry.ResumeKind = borrower.ResumeSessionID
			} else if histEntry.ResumeKind == "" {
				histEntry.ResumeKind = borrower.ResumeCWDLatest
			}
		case "opencode":
			if capturedID, capturedTitle := borrower.CaptureOpenCodeSession(ctx, spec.Path, spec.Env, cwd, startedAt); capturedID != "" {
				histEntry.AgentSessionID = capturedID
				histEntry.ResumeKind = borrower.ResumeSessionID
				if capturedTitle != "" {
					histEntry.Title = capturedTitle
				}
			} else if histEntry.ResumeKind == "" {
				histEntry.ResumeKind = borrower.ResumeCWDLatest
			}
		case "agy":
			if histEntry.ResumeKind == "" {
				histEntry.ResumeKind = borrower.ResumeCWDLatest
			}
		}
		_, _ = hb.Upsert(histEntry)
	}
	if runErr != nil {
		return runErr
	}
	if code != 0 {
		return exitStatus{code}
	}
	return nil
}

// followLeaseEvents folds the lender's lease messages into the board.
func followLeaseEvents(ctx context.Context, link *borrower.LenderLink, leaseID string, board *borrower.StatusBoard) {
	for {
		var up borrower.LinkUpdate
		select {
		case <-ctx.Done():
			return
		case up = <-link.Updates():
		}
		switch up.State {
		case borrower.LinkLost:
			board.ApplyConnection(false)
			continue
		case borrower.LinkRestored:
			board.ApplyConnection(true)
			board.ApplyLeaseStatus(up.Status)
			continue
		case borrower.LinkOver:
			board.ApplyRevoke(up.Reason)
			continue
		}
		env := up.Event
		switch env.Type {
		case protocol.MsgLeaseUsage, protocol.MsgLeaseStatus:
			var st protocol.LeaseStatus
			if json.Unmarshal(env.Payload, &st) == nil && st.LeaseID == leaseID {
				board.ApplyLeaseStatus(st)
			}
		case protocol.MsgLeasePause:
			var p protocol.LeasePause
			if json.Unmarshal(env.Payload, &p) == nil && p.LeaseID == leaseID {
				board.ApplyPause(p)
			}
		case protocol.MsgLeaseRevoke:
			var rv protocol.LeaseRevoke
			if json.Unmarshal(env.Payload, &rv) == nil && rv.LeaseID == leaseID {
				board.ApplyRevoke(rv.Reason)
			}
		}
	}
}

func (a *app) printProxyBanner(lease borrower.BorrowedLease, st borrower.ProxyStatus, px *borrower.LocalProxy, spec borrower.LaunchSpec, bar bool) {
	agent := lease.EffectiveAgent()
	fmt.Fprintf(a.err, "\n%s %s from %s\n", borrower.Badge, agent, st.Lender)
	fmt.Fprintf(a.err, "  %s\n", borrower.FormatStatusLine(st, time.Now()))
	fmt.Fprintf(a.err, "  Your %s runs here; its API calls go through %s to %s's account.\n", agent, px.Addr(), st.Lender)
	if agent == "agy" {
		fmt.Fprintln(a.err, "  Gemini Developer API billing. The lender sees prompts, replies and any file contents sent by tools.")
	} else {
		fmt.Fprintf(a.err, "  Your own %s login is not used. The lender sees prompts, replies and any history or file contents sent by the agent.\n", agent)
	}
	fmt.Fprintf(a.err, "  Resuming a lease alone loads no history. The latest local conversation may be personal. If continued, its history may be shared with %s (ID %s).\n", st.Lender, borrower.CleanText(lease.PeerID, 80))
	if st.MaxTokens > 0 {
		fmt.Fprintln(a.err, "  Input is estimated from encoded text. Provider overhead can push final usage over the token limit.")
	}
	if lease.Provider == openCodeGo {
		fmt.Fprintln(a.err, "  OpenCode Go subscription. Caps are percentages of the lender's 5-hour and weekly quota.")
	} else if lease.Balance.Version != 0 && agent != "agy" {
		fmt.Fprintf(a.err, "  %s API usage draws from the lease's USD budget.\n", sanitizeMenuText(borrowProviderLabel(lease.Provider)))
	} else if agent == "claude" || agent == "codex" {
		fmt.Fprintln(a.err, "  Lease percentages are estimates against the full account quota. Concurrent use of the lender's account can count toward your cap.")
	}
	switch {
	case spec.NativeStatus && !bar:
		fmt.Fprintf(a.err, "  Quota shows in %s's status line.\n", agent)
	case bar:
		fmt.Fprintf(a.err, "  Quota shows in the bottom bar (--no-bar hides it).\n")
	}
	for _, n := range spec.Notes {
		fmt.Fprintf(a.err, "  %s\n", borrower.CleanText(n, 200))
	}
	fmt.Fprintln(a.err)
}

func (a *app) printProxySummary(ctx context.Context, conn *borrower.Conn, lease borrower.BorrowedLease, board *borrower.StatusBoard, s borrower.ProxyStats) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	fresh := false
	var st protocol.LeaseStatus
	err := borrower.ErrClosed
	if conn != nil {
		st, err = conn.LeaseStatus(sctx, lease.LeaseID)
	}
	if err == nil {
		switch st.State {
		case protocol.LeaseActive, protocol.LeasePaused, protocol.LeaseExpired, protocol.LeaseReleased, protocol.LeaseRevoked:
			fresh = true
		}
		if st.ExpiresAt != nil {
			lease.ExpiresAt = st.ExpiresAt
		}
		board.ApplyLeaseStatus(st)
	}
	final := board.Get()
	final.Reconnecting = false // nothing reconnects any more
	a.writeProxySummary(lease, final, s, fresh, time.Now())
}

func (a *app) writeProxySummary(lease borrower.BorrowedLease, st borrower.ProxyStatus, s borrower.ProxyStats, fresh bool, now time.Time) {
	if st.Balance.Version != 0 {
		fmt.Fprint(a.err, borrower.USDReport(st, fresh))
	} else {
		fmt.Fprintf(a.err, "\n%s session ended: %d requests", borrower.Badge, s.Requests)
		if s.Refused > 0 {
			fmt.Fprintf(a.err, " (%d refused)", s.Refused)
		}
		switch {
		case s.Generations == 0:
			fmt.Fprintln(a.err)
		case s.Complete == s.Generations:
			fmt.Fprintf(a.err, ", %d in / %d out tokens.\n", s.InputTokens, s.OutputTokens)
		case s.Complete == 0 && s.InputTokens == 0 && s.OutputTokens == 0:
			fmt.Fprintln(a.err, ", session token usage unavailable.")
		default:
			fmt.Fprintf(a.err, ", %d in / %d out tokens (partial).\n", s.InputTokens, s.OutputTokens)
		}
		fmt.Fprintf(a.err, "  %s\n", borrower.FormatStatusLine(st, now))
		if report := borrower.TokenReport(st); report != "" {
			fmt.Fprint(a.err, report)
		} else if s.Generations > 0 {
			fmt.Fprintln(a.err, "  Lease token usage unavailable.")
		}
	}
	if lease.Expired(now) {
		fmt.Fprintf(a.err, "  Lease expired %s.\n", lease.ExpiresAt.Local().Format(time.RFC3339))
		return
	}
	if lease.ExpiresAt != nil {
		fmt.Fprintf(a.err, "  Lease expires %s.\n", lease.ExpiresAt.Local().Format(time.RFC3339))
	}
	if st.Ended {
		fmt.Fprintln(a.err, "  Lease ended.")
		return
	}
	fmt.Fprintln(a.err, "  Run `agent-lend stop` to end the lease.")
	switch {
	case !fresh:
		fmt.Fprintln(a.err, "  Could not confirm lease status. Check with `agent-lend status`.")
	case st.Paused:
		fmt.Fprintln(a.err, "  Lease paused.")
	case st.GenerationBlocked():
		// TokenReport explains why new lender approval is needed.
		return
	case st.TokenUsage.Pending:
		fmt.Fprintln(a.err, "  Lease open. Wait for usage confirmation before generating.")
	case st.MaxTokens > 0 && st.TokenUsage.Total() >= st.MaxTokens:
		fmt.Fprintln(a.err, "  Lease token limit reached.")
	case st.Balance.Version != 0 && st.Balance.Available() <= 0:
		fmt.Fprintln(a.err, "  No budget available.")
	default:
		fmt.Fprintln(a.err, "  Lease active.")
		a.printConversationHint(lease)
	}
}

var shellSafePeer = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func proxyResumeCommand(lease borrower.BorrowedLease) string {
	agent := lease.EffectiveAgent()
	if !proxyCapable(agent) || !shellSafePeer.MatchString(lease.PeerID) {
		return ""
	}
	cmd := "agent-lend use " + agent + " --peer-id " + lease.PeerID
	source, ok := borrowedSource(lease)
	if lease.IsProxy() && !ok {
		return ""
	}
	if ok && source != defaultBorrowSource(agent) {
		cmd += " --source " + string(source)
	}
	if agent == "opencode" && lease.Provider != "" && !isOpenCodeGo(lease.Provider) {
		if !shellSafePeer.MatchString(lease.Provider) {
			return ""
		}
		cmd += " --provider " + lease.Provider
	}
	return cmd
}

func (a *app) printConversationHint(lease borrower.BorrowedLease) {
	cmd := proxyResumeCommand(lease)
	if cmd == "" {
		return
	}
	fmt.Fprintf(a.err, "  Resume a lease without loading history with `%s`.\n", cmd)
	fmt.Fprintf(a.err, "  The latest local conversation may be personal and may be shared with the lender. Check the working directory before using `%s --continue`.\n", cmd)
	switch lease.EffectiveAgent() {
	case "claude":
		fmt.Fprintf(a.err, "  Choose a conversation with `%s -- --resume`.\n", cmd)
	case "codex":
		fmt.Fprintf(a.err, "  Choose a conversation with `%s -- resume`.\n", cmd)
	case "opencode":
		fmt.Fprintf(a.err, "  Select a session by replacing SESSION_ID in `%s -- --session SESSION_ID`.\n", cmd)
	case "agy":
		fmt.Fprintf(a.err, "  Select a conversation by replacing CONVERSATION_ID in `%s -- --conversation CONVERSATION_ID`.\n", cmd)
	}
}

// cmdStatusLine is Claude Code's status-line command in proxy mode.
func cmdStatusLine(_ context.Context, a *app, _ []string) error {
	return borrower.RunStatusLine(a.in, a.out, os.Getenv)
}
