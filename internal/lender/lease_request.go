package lender

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func (pc *peerConn) handleLeaseRequest(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.LeaseRequest](env)
	if err != nil {
		_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
			Code:    "bad_request",
			Message: "invalid lease.request payload",
			RefID:   env.ID,
		})
		return
	}

	pc.daemon.quota.CheckTimers()
	snap := pc.daemon.quota.Snapshot()

	// Determine requested duration bounded by lender config. Clamp in float64
	// before converting to time.Duration so huge values cannot overflow int64.
	dur := pc.daemon.cfg.DefaultLeaseDuration.Duration
	maxDur := pc.daemon.cfg.MaxLeaseDuration.Duration
	if req.MaxHours > 0 && !math.IsNaN(req.MaxHours) && !math.IsInf(req.MaxHours, 0) {
		maxHours := maxDur.Hours()
		hours := req.MaxHours
		if maxHours > 0 && hours > maxHours {
			hours = maxHours
		}
		requested := time.Duration(hours * float64(time.Hour))
		if requested > 0 {
			dur = requested
		}
	}
	if maxDur > 0 && dur > maxDur {
		dur = maxDur
	}

	agent := strings.ToLower(strings.TrimSpace(req.Agent))
	if agent == "" {
		agent = "claude"
	}

	policy := pc.daemon.policyConfig()
	proxyMode := req.Mode == protocol.ModeProxy
	if proxyMode {
		if reason := proxyLeaseProblem(agent, req); reason != "" {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    reason,
			})
			return
		}
	}
	var ad adapters.Adapter
	var reading UsageReading
	var leaseModel string // agy: the model sessions run when they name none
	var goKeyFingerprint string
	if agent == openCodeGo {
		ctx, cancel := context.WithTimeout(context.Background(), agentDetectTimeout)
		err := pc.daemon.validateOpenCodeGoLease(ctx, policy, req)
		if err == nil {
			reading, goKeyFingerprint, err = pc.daemon.proxy.openCodeGoLeaseReading(ctx)
		}
		cancel()
		if err != nil {
			var reset *time.Time
			var blocked refusal
			if errors.As(err, &blocked) {
				reset = timePtr(blocked.resetsAt)
			}
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: err.Error(), ResetsAt: reset})
			return
		}
		leaseModel = strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), proxypolicy.OpenCodeGoProvider+"/")
	} else if agent == "claude" {
		if req.MaxTokens > 0 {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    "claude does not support --tokens caps (use --5h, --weekly, --usd, --turns, or --hours)",
			})
			return
		}
		checkCtx, cancel := context.WithTimeout(context.Background(), proxyCredsTimeout)
		res := pc.daemon.launcher.detectClaude(checkCtx, pc.daemon.proxy.creds)
		cancel()
		if res.Binary == "" || !res.AuthOK {
			reason := reasonNotInstalled
			if res.Binary != "" {
				reason = "lender's Claude subscription login is missing or expired. Sign in on the lender and retry"
			}
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    "claude: " + reason,
			})
			return
		}
		// Refuse, without a popup, a lease that would start inside the reserve.
		if proxyMode {
			// Proxy mode runs nothing on the lender, not even a probe: the
			// first proxied response carries the windows.
			reading = pc.daemon.quota.Reading(freshReadingAge)
		} else {
			reading = pc.daemon.currentUsage(pc.closeCh)
		}
		if reason, resetsAt := pc.daemon.quota.noQuotaReason(reading); reason != "" {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    reason,
				ResetsAt:  resetsAt,
			})
			return
		}
	} else if agent == "agy" && proxyMode {
		if err := pc.daemon.geminiLease(req); err != nil {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: err.Error()})
			return
		}
		leaseModel = req.RequestedModel
	} else {
		var err error
		ad, err = validateAdapterLeaseRequest(context.Background(), pc.daemon.adapters, policy, req)
		if err != nil {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    err.Error(),
			})
			return
		}
		agent = ad.Name()
		var reason string
		var resetsAt *time.Time
		if protocol.UsesUSD(agent, req.Mode) {
			if agent == "opencode" {
				req.Provider = strings.ToLower(canonicalOpenCodeProvider(policy.AllowedOpenCodeProviders, req.Provider))
				leaseModel, reason = selectUSDModel(policy, req)
			}
		} else if lister, ok := ad.(adapters.ModelLister); ok {
			leaseModel, reason, resetsAt = chooseLeaseModel(context.Background(), pc.daemon.quota, ad, lister, pc.daemon.cfg.AllowedModels, req.RequestedModel)
		} else {
			reason, resetsAt = adapterNoQuotaReason(context.Background(), pc.daemon.quota, ad, req.RequestedModel)
		}
		if reason != "" {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    reason,
				ResetsAt:  resetsAt,
			})
			return
		}
	}

	if agent == "codex" {
		reading = pc.daemon.quota.AgentReading(agent, freshReadingAge)
		if reason, reset := pc.daemon.quota.noQuotaReason(reading); reason != "" {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: reason, ResetsAt: reset})
			return
		}
		// Older borrowers and explicit --5h can bypass the picker. Refuse
		// rather than silently changing the requested cap. On a cold start
		// neither window is known until the first upstream response.
		if proxyMode && req.FiveHourPct > 0 && reading.FiveHour == nil && reading.SevenDay != nil {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: codexWeeklyOnlyHint})
			return
		}
	}
	// Never show Claude's account reset time on another agent's approval.
	snap.SevenDayResetsAt = time.Time{}
	if reading.SevenDay != nil {
		snap.SevenDayResetsAt = reading.SevenDay.ResetsAt
	}

	if reason := financialProblem(agent, req, policy); reason != "" {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: reason})
		return
	}
	if agent == "opencode" && protocol.UsesUSD(agent, req.Mode) {
		if minBudget, err := proxypolicy.MinUSDBudget(req.Provider, leaseModel); err == nil && req.Budget < minBudget {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Reason:    fmt.Sprintf("budget %s is below the minimum %s required for %s", req.Budget, minBudget, leaseModel),
			})
			return
		}
	}
	livePeer, peerOK := pc.daemon.lookupLivePeer(pc.peer.ID)
	if !peerOK || livePeer.Revoked {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    "peer access has been revoked",
		})
		return
	}

	manual := agent == openCodeGo || manualUSD(agent, req)
	approved := !manual && pc.daemon.cfg.AutoApproveTrusted
	autoApprovedByPolicy := false
	if !manual && !approved && livePeer.AutoApprove.Allows(agent, ad != nil && ad.Experimental(), req.AllowRollover, dur, req.FiveHourPct, req.WeeklyPct, req.MaxUSD, req.MaxTurns) {
		approved = true
		autoApprovedByPolicy = true
	}
	denyReason := ""

	if !approved {
		if (agent == "claude" || agent == "codex") && (reading.FiveHour == nil || reading.SevenDay == nil) {
			pctx, pcancel := context.WithTimeout(context.Background(), usageProbeTimeout)
			reading = pc.daemon.refreshAccountUsage(pctx, agent)
			pcancel()
		}
		popupReq := buildApprovalPopup(pc.peer.Name, agent, ad != nil && ad.Experimental(), req, snap, reading, dur, pc.daemon.cfg.ApprovalTimeout.Duration)
		maxUSD := req.MaxUSD
		if req.Budget > 0 {
			maxUSD = req.Budget.Float64()
		}
		popupReq.Details = &platform.ApprovalDetails{
			PeerID:          pc.peer.ID,
			PeerName:        pc.peer.Name,
			Agent:           agent,
			Provider:        req.Provider,
			Mode:            req.Mode,
			Model:           leaseModel,
			WeeklyPct:       req.WeeklyPct,
			FiveHourPct:     req.FiveHourPct,
			MaxUSD:          maxUSD,
			MaxTokens:       req.MaxTokens,
			DurationSeconds: int64(dur / time.Second),
		}
		ctx, cancel := context.WithTimeout(context.Background(), pc.daemon.cfg.ApprovalTimeout.Duration)
		watchDone := make(chan struct{})
		go func() {
			select {
			case <-pc.daemon.stopCh:
				cancel()
			case <-pc.closeCh:
				cancel()
			case <-watchDone:
			}
		}()
		res, err := pc.daemon.plat.RequestApproval(ctx, popupReq)
		close(watchDone)
		cancel()
		if err != nil {
			denyReason = fmt.Sprintf("approval dialog error: %v", err)
		} else if !res.Approved() {
			if res.Outcome == platform.TimedOut {
				denyReason = "approval request timed out"
			} else {
				denyReason = "denied by lender"
			}
		} else {
			approved = true
		}
	}

	if !approved {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    denyReason,
		})
		return
	}
	if agent == openCodeGo && !pc.daemon.policyConfig().OpenCodeGoEnabled {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: reasonOpenCodeGoOff})
		return
	}
	if agent == openCodeGo && pc.daemon.proxy.goBillingBlocked.Load() {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: reasonOpenCodeGoBillingBlocked})
		return
	}

	// Re-check peer revocation and connection liveness after any blocking popup
	// so a concurrent RevokePeer cannot miss a newly created lease.
	if livePeer, ok := pc.daemon.lookupLivePeer(pc.peer.ID); !ok || livePeer.Revoked || pc.isClosed() {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    "peer access has been revoked",
		})
		return
	}

	leaseID, err := randomID("lease")
	if err != nil {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    "internal error generating lease id",
		})
		return
	}

	expiresAt := time.Now().UTC().Add(dur)
	params := LeaseCreateParams{
		ID:               leaseID,
		PeerID:           pc.peer.ID,
		Agent:            agent,
		Provider:         req.Provider,
		Model:            leaseModel,
		GoKeyFingerprint: goKeyFingerprint,
		WeeklyCapPct:     req.WeeklyPct,
		FiveHourCapPct:   req.FiveHourPct,
		MaxUSD:           req.MaxUSD,
		Budget:           req.Budget,
		MaxTurns:         req.MaxTurns,
		MaxTokens:        req.MaxTokens,
		AllowRollover:    req.AllowRollover,
		Private:          req.Private,
		Mode:             leaseMode(proxyMode),
		ExpiresAt:        &expiresAt,
	}
	create := pc.daemon.quota.CreateLease
	if agent == openCodeGo {
		create = pc.daemon.proxy.createOpenCodeGoLease
	}
	rec, err := create(params)
	if err != nil {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    fmt.Sprintf("create lease failed: %v", err),
		})
		return
	}

	if proxyMode {
		// No workspace: nothing of the borrower's runs here.
	} else if _, err := pc.daemon.getOrCreateLeaseWorkspace(rec); err != nil {
		_, _ = pc.daemon.quota.RevokeLease(rec.ID, "failed to prepare lease workspace")
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    fmt.Sprintf("prepare workspace failed: %v", err),
		})
		return
	}

	var resetsAt *time.Time
	if !protocol.UsesUSD(agent, req.Mode) && !snap.SevenDayResetsAt.IsZero() {
		t := snap.SevenDayResetsAt
		resetsAt = &t
	}

	allowedModels := pc.daemon.cfg.AllowedModels
	if agent == openCodeGo && leaseModel != "" {
		allowedModels = []string{leaseModel}
	}
	_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
		RequestID:              req.RequestID,
		LeaseID:                rec.ID,
		Agent:                  rec.Agent,
		Approved:               true,
		USDVersion:             req.USDVersion,
		Budget:                 req.Budget,
		GrantedDurationSeconds: int64(dur.Seconds()),
		ExpiresAt:              rec.ExpiresAt,
		ResetsAt:               resetsAt,
		AllowedModels:          allowedModels,
		Model:                  rec.Model,
		Mode:                   leaseMode(proxyMode),
	})
	if autoApprovedByPolicy && pc.daemon.plat != nil {
		peerName, leaseAgent, leaseDur := pc.peer.Name, rec.Agent, dur
		go func() {
			nctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = pc.daemon.plat.Notify(nctx, platform.Notification{
				Title: "Agent-Lend Auto-Approved",
				Body:  fmt.Sprintf("Approved %s lease for %s (%s)", leaseAgent, peerName, leaseDur.Round(time.Minute)),
			})
		}()
	}
}

