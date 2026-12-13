package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/apiproxy"
	"github.com/agent-lend/agent-lend/internal/client"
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
	return fmt.Errorf("%s's agent-lend is too old for proxy mode: the lender needs to update agent-lend (or use `agent-lend use --chat`)", sanitizeMenuText(lender))
}

// proxyRun is the parsed state of a proxy-mode `use`.
type proxyRun struct {
	agent          string
	agentSpecified bool
	agentArgs      []string
	req            protocol.LeaseRequest
	wantsFresh     bool
	interactive    bool
	bar, noBar     bool
	peerFilter     string
}

// useProxy creates or resumes a proxy lease and runs the agent CLI.
func (a *app) useProxy(ctx context.Context, env sessionEnv, r proxyRun) error {
	if r.agent == "opencode" {
		if err := client.ValidateOpenCodeArgs(r.agentArgs); err != nil {
			return err
		}
	}
	if r.agentSpecified {
		if _, err := client.FindAgentCLI(r.agent); err != nil {
			return a.notInstalled(r.agent)
		}
	}

	var (
		conn  *client.Conn
		lease client.BorrowedLease
	)
	if !r.wantsFresh {
		c, l, ok, err := a.resumeProxyLease(ctx, env, r)
		if err != nil {
			return err
		}
		if ok {
			conn, lease = c, l
		}
	}
	if conn == nil {
		peer, err := a.resolveOrPickLender(env.paths.PeersPath(), r.peerFilter, env.bcfg.DefaultPeer, true)
		if err != nil {
			return err
		}
		env.peer = peer
		conn, err = client.Connect(ctx, peer, a.dialOptions(env.bcfg))
		if err != nil {
			return err
		}
		req := r.req
		req.Mode = protocol.ModeProxy
		lendable, err := a.prepareLeaseList(ctx, conn, peer.Name, &req, r.agentSpecified, r.interactive)
		if err != nil {
			_ = conn.Close()
			return err
		}
		agent := canonicalAgent(req.Agent)
		if !proxyCapable(agent) {
			_ = conn.Close()
			return errors.New("agent does not support native proxy mode")
		}
		if err := proxySupported(lendable, peer.Name, agent, req.Provider); err != nil {
			_ = conn.Close()
			return err
		}
		if !r.agentSpecified {
			if agent == "opencode" {
				if err := client.ValidateOpenCodeArgs(r.agentArgs); err != nil {
					_ = conn.Close()
					return err
				}
			}
			if _, err := client.FindAgentCLI(agent); err != nil {
				_ = conn.Close()
				return a.notInstalled(agent)
			}
		}
		if agent == "agy" {
			if err := a.prepareAgyProxy(ctx, &req, r.agentArgs); err != nil {
				_ = conn.Close()
				return err
			}
		}
		a.waitingForApproval(req, peer.Name)
		approval, err := conn.RequestLease(ctx, req)
		if err != nil {
			_ = conn.Close()
			return err
		}
		if approval.Mode != protocol.ModeProxy {
			// An old lender granted a chat lease: give it back.
			_ = conn.ReleaseLease(ctx, approval.LeaseID, "proxy mode unsupported", false)
			_ = conn.Close()
			return errLenderTooOld(peer.Name)
		}
		if agent == "opencode" && r.req.RequestedModel == "" {
			r.req.RequestedModel = approval.Model
		}
		lease = client.BorrowedLease{
			LeaseID:   approval.LeaseID,
			PeerID:    peer.ID,
			PeerName:  peer.Name,
			Agent:     canonicalAgent(approval.Agent),
			GrantedAt: time.Now().UTC(),
			ExpiresAt: approval.ExpiresAt,
			Mode:      protocol.ModeProxy,
			Provider:  req.Provider,
			Model:     approval.Model,
			Balance:   protocol.Balance{Version: approval.USDVersion, Limit: approval.Budget},
			// Models pin the CLI to what the lender allows.
			AllowedModels: approval.AllowedModels,
		}
		if err := env.book.Add(lease); err != nil {
			_ = conn.Close()
			return err
		}
		fmt.Fprintf(a.err, "Lease %s approved%s.\n", sanitizeMenuText(approval.LeaseID), untilText(approval.ExpiresAt))
	}
	defer func() { _ = conn.Close() }()
	return a.runProxy(ctx, conn, env, lease, r)
}

