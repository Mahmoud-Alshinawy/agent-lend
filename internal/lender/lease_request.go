package lender

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const reasonPeerRevoked = "peer access has been revoked"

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
			Agent:     cleanLabel(agent),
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
	if reason := cleanRequest(agent, &req); reason != "" {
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
		var reason string
		var resetsAt *time.Time
		if reading, reason, resetsAt = pc.daemon.accountProblem(agent); reason != "" {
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
		var reason string
		var reset *time.Time
		if reading, reason, reset = pc.daemon.accountProblem(agent); reason != "" {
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
	// These refusals do not name the agent.
	deny := func(reason string) {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Reason: reason})
	}
	livePeer, peerOK := pc.daemon.lookupLivePeer(pc.peer.ID)
	if !peerOK || livePeer.Revoked {
		deny(reasonPeerRevoked)
		return
	}

	leaseID, err := randomID("lease")
	if err != nil {
		deny("internal error generating lease id")
		return
	}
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
	}
	create := func(p LeaseCreateParams) (LeaseRecord, error) {
		expiresAt := time.Now().UTC().Add(dur)
		p.ExpiresAt = &expiresAt
		if agent == openCodeGo {
			return pc.daemon.proxy.createOpenCodeGoLease(p)
		}
		return pc.daemon.quota.CreateLease(p)
	}

	manual := agent == openCodeGo || manualUSD(agent, req)
	approved := !manual && pc.daemon.cfg.AutoApproveTrusted
	autoApprovedByPolicy, whyAsked := false, ""
	if approved && pc.daemon.quota.TooManyLeases(pc.peer.ID) {
		approved, whyAsked = false, askedTooMany
	}
	var rec LeaseRecord
	if !manual && !approved && livePeer.AutoApprove.Allows(agent, false, req.AllowRollover, dur, req.FiveHourPct, req.WeeklyPct, req.MaxUSD, req.MaxTurns) {
		auto := params
		auto.AutoApproveRule = livePeer.AutoApprove
		rec, err = create(auto)
		switch {
		case err == nil:
			autoApprovedByPolicy = true
		case errors.Is(err, errTooManyLeases):
			whyAsked = askedTooMany
		case errors.Is(err, errOverTrustLimit):
			whyAsked = askedOverLimit
		case errors.Is(err, errUsageCreditsInUse):
			refuse(creditsInUseReason(agent), nil)
			return
		default:
			deny(fmt.Sprintf("create lease failed: %v", err))
			return
		}
	}

	if !approved && !autoApprovedByPolicy {
		if reason := pc.askLender(agent, leaseModel, req, snap, reading, dur, whyAsked); reason != "" {
			deny(reason)
			return
		}
	}
	if !autoApprovedByPolicy {
		if agent == openCodeGo && !pc.daemon.policyConfig().OpenCodeGoEnabled {
			refuse(reasonOpenCodeGoOff, nil)
			return
		}
		if agent == openCodeGo && pc.daemon.proxy.goBillingBlocked.Load() {
			refuse(reasonOpenCodeGoBillingBlocked, nil)
			return
		}
		if pc.isClosed() || !pc.daemon.isPeerActive(pc.peer.ID) {
			deny(reasonPeerRevoked)
			return
		}
		if rec, err = create(params); errors.Is(err, errUsageCreditsInUse) {
			refuse(creditsInUseReason(agent), nil)
			return
		} else if err != nil {
			deny(fmt.Sprintf("create lease failed: %v", err))
			return
		}
	}
	// Check again now that the lease exists: RevokePeer ends the leases it can
	// see, so a removal either ended this one or is visible here.
	livePeer, peerOK = pc.daemon.lookupLivePeer(pc.peer.ID)
	if autoApprovedByPolicy && (livePeer.AutoApprove == nil || !livePeer.AutoApprove.Enabled) {
		peerOK = false // untrusted while the request was being checked
	}
	if !peerOK || livePeer.Revoked || pc.isClosed() {
		_, _ = pc.daemon.quota.RevokeLease(rec.ID, reasonPeerRevoked)
		deny(reasonPeerRevoked)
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
		name := peerLabel(pc.peer.Name)
		pc.daemon.autoNotices.granted(pc.peer.ID, name, fmt.Sprintf("Approved %s lease for %s (%s)", rec.Agent, name, dur.Round(time.Minute)))
	}
}

