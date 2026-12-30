package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// proxy-serve event types (NDJSON on stdout).
const (
	evAwaitingApproval = "awaiting_approval"
	evReady            = "ready"
	evUsage            = "usage"
	evPaused           = "paused"
	evResumed          = "resumed"
	evEnded            = "ended"
	evStopped          = "stopped"
	evError            = "error"
)

type apiReadyEvent struct {
	Type            string                 `json:"type"`
	Lease           borrower.BorrowedLease `json:"lease"`
	ProxyURL        string                 `json:"proxy_url"`
	Secret          string                 `json:"secret"`
	Wire            proxypolicy.Wire       `json:"wire"`
	DriverEnv       map[string]string      `json:"driver_env"`
	DriverUnsetEnv  []string               `json:"driver_unset_env"`
	CodexLaunchArgs []string               `json:"codex_launch_args,omitempty"`
	LaunchArgs      []string               `json:"launch_args"`
	Status          protocol.LeaseStatus   `json:"status"`
}

type apiStatusEvent struct {
	Type   string               `json:"type"`
	Status protocol.LeaseStatus `json:"status"`
}

type apiPauseEvent struct {
	Type     string     `json:"type"`
	Reason   string     `json:"reason,omitempty"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
}

type apiEndedEvent struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
	// Resumable means the lease may still be active on the lender (the
	// connection dropped); `--resume <lease>` picks it up again.
	Resumable bool `json:"resumable,omitempty"`
}

// apiProxyServe borrows (or resumes) a proxy-mode lease and serves its
// loopback API proxy for an external driver until told to stop.
func apiProxyServe(ctx context.Context, a *app, stdin io.Reader, args []string) error {
	fs := a.flags("api proxy-serve", "")
	peerID := fs.String("peer", "", "lender peer ID")
	agentFlag := fs.String("agent", "", "claude, codex, opencode, opencode-go or agy")
	provider := fs.String("provider", "", "API-key provider (claude: anthropic, codex: openai, opencode: any shared)")
	model := fs.String("model", "", "model to request")
	fiveHour := fs.Float64("5h", 0, "max % of the lender's 5-hour window")
	weekly := fs.Float64("weekly", 0, "max % of the lender's weekly window")
	tokens := fs.Int64("tokens", 0, "max tokens for the lease")
	rawUSD := fs.String("usd", "", "USD budget (API-key sources)")
	hours := fs.Float64("hours", 0, "lease duration in hours (0 = lender default)")
	resume := fs.String("resume", "", "resume this borrowed proxy lease instead of requesting one")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	for name, v := range map[string]float64{"--weekly": *weekly, "--5h": *fiveHour} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
			return usagef("%s must be between 0 and 100", name)
		}
	}
	if math.IsNaN(*hours) || math.IsInf(*hours, 0) || *hours < 0 || *tokens < 0 {
		return usagef("--hours and --tokens must be finite and not negative")
	}

	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	env := sessionEnv{paths: paths, bcfg: bcfg, book: borrower.NewLeaseBook(paths.DataDir), project: cwd}
	out := &ndjson{w: a.out}

	var (
		conn  *borrower.Conn
		lease borrower.BorrowedLease
		st    protocol.LeaseStatus
	)
	if *resume != "" {
		conn, lease, st, err = a.resumeServedLease(ctx, env, *resume, *peerID)
		if err != nil {
			return err
		}
	} else {
		r, err := proxyServeRequest(*agentFlag, *provider, *model, *rawUSD, *fiveHour, *weekly, *tokens, *hours, explicit)
		if err != nil {
			return err
		}
		r.req.WorkdirHint = cwd
		if *peerID == "" {
			return usagef("--peer is required")
		}
		env.peer, err = borrower.FindLenderByID(paths.PeersPath(), *peerID)
		if err != nil {
			return err
		}
		conn, lease, st, err = a.acquireProxyLease(ctx, env, env.peer, r, func(req protocol.LeaseRequest, name string) {
			out.emit(map[string]string{"type": evAwaitingApproval, "peer_id": env.peer.ID, "peer_name": name, "agent": canonicalAgent(req.Agent)})
		})
		if err != nil {
			return err
		}
	}
	defer func() { _ = conn.Close() }()
	return a.serveProxyLease(ctx, conn, env, lease, st, *model, stdin, out)
}

// proxyServeRequest validates flags into a non-interactive proxy run.
func proxyServeRequest(agentName, provider, model, rawUSD string, fiveHour, weekly float64, tokens int64, hours float64, explicit map[string]bool) (proxyRun, error) {
	if strings.TrimSpace(agentName) == "" {
		return proxyRun{}, usagef("--agent is required")
	}
	agentName = canonicalAgent(agentName)
	providerName := canonicalProvider(provider)
	sourceRaw, sourceExplicit := "", false
	switch agentName {
	case openCodeGo:
		if providerName != "" && providerName != openCodeGo {
			return proxyRun{}, usagef("opencode-go uses provider opencode-go")
		}
		agentName, providerName = "opencode", openCodeGo
	case "claude", "codex":
		if providerName != "" {
			sourceRaw, sourceExplicit = string(sourceAPIKey), true
		}
	case "opencode", "agy":
	default:
		return proxyRun{}, usagef("%s can't be borrowed in proxy mode (chat mode is not available through the api)", agentName)
	}
	source, err := parseBorrowSource(agentName, protocol.ModeProxy, providerName, sourceRaw, sourceExplicit)
	if err != nil {
		return proxyRun{}, err
	}
	wireAgent, fixedProvider := source.route(agentName)
	if fixedProvider != "" {
		providerName = fixedProvider
	}
	if wireAgent == openCodeGo && explicit["tokens"] {
		return proxyRun{}, usagef("OpenCode Go uses percentage caps with --5h and --weekly")
	}
	usd, budget, err := parseLeaseUSD(wireAgent, protocol.ModeProxy, rawUSD, explicit)
	if err != nil {
		return proxyRun{}, err
	}
	if explicit["usd"] && !protocol.UsesUSD(wireAgent, protocol.ModeProxy) {
		return proxyRun{}, usagef("--usd needs an API-key source (pass --provider); subscription leases use --5h, --weekly or --tokens")
	}
	return proxyRun{
		agent:          agentName,
		agentSpecified: true,
		source:         source,
		wantsFresh:     true,
		req: protocol.LeaseRequest{
			Agent:          agentName,
			Provider:       providerName,
			WeeklyPct:      weekly,
			FiveHourPct:    fiveHour,
			MaxTokens:      tokens,
			MaxUSD:         usd,
			Budget:         budget,
			MaxHours:       hours,
			RequestedModel: model,
		},
	}, nil
}

// resumeServedLease reconnects to a proxy lease in the local lease book.
func (a *app) resumeServedLease(ctx context.Context, env sessionEnv, leaseID, peerID string) (*borrower.Conn, borrower.BorrowedLease, protocol.LeaseStatus, error) {
	var none borrower.BorrowedLease
	l, ok, err := env.book.Find(leaseID)
	if err != nil {
		return nil, none, protocol.LeaseStatus{}, err
	}
	if !ok || !l.IsProxy() {
		return nil, none, protocol.LeaseStatus{}, fmt.Errorf("no borrowed proxy lease %q", leaseID)
	}
	if peerID != "" && l.PeerID != peerID {
		return nil, none, protocol.LeaseStatus{}, fmt.Errorf("lease %q is not from peer %q", leaseID, peerID)
	}
	peer, err := borrower.FindLenderByID(env.paths.PeersPath(), l.PeerID)
	if err != nil {
		return nil, none, protocol.LeaseStatus{}, err
	}
	l.PeerName = peer.Name
	conn, err := borrower.Connect(ctx, peer, a.dialOptions(env.bcfg))
	if err != nil {
		return nil, none, protocol.LeaseStatus{}, err
	}
	st, err := conn.LeaseStatus(ctx, l.LeaseID)
	if err == nil && st.State != protocol.LeaseActive && st.State != protocol.LeasePaused {
		err = fmt.Errorf("lease %s has ended (%s)", l.LeaseID, st.State)
		_ = env.book.Remove(l.LeaseID)
	}
	if err == nil {
		err = validateProxyBilling(l, st)
	}
	if err != nil {
		_ = conn.Close()
		return nil, none, protocol.LeaseStatus{}, err
	}
	return conn, l, st, nil
}

// serveProxyLease runs the loopback proxy for a driver and streams lease
// events until the lease ends, a stdin command stops it, stdin closes or
// ctx is cancelled (SIGTERM).
func (a *app) serveProxyLease(ctx context.Context, conn *borrower.Conn, env sessionEnv, lease borrower.BorrowedLease, st protocol.LeaseStatus, model string, stdin io.Reader, out *ndjson) error {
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
	if model == "" && (agent == "opencode" || lease.Balance.Version != 0 && agent != "agy") {
		model = lease.Model
	}
	wire, err := borrower.LaunchWire(launchAgent, lease.Provider)
	if err != nil {
		return err
	}
	px, err := borrower.StartLocalProxy(borrower.LocalProxyOptions{Conn: conn, LeaseID: lease.LeaseID, Agent: launchAgent, Wire: wire, Board: board})
	if err != nil {
		return err
	}
	defer func() { _ = px.Close() }()

	base := os.Environ()
	spec, err := borrower.BuildLaunch(borrower.LaunchParams{
		Agent:         launchAgent,
		Provider:      lease.Provider,
		ProxyURL:      px.URL(),
		Secret:        px.Secret(),
		LenderName:    lease.PeerName,
		AllowedModels: lease.AllowedModels,
		Model:         model,
		LeaseModel:    lease.Model,
		StateDir:      env.paths.DataDir,
		Cwd:           env.project,
		BaseEnv:       base,
		Driver:        true,
	})
	if err != nil {
		return err
	}
	if spec.Wire != wire {
		return errProxyBilling
	}
	set, unset := driverEnv(base, spec.Env)
	ready := apiReadyEvent{
		Type: evReady, Lease: lease, ProxyURL: px.URL(), Secret: px.Secret(), Wire: wire,
		DriverEnv: set, DriverUnsetEnv: unset, LaunchArgs: append([]string{}, spec.Args...), Status: st,
	}
	if launchAgent == "codex" {
		ready.CodexLaunchArgs = ready.LaunchArgs
	}
	out.emit(ready)

	cmds := make(chan proxyServeCmd, 4)
	go readCommands(stdin, cmds)
	var expiry <-chan time.Time
	if lease.ExpiresAt != nil {
		t := time.NewTimer(time.Until(*lease.ExpiresAt))
		defer t.Stop()
		expiry = t.C
	}
	paused := st.State == protocol.LeasePaused
	ended := func(reason string, forget bool) error {
		if forget {
			_ = env.book.Remove(lease.LeaseID)
			_ = borrower.NewHistoryBook(env.paths.DataDir).MarkLeaseEnded(lease.LeaseID, time.Now())
		}
		out.emit(apiEndedEvent{Type: evEnded, Reason: reason})
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			// SIGTERM: close the proxy, keep the lease for a later --resume.
			out.emit(map[string]string{"type": evStopped})
			return nil
		case <-expiry:
			return ended("lease expired", true)
		case <-conn.Done():
			out.emit(apiEndedEvent{Type: evEnded, Reason: "lost the connection to the lender", Resumable: true})
			return nil
		case c, ok := <-cmds:
			if !ok {
				// stdin closed: same as stop.
				out.emit(map[string]string{"type": evStopped})
				return nil
			}
			switch {
			case c.bad:
				out.emit(map[string]string{"type": evError, "error": "stdin commands must be JSON objects"})
			case c.Cmd == "stop":
				out.emit(map[string]string{"type": evStopped})
				return nil
			case c.Cmd == "release":
				reason := strings.TrimSpace(c.Reason)
				if reason == "" {
					reason = "released by borrower"
				}
				rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				err := conn.ReleaseLease(rctx, lease.LeaseID, reason, false)
				cancel()
				if err != nil {
					if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, borrower.ErrClosed) {
						// The lender stopped answering: forget the lease here
						// anyway. Its side ends when the lease expires.
						return ended(reason+" (lender offline)", true)
					}
					out.emit(map[string]string{"type": evError, "error": "release failed: " + err.Error()})
					continue
				}
				return ended(reason, true)
			default:
				out.emit(map[string]string{"type": evError, "error": fmt.Sprintf("unknown command %q", c.Cmd)})
			}
		case ev, ok := <-conn.Events():
			if !ok {
				out.emit(apiEndedEvent{Type: evEnded, Reason: "lost the connection to the lender", Resumable: true})
				return nil
			}
			switch ev.Type {
			case protocol.MsgLeaseUsage, protocol.MsgLeaseStatus:
				var s protocol.LeaseStatus
				if json.Unmarshal(ev.Payload, &s) != nil || s.LeaseID != lease.LeaseID {
					continue
				}
				board.ApplyLeaseStatus(s)
				out.emit(apiStatusEvent{Type: evUsage, Status: s})
				switch s.State {
				case protocol.LeaseRevoked, protocol.LeaseExpired, protocol.LeaseReleased:
					return ended(firstNonEmpty(s.Reason, "lease "+string(s.State)), true)
				case protocol.LeasePaused:
					if !paused {
						paused = true
						out.emit(apiPauseEvent{Type: evPaused, Reason: s.Reason, ResetsAt: s.ResetsAt})
					}
				case protocol.LeaseActive:
					if paused {
						paused = false
						out.emit(map[string]string{"type": evResumed})
					}
				}
			case protocol.MsgLeasePause:
				var p protocol.LeasePause
				if json.Unmarshal(ev.Payload, &p) != nil || p.LeaseID != lease.LeaseID {
					continue
				}
				board.ApplyPause(p)
				if p.Paused && !paused {
					paused = true
					out.emit(apiPauseEvent{Type: evPaused, Reason: p.Reason, ResetsAt: p.ResetsAt})
				} else if !p.Paused && paused {
					paused = false
					out.emit(map[string]string{"type": evResumed})
				}
			case protocol.MsgLeaseRevoke:
				var rv protocol.LeaseRevoke
				if json.Unmarshal(ev.Payload, &rv) != nil || rv.LeaseID != lease.LeaseID {
					continue
				}
				board.ApplyRevoke(rv.Reason)
				return ended(firstNonEmpty(rv.Reason, "revoked by lender"), true)
			}
		}
	}
}