func (a *app) notInstalled(agent string) error {
	fmt.Fprintf(a.err, "%s is not installed on this machine. Install it with:\n  %s\nor run the lender's copy headless with: agent-lend use %s --chat\n", agent, client.InstallHint(agent), agent)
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
		return fmt.Errorf("%s can't lend %s in proxy mode; use `agent-lend use %s --chat`", sanitizeMenuText(lender), agent, agent)
	}
	if agent == "opencode" && !containsFold(ag.ProxyProviders, provider) {
		return fmt.Errorf("opencode provider %q has no proxy endpoint on %s; use --chat", sanitizeMenuText(provider), sanitizeMenuText(lender))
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
func (a *app) resumeProxyLease(ctx context.Context, env sessionEnv, r proxyRun) (*client.Conn, client.BorrowedLease, bool, error) {
	peerID := ""
	if r.peerFilter != "" {
		peer, err := client.FindLender(env.paths.PeersPath(), r.peerFilter, "")
		if err != nil {
			return nil, client.BorrowedLease{}, false, err
		}
		peerID = peer.ID
	}
	agent := ""
	if r.agentSpecified {
		agent = r.agent
	}
	candidates, err := env.book.Active(peerID, agent)
	if err != nil {
		return nil, client.BorrowedLease{}, false, err
	}
	eligible := candidates[:0]
	for _, l := range candidates {
		if !l.IsProxy() || r.req.Provider != "" && !strings.EqualFold(l.Provider, r.req.Provider) {
			continue
		}
		if !r.agentSpecified {
			if _, err := client.FindAgentCLI(l.EffectiveAgent()); err != nil {
				continue
			}
		}
		eligible = append(eligible, l)
	}
	chosen, err := a.chooseSession(env.paths.PeersPath(), r.peerFilter, eligible, true)
	if err != nil || chosen == nil {
		return nil, client.BorrowedLease{}, false, err
	}
	l := *chosen
	peer, err := client.FindLender(env.paths.PeersPath(), l.PeerID, "")
	if err != nil {
		_ = env.book.Remove(l.LeaseID)
		return nil, client.BorrowedLease{}, false, nil
	}
	conn, err := client.Connect(ctx, peer, a.dialOptions(env.bcfg))
	if err != nil {
		return nil, client.BorrowedLease{}, false, err
	}
	st, err := conn.LeaseStatus(ctx, l.LeaseID)
	if err == nil && (st.State == protocol.LeaseActive || st.State == protocol.LeasePaused) {
		fmt.Fprintf(a.err, "Resuming %s lease %s on %s.\n", l.EffectiveAgent(), sanitizeMenuText(l.LeaseID), sanitizeMenuText(peer.Name))
		return conn, l, true, nil
	}
	_ = conn.Close()
	if ctx.Err() != nil {
		return nil, client.BorrowedLease{}, false, ctx.Err()
	}
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "lease not found") {
		return nil, client.BorrowedLease{}, false, err
	}
	_ = env.book.Remove(l.LeaseID)
	fmt.Fprintf(a.err, "Previous %s lease on %s has ended; starting a new one.\n", l.EffectiveAgent(), sanitizeMenuText(peer.Name))
	return nil, client.BorrowedLease{}, false, nil
}

