package lender

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const (
	defaultClaudeUsageURL = "https://api.anthropic.com/api/oauth/usage"
	claudeUsageUserAgent  = "claude-code/2.1.345"
	usageProbeCooldown    = 60 * time.Second
	// A failed probe is retried soon, then less often while it keeps failing.
	usageProbeRetry = 5 * time.Second
	// usageProbeSoon is the cooldown for a reading that requests wait for.
	usageProbeSoon    = 15 * time.Second
	usageProbeTimeout = 4 * time.Second
	// catalogUsageWait caps how long agents.list waits on live usage probes.
	catalogUsageWait  = 2 * time.Second
	maxUsageProbeBody = 64 << 10
)

// ObserveExternal records a fresh lender account usage reading obtained out of
// band (not from a borrower request) without charging any borrower lease.
func (e *QuotaEngine) ObserveExternal(agent string, windows proxypolicy.Windows) {
	e.observeUsage(agent, windows, time.Time{})
}

// observeUsage is ObserveExternal for an answer to a request sent at started.
func (e *QuotaEngine) observeUsage(agent string, windows proxypolicy.Windows, started time.Time) {
	if e == nil || windows.Empty() {
		return
	}
	e.mu.Lock()
	now := e.now().UTC()
	transitions := e.accountLocked(agent, windows, started, now, false)
	_, _ = e.finishSampleLocked(transitions)
}

// refreshAccountUsage returns the freshest known usage reading for agent,
// probing the provider, at most as often as finishUsageProbe allows, when either 5h or weekly usage is
// still missing or stale.
func (d *Server) refreshAccountUsage(ctx context.Context, agent string) UsageReading {
	if d == nil || d.quota == nil {
		return UsageReading{}
	}
	r := d.quota.FreshReading(agent)
	if r.FiveHour != nil && r.SevenDay != nil {
		return r
	}
	if d.proxy == nil {
		return r
	}
	d.proxy.probeAccountUsage(ctx, agent)
	return d.quota.FreshReading(agent)
}

// refreshCredits asks the provider again whether paid credits are on, if the
// last answer is older than maxAge or they stopped lending. It shares the usage
// probe and its cooldown.
func (p *apiProxy) refreshCredits(ctx context.Context, agent string, maxAge time.Duration) {
	if hasUsageCredits(agent) && (p.d.quota.CreditsBlock(agent) || p.d.quota.creditsStale(agent, maxAge)) {
		p.probeAccountUsage(ctx, agent)
	}
}

// accountUsage is one answer from a usage probe.
type accountUsage struct {
	windows proxypolicy.Windows
	models  []proxypolicy.ModelLimit
	credits proxypolicy.Credits
}

// usageProbe is one agent's probe state, guarded by apiProxy.mu.
type usageProbe struct {
	inflight chan struct{} // closed when the running probe ends
	next     time.Time     // no new probe before this
	soon     time.Time     // nor before this if a request waits for it
	began    time.Time     // when the last successful one was sent
	failures int           // in a row
}

// errProbeSkipped means the provider was not asked, so nothing failed.
var errProbeSkipped = errors.New("usage probe skipped")

var (
	errProbeLogin   = errors.New("the login needs attention")
	errProbeRequest = errors.New("the request to the provider failed")
)

func (p *apiProxy) probeAccountUsage(ctx context.Context, agent string) {
	p.probeUsageSince(ctx, agent, time.Time{})
}

// nextUsageReading is when a reading that shows usage up to at can be had.
func (p *apiProxy) nextUsageReading(agent string, at time.Time) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.usageProbes[agent]; st != nil && st.soon.After(at) {
		return st.soon
	}
	return at
}

