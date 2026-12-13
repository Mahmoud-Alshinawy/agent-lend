package apiproxy

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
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
	raw := builtInPrices
	if file := os.Getenv("AGENT_LEND_USD_PRICING"); file != "" {
		var err error
		raw, err = os.ReadFile(file)
		if err != nil {
			return rates{}, time.Time{}, ErrPricing
		}
	}
	var c catalog
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || dec.Decode(new(any)) != io.EOF {
		return rates{}, time.Time{}, ErrPricing
	}
	start, err := time.Parse(time.DateOnly, c.Reviewed)
	end := start.AddDate(0, 0, 30)
	if err != nil || now.Before(start) {
		return rates{}, end, ErrPricing
	}
	if c.Expires != "" {
		earlier, err := time.Parse(time.RFC3339, c.Expires)
		if err != nil {
			return rates{}, end, ErrPricing
		}
		if earlier.Before(end) {
			end = earlier
		}
	}
	if !now.Before(end) {
		return rates{}, end, ErrPricing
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
	return rates{}, end, ErrPricing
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
		return time.Time{}, ErrPricing
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://openrouter.ai/api/v1/models/"+r.IDs[0]+"/endpoints", nil)
	if err != nil {
		return time.Time{}, ErrPricing
	}
	resp, err := b.Client.Do(req)
	if err != nil {
		return time.Time{}, ErrPricing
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
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&doc) != nil {
		return time.Time{}, ErrPricing
	}
	for _, ep := range doc.Data.Endpoints {
		if ep.Provider != "OpenAI" || ep.Context <= 0 || ep.Context > r.Context {
			continue
		}
		in, _ := ParseUSD(ep.Pricing["prompt"].String())
		out, _ := ParseUSD(ep.Pricing["completion"].String())
		if in != r.InputRate || out != r.OutputRate {
			continue
		}
		for k, s := range ep.Pricing {
			v, e := ParseUSD(s.String())
			if e != nil {
				return time.Time{}, ErrPricing
			}
			switch k {
			case "prompt", "completion", "web_search": // server tools are forbidden at preflight
			case "input_cache_read":
				if v > in {
					return time.Time{}, ErrPricing
				}
			default:
				if v != 0 {
					return time.Time{}, ErrPricing
				}
			}
		}
		b.checked = r
		b.until = now.Add(15 * time.Minute)
		return b.until, nil
	}
	return time.Time{}, ErrPricing
}

func HasUSDModel(provider, model string) bool {
	_, _, err := lookupPrice(provider, model, time.Now())
	return model != "" && err == nil
}
