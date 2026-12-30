package proxypolicy

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Rates are pico-USD/token. Refresh against api-docs.deepseek.com/quick_start/pricing,
// developers.openai.com/api/docs/models and platform.claude.com/docs/en/about-claude/pricing.
// Lenders can replace the complete reviewed catalog via AGENT_LEND_USD_PRICING.
// New billing schemes require code review, not just a new model alias.
//
//go:embed pricing.json
var builtInPrices []byte

type rates struct {
	Provider                                           string
	IDs                                                []string
	Context, Output                                    int64
	InputRate, CachedRate, OutputRate, Write5, Write60 USD
}
type catalog struct {
	Reviewed string
	Expires  string
	Models   []rates
}

var ErrPricing = errors.New("no current verified pricing for this provider or model; update the lender's USD catalog")

func lookupPrice(provider, model string, now time.Time) (rates, time.Time, error) {
	if strings.EqualFold(provider, OpenCodeConsoleProvider) {
		if model != "" && model != OpenCodeConsoleModel {
			return rates{}, time.Time{}, fmt.Errorf("%w: unsupported OpenCode Console model %q", ErrPricing, model)
		}
		return openCodeConsoleRates, now.Add(openCodeConsolePlanTTL), nil
	}
	raw := builtInPrices
	if file := os.Getenv("AGENT_LEND_USD_PRICING"); file != "" {
		var err error
		raw, err = os.ReadFile(file)
		if err != nil {
			return rates{}, time.Time{}, fmt.Errorf("%w: read AGENT_LEND_USD_PRICING: %v", ErrPricing, err)
		}
	}
	var c catalog
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return rates{}, time.Time{}, fmt.Errorf("%w: decode catalog: %v", ErrPricing, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return rates{}, time.Time{}, fmt.Errorf("%w: trailing data in catalog", ErrPricing)
	}
	start, err := time.Parse(time.DateOnly, c.Reviewed)
	end := start.AddDate(0, 0, 30)
	if err != nil || now.Before(start) {
		return rates{}, end, fmt.Errorf("%w: catalog reviewed date %q not valid at %s", ErrPricing, c.Reviewed, now.UTC().Format(time.RFC3339))
	}
	if c.Expires != "" {
		earlier, err := time.Parse(time.RFC3339, c.Expires)
		if err != nil {
			return rates{}, end, fmt.Errorf("%w: invalid catalog expires %q", ErrPricing, c.Expires)
		}
		if earlier.Before(end) {
			end = earlier
		}
	}
	if !now.Before(end) {
		return rates{}, end, fmt.Errorf("%w: catalog expired at %s", ErrPricing, end.UTC().Format(time.RFC3339))
	}
	for _, r := range c.Models {
		if !strings.EqualFold(r.Provider, provider) || r.Context <= 0 || r.Output <= 0 || r.InputRate <= 0 || r.OutputRate <= 0 || r.CachedRate <= 0 || r.CachedRate > r.InputRate || r.Write5 < 0 || r.Write60 < 0 {
			continue
		}
		if r.Provider == "anthropic" && (r.Write5 <= 0 || r.Write60 <= 0) {
			continue
		}
		if r.Provider == "deepseek" && (r.InputRate%2 != 0 || r.OutputRate%2 != 0 || r.CachedRate%2 != 0) {
			continue
		}
		for _, id := range r.IDs {
			if id != "" && (model == "" || model == id) {
				return r, end, nil
			}
		}
	}
	return rates{}, end, fmt.Errorf("%w: model %q not found for provider %q", ErrPricing, model, provider)
}

// MinUSDBudget returns the minimum whole-cent lease budget required to admit
// at least one generation request for provider and model under current pricing.
func MinUSDBudget(provider, model string) (USD, error) {
	r, _, err := lookupPrice(provider, model, time.Now())
	if err != nil {
		return 0, err
	}
	var minimum USD
	if strings.EqualFold(r.Provider, OpenCodeConsoleProvider) {
		inCost, err := USD(0).AddTokens(r.Context, r.InputRate)
		if err != nil {
			return 0, ErrPricing
		}
		minimum, err = inCost.AddTokens(r.Output, r.OutputRate)
		if err != nil {
			return 0, ErrPricing
		}
	} else {
		inCost, err := USD(0).AddTokens(r.Context, r.InputRate)
		if err != nil {
			return 0, ErrPricing
		}
		minimum, err = inCost.AddTokens(1, r.OutputRate)
		if err != nil {
			return 0, ErrPricing
		}
	}
	if minimum <= 0 {
		return Cent, nil
	}
	cents := (minimum-1)/Cent + 1
	return cents * Cent, nil
}

