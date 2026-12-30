package lender

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const (
	openCodeGo                     = protocol.AgentOpenCodeGo
	openCodeGoIntegration          = "opencode"
	openCodeGoUsageURL             = "https://opencode.ai/inference/go/v1/usage"
	openCodeGoUsageWait            = 15 * time.Second
	reasonOpenCodeGoOff            = "lender hasn't opted in to OpenCode Go"
	reasonOpenCodeGoBillingBlocked = "OpenCode Go lending is suspended after unexpected billing. Check Use balance and your paid budget on the lender before restarting agent-lend."
)

func openCodeGoAvailability(dets []AgentDetection, cfg config.LenderConfig) AgentAvailability {
	a := AgentAvailability{LendableAgent: protocol.LendableAgent{Name: openCodeGo, QuotaKind: protocol.QuotaPercentWindows}}
	for _, det := range dets {
		if det.Name == openCodeGoIntegration {
			a.Binary, a.Version = det.Result.Binary, det.Result.Version
			a.Reason = openCodeGoProblem(cfg, det.Result)
			break
		}
	}
	if a.Binary == "" && a.Reason == "" {
		a.Reason = openCodeGoProblem(cfg, adapters.DetectResult{})
	}
	a.Detail = a.Reason
	if !cfg.OpenCodeGoEnabled {
		a.Detail = "Confirm Use balance is OFF and the paid budget is zero before enabling OpenCode Go lending."
	}
	if a.Reason == "" {
		a.Available = true
		a.Modes = []string{protocol.ModeProxy}
		a.ProxyVersion = protocol.ProxyProtocolVersion
		a.Providers = []string{proxypolicy.OpenCodeGoProvider}
		a.ProxyProviders = a.Providers
	}
	return a
}

func openCodeGoProblem(cfg config.LenderConfig, det adapters.DetectResult) string {
	switch {
	case !cfg.OpenCodeGoEnabled:
		return reasonOpenCodeGoOff
	case det.Binary == "":
		return "OpenCode is not installed on the lender"
	case det.CheckFailed:
		return reasonCheckFailed
	case !slices.Contains(det.KeyProviders, openCodeGoIntegration):
		return "lender has no OpenCode Console API key for Go"
	default:
		return det.ProxyProblem
	}
}

func (d *Daemon) validateOpenCodeGoLease(ctx context.Context, cfg config.LenderConfig, req protocol.LeaseRequest) error {
	switch {
	case !cfg.OpenCodeGoEnabled:
		return errors.New(reasonOpenCodeGoOff)
	case req.Mode != protocol.ModeProxy || req.Provider != proxypolicy.OpenCodeGoProvider:
		return errors.New("OpenCode Go requires proxy mode and provider " + proxypolicy.OpenCodeGoProvider)
	case req.USDVersion != 0 || req.Budget != 0 || req.MaxUSD != 0:
		return errors.New("OpenCode Go requires a zero paid budget")
	case req.MaxTokens != 0 || req.MaxTurns != 0:
		return errors.New("OpenCode Go supports percentage caps with --5h and --weekly")
	case !validPct(req.WeeklyPct) || !validPct(req.FiveHourPct):
		return errors.New("OpenCode Go caps must be percentages from 0 to 100")
	}
	if model := strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), proxypolicy.OpenCodeGoProvider+"/"); model != "" && !modelAllowed(cfg.AllowedModels, model) {
		return errors.New("lender disallows OpenCode Go model " + model)
	}
	ad, err := d.adapters.Resolve(openCodeGoIntegration, false)
	if err != nil {
		return err
	}
	if reason := openCodeGoProblem(cfg, ad.Detect(ctx)); reason != "" {
		return errors.New(reason)
	}
	return nil
}

type openCodeGoMeter struct {
	proxypolicy.Window
	limited bool
}

type openCodeGoUsage struct {
	rolling, weekly, monthly openCodeGoMeter
}

func (u openCodeGoUsage) windows() proxypolicy.Windows {
	return proxypolicy.Windows{FiveHour: &u.rolling.Window, SevenDay: &u.weekly.Window}
}

