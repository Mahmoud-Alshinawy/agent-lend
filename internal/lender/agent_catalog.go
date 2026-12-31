package lender

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const (
	// agentCatalogTTL is how long detection results are served before they
	// are refreshed in the background.
	agentCatalogTTL = 60 * time.Second
	// agentDetectTimeout bounds one detection pass over every agent.
	agentDetectTimeout = 20 * time.Second
)

// Borrower-facing reasons. They name the blocker without lender-local
// detail such as paths or version strings; doctor shows those instead.
const (
	reasonNotInstalled = "not installed on the lender"
	reasonNoAPIKeys    = "no supported API key is available on the lender"
	reasonOpenCodeOff  = "lender disabled all OpenCode providers"
	reasonNoGeminiKey  = "needs a Gemini API key; subscriptions can't be lent"
	reasonCheckFailed  = "command check failed on the lender. Run agent-lend doctor there"
)

// AgentDetection is one agent's detection result plus the static facts the
// availability rules need.
type AgentDetection struct {
	Name    string
	Limits  adapters.QuotaCapabilities
	Result  adapters.DetectResult
	skipped bool // Disabled by policy, so no CLI was started.
}

// AgentAvailability is what the lender can lend for one agent. The embedded
// LendableAgent is what borrowers see; the other fields stay on the lender
// (doctor prints them).
type AgentAvailability struct {
	protocol.LendableAgent
	Binary  string `json:"binary,omitempty"`
	Version string `json:"version,omitempty"`
	// Detail explains the problem with lender-local detail.
	Detail string `json:"detail,omitempty"`
	// Fixes are the commands that make the agent lendable, in order.
	Fixes []string `json:"fixes,omitempty"`
}

// claudeLimits are the caps the Claude lease path enforces.
var claudeLimits = adapters.QuotaCapabilities{FiveHourPct: true, WeeklyPct: true}

func quotaKind(l adapters.QuotaCapabilities) protocol.QuotaKind {
	if l.HasPercentWindows() {
		return protocol.QuotaPercentWindows
	}
	return protocol.QuotaUSDTokensTurns
}

// signInCommand is the command that signs the lender in to an agent.
func signInCommand(agent string) string {
	switch agent {
	case "claude":
		return "claude (then run /login)"
	case "codex":
		return "codex login"
	case "opencode":
		return "opencode auth login"
	default:
		return agent
	}
}

// sharedOpenCodeProviders returns the allowed providers that also hold an API
// key, spelled as in allowed (the lease path canonicalizes to that spelling).
func sharedOpenCodeProviders(allowed, keyed []string) []string {
	var out []string
	for _, a := range allowed {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		for _, k := range keyed {
			if strings.EqualFold(a, strings.TrimSpace(k)) && !slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, a) }) {
				out = append(out, a)
				break
			}
		}
	}
	return out
}