// probeUsageSince reads the usage unless there is a reading from since or later.
// With a since, it only keeps to the short cooldown.
func (p *apiProxy) probeUsageSince(ctx context.Context, agent string, since time.Time) {
	if p == nil || p.d == nil || p.d.quota == nil || !p.liveProbes {
		return
	}
	var probe func(context.Context) (accountUsage, error)
	switch agent {
	case "claude":
		probe = p.probeClaudeUsage
	case "codex":
		probe = p.probeCodexUsage
	case openCodeGo:
		probe = p.probeOpenCodeGoUsage
	default:
		return
	}
	p.mu.Lock()
	if p.usageProbes == nil {
		p.usageProbes = map[string]*usageProbe{}
	}
	st := p.usageProbes[agent]
	if st == nil {
		st = &usageProbe{}
		p.usageProbes[agent] = st
	}
	for st.inflight != nil {
		ch := st.inflight
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return
		}
		if since.IsZero() {
			return
		}
		p.mu.Lock() // that one may have been asked too early
	}
	wait := st.next
	if !since.IsZero() {
		wait = st.soon
	}
	if p.d.quota.now().Before(wait) || !since.IsZero() && !st.began.Before(since) {
		p.mu.Unlock()
		return
	}
	ch := make(chan struct{})
	st.inflight = ch
	p.mu.Unlock()

	err := errProbeSkipped
	var began time.Time
	defer func() {
		p.finishUsageProbe(agent, st, began, err)
		close(ch)
	}()

	pctx, cancel := context.WithTimeout(ctx, usageProbeTimeout)
	defer cancel()
	startedAt := p.d.quota.now()
	began = startedAt
	usage, perr := probe(pctx)
	if perr == nil {
		if !usage.windows.Empty() {
			p.d.quota.observeModelLimits(agent, usage.models, startedAt, true)
		}
		p.d.quota.observeUsage(agent, usage.windows, startedAt)
		p.d.quota.ObserveCredits(agent, usage.credits, startedAt)
	}
	switch {
	case perr == nil && usage.windows.Empty():
		perr = errors.New("the provider sent no usage reading")
	case perr == nil:
	case ctx.Err() != nil:
		perr = errProbeSkipped // the caller left
	case pctx.Err() != nil:
		perr = errors.New("the provider did not answer in time")
	}
	err = perr
}

// finishUsageProbe schedules the next probe: after the cooldown following a
// reading, or after a growing wait following failures. It logs only when
// probing starts to fail or works again. Errors here never carry provider
// output, which could hold secrets.
func (p *apiProxy) finishUsageProbe(agent string, st *usageProbe, began time.Time, err error) {
	p.mu.Lock()
	failedBefore := st.failures > 0
	wait := usageProbeCooldown
	switch {
	case err == nil:
		st.failures, st.began = 0, began
	case errors.Is(err, errProbeSkipped):
		wait = usageProbeRetry
	default:
		wait = min(usageProbeRetry<<min(st.failures, 4), usageProbeCooldown)
		st.failures++
	}
	failing := st.failures > 0
	st.next = p.d.quota.now().Add(wait)
	st.soon = p.d.quota.now().Add(min(wait, usageProbeSoon))
	if st.failures > 1 {
		st.soon = st.next
	}
	st.inflight = nil
	p.mu.Unlock()
	switch {
	case failing && !failedBefore:
		p.d.logf("usage: can't read %s usage, will keep trying: %v", agent, err)
	case failedBefore && !failing:
		p.d.logf("usage: reading %s usage works again", agent)
	}
}