func (u openCodeGoUsage) reading() UsageReading {
	return UsageReading{
		FiveHour: &windowSnapshot{UsedPct: u.rolling.UsedPct, ResetsAt: u.rolling.ResetsAt},
		SevenDay: &windowSnapshot{UsedPct: u.weekly.UsedPct, ResetsAt: u.weekly.ResetsAt},
	}
}

func (p *apiProxy) openCodeGoLeaseReading(ctx context.Context) (UsageReading, string, error) {
	select {
	case p.goSlot <- struct{}{}:
		defer func() { <-p.goSlot }()
	case <-ctx.Done():
		return UsageReading{}, "", errors.New("agent-lend: OpenCode Go usage check did not finish, try again")
	}
	if p.goBillingBlocked.Load() {
		return UsageReading{}, "", errors.New(reasonOpenCodeGoBillingBlocked)
	}
	up, err := proxypolicy.OpenCodeUpstream(proxypolicy.OpenCodeGoProvider, nil)
	if err != nil {
		return UsageReading{}, "", err
	}
	creds, err := p.creds.get(ctx, up)
	if err != nil {
		return UsageReading{}, "", errors.New("agent-lend: the lender's OpenCode Console key needs attention")
	}
	fingerprint := goKeyFingerprint(creds)
	if err = p.useOpenCodeGoAccount(fingerprint); err != nil {
		return UsageReading{}, "", err
	}
	u, err := p.readOpenCodeGoUsage(ctx, creds)
	if err != nil {
		return UsageReading{}, "", err
	}
	q := p.d.quota
	q.mu.Lock()
	now := q.now().UTC()
	transitions := q.accountLocked(openCodeGo, u.windows(), now, now, true)
	if _, err := q.finishSampleLocked(transitions); err != nil {
		return UsageReading{}, "", errors.New("agent-lend: could not update OpenCode Go quota")
	}
	if r, blocked := u.blocked(q.ReservePct(), q.now()); blocked {
		return UsageReading{}, "", r
	}
	return u.reading(), fingerprint, nil
}

func goKeyFingerprint(creds upstreamCreds) string {
	digest := sha256.Sum256([]byte("agent-lend OpenCode Go\x00" + creds.headers["Authorization"]))
	return hex.EncodeToString(digest[:])
}

// Go quota windows describe one account. A new key must not reuse another
// account's quota baselines or lend while approvals for the previous key stand.
// Called with the subscription slot held.
func (p *apiProxy) useOpenCodeGoAccount(fingerprint string) error {
	if p.goAccount == fingerprint {
		return nil
	}
	q := p.d.quota
	q.mu.Lock()
	defer q.mu.Unlock()
	active := false
	for _, l := range q.leases {
		if l.Agent != openCodeGo || l.IsTerminal() {
			continue
		}
		if l.GoKeyFingerprint != fingerprint {
			return errors.New("agent-lend: the lender's OpenCode Go key changed. End previous Go leases before approving the new key")
		}
		active = true
	}
	if !active {
		delete(q.agentWindows, openCodeGo)
	}
	p.goAccount = fingerprint
	p.lastGoUsage = openCodeGoUsage{}
	return nil
}

func (p *apiProxy) createOpenCodeGoLease(params LeaseCreateParams) (LeaseRecord, error) {
	timer := time.NewTimer(p.slotWait)
	defer timer.Stop()
	select {
	case p.goSlot <- struct{}{}:
		defer func() { <-p.goSlot }()
	case <-timer.C:
		return LeaseRecord{}, errors.New("OpenCode Go is busy, try again")
	}
	if p.goBillingBlocked.Load() {
		return LeaseRecord{}, errors.New(reasonOpenCodeGoBillingBlocked)
	}
	if p.goAccount != params.GoKeyFingerprint || !p.d.policyConfig().OpenCodeGoEnabled {
		return LeaseRecord{}, errors.New("OpenCode Go policy or credentials changed during approval")
	}
	return p.d.quota.CreateLease(params)
}

