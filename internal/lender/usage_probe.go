package lender

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/apiproxy"
)

const (
	defaultClaudeUsageURL = "https://api.anthropic.com/api/oauth/usage"
	claudeUsageUserAgent  = "claude-code/2.1.345"
	usageProbeCooldown    = 60 * time.Second
	usageProbeTimeout     = 4 * time.Second
	// catalogUsageWait caps how long agents.list waits on live usage probes.
	catalogUsageWait  = 2 * time.Second
	maxUsageProbeBody = 64 << 10
)

// ObserveExternal records a fresh lender account usage reading obtained out of
// band (not from a borrower request) without charging any borrower lease.
func (e *QuotaEngine) ObserveExternal(agent string, windows apiproxy.Windows) {
	if e == nil || windows.Empty() {
		return
	}
	e.mu.Lock()
	now := e.now().UTC()
	transitions := e.accountLocked(agent, windows, now, now, false)
	_, _ = e.finishSampleLocked(transitions)
}

// refreshAccountUsage returns the freshest known usage reading for agent,
// probing the provider once per cooldown when either 5h or weekly usage is
// still missing or stale.
func (d *Daemon) refreshAccountUsage(ctx context.Context, agent string) UsageReading {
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

func (p *apiProxy) probeAccountUsage(ctx context.Context, agent string) {
	if p == nil || p.d == nil || p.d.quota == nil || !p.liveProbes {
		return
	}
	now := p.d.quota.now().UTC()
	p.mu.Lock()
	if p.usageProbeInflight == nil {
		p.usageProbeInflight = map[string]chan struct{}{}
	}
	if p.usageProbeLast == nil {
		p.usageProbeLast = map[string]time.Time{}
	}
	if ch, ok := p.usageProbeInflight[agent]; ok {
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		return
	}
	if last, ok := p.usageProbeLast[agent]; ok && now.Sub(last) < usageProbeCooldown {
		p.mu.Unlock()
		return
	}
	ch := make(chan struct{})
	p.usageProbeInflight[agent] = ch
	p.usageProbeLast[agent] = now
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		delete(p.usageProbeInflight, agent)
		p.mu.Unlock()
		close(ch)
	}()

	pctx, cancel := context.WithTimeout(ctx, usageProbeTimeout)
	defer cancel()

	var windows apiproxy.Windows
	switch agent {
	case "claude":
		windows = p.probeClaudeUsage(pctx)
	case "codex":
		windows = p.probeCodexUsage(pctx)
	case openCodeGo:
		windows = p.probeOpenCodeGoUsage(pctx)
	default:
		return
	}
	if !windows.Empty() {
		p.d.quota.ObserveExternal(agent, windows)
	}
}

func (p *apiProxy) probeClaudeUsage(ctx context.Context) apiproxy.Windows {
	if p.creds == nil || p.client == nil || p.claudeUsageURL == "" {
		return apiproxy.Windows{}
	}
	cr, err := p.creds.get(ctx, apiproxy.ClaudeUpstream())
	if err != nil {
		return apiproxy.Windows{}
	}
	auth := cr.headers["Authorization"]
	if auth == "" {
		return apiproxy.Windows{}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.claudeUsageURL, nil)
	if err != nil {
		return apiproxy.Windows{}
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", claudeUsageUserAgent)
	resp, err := p.client.Do(req)
	if err != nil {
		return apiproxy.Windows{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return apiproxy.Windows{}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageProbeBody))
	if err != nil {
		return apiproxy.Windows{}
	}
	return parseClaudeOAuthUsage(body, p.d.quota.now().UTC())
}

func parseClaudeOAuthUsage(body []byte, now time.Time) apiproxy.Windows {
	type oauthWindow struct {
		Utilization *float64 `json:"utilization"`
		ResetsAt    string   `json:"resets_at"`
	}
	var doc struct {
		FiveHour *oauthWindow `json:"five_hour"`
		SevenDay *oauthWindow `json:"seven_day"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return apiproxy.Windows{}
	}
	convert := func(src *oauthWindow) *apiproxy.Window {
		if src == nil || src.Utilization == nil || !validPct(*src.Utilization) {
			return nil
		}
		w := &apiproxy.Window{UsedPct: *src.Utilization}
		if src.ResetsAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, src.ResetsAt); err == nil && t.After(now) {
				w.ResetsAt = t.UTC()
			}
		}
		return w
	}
	return apiproxy.Windows{
		FiveHour: convert(doc.FiveHour),
		SevenDay: convert(doc.SevenDay),
	}
}

func (p *apiProxy) probeCodexUsage(ctx context.Context) apiproxy.Windows {
	if p.creds == nil || p.creds.run == nil {
		return apiproxy.Windows{}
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
		return apiproxy.Windows{}
	}
	return codexAccountWindows(raw, p.d.quota.now().UTC())
}

func (p *apiProxy) probeOpenCodeGoUsage(ctx context.Context) apiproxy.Windows {
	if p.goBillingBlocked.Load() || !p.d.policyConfig().OpenCodeGoEnabled {
		return apiproxy.Windows{}
	}
	select {
	case p.goSlot <- struct{}{}:
		defer func() { <-p.goSlot }()
	default:
		return apiproxy.Windows{}
	}
	up, err := apiproxy.OpenCodeUpstream(apiproxy.OpenCodeGoProvider, nil)
	if err != nil {
		return apiproxy.Windows{}
	}
	creds, err := p.creds.get(ctx, up)
	if err != nil {
		return apiproxy.Windows{}
	}
	u, err := p.readOpenCodeGoUsage(ctx, creds)
	if err != nil {
		return apiproxy.Windows{}
	}
	return u.windows()
}

func (d *Daemon) refreshCatalogUsage(ctx context.Context, list []AgentAvailability) {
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
		if r.FiveHour != nil && r.SevenDay != nil {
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