func (p *apiProxy) probeClaudeUsage(ctx context.Context) (accountUsage, error) {
	if p.creds == nil || p.client == nil || p.claudeUsageURL == "" {
		return accountUsage{}, errProbeSkipped
	}
	cr, err := p.creds.get(ctx, proxypolicy.ClaudeUpstream())
	if err != nil {
		return accountUsage{}, errProbeLogin
	}
	auth := cr.headers["Authorization"]
	if auth == "" {
		return accountUsage{}, errProbeLogin
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.claudeUsageURL, nil)
	if err != nil {
		return accountUsage{}, errProbeRequest
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", claudeUsageUserAgent)
	resp, err := p.client.Do(req)
	if err != nil {
		return accountUsage{}, errProbeRequest
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return accountUsage{}, fmt.Errorf("the provider answered with status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageProbeBody))
	if err != nil {
		return accountUsage{}, errProbeRequest
	}
	windows, models := proxypolicy.ParseClaudeUsage(body, p.d.quota.now().UTC())
	return accountUsage{windows: windows, models: models, credits: parseClaudeOAuthCredits(body)}, nil
}

// parseClaudeOAuthCredits reads extra_usage.is_enabled, which Anthropic's Agent
// SDK describes as false while extra usage can't cover requests. A null
// extra_usage means the plan has none. spend.enabled only decides when
// extra_usage does not; that it means the same is inferred.
func parseClaudeOAuthCredits(body []byte) proxypolicy.Credits {
	var doc struct {
		ExtraUsage json.RawMessage `json:"extra_usage"`
		Spend      json.RawMessage `json:"spend"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return proxypolicy.CreditsUnknown
	}
	var extra *struct {
		Enabled *bool `json:"is_enabled"`
	}
	var spend *struct {
		Enabled *bool `json:"enabled"`
	}
	extraOK := len(doc.ExtraUsage) > 0 && json.Unmarshal(doc.ExtraUsage, &extra) == nil
	_ = json.Unmarshal(doc.Spend, &spend)
	state := func(on bool) proxypolicy.Credits {
		if on {
			return proxypolicy.CreditsOn
		}
		return proxypolicy.CreditsOff
	}
	switch {
	case extraOK && extra != nil && extra.Enabled != nil:
		return state(*extra.Enabled)
	case spend != nil && spend.Enabled != nil:
		return state(*spend.Enabled)
	case extraOK && extra == nil:
		return proxypolicy.CreditsOff
	}
	return proxypolicy.CreditsUnknown
}

func (p *apiProxy) probeCodexUsage(ctx context.Context) (accountUsage, error) {
	if p.creds == nil || p.creds.run == nil {
		return accountUsage{}, errProbeSkipped
	}
	raw, err := p.creds.run(ctx, refreshCmd{
		name: p.creds.codexBin,
		args: []string{"app-server"},
		stdin: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"agent-lend","version":"1"}}}` + "\n" +
			`{"jsonrpc":"2.0","method":"initialized"}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"account/rateLimits/read"}` + "\n"),
		doneMarker: `"id":2`,
	})
	if err != nil || ctx.Err() != nil {
		return accountUsage{}, errors.New("the Codex CLI did not report usage")
	}
	return accountUsage{windows: codexAccountWindows(raw, p.d.quota.now().UTC()), credits: codexAccountCredits(raw)}, nil
}

func (p *apiProxy) probeOpenCodeGoUsage(ctx context.Context) (accountUsage, error) {
	if p.goBillingBlocked.Load() || !p.d.policyConfig().OpenCodeGoEnabled {
		return accountUsage{}, errProbeSkipped
	}
	select {
	case p.goSlot <- struct{}{}:
		defer func() { <-p.goSlot }()
	default:
		return accountUsage{}, errProbeSkipped
	}
	up, err := proxypolicy.OpenCodeUpstream(proxypolicy.OpenCodeGoProvider, nil)
	if err != nil {
		return accountUsage{}, errProbeRequest
	}
	creds, err := p.creds.get(ctx, up)
	if err != nil {
		return accountUsage{}, errProbeLogin
	}
	u, err := p.readOpenCodeGoUsage(ctx, creds)
	if err != nil {
		return accountUsage{}, errProbeRequest
	}
	return accountUsage{windows: u.windows()}, nil
}

// refreshCatalogUsage reads what the agent list needs: whether paid credits are
// on, and the usage windows if the lender shares them.
func (d *Server) refreshCatalogUsage(ctx context.Context, list []AgentAvailability, share bool) {
	if d == nil || d.proxy == nil || !d.proxy.liveProbes || d.quota == nil {
		return
	}
	// Probes outlive this request: a borrower should get the agent list
	// quickly, and a slow provider reading lands in the next list instead.
	base := context.Background()
	if d.agentCatalog != nil && d.agentCatalog.base != nil {
		base = d.agentCatalog.base
	}
	var wg sync.WaitGroup
	for _, a := range list {
		if !a.Available {
			continue
		}
		if a.Name != "claude" && a.Name != "codex" && a.Name != openCodeGo {
			continue
		}
		r := d.quota.FreshReading(a.Name)
		if (!share || r.FiveHour != nil && r.SevenDay != nil) &&
			(!hasUsageCredits(a.Name) || !d.quota.creditsStale(a.Name, freshReadingAge)) {
			continue
		}
		agent := a.Name
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.proxy.probeAccountUsage(base, agent)
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	wait := time.NewTimer(catalogUsageWait)
	defer wait.Stop()
	select {
	case <-done:
	case <-wait.C:
	case <-ctx.Done():
	}
}
