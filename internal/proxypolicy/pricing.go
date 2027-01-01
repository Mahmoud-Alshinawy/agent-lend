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

// Rates are pico-USD/token. Refresh against api-docs.deepseek.com/quick_start/pricing
// (peak rates), developers.openai.com/api/docs/models, openrouter.ai/api/v1/models and
// platform.claude.com/docs/en/about-claude/pricing, and check that no model was retired.
// "reviewed" also dates the rates in gemini_billing.go: check both before changing it.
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

	reviewed, expires time.Time
}

var ErrPricing = errors.New("no current verified prices for this provider or model; update agent-lend on the lender")

// PriceLifetime is how long a list counts as current after its review. Old
// prices could charge a lender more than the agreed budget.
const PriceLifetime = 180 * 24 * time.Hour

// PriceClock dates the prices. Tests replace it so that they also pass once the
// list they were written with is out of date.
var PriceClock = time.Now

// ErrPricesExpired is the ErrPricing of a list that is too old.
var ErrPricesExpired error = expiredPrices{}

type expiredPrices struct{}

func (expiredPrices) Error() string {
	return "the lender's list of model prices is out of date, so dollar budgets are off; update agent-lend on the lender"
}
func (expiredPrices) Unwrap() error { return ErrPricing }

// PriceListProblem says that dollar budgets on provider stopped because the
// prices are too old, or returns "".
func PriceListProblem(provider string) string {
	var err error
	switch strings.ToLower(provider) {
	case OpenCodeConsoleProvider: // priced when used
	case "gemini":
		_, err = geminiPrice(GeminiLite, 0, PriceClock())
	default:
		_, _, err = currentPrices(PriceClock())
	}
	if errors.Is(err, ErrPricesExpired) {
		return ErrPricesExpired.Error()
	}
	return ""
}

// PricesExpire reports when the prices for dollar budgets stop being used, and
// whether they come from the lender's own AGENT_LEND_USD_PRICING file.
func PricesExpire(now time.Time) (end time.Time, own bool, err error) {
	_, end, err = currentPrices(now)
	if errors.Is(err, ErrPricesExpired) {
		err = nil
	}
	return end, os.Getenv("AGENT_LEND_USD_PRICING") != "", err
}

// BuiltInPricesExpire is when the list in this program stops being used. The
// Gemini prices in gemini_billing.go are reviewed together with it.
func BuiltInPricesExpire() time.Time { return builtInReview.Add(PriceLifetime) }

var builtInReview = func() time.Time {
	c, err := readPrices(builtInPrices)
	if err != nil {
		panic(err)
	}
	return c.reviewed
}()

func currentPrices(now time.Time) (catalog, time.Time, error) {
	raw := builtInPrices
	if file := os.Getenv("AGENT_LEND_USD_PRICING"); file != "" {
		var err error
		if raw, err = os.ReadFile(file); err != nil {
			return catalog{}, time.Time{}, fmt.Errorf("%w: read AGENT_LEND_USD_PRICING: %v", ErrPricing, err)
		}
	}
	c, err := readPrices(raw)
	if err != nil {
		return c, time.Time{}, err
	}
	end := c.reviewed.Add(PriceLifetime)
	if !c.expires.IsZero() && c.expires.Before(end) {
		end = c.expires
	}
	if now.Before(c.reviewed) {
		return c, end, fmt.Errorf("%w: catalog reviewed date %q is in the future at %s", ErrPricing, c.Reviewed, now.UTC().Format(time.RFC3339))
	}
	if !now.Before(end) {
		return c, end, fmt.Errorf("%w (since %s)", ErrPricesExpired, end.UTC().Format(time.DateOnly))
	}
	return c, end, nil
}

func readPrices(raw []byte) (catalog, error) {
	var c catalog
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%w: decode catalog: %v", ErrPricing, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return c, fmt.Errorf("%w: trailing data in catalog", ErrPricing)
	}
	var err error
	if c.reviewed, err = time.Parse(time.DateOnly, c.Reviewed); err != nil {
		return c, fmt.Errorf("%w: invalid catalog reviewed date %q", ErrPricing, c.Reviewed)
	}
	if c.Expires != "" {
		if c.expires, err = time.Parse(time.RFC3339, c.Expires); err != nil {
			return c, fmt.Errorf("%w: invalid catalog expires %q", ErrPricing, c.Expires)
		}
	}
	return c, nil
}

func lookupPrice(provider, model string, now time.Time) (rates, time.Time, error) {
	if strings.EqualFold(provider, OpenCodeConsoleProvider) {
		if model != "" && model != OpenCodeConsoleModel {
			return rates{}, time.Time{}, fmt.Errorf("%w: unsupported OpenCode Console model %q", ErrPricing, model)
		}
		return openCodeConsoleRates, now.Add(openCodeConsolePlanTTL), nil
	}
	c, end, err := currentPrices(now)
	if err != nil {
		return rates{}, end, err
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
	r, _, err := lookupPrice(provider, model, PriceClock())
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
	r, _, err := lookupPrice(provider, "", PriceClock())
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
	_, _, err := lookupPrice(provider, model, PriceClock())
	return model != "" && err == nil
}