func buildApprovalPopup(peerName, agent string, experimental bool, req protocol.LeaseRequest, snap QuotaSnapshot, reading UsageReading, dur, timeout time.Duration) platform.ApprovalRequest {
	if protocol.UsesUSD(agent, req.Mode) {
		return financialPopup(peerName, agent, req, dur, timeout)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Borrower: %s\n", peerName)
	if agent == "" {
		agent = "claude"
	}
	if req.Provider != "" {
		fmt.Fprintf(&b, "Agent: %s (provider: %s)\n", agent, req.Provider)
	} else {
		fmt.Fprintf(&b, "Agent: %s\n", agent)
	}
	if req.Mode == protocol.ModeProxy {
		b.WriteString("Mode: proxy (the borrower runs the agent on their machine; only API calls use your login)\n")
	}
	approveLabel := "Approve Lease"
	if agent == openCodeGo {
		if m := strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), proxypolicy.OpenCodeGoProvider+"/"); m != "" {
			fmt.Fprintf(&b, "OpenCode Go subscription model: %s\n", m)
		} else {
			b.WriteString("OpenCode Go subscription (all Go models)\n")
		}
		b.WriteString("Paid fallback risk: OpenCode can charge your Console balance when Use balance is on. Agent-lend cannot verify that setting. Approve only after confirming Use balance is OFF and your paid budget is zero.\n")
		approveLabel = "Confirm and approve Go"
	}
	if experimental {
		b.WriteString("WARNING: EXPERIMENTAL agent — tool lockdown is hook-enforced, not flag-verified.\n")
	}
	if req.WeeklyPct > 0 {
		fmt.Fprintf(&b, "Requested Weekly Cap: %.1f%%\n", req.WeeklyPct)
	}
	if req.FiveHourPct > 0 {
		fmt.Fprintf(&b, "Requested 5h Burst Cap: %.1f%%\n", req.FiveHourPct)
	}
	if req.MaxUSD > 0 {
		fmt.Fprintf(&b, "Requested USD Cap: $%.2f\n", req.MaxUSD)
	}
	if req.MaxTurns > 0 {
		fmt.Fprintf(&b, "Requested Turn Cap: %d\n", req.MaxTurns)
	}
	if req.MaxTokens > 0 {
		fmt.Fprintf(&b, "Requested Token Cap: %d\n", req.MaxTokens)
		if req.Mode == protocol.ModeProxy {
			b.WriteString("Requires output limit support. Input is estimated, so provider overhead can push usage over the cap.\n")
		} else {
			b.WriteString("Checked after each response. The last response may exceed the limit.\n")
		}
	}
	fmt.Fprintf(&b, "Duration: %s\n", dur.Round(time.Minute))
	if reading.FiveHour != nil {
		fmt.Fprintf(&b, "Current 5h Usage: %.1f%% (Lender Reserve: %d%%)\n", reading.FiveHour.UsedPct, snap.ReservePct)
	} else {
		fmt.Fprintf(&b, "Current 5h Usage: unknown (Lender Reserve: %d%%)\n", snap.ReservePct)
	}
	if reading.SevenDay != nil {
		fmt.Fprintf(&b, "Current Weekly Usage: %.1f%%\n", reading.SevenDay.UsedPct)
	} else {
		b.WriteString("Current Weekly Usage: unknown\n")
	}
	if req.AllowRollover {
		b.WriteString("Rollover: ALLOWED across weekly reset\n")
	}
	if req.Private {
		b.WriteString("Privacy Mode: ON (conversation kept only in the lease workspace)\n")
	}
	return platform.ApprovalRequest{
		Title:        fmt.Sprintf("agent-lend: Lease request from %s", peerName),
		Body:         strings.TrimSpace(b.String()),
		ApproveLabel: approveLabel,
		DenyLabel:    "Deny",
		Timeout:      timeout,
	}
}

func leaseMode(proxy bool) string {
	if proxy {
		return protocol.ModeProxy
	}
	return ""
}

// proxyLeaseProblem refuses proxy-mode requests the proxy can't honour.
func proxyLeaseProblem(agent string, req protocol.LeaseRequest) string {
	switch agent {
	case "claude", "codex", "opencode", "agy", openCodeGo:
	default:
		return agent + " can't be lent in proxy mode; use `agent-lend use " + agent + " --chat`"
	}
	if protocol.UsesUSD(agent, protocol.ModeProxy) || agent == openCodeGo {
		// OpenCode Go validates its own zero-paid-budget and percentage caps.
		return ""
	}
	if req.MaxUSD > 0 {
		return "--usd caps aren't supported in proxy mode (use --5h, --weekly or --tokens)"
	}
	if req.MaxTurns > 0 {
		return "--turns caps aren't supported in proxy mode: a turn is many API requests (use --5h, --weekly or --tokens)"
	}
	return ""
}
