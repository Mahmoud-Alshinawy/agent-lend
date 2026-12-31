package lender

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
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

	agent := strings.ToLower(strings.TrimSpace(req.Agent))
	if agent == "" {
		agent = "claude"
	}
	refuse := func(reason string, resetsAt *time.Time) {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Agent:     agent,
			Reason:    reason,
			ResetsAt:  resetsAt,
		})
	}
	// Before anything else: a request that would run an agent on this machine
	// must not reach detection, the approval dialog or an auto-approve rule.
	if reason := modeProblem(req.Mode); reason != "" {
		refuse(reason, nil)
		return
	}
	if reason := limitProblem(agent, req); reason != "" {
		refuse(reason, nil)
		return
	}

	pc.daemon.quota.CheckTimers()
	snap := pc.daemon.quota.Snapshot()

	// Clamp to the lender's maximum in float64 before converting to
	// time.Duration so huge values cannot overflow int64.
	dur := pc.daemon.cfg.DefaultLeaseDuration.Duration
	maxDur := pc.daemon.cfg.MaxLeaseDuration.Duration
	if req.MaxHours > 0 {
		hours := req.MaxHours
		if maxDur > 0 {
			hours = min(hours, maxDur.Hours())
		}
		dur = time.Duration(hours * float64(time.Hour))
	}
	if maxDur > 0 && dur > maxDur {
		dur = maxDur
	}

	policy := pc.daemon.policyConfig()
	var reading UsageReading
	var leaseModel string
	var goKeyFingerprint string
	switch agent {
	case openCodeGo:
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
			refuse(err.Error(), reset)
			return
		}
		leaseModel = strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), proxypolicy.OpenCodeGoProvider+"/")
	case "claude":
		checkCtx, cancel := context.WithTimeout(context.Background(), proxyCredsTimeout)
		res := detectClaude(checkCtx, pc.daemon.cfg.ClaudeBinary, pc.daemon.proxy.creds)
		cancel()
		if res.Binary == "" {
			refuse("claude: "+reasonNotInstalled, nil)
			return
		}
		if !res.AuthOK {
			refuse("claude: lender's Claude subscription login is missing or expired. Sign in on the lender and retry", nil)
			return
		}
		// Refuse, without a popup, a lease that would start inside the
		// reserve. On a cold start the first response carries the windows.
		reading = pc.daemon.quota.Reading(freshReadingAge)
		if reason, resetsAt := pc.daemon.quota.noQuotaReason(reading); reason != "" {
			refuse(reason, resetsAt)
			return
		}
	case "agy":
		if err := pc.daemon.geminiLease(req); err != nil {
			refuse(err.Error(), nil)
			return
		}
		leaseModel = req.RequestedModel
	default:
		if err := validateAdapterLeaseRequest(context.Background(), pc.daemon.adapters, policy, req); err != nil {
			refuse(err.Error(), nil)
			return
		}
		if agent == "opencode" {
			req.Provider = strings.ToLower(canonicalOpenCodeProvider(policy.AllowedOpenCodeProviders, req.Provider))
			var reason string
			if leaseModel, reason = selectUSDModel(policy, req); reason != "" {
				refuse(reason, nil)
				return
			}
		}
	}

	if agent == "codex" {
		reading = pc.daemon.quota.AgentReading(agent, freshReadingAge)
		if reason, reset := pc.daemon.quota.noQuotaReason(reading); reason != "" {
			refuse(reason, reset)
			return
		}
		// Older borrowers and explicit --5h can bypass the picker. Refuse
		// rather than silently changing the requested cap. On a cold start
		// neither window is known until the first upstream response.
		if req.FiveHourPct > 0 && reading.FiveHour == nil && reading.SevenDay != nil {
			refuse(codexWeeklyOnlyHint, nil)
			return
		}
	}
	// Never show Claude's account reset time on another agent's approval.
	snap.SevenDayResetsAt = time.Time{}
	if reading.SevenDay != nil {
		snap.SevenDayResetsAt = reading.SevenDay.ResetsAt
	}

	if reason := financialProblem(agent, req, policy); reason != "" {
		refuse(reason, nil)
		return
	}
	if agent == "opencode" {
		if minBudget, err := proxypolicy.MinUSDBudget(req.Provider, leaseModel); err == nil && req.Budget < minBudget {
			refuse(fmt.Sprintf("budget %s is below the minimum %s required for %s", req.Budget, minBudget, leaseModel), nil)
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
	if !manual && !approved && livePeer.AutoApprove.Allows(agent, false, req.AllowRollover, dur, req.FiveHourPct, req.WeeklyPct, req.MaxUSD, req.MaxTurns) {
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
		popupReq := buildApprovalPopup(pc.peer.Name, agent, req, snap, reading, dur, pc.daemon.cfg.ApprovalTimeout.Duration)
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
		refuse(reasonOpenCodeGoOff, nil)
		return
	}
	if agent == openCodeGo && pc.daemon.proxy.goBillingBlocked.Load() {
		refuse(reasonOpenCodeGoBillingBlocked, nil)
		return
	}

	// Re-check peer revocation and connection liveness after any blocking popup
	// so a concurrent RevokePeer cannot miss a newly created lease.
	livePeer, peerOK = pc.daemon.lookupLivePeer(pc.peer.ID)
	if autoApprovedByPolicy && (livePeer.AutoApprove == nil || !livePeer.AutoApprove.Enabled) {
		peerOK = false // untrusted while the request was being checked
	}
	if !peerOK || livePeer.Revoked || pc.isClosed() {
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
		MaxTokens:        req.MaxTokens,
		AllowRollover:    req.AllowRollover,
		Mode:             protocol.ModeProxy,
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
		Mode:                   protocol.ModeProxy,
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

func buildApprovalPopup(peerName, agent string, req protocol.LeaseRequest, snap QuotaSnapshot, reading UsageReading, dur, timeout time.Duration) platform.ApprovalRequest {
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
	b.WriteString("Mode: proxy (the borrower runs the agent on their machine; only API calls use your login)\n")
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
	if req.WeeklyPct > 0 {
		fmt.Fprintf(&b, "Requested Weekly Cap: %.1f%%\n", req.WeeklyPct)
	}
	if req.FiveHourPct > 0 {
		fmt.Fprintf(&b, "Requested 5h Burst Cap: %.1f%%\n", req.FiveHourPct)
	}
	if req.MaxTokens > 0 {
		fmt.Fprintf(&b, "Requested Token Cap: %d\n", req.MaxTokens)
		b.WriteString("Requires output limit support. Input is estimated, so provider overhead can push usage over the cap.\n")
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
	return platform.ApprovalRequest{
		Title:        fmt.Sprintf("agent-lend: Lease request from %s", peerName),
		Body:         strings.TrimSpace(b.String()),
		ApproveLabel: approveLabel,
		DenyLabel:    "Deny",
		Timeout:      timeout,
	}
}

// modeProblem refuses every lease that is not a proxy lease. Borrowers that
// predate proxy mode send no mode at all; they mean chat.
func modeProblem(mode string) string {
	switch mode {
	case protocol.ModeProxy:
		return ""
	case "", protocol.ModeChat:
		return protocol.ChatRemovedReason
	}
	return fmt.Sprintf("unknown lease mode %q; update agent-lend on the lender", truncateUTF8(mode, 32))
}

// limitProblem refuses a request with a limit this lender can't enforce for
// the agent, so nobody approves a lease that is looser than it reads.
func limitProblem(agent string, req protocol.LeaseRequest) string {
	switch agent {
	case "claude", "codex", "opencode", "agy", openCodeGo:
	default:
		return agent + " can't be lent"
	}
	if req.MaxHours != 0 && !(req.MaxHours*float64(time.Hour) >= 1) {
		return "--hours must be greater than zero"
	}
	if protocol.UsesUSD(agent, req.Mode) || agent == openCodeGo {
		// These check their own caps (financialProblem, validateOpenCodeGoLease).
		return ""
	}
	switch {
	case req.MaxUSD != 0:
		return "--usd caps can't be enforced on a subscription lease (use --5h, --weekly or --hours)"
	case req.MaxTurns != 0:
		return "turn caps can't be enforced: a turn is many API requests (use --5h, --weekly or --hours)"
	case agent == "claude" && req.MaxTokens != 0:
		return "claude does not support --tokens caps (use --5h, --weekly or --hours)"
	case req.MaxTokens < 0:
		return "--tokens must be greater than zero"
	case !validPct(req.WeeklyPct) || !validPct(req.FiveHourPct):
		return "--5h and --weekly caps must be percentages from 0 to 100"
	}
	return ""
}

// validateAdapterLeaseRequest checks a Codex or OpenCode request against
// OpenCode's fail-closed provider allowlist and the adapter's limits, and
// detects the agent so an unusable one fails before the approval popup.
func validateAdapterLeaseRequest(ctx context.Context, reg *adapters.Registry, cfg config.LenderConfig, req protocol.LeaseRequest) error {
	ad, err := reg.Resolve(req.Agent)
	if err != nil {
		return err
	}
	if ad.Name() == "opencode" {
		if !slices.ContainsFunc(config.SupportedOpenCodeProviders(), func(p string) bool {
			return strings.EqualFold(p, strings.TrimSpace(req.Provider))
		}) {
			return fmt.Errorf("OpenCode provider %q is unsupported for paid API lending", req.Provider)
		}
		if !isOpenCodeProviderAllowed(cfg.AllowedOpenCodeProviders, req.Provider) {
			if len(cfg.AllowedOpenCodeProviders) == 0 {
				return errors.New("opencode is disabled: lender has no allowed_opencode_providers configured")
			}
			return fmt.Errorf("opencode provider %q is not in lender's allowed_opencode_providers (%s)", req.Provider, strings.Join(cfg.AllowedOpenCodeProviders, ", "))
		}
	}
	limits := ad.Limits()
	if req.WeeklyPct > 0 && !limits.WeeklyPct {
		return fmt.Errorf("agent %q does not support --weekly percentage caps", ad.Name())
	}
	if req.FiveHourPct > 0 && !limits.FiveHourPct {
		return fmt.Errorf("agent %q does not support --5h percentage caps", ad.Name())
	}

	detectCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res := ad.Detect(detectCtx)
	if res.CheckFailed {
		return fmt.Errorf("%s: %s", ad.Name(), reasonCheckFailed)
	}
	if res.Binary == "" || !res.AuthOK || res.Problem != "" {
		return fmt.Errorf("agent %q is not usable on lender. Run agent-lend doctor there", ad.Name())
	}
	// Real detection always lists the API-key integrations when it succeeds.
	if ad.Name() == "opencode" && !slices.ContainsFunc(res.KeyProviders, func(k string) bool {
		return strings.EqualFold(strings.TrimSpace(k), strings.TrimSpace(req.Provider))
	}) {
		return fmt.Errorf("lender has no API key for OpenCode provider %q", req.Provider)
	}
	return nil
}