// runProxy starts the loopback proxy and runs the agent CLI on a lease.
func (a *app) runProxy(ctx context.Context, conn *client.Conn, env sessionEnv, lease client.BorrowedLease, r proxyRun) error {
	agent := lease.EffectiveAgent()
	board := client.NewStatusBoard(lease.PeerName, agent)
	st, err := conn.LeaseStatus(ctx, lease.LeaseID)
	if err != nil {
		return err
	}
	if st.Mode != "" && st.Mode != protocol.ModeProxy {
		return fmt.Errorf("lease %s is a chat lease; use --chat", sanitizeMenuText(lease.LeaseID))
	}
	if protocol.UsesUSD(agent, st.Mode) && (st.Balance.Version != protocol.USDVersion || st.Balance.Limit != lease.Balance.Limit || !strings.EqualFold(st.Provider, lease.Provider)) {
		return errors.New("incompatible USD lease; request a new lease with --new")
	}
	board.ApplyLeaseStatus(st)

	wire := apiproxy.WireAnthropic
	switch agent {
	case "agy":
		if st.Mode != protocol.ModeProxy || st.Provider != "gemini" {
			return errors.New("expected native Gemini lease")
		}
		if err := client.CheckAgy(ctx); err != nil {
			return err
		}
		wire = apiproxy.WireGemini
	case "codex":
		wire = apiproxy.WireCodex
	case "opencode":
		wire = client.OpenCodeWire(lease.Provider)
		if r.req.RequestedModel == "" {
			r.req.RequestedModel = lease.Model
		}
	}
	px, err := client.StartAPIProxy(client.APIProxyOptions{Conn: conn, LeaseID: lease.LeaseID, Wire: wire, Board: board})
	if err != nil {
		return err
	}
	defer func() { _ = px.Close() }()

	evCtx, stopEvents := context.WithCancel(ctx)
	defer stopEvents()
	go followLeaseEvents(evCtx, conn, lease.LeaseID, board)

	self, _ := os.Executable()
	cwd := env.project
	params := client.LaunchParams{
		Agent:         agent,
		Provider:      lease.Provider,
		ProxyURL:      px.URL(),
		Secret:        px.Secret(),
		StatusAddr:    px.Addr(),
		StatusKey:     px.StatusKey(),
		SelfExe:       self,
		LenderName:    lease.PeerName,
		AgentArgs:     r.agentArgs,
		AllowedModels: lease.AllowedModels,
		Model:         r.req.RequestedModel,
		LeaseModel:    lease.Model,
		Cwd:           cwd,
		BaseEnv:       os.Environ(),
	}
	if agent == "claude" {
		params.StatusLine = client.DecideClaudeStatusLine(cwd, r.agentArgs, os.Getenv)
	}
	spec, err := client.BuildLaunch(params)
	if errors.Is(err, client.ErrAgentNotInstalled) {
		return a.notInstalled(agent)
	}
	if err != nil {
		return err
	}

	showBar := !spec.NativeStatus
	if r.bar {
		showBar = true
	}
	if r.noBar {
		showBar = false
	}
	term := client.StdTerminal()
	a.printProxyBanner(lease, board.Get(), px, spec, showBar && term.IsTerminal())

	code, runErr := client.RunWrapped(ctx, client.WrapOptions{
		Term:  term,
		Spec:  spec,
		Dir:   cwd,
		Board: board,
		Bar:   showBar,
	})
	stopEvents()
	a.printProxySummary(ctx, conn, lease, board, px.Stats())
	if board.Get().Balance.Version != 0 {
		_ = env.book.SetBalance(lease.LeaseID, board.Get().Balance)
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
func followLeaseEvents(ctx context.Context, conn *client.Conn, leaseID string, board *client.StatusBoard) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-conn.Done():
			board.ApplyRevoke("lost the connection to the lender")
			return
		case env, ok := <-conn.Events():
			if !ok {
				board.ApplyRevoke("lost the connection to the lender")
				return
			}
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
}

func (a *app) printProxyBanner(lease client.BorrowedLease, st client.ProxyStatus, px *client.APIProxy, spec client.LaunchSpec, bar bool) {
	agent := lease.EffectiveAgent()
	fmt.Fprintf(a.err, "\n%s %s from %s\n", client.Badge, agent, st.Lender)
	fmt.Fprintf(a.err, "  %s\n", client.FormatStatusLine(st, time.Now()))
	fmt.Fprintf(a.err, "  Your %s runs here; its API calls go through %s to %s's account.\n", agent, px.Addr(), st.Lender)
	if agent == "agy" {
		fmt.Fprintln(a.err, "  Gemini Developer API billing. The lender sees prompts, replies and any file contents sent by tools.")
	} else {
		fmt.Fprintf(a.err, "  Your own %s login is not used. The lender sees prompts and replies, not your files.\n", agent)
	}
	if agent == "claude" || agent == "codex" {
		fmt.Fprintln(a.err, "  Lease percentages are estimates. Concurrent use of the lender's account can count toward your cap.")
	}
	switch {
	case spec.NativeStatus && !bar:
		fmt.Fprintf(a.err, "  Quota shows in %s's status line.\n", agent)
	case bar:
		fmt.Fprintf(a.err, "  Quota shows in the bottom bar (--no-bar hides it).\n")
	}
	for _, n := range spec.Notes {
		fmt.Fprintf(a.err, "  %s\n", client.CleanText(n, 200))
	}
	fmt.Fprintln(a.err)
}

func (a *app) printProxySummary(ctx context.Context, conn *client.Conn, lease client.BorrowedLease, board *client.StatusBoard, s client.ProxyStats) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	fresh := false
	if st, err := conn.LeaseStatus(sctx, lease.LeaseID); err == nil {
		fresh = true
		board.ApplyLeaseStatus(st)
	}
	if st := board.Get(); st.Balance.Version != 0 {
		fmt.Fprint(a.err, client.USDReport(st, fresh))
		return
	}
	fmt.Fprintf(a.err, "\n%s session ended: %d requests", client.Badge, s.Requests)
	if s.Refused > 0 {
		fmt.Fprintf(a.err, " (%d refused)", s.Refused)
	}
	fmt.Fprintf(a.err, ", %s in / %s out tokens.\n", compactCount(s.InputTokens), compactCount(s.OutputTokens))
	st := board.Get()
	fmt.Fprintf(a.err, "  %s\n", client.FormatStatusLine(st, time.Now()))
	if !st.Ended {
		fmt.Fprintf(a.err, "  The lease stays open%s. Run `agent-lend use %s` to continue, or `agent-lend stop` to end it.\n", untilText(lease.ExpiresAt), lease.EffectiveAgent())
	}
}

func compactCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

// cmdStatusLine is Claude Code's status-line command in proxy mode.
func cmdStatusLine(_ context.Context, a *app, _ []string) error {
	return client.RunStatusLine(a.in, a.out, os.Getenv)
}
