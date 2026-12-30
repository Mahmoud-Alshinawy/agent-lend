package lender

import (
	"context"
	"errors"
	"fmt"
	"os"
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
	reasonExperimentalOff = "lender hasn't enabled experimental agents"
	reasonNotInstalled    = "not installed on the lender"
	reasonNoAPIKeys       = "no supported API key is available on the lender"
	reasonOpenCodeOff     = "lender disabled all OpenCode providers"
	reasonCheckFailed     = "command check failed on the lender. Run agent-lend doctor there"
)

// AgentDetection is one agent's detection result plus the static facts the
// availability rules need.
type AgentDetection struct {
	Name         string
	Experimental bool
	Limits       adapters.QuotaCapabilities
	Result       adapters.DetectResult
	skipped      bool // Disabled by policy, so no CLI was started.
	// ModelGroups is set for agents whose quota is per model (agy) when they
	// are usable and the groups could be read.
	ModelGroups []adapters.ModelGroup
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
var claudeLimits = adapters.QuotaCapabilities{FiveHourPct: true, WeeklyPct: true, USD: true, Turns: true}

func quotaKind(l adapters.QuotaCapabilities) protocol.QuotaKind {
	if l.HasPercentWindows() {
		return protocol.QuotaPercentWindows
	}
	return protocol.QuotaUSDTokensTurns
}

// binaryConfigKey is the lender config key that points at an agent's binary.
func binaryConfigKey(agent string) string {
	if agent == "agy" {
		return "antigravity_binary"
	}
	return agent + "_binary"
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
				Name:         det.Name,
				QuotaKind:    quotaKind(det.Limits),
				Experimental: det.Experimental,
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

		// The lender's deliberate choice is the borrower's most useful reason.
		if det.Experimental && !cfg.AllowExperimentalAgents {
			reasons = append(reasons, reasonExperimentalOff)
			details = append(details, "experimental agents are disabled in the lender config")
		}
		switch {
		case det.skipped:
			// The policy check is sufficient. We have no evidence that
			// the disabled executable is missing or signed out.
			if det.Name == "opencode" {
				reasons = append(reasons, reasonOpenCodeOff)
				details = append(details, "allowed_opencode_providers is empty")
				addFix("agent-lend config set lender.allowed_opencode_providers <name>")
			} else if len(reasons) == 0 {
				reasons = append(reasons, "agent check pending")
			}
		case r.Binary == "":
			reasons = append(reasons, reasonNotInstalled)
			details = append(details, nonEmpty(r.Problem, det.Name+" was not found on PATH"))
			addFix(fmt.Sprintf("install %s, or: agent-lend config set lender.%s /path/to/%s", det.Name, binaryConfigKey(det.Name), det.Name))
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
		if det.ModelGroups != nil && len(reasons) == 0 {
			c := lendableModels(det.ModelGroups, ClampReservePct(cfg.ReservePct), cfg.AllowedModels)
			if c.Considered && len(c.Models) == 0 {
				reason, _ := noModelQuotaReason(c.FreesAt)
				reasons = append(reasons, reason)
				details = append(details, "every "+det.Name+" model group is inside the reserve or past its weekly limit")
			}
			a.Models = c.Models
		}
		if det.Experimental && !cfg.AllowExperimentalAgents {
			addFix("agent-lend config set lender.allow_experimental_agents true")
		}

		a.Available = len(reasons) == 0
		if !a.Available {
			a.Reason = reasons[0]
			a.Providers = nil
			a.Models = nil
		}
		a.Detail = strings.Join(details, "; ")
		a.Fixes = fixes
		setLendModes(&a.LendableAgent, cfg)
		if a.Available && r.ProxyProblem != "" {
			if slices.Contains(a.Modes, protocol.ModeChat) {
				a.Modes = []string{protocol.ModeChat}
			} else {
				a.Available = false
				a.Reason = "native proxy unavailable on the lender"
				a.Modes = nil
				a.Providers, a.ProxyProviders = nil, nil
			}
			a.ProxyVersion = 0
			a.Detail = "native unavailable: " + r.ProxyProblem
		}
		if a.Available && r.ChatProblem != "" {
			if !slices.Contains(a.Modes, protocol.ModeProxy) {
				a.Modes = nil
				a.Available = false
				a.Reason = "lender has no compatible native or chat mode"
				a.Detail += "; chat unavailable: " + r.ChatProblem
			} else {
				a.Modes = []string{protocol.ModeProxy}
				a.Detail = "native only. Chat unavailable: " + r.ChatProblem
			}
		}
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
	return detectAgents(ctx, d.adapters, d.launcher, d.proxy.creds, cfg)
}

func (det AgentDetection) enabled(cfg config.LenderConfig) bool {
	return (!det.Experimental || cfg.AllowExperimentalAgents) &&
		(det.Name != "opencode" || len(cfg.AllowedOpenCodeProviders) > 0 || cfg.OpenCodeGoEnabled)
}

// Running an agent for a menu lookup can spawn CLI helpers on the lender.
// Probe only enabled integrations. Native Gemini is handled by withGemini
// and never requires invoking the experimental Antigravity CLI.
func detectAgents(ctx context.Context, reg *adapters.Registry, launcher *Launcher, creds *credStore, cfg config.LenderConfig) []AgentDetection {
	ads := reg.All()
	out := make([]AgentDetection, 1+len(ads))
	var wg sync.WaitGroup
	wg.Go(func() {
		out[0] = AgentDetection{Name: "claude", Limits: claudeLimits, Result: launcher.detectClaude(ctx, creds)}
	})
	for i, ad := range ads {
		out[i+1] = AgentDetection{Name: ad.Name(), Experimental: ad.Experimental(), Limits: ad.Limits()}
		if !out[i+1].enabled(cfg) {
			out[i+1].skipped = true
			continue
		}
		wg.Add(1)
		go func(i int, ad adapters.Adapter) {
			defer wg.Done()
			out[i+1].Result = ad.Detect(ctx)
			r := out[i+1].Result
			if lister, ok := ad.(adapters.ModelLister); ok && r.Binary != "" && r.AuthOK && r.Problem == "" {
				if groups, err := lister.ModelGroups(ctx); err == nil {
					out[i+1].ModelGroups = groups
				}
			}
		}(i, ad)
	}
	wg.Wait()
	return out
}

// Check the same local login the proxy uses. A valid local token cannot
// prove the provider has not revoked it, so upstream 401 handling still applies.
func (l *Launcher) detectClaude(ctx context.Context, creds *credStore) adapters.DetectResult {
	res := adapters.DetectResult{Agent: "claude", AuthOK: true}
	bin := l.claudeBinary()
	switch l.runner.(type) {
	case ExecRunner, *ExecRunner:
	default:
		// A substitute runner (tests) starts the process itself.
		res.Binary = bin
		return res
	}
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
	list := withGemini(BuildAgentAvailability(dets, cfg), d.paths, cfg)
	list = append(list, openCodeGoAvailability(dets, cfg))
	if cfg.SharesUsageSummary() {
		d.refreshCatalogUsage(ctx, list)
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
			for j := range a.Models {
				a.Models[j].FiveHourPct, a.Models[j].WeeklyPct = nil, nil
			}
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
	l := NewLauncher(cfg, nil)
	creds := newCredStore(l.credentialsDir, cfg.ClaudeBinary, "", "", "", nil)
	ctx, cancel := context.WithTimeout(ctx, agentDetectTimeout)
	defer cancel()
	paths, _ := config.ResolvePaths()
	dets := detectAgents(ctx, buildAdapterRegistry(cfg), l, creds, cfg)
	return append(withGemini(BuildAgentAvailability(dets, cfg), paths, cfg), openCodeGoAvailability(dets, cfg))
}

// policyConfig returns the daemon's config with the lending policy
// (allow_experimental_agents, allowed_opencode_providers) re-read from
// lender.json, so `agent-lend config set` applies without a restart. If the
// file becomes unreadable, disable OpenCode requests until repaired.
func (d *Server) policyConfig() config.LenderConfig {
	cfg := d.cfg
	if d.configPath == "" {
		return cfg
	}
	fresh, err := config.LoadLenderConfig(d.configPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return cfg
	case err != nil:
		d.logf("lender config unreadable, disabling OpenCode until repaired: %v", err)
		cfg.AllowedOpenCodeProviders = nil
		cfg.OpenCodeGoEnabled = false
		return cfg
	}
	cfg.AllowExperimentalAgents = fresh.AllowExperimentalAgents
	cfg.AllowedOpenCodeProviders = fresh.AllowedOpenCodeProviders
	cfg.OpenCodeProviderEndpoints = fresh.OpenCodeProviderEndpoints
	cfg.OpenCodeGoEnabled = fresh.OpenCodeGoEnabled
	cfg.ShareUsageSummary = fresh.ShareUsageSummary
	return cfg
}

func (pc *peerConn) handleAgentsList(env protocol.Envelope) {
	ctx, cancel := context.WithTimeout(context.Background(), agentDetectTimeout+5*time.Second)
	defer cancel()
	go func() {
		select {
		case <-pc.closeCh:
			cancel()
		case <-ctx.Done():
		}
	}()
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

// setLendModes advertises the modes an available agent can be lent in.
// Proxy mode covers claude, codex and OpenCode providers with a known
// endpoint. withGemini adds native agy separately from subscription detection.
func setLendModes(a *protocol.LendableAgent, cfg config.LenderConfig) {
	if !a.Available {
		return
	}
	a.Modes = []string{protocol.ModeChat}
	chat := true
	proxy := false
	switch a.Name {
	case "claude", "codex":
		proxy = true
	case "opencode":
		for _, p := range a.Providers {
			if _, reason := selectUSDModel(cfg, protocol.LeaseRequest{Provider: p}); reason == "" && verifiedProvider(cfg, p) {
				a.ProxyProviders = append(a.ProxyProviders, p)
			}
		}
		a.Providers = a.ProxyProviders
		proxy = len(a.ProxyProviders) > 0
		chat = slices.ContainsFunc(a.Providers, func(p string) bool { return !strings.EqualFold(p, proxypolicy.OpenCodeConsoleProvider) })
		if proxy {
			a.USDVersion = protocol.USDVersion
		} else {
			a.Available = false
			a.Reason = "no verified USD provider pricing"
			a.Modes = nil
		}
	}
	if proxy {
		a.Modes = []string{protocol.ModeProxy}
		if chat {
			a.Modes = append(a.Modes, protocol.ModeChat)
		}
		a.ProxyVersion = protocol.ProxyProtocolVersion
	}
}