func DefaultUSDModel(provider string) string {
	r, _, err := lookupPrice(provider, "", time.Now())
	if err != nil {
		return ""
	}
	return r.IDs[0]
}

type ProviderBiller struct {
	Provider string
	Client   *http.Client
	Now      func() time.Time
	mu       sync.Mutex
	checked  rates
	until    time.Time
}

// Only pinned OpenAI text endpoints are eligible. Check public endpoint prices
// without sending prompts or credentials, and also constrain the inference route.
func (b *ProviderBiller) router(ctx context.Context, r rates, now time.Time) (time.Time, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.Before(b.until) && b.checked.IDs[0] == r.IDs[0] && b.checked.InputRate == r.InputRate && b.checked.OutputRate == r.OutputRate {
		return b.until, nil
	}
	if r.IDs[0] != "openai/gpt-4.1-mini" || b.Client == nil {
		return time.Time{}, fmt.Errorf("%w: openrouter router unsupported for model %q (client=%v)", ErrPricing, r.IDs[0], b.Client != nil)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://openrouter.ai/api/v1/models/"+r.IDs[0]+"/endpoints", nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: openrouter endpoints request build: %v", ErrPricing, err)
	}
	resp, err := b.Client.Do(req)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: openrouter endpoints fetch: %v", ErrPricing, err)
	}
	defer resp.Body.Close()
	var doc struct {
		Data struct {
			Endpoints []struct {
				Provider string `json:"provider_name"`
				Context  int64  `json:"context_length"`
				Pricing  map[string]json.Number
			}
		}
	}
	if resp.StatusCode != 200 {
		return time.Time{}, fmt.Errorf("%w: openrouter endpoints HTTP %d", ErrPricing, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&doc); err != nil {
		return time.Time{}, fmt.Errorf("%w: openrouter endpoints decode: %v", ErrPricing, err)
	}
	for _, ep := range doc.Data.Endpoints {
		if ep.Provider != "OpenAI" || ep.Context <= 0 || ep.Context > r.Context {
			continue
		}
		in, inErr := ParseUSD(ep.Pricing["prompt"].String())
		out, outErr := ParseUSD(ep.Pricing["completion"].String())
		if inErr != nil || outErr != nil || in != r.InputRate || out != r.OutputRate {
			continue
		}
		for k, s := range ep.Pricing {
			raw := s.String()
			if raw == "" && k != "prompt" && k != "completion" {
				// JSON null in an optional pricing field unmarshals to empty json.Number.
				continue
			}
			v, e := ParseUSD(raw)
			if e != nil {
				return time.Time{}, fmt.Errorf("%w: openrouter pricing key %q invalid value %q", ErrPricing, k, raw)
			}
			switch k {
			case "prompt", "completion", "web_search": // server tools are forbidden at preflight
			case "input_cache_read":
				if v > in {
					return time.Time{}, fmt.Errorf("%w: openrouter input_cache_read %s exceeds prompt rate %s", ErrPricing, v, in)
				}
			default:
				if v != 0 {
					return time.Time{}, fmt.Errorf("%w: openrouter unexpected non-zero pricing key %q=%s", ErrPricing, k, v)
				}
			}
		}
		b.checked = r
		b.until = now.Add(15 * time.Minute)
		return b.until, nil
	}
	return time.Time{}, fmt.Errorf("%w: openrouter returned no matching OpenAI endpoint for %q (%d endpoints)", ErrPricing, r.IDs[0], len(doc.Data.Endpoints))
}

func HasUSDModel(provider, model string) bool {
	_, _, err := lookupPrice(provider, model, time.Now())
	return model != "" && err == nil
}