// accountProblem says why the account can't start a loan now: no quota to lend,
// or paid credits being charged. Usage that can't be read doesn't refuse the
// lease; its requests check again (QuotaEngine.beginPlan).
func (d *Server) accountProblem(agent string) (UsageReading, string, *time.Time) {
	reading := d.quota.FreshReading(agent)
	if reason, reset := d.quota.noQuotaReason(agent, reading); reason != "" {
		return reading, reason, reset
	}
	d.syncCreditsPolicy()
	ctx, cancel := context.WithTimeout(context.Background(), usageProbeTimeout)
	d.proxy.refreshCredits(ctx, agent, usageProbeCooldown)
	cancel()
	if d.quota.CreditsBlock(agent) {
		return reading, creditsInUseReason(agent), nil
	}
	reading = d.quota.FreshReading(agent)
	reason, reset := d.quota.noQuotaReason(agent, reading)
	return reading, reason, reset
}

// Why the lender is asked although this borrower normally needs no approval.
const (
	askedOverLimit = "You are asked because this would exceed what you let this borrower have automatically."
	askedTooMany   = "You are asked because this borrower got many leases automatically in a short time."
)

// askLender puts the request in front of the lender. It returns "" if the lender
// approved it, or why there is no lease.
func (pc *peerConn) askLender(agent, model string, req protocol.LeaseRequest, snap QuotaSnapshot, reading UsageReading, dur time.Duration, whyAsked string) string {
	d := pc.daemon
	if problem := d.approvals.enter(pc.peer.ID); problem != "" {
		return problem
	}
	denied := false
	defer func() { d.approvals.leave(pc.peer.ID, denied) }()

	timeout := d.cfg.ApprovalTimeout.Duration
	if (agent == "claude" || agent == "codex") && (reading.FiveHour == nil || reading.SevenDay == nil) {
		ctx, cancel := context.WithTimeout(context.Background(), usageProbeTimeout)
		reading = d.refreshAccountUsage(ctx, agent)
		cancel()
	}
	snap.ReservePct = d.quota.Reserve(agent)
	popup := buildApprovalPopup(pc.peer.Name, agent, req, snap, reading, dur, timeout)
	if whyAsked != "" {
		popup.Body += "\n" + whyAsked
	}
	maxUSD := req.MaxUSD
	if req.Budget > 0 {
		maxUSD = req.Budget.Float64()
	}
	if note := d.quota.PlanNote(agent); note != "" {
		popup.Body += "\n" + note
	}
	popup.Details = &platform.ApprovalDetails{
		PeerID:          pc.peer.ID,
		PeerName:        peerLabel(pc.peer.Name),
		Agent:           agent,
		Provider:        req.Provider,
		Mode:            req.Mode,
		Model:           model,
		WeeklyPct:       req.WeeklyPct,
		FiveHourPct:     req.FiveHourPct,
		MaxUSD:          maxUSD,
		MaxTokens:       req.MaxTokens,
		DurationSeconds: int64(dur / time.Second),
	}
	// A borrower that leaves takes its dialog off the screen.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	go func() {
		select {
		case <-d.stopCh:
			cancel()
		case <-pc.closeCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	res, err := d.plat.RequestApproval(ctx, popup)
	switch {
	case err != nil:
		return fmt.Sprintf("approval dialog error: %v", err)
	case res.Approved():
		return ""
	case res.Outcome == platform.TimedOut:
		return "approval request timed out"
	}
	// Some dialogs report a withdrawn request as denied.
	denied = ctx.Err() == nil
	return "denied by lender"
}

// peerLabel is a borrower's name as shown to the lender.
func peerLabel(name string) string { return cleanLabel(config.CleanPeerName(name)) }

// pctCap says a percentage cap, or that there is none.
func pctCap(p float64) string {
	if p > 0 {
		return fmt.Sprintf("%.1f%%", p)
	}
	return "no limit"
}

// buildApprovalPopup says who asks for what first; the rest explains it. Only
// checked fields of req may be shown: a line the borrower could add would look
// like one of these.
func buildApprovalPopup(peerName, agent string, req protocol.LeaseRequest, snap QuotaSnapshot, reading UsageReading, dur, timeout time.Duration) platform.ApprovalRequest {
	if protocol.UsesUSD(agent, req.Mode) {
		return financialPopup(peerName, agent, req, dur, timeout)
	}
	if agent == "" {
		agent = "claude"
	}
	peerName = peerLabel(peerName)
	var b strings.Builder
	fmt.Fprintf(&b, "Borrower: %s\n", peerName)
	fmt.Fprintf(&b, "Agent: %s\n", agent)
	approveLabel := "Approve Lease"
	if agent == openCodeGo {
		if m := strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), proxypolicy.OpenCodeGoProvider+"/"); m != "" {
			fmt.Fprintf(&b, "OpenCode Go subscription model: %s\n", cleanLabel(m))
		} else {
			b.WriteString("OpenCode Go subscription (all Go models)\n")
		}
		approveLabel = "Confirm and approve Go"
	}
	fmt.Fprintf(&b, "Requested 5h Burst Cap: %s\n", pctCap(req.FiveHourPct))
	fmt.Fprintf(&b, "Requested Weekly Cap: %s\n", pctCap(req.WeeklyPct))
	if agent == "codex" {
		tokens := "no limit"
		if req.MaxTokens > 0 {
			tokens = strconv.FormatInt(req.MaxTokens, 10)
		}
		fmt.Fprintf(&b, "Requested Token Cap: %s\n", tokens)
	}
	fmt.Fprintf(&b, "Duration: %s\n", dur.Round(time.Minute))
	if req.AllowRollover {
		b.WriteString("Rollover: ALLOWED across weekly reset\n")
	}
	if agent == openCodeGo {
		b.WriteString("Paid fallback risk: OpenCode can charge your Console balance when Use balance is on. Agent-lend cannot verify that setting. Approve only after confirming Use balance is OFF and your paid budget is zero.\n")
	}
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
	if req.MaxTokens > 0 {
		b.WriteString("The token cap requires output limit support. Input is estimated, so provider overhead can push usage over the cap.\n")
	}
	b.WriteString("Mode: proxy (the borrower runs the agent on their machine; only API calls use your login)")
	return platform.ApprovalRequest{
		Title:        fmt.Sprintf("agent-lend: Lease request from %s", peerName),
		Body:         b.String(),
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
		return cleanLabel(agent) + " can't be lent"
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

// cleanRequest refuses text no real borrower sends, and drops fields that have no
// effect on the lease. What is left may be shown to the lender and saved. The
// agents that are billed per provider or model check those themselves.
func cleanRequest(agent string, req *protocol.LeaseRequest) string {
	if len(req.RequestID) > maxControlID {
		req.RequestID = ""
		return "the request ID is too long"
	}
	req.Agent, req.Reason, req.WorkdirHint = agent, "", ""
	if agent == "claude" || agent == "codex" {
		p := strings.TrimSpace(req.Provider)
		if p != "" && !slices.ContainsFunc(config.SupportedOpenCodeProviders(), func(k string) bool { return strings.EqualFold(k, p) }) {
			return fmt.Sprintf("unknown provider %q for %s", cleanLabel(p), agent)
		}
		req.Provider, req.RequestedModel = "", ""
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