// BuildAgentAvailability decides, for each detected agent, whether it can be
// lent under cfg. An agent is available only if its binary was found, it is
// signed in, and the lender config allows it.
func BuildAgentAvailability(dets []AgentDetection, cfg config.LenderConfig) []AgentAvailability {
	out := make([]AgentAvailability, 0, len(dets))
	for _, det := range dets {
		r := det.Result
		a := AgentAvailability{
			LendableAgent: protocol.LendableAgent{
				Name:      det.Name,
				QuotaKind: quotaKind(det.Limits),
			},
			Binary:  r.Binary,
			Version: r.Version,
		}
		var reasons, details, fixes []string
		addFix := func(f string) {
			if !slices.Contains(fixes, f) {
				fixes = append(fixes, f)
			}
		}

		switch {
		case det.skipped:
			// The policy check is sufficient. We have no evidence that
			// the disabled executable is missing or signed out.
			reasons = append(reasons, reasonOpenCodeOff)
			details = append(details, "allowed_opencode_providers is empty")
			addFix("agent-lend config set lender.allowed_opencode_providers <name>")
		case r.Binary == "":
			reasons = append(reasons, reasonNotInstalled)
			details = append(details, nonEmpty(r.Problem, det.Name+" was not found on PATH"))
			addFix(fmt.Sprintf("install %s, or: agent-lend config set lender.%s_binary /path/to/%s", det.Name, det.Name, det.Name))
		case r.CheckFailed:
			reasons = append(reasons, reasonCheckFailed)
			details = append(details, r.Problem)
			addFix("check the installed CLI with " + det.Name + " --version")
		case !r.AuthOK:
			if det.Name == "opencode" {
				reasons = append(reasons, reasonNoAPIKeys)
			} else {
				reasons = append(reasons, "lender isn't signed in to "+det.Name)
			}
			details = append(details, nonEmpty(r.Problem, "not signed in"))
			addFix(signInCommand(det.Name))
		case r.Problem != "":
			reasons = append(reasons, det.Name+" isn't working on the lender")
			details = append(details, r.Problem)
		}

		if det.Name == "opencode" && r.Binary != "" && !r.CheckFailed {
			// Only suggest fixed, supported IDs in configuration commands.
			keyed := strings.Join(sharedOpenCodeProviders(config.SupportedOpenCodeProviders(), r.KeyProviders), ",")
			shared := sharedOpenCodeProviders(cfg.AllowedOpenCodeProviders, r.KeyProviders)
			switch {
			case len(cfg.AllowedOpenCodeProviders) == 0:
				reasons = append(reasons, reasonOpenCodeOff)
				details = append(details, "allowed_opencode_providers is empty")
				addFix("agent-lend config set lender.allowed_opencode_providers " + nonEmpty(keyed, "<name>"))
			case len(shared) == 0 && r.AuthOK:
				if keyed != "" {
					reasons = append(reasons, "lender disallows the signed-in OpenCode providers")
					details = append(details, "signed-in supported paid providers: "+keyed)
					addFix("agent-lend config set lender.allowed_opencode_providers " + keyed)
				} else if len(r.KeyProviders) > 0 {
					reasons = append(reasons, "signed-in OpenCode providers lack verified USD support")
					details = append(details, "paid lending needs a supported provider with verified pricing")
					addFix(signInCommand("opencode"))
				} else {
					reasons = append(reasons, reasonNoAPIKeys)
					details = append(details, "no API-key integrations reported by OpenCode")
					addFix(signInCommand("opencode"))
				}
			}
			a.Providers = shared
		}
		a.Available = len(reasons) == 0
		if !a.Available {
			a.Reason = reasons[0]
			a.Providers = nil
		}
		a.Detail = strings.Join(details, "; ")
		a.Fixes = fixes
		setLendModes(&a.LendableAgent, cfg)
		out = append(out, a)
	}
	return out
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func (d *Server) detectAgents(ctx context.Context) []AgentDetection {
	cfg := d.policyConfig()
	return detectAgents(ctx, d.adapters, d.proxy.creds, cfg)
}

func (det AgentDetection) enabled(cfg config.LenderConfig) bool {
	return det.Name != "opencode" || len(cfg.AllowedOpenCodeProviders) > 0 || cfg.OpenCodeGoEnabled
}

// Running an agent for a menu lookup can spawn CLI helpers on the lender.
// Probe only enabled integrations. Antigravity is lent through a Gemini API
// key, so its CLI is never run (see antigravityAvailability).
func detectAgents(ctx context.Context, reg *adapters.Registry, creds *credStore, cfg config.LenderConfig) []AgentDetection {
	ads := reg.All()
	out := make([]AgentDetection, 1+len(ads))
	var wg sync.WaitGroup
	wg.Go(func() {
		out[0] = AgentDetection{Name: "claude", Limits: claudeLimits, Result: detectClaude(ctx, cfg.ClaudeBinary, creds)}
	})
	for i, ad := range ads {
		out[i+1] = AgentDetection{Name: ad.Name(), Limits: ad.Limits()}
		if !out[i+1].enabled(cfg) {
			out[i+1].skipped = true
			continue
		}
		wg.Go(func() { out[i+1].Result = ad.Detect(ctx) })
	}
	wg.Wait()
	return out
}

// Check the same local login the proxy uses. A valid local token cannot
// prove the provider has not revoked it, so upstream 401 handling still applies.
func detectClaude(ctx context.Context, bin string, creds *credStore) adapters.DetectResult {
	res := adapters.DetectResult{Agent: "claude", AuthOK: true}
	p, err := platform.AgentPath(bin)
	if err != nil {
		res.Problem = fmt.Sprintf("%q was not found on PATH", bin)
		return res
	}
	res.Binary = p
	cr, err := creds.get(ctx, proxypolicy.ClaudeUpstream())
	if err != nil || !cr.expiresAt.After(creds.now()) {
		res.AuthOK = false
		res.Problem = "Claude subscription login missing, unreadable or expired"
	}
	return res
}

// agentCatalog caches detection results. A stale cache is served at once
// while a refresh runs in the background, so agents.list stays fast; only
// the first request after start waits for detection.
type agentCatalog struct {
	detect func(context.Context) []AgentDetection
	base   context.Context // cancelled when the daemon stops
	ttl    time.Duration
	now    func() time.Time

	mu      sync.Mutex
	dets    []AgentDetection
	at      time.Time
	running chan struct{} // closed when the in-flight refresh ends
}

func newAgentCatalog(base context.Context, detect func(context.Context) []AgentDetection) *agentCatalog {
	return &agentCatalog{detect: detect, base: base, ttl: agentCatalogTTL, now: time.Now}
}

// get returns detection results. refresh forces a new pass and waits for it.
func (c *agentCatalog) get(ctx context.Context, refresh bool) ([]AgentDetection, error) {
	c.mu.Lock()
	cached, have := c.dets, c.dets != nil
	if have && !refresh && c.now().Sub(c.at) < c.ttl {
		c.mu.Unlock()
		return cached, nil
	}
	done := c.startLocked()
	c.mu.Unlock()
	if have && !refresh {
		return cached, nil
	}
	select {
	case <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dets == nil {
		return nil, errors.New("agent detection did not finish")
	}
	return c.dets, nil
}

// warm starts a detection pass in the background if none has run yet.
func (c *agentCatalog) warm() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dets == nil {
		c.startLocked()
	}
}

func (c *agentCatalog) startLocked() chan struct{} {
	if c.running != nil {
		return c.running
	}
	done := make(chan struct{})
	c.running = done
	go func() {
		ctx, cancel := context.WithTimeout(c.base, agentDetectTimeout)
		dets := c.detect(ctx)
		cancel()
		c.mu.Lock()
		if c.base.Err() == nil {
			c.dets, c.at = dets, c.now()
		}
		c.running = nil
		c.mu.Unlock()
		close(done)
	}()
	return done
}

// LendableAgents reports which agents this lender can lend right now under
// its current config. refresh forces fresh detection (doctor uses it).
func (d *Server) LendableAgents(ctx context.Context, refresh bool) ([]AgentAvailability, error) {
	dets, err := d.agentCatalog.get(ctx, refresh)
	if err != nil {
		return nil, err
	}
	cfg := d.policyConfig()
	// Enabling an integration takes effect on the next request, even
	// if the cached pass deliberately skipped that executable.
	if !refresh && slices.ContainsFunc(dets, func(det AgentDetection) bool {
		return det.skipped && det.enabled(cfg)
	}) {
		dets, err = d.agentCatalog.get(ctx, true)
		if err != nil {
			return nil, err
		}
	}
	list := agentAvailability(dets, d.paths, cfg)
	d.refreshCatalogUsage(ctx, list, cfg.SharesUsageSummary())
	d.syncCreditsPolicy()
	for i := range list {
		if a := &list[i]; a.Available && d.quota.CreditsBlock(a.Name) {
			blockForCredits(a)
		}
	}
	// Window availability changes independently of cached binary detection.
	for i := range list {
		if list[i].Name == "codex" && list[i].Available {
			list[i].CodexFiveHour = d.quota.FreshReading("codex").FiveHour != nil
		}
	}
	applyUsageSharing(list, cfg, d.quota)
	return list, nil
}

// blockForCredits takes an agent off the list while its plan could charge a
// loan to the lender's paid credits.
func blockForCredits(a *AgentAvailability) {
	a.Available, a.Modes, a.ProxyVersion = false, nil, 0
	a.Reason = creditsOnReason(a.Name)
	allow := "agent-lend config set lender.allow_usage_credits true (borrowers can then cost you money)"
	if a.Name == "codex" {
		a.Detail = "Codex spends credits once a plan limit is reached"
		a.Fixes = []string{allow}
		return
	}
	a.Detail = "Claude charges usage credits once a plan limit is reached"
	a.Fixes = []string{"turn usage credits off in claude.ai Settings > Usage", "or: " + allow}
}

// usageSummaryAgents are the subscription agents whose window usage a lender
// may share in agents.list.
var usageSummaryAgents = []string{"claude", "codex", protocol.AgentOpenCodeGo}

// applyUsageSharing adds (or, when the lender opted out, strips) the live
// usage summary each available subscription agent reports to borrowers.
func applyUsageSharing(list []AgentAvailability, cfg config.LenderConfig, quota *QuotaEngine) {
	share := cfg.SharesUsageSummary() && quota != nil
	for i := range list {
		a := &list[i]
		a.Usage = nil
		if !share {
			continue
		}
		if !a.Available || !slices.Contains(usageSummaryAgents, a.Name) {
			continue
		}
		a.Usage = usageSummary(quota.FreshReading(a.Name), quota.ReservePct())
	}
}

func usageSummary(r UsageReading, reservePct int) *protocol.AgentUsageSummary {
	u := &protocol.AgentUsageSummary{ReservePct: reservePct}
	var observed time.Time
	if w := r.FiveHour; w != nil {
		pct := w.UsedPct
		u.FiveHourPct = &pct
		if !w.ResetsAt.IsZero() {
			t := w.ResetsAt.UTC()
			u.FiveHourResetsAt = &t
		}
		observed = w.ObservedAt
	}
	if w := r.SevenDay; w != nil {
		pct := w.UsedPct
		u.WeeklyPct = &pct
		if !w.ResetsAt.IsZero() {
			t := w.ResetsAt.UTC()
			u.WeeklyResetsAt = &t
		}
		if w.ObservedAt.After(observed) {
			observed = w.ObservedAt
		}
	}
	if !observed.IsZero() {
		t := observed.UTC()
		u.ObservedAt = &t
	}
	return u
}

// DetectLendableAgents runs detection once without a daemon, for doctor when
// the daemon is not running.
func DetectLendableAgents(ctx context.Context, cfg config.LenderConfig) []AgentAvailability {
	if cfg.ClaudeBinary == "" {
		cfg.ClaudeBinary = config.DefaultClaudeBinary
	}
	creds := newCredStore(defaultCredentialsDir(), cfg.ClaudeBinary, "", "", "", nil)
	ctx, cancel := context.WithTimeout(ctx, agentDetectTimeout)
	defer cancel()
	paths, _ := config.ResolvePaths()
	dets := detectAgents(ctx, buildAdapterRegistry(cfg), creds, cfg)
	return agentAvailability(dets, paths, cfg)
}

// agentAvailability is everything a lender could lend, in menu order.
func agentAvailability(dets []AgentDetection, paths config.Paths, cfg config.LenderConfig) []AgentAvailability {
	return append(BuildAgentAvailability(dets, cfg), antigravityAvailability(paths, cfg), openCodeGoAvailability(dets, cfg))
}

func buildAdapterRegistry(cfg config.LenderConfig) *adapters.Registry {
	codex := adapters.NewCodex()
	if cfg.CodexBinary != "" {
		codex.Binary = cfg.CodexBinary
	}
	oc := adapters.NewOpenCode()
	if cfg.OpenCodeBinary != "" {
		oc.Binary = cfg.OpenCodeBinary
	}
	return adapters.NewRegistry(codex, oc)
}

func defaultCredentialsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// policyConfig returns the daemon's config with the lending policy (OpenCode
// providers and Go, usage sharing, paid credits) re-read from lender.json, so `agent-lend
// config set` applies without a restart. If the file becomes unreadable,
// disable OpenCode requests and paid credits until repaired.
func (d *Server) policyConfig() config.LenderConfig {
	cfg, err := d.readPolicy()
	if err != nil {
		d.logf("lender config unreadable, disabling OpenCode until repaired: %v", err)
	}
	return cfg
}

// syncCreditsPolicy applies the current allow_usage_credits setting. It runs on
// every timer tick, so it leaves reporting an unreadable file to policyConfig.
func (d *Server) syncCreditsPolicy() {
	cfg, _ := d.readPolicy()
	d.quota.SetAllowCredits(cfg.AllowUsageCredits)
}

func (d *Server) readPolicy() (config.LenderConfig, error) {
	cfg := d.cfg
	if d.configPath == "" {
		return cfg, nil
	}
	fresh, err := config.LoadLenderConfig(d.configPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return cfg, nil
	case err != nil:
		cfg.AllowedOpenCodeProviders = nil
		cfg.OpenCodeGoEnabled = false
		cfg.AllowUsageCredits = false
		return cfg, err
	}
	cfg.AllowedOpenCodeProviders = fresh.AllowedOpenCodeProviders
	cfg.OpenCodeProviderEndpoints = fresh.OpenCodeProviderEndpoints
	cfg.OpenCodeGoEnabled = fresh.OpenCodeGoEnabled
	cfg.ShareUsageSummary = fresh.ShareUsageSummary
	cfg.AllowUsageCredits = fresh.AllowUsageCredits
	return cfg, nil
}

func (pc *peerConn) handleAgentsList(env protocol.Envelope) {
	ctx, cancel := context.WithTimeout(pc.ctx, agentDetectTimeout+5*time.Second)
	defer cancel()
	list, err := pc.daemon.LendableAgents(ctx, false)
	if err != nil {
		_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
			Code:    "unavailable",
			Message: "agent detection did not finish; try again",
			RefID:   env.ID,
		})
		return
	}
	resp := protocol.AgentsListResponse{Agents: make([]protocol.LendableAgent, 0, len(list))}
	for _, a := range list {
		resp.Agents = append(resp.Agents, a.LendableAgent)
	}
	_ = pc.codec.WriteMessage(protocol.MsgAgentsListResponse, env.ID, resp)
}

// setLendModes advertises how an available agent can be lent. OpenCode needs at
// least one provider with a known endpoint and verified pricing.
func setLendModes(a *protocol.LendableAgent, cfg config.LenderConfig) {
	if !a.Available {
		return
	}
	if a.Name == "opencode" {
		for _, p := range a.Providers {
			if _, reason := selectUSDModel(cfg, protocol.LeaseRequest{Provider: p}); reason == "" && verifiedProvider(cfg, p) {
				a.ProxyProviders = append(a.ProxyProviders, p)
			}
		}
		a.Providers = a.ProxyProviders
		if len(a.ProxyProviders) == 0 {
			a.Available = false
			a.Reason = "no verified USD provider pricing"
			return
		}
		a.USDVersion = protocol.USDVersion
	}
	a.Modes = []string{protocol.ModeProxy}
	a.ProxyVersion = protocol.ProxyProtocolVersion
}