func parseOpenCodeGoUsage(body []byte, now time.Time) (openCodeGoUsage, error) {
	invalid := errors.New("invalid or stale OpenCode Go usage")
	doc, err := proxypolicy.ParseBody(body)
	if err != nil {
		return openCodeGoUsage{}, invalid
	}
	meters, err := proxypolicy.ParseBody(doc["usage"])
	if err != nil {
		return openCodeGoUsage{}, invalid
	}
	var u openCodeGoUsage
	for _, m := range []struct {
		name string
		span time.Duration
		dst  *openCodeGoMeter
	}{
		{"rolling", 5 * time.Hour, &u.rolling},
		{"weekly", 7 * 24 * time.Hour, &u.weekly},
		{"monthly", 31 * 24 * time.Hour, &u.monthly},
	} {
		fields, err := proxypolicy.ParseBody(meters[m.name])
		if err != nil {
			return openCodeGoUsage{}, invalid
		}
		var status string
		var pct *int
		var reset time.Time
		if json.Unmarshal(fields["status"], &status) != nil ||
			json.Unmarshal(fields["percent"], &pct) != nil || pct == nil || *pct < 0 || *pct > 100 ||
			json.Unmarshal(fields["resetsAt"], &reset) != nil || !reset.After(now) || reset.After(now.Add(m.span+5*time.Second)) ||
			(status != "ok" && status != "rate-limited") {
			return openCodeGoUsage{}, invalid
		}
		*m.dst = openCodeGoMeter{Window: proxypolicy.Window{UsedPct: float64(*pct), ResetsAt: reset.UTC()}, limited: status == "rate-limited"}
	}
	return u, nil
}

func (p *apiProxy) readOpenCodeGoUsage(ctx context.Context, creds upstreamCreds) (openCodeGoUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, openCodeGoUsageWait)
	defer cancel()
	const unavailable = "agent-lend: fresh OpenCode Go usage could not be verified"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, openCodeGoUsageURL, http.NoBody)
	if err != nil {
		return openCodeGoUsage{}, errors.New(unavailable)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache, no-store")
	req.Header.Set("Authorization", creds.headers["Authorization"])
	resp, err := p.client.Do(req)
	if err != nil {
		return openCodeGoUsage{}, errors.New(unavailable)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return openCodeGoUsage{}, errors.New("agent-lend: OpenCode Go rejected the lender's OpenCode Console key")
	case http.StatusForbidden:
		return openCodeGoUsage{}, errors.New("agent-lend: the lender's key is not entitled to OpenCode Go usage")
	default:
		return openCodeGoUsage{}, errors.New(unavailable)
	}
	const maxUsageBody = 16 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUsageBody+1))
	now := p.d.quota.now()
	if err != nil || ctx.Err() != nil || len(body) > maxUsageBody {
		return openCodeGoUsage{}, errors.New(unavailable)
	}
	if age := resp.Header.Get("Age"); age != "" && age != "0" {
		return openCodeGoUsage{}, errors.New(unavailable)
	}
	if date := resp.Header.Get("Date"); date != "" {
		at, err := http.ParseTime(date)
		if err != nil || now.Sub(at) > openCodeGoUsageWait || at.Sub(now) > openCodeGoUsageWait {
			return openCodeGoUsage{}, errors.New(unavailable)
		}
	}
	u, err := parseOpenCodeGoUsage(body, now)
	if err != nil {
		return openCodeGoUsage{}, errors.New(unavailable)
	}
	previous := p.lastGoUsage
	for _, m := range [][2]openCodeGoMeter{{previous.rolling, u.rolling}, {previous.weekly, u.weekly}, {previous.monthly, u.monthly}} {
		if m[0].ResetsAt.After(now) && (m[1].UsedPct < m[0].UsedPct || m[0].limited && !m[1].limited) {
			return openCodeGoUsage{}, errors.New(unavailable)
		}
	}
	p.lastGoUsage = u
	return u, nil
}

func (u openCodeGoUsage) blocked(reserve int, now time.Time) (refusal, bool) {
	for _, m := range []struct {
		name string
		openCodeGoMeter
	}{{"5-hour", u.rolling}, {"weekly", u.weekly}, {"monthly", u.monthly}} {
		if !m.ResetsAt.After(now) {
			return refusal{status: http.StatusBadGateway, kind: proxypolicy.RefusalUpstream, message: "agent-lend: OpenCode Go usage expired during preflight"}, true
		}
		if m.limited || m.UsedPct >= 100 {
			return refusal{status: http.StatusTooManyRequests, kind: proxypolicy.RefusalCap, message: "agent-lend: the lender's OpenCode Go " + m.name + " limit has been reached", resetsAt: m.ResetsAt}, true
		}
	}
	if u.rolling.UsedPct >= float64(100-reserve) {
		return refusal{status: http.StatusTooManyRequests, kind: proxypolicy.RefusalReserve, message: "agent-lend: the lender's OpenCode Go 5-hour reserve has been reached", resetsAt: u.rolling.ResetsAt}, true
	}
	return refusal{}, false
}

