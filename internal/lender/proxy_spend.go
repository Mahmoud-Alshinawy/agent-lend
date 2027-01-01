package lender

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func (p *apiProxy) usdBiller(rec LeaseRecord) (proxypolicy.USDBiller, proxypolicy.CountTokensFunc, error) {
	key := proxypolicy.USDKey{Agent: rec.Agent, Mode: rec.Mode, Provider: strings.ToLower(rec.Provider)}
	if key == (proxypolicy.USDKey{Agent: "agy", Mode: protocol.ModeProxy, Provider: "gemini"}) {
		return proxypolicy.GeminiBiller{}, nil, nil
	}
	if key.Agent != "opencode" {
		return nil, nil, proxypolicy.ErrPricing
	}
	cfg := p.d.policyConfig()
	if !isOpenCodeProviderAllowed(cfg.AllowedOpenCodeProviders, key.Provider) || !verifiedProvider(cfg, key.Provider) {
		return nil, nil, proxypolicy.ErrPricing
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.billers == nil {
		p.billers = make(map[proxypolicy.USDKey]proxypolicy.USDBiller)
	}
	if p.billers[key] == nil {
		p.billers[key] = &proxypolicy.ProviderBiller{Provider: key.Provider, Client: p.client}
	}
	return p.billers[key], nil, nil
}

// Only a complete upstream body can establish a final charge. The existing
// relay may return early on downstream cancellation or an idle timeout.
type meteredBody struct {
	io.ReadCloser
	scanner  proxypolicy.USDScanner
	complete bool
}

func (m *meteredBody) Read(buf []byte) (int, error) {
	n, err := m.ReadCloser.Read(buf)
	if n > 0 {
		_, _ = m.scanner.Write(buf[:n])
	}
	m.complete = err == io.EOF
	return n, err
}

func (p *apiProxy) serveUSD(ctx context.Context, stream net.Conn, r LeaseRecord, up proxypolicy.Upstream, rt proxypolicy.Route, model string, body []byte) {
	reject := func(status int, msg string) {
		refusal{status: status, kind: proxypolicy.RefusalModel, message: msg}.write(stream, up.Wire)
	}
	biller, count, err := p.usdBiller(r)
	if err != nil || r.Balance.Version != protocol.USDVersion {
		reject(403, "USD pricing or enforcement unavailable")
		return
	}
	if rt.Method == "GET" {
		// Never forward an arbitrary body, query or headers to a metadata route.
		body = nil
	}
	var plan proxypolicy.USDPlan
	if rt.Method != "GET" {
		pre, cancel := context.WithTimeout(ctx, 30*time.Second)
		plan, err = biller.Preflight(pre, proxypolicy.USDRequest{Method: rt.Method, Path: rt.Path, Model: model, Body: body}, count)
		cancel()
		if err != nil {
			p.d.logf("proxy: USD preflight rejected for lease %s (%s %s): %v", r.ID, r.Provider, model, err)
			msg := err.Error()
			if errors.Is(err, proxypolicy.ErrPricing) {
				msg = proxypolicy.ErrPricing.Error()
				if errors.Is(err, proxypolicy.ErrPricesExpired) {
					msg = proxypolicy.ErrPricesExpired.Error()
				}
			}
			reject(400, msg)
			return
		}
	}
	credCtx, cancel := context.WithTimeout(ctx, proxyCredsTimeout)
	var cr upstreamCreds
	if up.Wire == proxypolicy.WireGemini {
		var key string
		key, err = p.d.paths.GeminiKey()
		cr = upstreamCreds{headers: map[string]string{"X-Goog-Api-Key": key}, secrets: []string{key}}
	} else {
		cr, err = p.creds.get(credCtx, up)
	}
	cancel()
	if err != nil {
		reject(503, "lender authentication unavailable")
		return
	}
	var hold usdHold
	var usage *proxypolicy.USDUsage
	if plan != nil {
		hold, body, err = p.d.quota.reserveUSD(r.ID, plan)
		if err != nil {
			if errors.Is(err, proxypolicy.ErrInsufficient) {
				if latest, ok := p.d.quota.GetLease(r.ID); ok && latest.Balance.Reserved > 0 {
					reject(429, "funds reserved for pending requests; retry after they finish")
					return
				}
			}
			reject(402, err.Error())
			return
		}
		defer func() {
			if err := p.d.quota.settleUSD(r.ID, hold, usage); err != nil {
				p.d.logf("USD settlement blocked for lease %s: %v", r.ID, err)
			}
			p.pushUsage(r.ID)
		}()
		p.pushUsage(r.ID)
	}
	// Rebuild headers to exclude borrower-controlled billing, beta, auth and
	// retry options. Never automatically replay a potentially billable POST.
	query := ""
	if up.Wire == proxypolicy.WireGemini {
		query = "alt=sse"
	}
	out, err := http.NewRequestWithContext(ctx, rt.Method, up.Target(rt, query).String(), bytes.NewReader(body))
	if err != nil || ctx.Err() != nil {
		usage = &proxypolicy.USDUsage{}
		reject(400, "request cancelled before dispatch")
		return
	}
	out.GetBody = nil
	out.Header.Set("Content-Type", "application/json")
	if up.Wire == proxypolicy.WireAnthropic {
		out.Header.Set("Anthropic-Version", "2023-06-01")
	}
	for k, v := range cr.headers {
		out.Header.Set(k, v)
	}
	resp, err := p.client.Do(out)
	if err != nil {
		reject(502, "upstream unavailable; pending charge withheld")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		reject(502, "provider rejected request; potential charge withheld")
		return
	}
	// Do not relay provider account identifiers, diagnostics or redirect URLs.
	contentType := resp.Header.Get("Content-Type")
	if up.Wire == proxypolicy.WireGemini {
		contentType = "text/event-stream"
	}
	resp.Header = http.Header{"Content-Type": {contentType}}
	if plan == nil {
		p.relay(ctx, stream, resp, cr.secrets)
		return
	}
	m := &meteredBody{ReadCloser: resp.Body, scanner: biller.NewScanner(plan, resp.StatusCode, resp.Header)}
	resp.Body = m
	p.relay(ctx, stream, resp, cr.secrets)
	if m.complete {
		if u, err := m.scanner.Finish(); err == nil && u.Charge > 0 {
			usage = &u
		}
	}
}