// Require usage in streaming responses so capped leases can account for them.
func prepareOpenCodeGoStream(path string, body []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	for key := range fields {
		switch strings.ToLower(key) {
		case "models", "provider", "use_balance", "billing_source":
			return nil, errors.New("OpenCode Go forbids overriding model routing or billing")
		case "stream", "stream_options":
			if key != strings.ToLower(key) {
				return nil, errors.New("OpenCode Go requires lowercase stream options")
			}
		}
	}
	if stream := fields["stream"]; stream != nil {
		var enabled bool
		if err := json.Unmarshal(stream, &enabled); err != nil {
			return nil, errors.New(`request body's "stream" is not a boolean`)
		}
		if enabled && path == "/chat/completions" {
			fields["stream_options"] = json.RawMessage(`{"include_usage":true}`)
		}
	}
	return json.Marshal(fields)
}

func (p *apiProxy) serveOpenCodeGo(ctx context.Context, stream net.Conn, rec LeaseRecord, up proxypolicy.Upstream, rt proxypolicy.Route, req *http.Request, body []byte, model string, refuse func(refusal), logLine func(string, string, int, int64, string)) {
	timer := time.NewTimer(p.slotWait)
	defer timer.Stop()
	select {
	case p.goSlot <- struct{}{}:
		defer func() { <-p.goSlot }()
	case <-timer.C:
		refuse(refusal{status: http.StatusTooManyRequests, kind: proxypolicy.RefusalBusy, message: "agent-lend: another OpenCode Go request is still running"})
		return
	case <-ctx.Done():
		return
	}
	if r, stopped := p.admit(rec.ID); stopped {
		refuse(r)
		return
	}
	if p.goBillingBlocked.Load() {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalForbidden, message: reasonOpenCodeGoBillingBlocked})
		return
	}
	if !p.d.policyConfig().OpenCodeGoEnabled {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalForbidden, message: reasonOpenCodeGoOff})
		return
	}
	credsCtx, cancel := context.WithTimeout(ctx, proxyCredsTimeout)
	creds, err := p.creds.get(credsCtx, up)
	cancel()
	if err != nil {
		refuse(refusal{status: http.StatusBadGateway, kind: proxypolicy.RefusalLogin, message: "agent-lend: the lender's OpenCode Console key needs attention"})
		return
	}
	fingerprint := goKeyFingerprint(creds)
	if rec.GoKeyFingerprint != fingerprint {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalLogin, message: "agent-lend: OpenCode Go credentials changed since the lender approved this lease"})
		return
	}
	if err = p.useOpenCodeGoAccount(fingerprint); err != nil {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalLogin, message: err.Error()})
		return
	}
	q := p.d.quota
	preflight, err := p.readOpenCodeGoUsage(ctx, creds)
	if err != nil {
		refuse(refusal{status: http.StatusBadGateway, kind: proxypolicy.RefusalUpstream, message: err.Error()})
		return
	}
	started := q.now()
	if _, err = q.ingestProxy(rec.ID, proxyUsage{windows: preflight.windows(), borrowerObservation: true, startedAt: started}); err != nil {
		refuse(refusal{status: http.StatusServiceUnavailable, kind: proxypolicy.RefusalUpstream, message: "agent-lend: could not update OpenCode Go quota"})
		return
	}
	if r, blocked := preflight.blocked(q.ReservePct(), q.now()); blocked {
		refuse(r)
		return
	}
	if r, stopped := p.admit(rec.ID); stopped {
		refuse(r)
		return
	}
	latest, _ := q.GetLease(rec.ID)
	if reason := q.proxyQuotaProblem(latest); reason != "" {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalForbidden, message: "agent-lend: " + reason})
		return
	}
	if !p.d.policyConfig().OpenCodeGoEnabled || ctx.Err() != nil {
		refuse(refusal{status: http.StatusForbidden, kind: proxypolicy.RefusalForbidden, message: "agent-lend: the OpenCode Go request is no longer authorized"})
		return
	}
	var bodyReader io.Reader = http.NoBody
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	out, err := http.NewRequestWithContext(ctx, req.Method, up.Target(rt, req.URL.RawQuery).String(), bodyReader)
	if err != nil {
		refuse(refusal{status: http.StatusBadGateway, kind: proxypolicy.RefusalUpstream, message: "agent-lend: could not prepare the OpenCode Go request"})
		return
	}
	headers := proxypolicy.RequestHeaders(req.Header)
	up.RewriteHeaders(headers, p.creds.identity())
	if len(body) > 0 {
		out.Header.Set("Content-Type", "application/json")
	}
	out.Header.Set("User-Agent", "agent-lend")
	rawKey := strings.TrimPrefix(creds.headers["Authorization"], "Bearer ")
	switch rt.Path {
	case "/messages":
		out.Header.Set("X-Api-Key", rawKey)
		out.Header.Set("Anthropic-Version", nonEmpty(headers.Get("Anthropic-Version"), "2023-06-01"))
		if beta := headers.Get("Anthropic-Beta"); beta != "" {
			out.Header.Set("Anthropic-Beta", beta)
		}
	case "/interactions":
		out.Header.Set("X-Goog-Api-Key", rawKey)
	default:
		out.Header.Set("Authorization", creds.headers["Authorization"])
	}
	out.Header.Set("X-OpenCode-Session", nonEmpty(headers.Get("X-OpenCode-Session"), rec.ID))
	// The same lender credential covers both meter reads and generation.
	resp, err := p.client.Do(out)
	var usage proxyUsage
	var auditFailure string
	if err != nil {
		if rt.Model {
			usage = subscriptionResponseUsage(nil, true)
		}
		refuse(refusal{status: http.StatusBadGateway, kind: proxypolicy.RefusalUpstream, message: "agent-lend: the lender could not reach OpenCode Go"})
	} else {
		n, scan := p.relay(ctx, stream, resp, creds.secrets)
		_ = resp.Body.Close()
		logLine(req.Method, rt.Path, resp.StatusCode, n, model)
		if rt.Model {
			usage = subscriptionResponseUsage(scan, resp.StatusCode < 300 || resp.StatusCode >= 500)
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				source := ""
				if scan != nil {
					source = scan.OpenCodeBillingSource
				}
				switch source {
				case "go", "go-plus":
				case "":
					if rt.Path == "/chat/completions" {
						auditFailure = "OpenCode Go did not confirm subscription billing. Further generation is blocked for this lease."
					}
				default:
					auditFailure = "OpenCode Go reported non-subscription billing. " + reasonOpenCodeGoBillingBlocked
					p.goBillingBlocked.Store(true)
				}
			}
		}
	}
	// Even a disconnected borrower may have triggered generation. Finish
	// accounting before another lease can begin its preflight.
	postflight, err := p.readOpenCodeGoUsage(context.WithoutCancel(ctx), creds)
	if err == nil {
		usage.windows = postflight.windows()
	} else if usage.generation {
		usage.usage.Incomplete = 1
	}
	usage.startedAt = started
	if _, err := q.ingestProxy(rec.ID, usage); err != nil && !errors.Is(err, ErrLeaseNotFound) {
		p.d.logf("proxy: quota update for OpenCode Go lease %s: %v", rec.ID, err)
	}
	if auditFailure != "" {
		p.stopOpenCodeGo(rec.ID, auditFailure)
	}
	p.pushUsage(rec.ID)
}

func (p *apiProxy) stopOpenCodeGo(leaseID, reason string) {
	p.d.logf("proxy: %s", reason)
	for _, rec := range p.d.quota.ListLeases() {
		if rec.Agent == openCodeGo && !rec.IsTerminal() && (rec.ID == leaseID || p.goBillingBlocked.Load()) {
			if _, err := p.d.RevokeLease(rec.ID, reason); err != nil {
				p.d.logf("proxy: could not save revoked OpenCode Go lease %s: %v", rec.ID, err)
			}
		}
	}
	if p.d.plat != nil {
		p.d.goTeardown(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = p.d.plat.Notify(ctx, platform.Notification{Title: "Agent-Lend stopped OpenCode Go", Body: reason})
		})
	}
}
