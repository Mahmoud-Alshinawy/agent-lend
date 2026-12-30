package proxypolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"time"
)

// OpenCodeConsoleModel is the only model reviewed for Console balance billing.
const OpenCodeConsoleModel = "minimax-m2.7"

const openCodeConsoleCatalog = "https://opencode.ai/inference/v1/models"

// Verified against the public catalog and https://opencode.ai/docs/console/models/.
// Rates are pico-USD per token. Keep Console outside the overridable catalog:
// a change to its model, endpoint, token limits or charging rules requires review.
var openCodeConsoleRates = rates{
	Provider:   OpenCodeConsoleProvider,
	IDs:        []string{OpenCodeConsoleModel},
	Context:    204800,
	Output:     131072,
	InputRate:  300000,
	CachedRate: 60000,
	OutputRate: 1200000,
}

func openCodeConsoleChatField(key string) bool {
	switch key {
	case "model", "messages", "stream", "stream_options", "max_tokens", "max_completion_tokens", "n",
		"temperature", "top_p", "stop", "seed", "frequency_penalty", "presence_penalty", "tools", "tool_choice",
		"parallel_tool_calls", "response_format", "reasoning", "reasoning_effort":
		return true
	default:
		return false
	}
}

type openCodeConsolePlan struct {
	rates
	now       func() time.Time
	until     time.Time
	body      []byte
	maxCharge USD
	stream    bool
}

func (b *ProviderBiller) openCodeConsolePreflight(ctx context.Context, raw map[string]json.RawMessage, price rates, hasMax bool, maxOut int64, now func() time.Time, until time.Time) (USDPlan, error) {
	stream, hasStream := raw["stream"]
	if raw["messages"] == nil || hasStream && string(stream) != "true" && string(stream) != "false" {
		return nil, errFeature
	}
	delete(raw, "reasoning")
	delete(raw, "reasoning_effort")
	if hasMax {
		raw["max_tokens"], _ = json.Marshal(maxOut)
	}
	body, err := json.Marshal(raw)
	if err != nil {
		return nil, errFeature
	}
	if err := checkOpenCodeConsoleCatalog(ctx, b.Client, price); err != nil {
		return nil, err
	}
	// Reserve the full context at the uncached rate and the full output limit,
	// including reasoning, even when the request asks for fewer output tokens.
	// The bound does not rely on limit translation at the gateway.
	maxCharge := USD(price.Context)*price.InputRate + USD(price.Output)*price.OutputRate
	return &openCodeConsolePlan{price, now, until, body, maxCharge, string(stream) == "true"}, nil
}

func (p *openCodeConsolePlan) Bound(available USD) (USDBound, error) {
	if !p.now().Before(p.until) {
		return USDBound{}, ErrPricing
	}
	if err := requireBudget(available, p.maxCharge); err != nil {
		return USDBound{}, err
	}
	return USDBound{Body: p.body, MaxCharge: p.maxCharge}, nil
}

func checkOpenCodeConsoleCatalog(ctx context.Context, client *http.Client, price rates) error {
	if client == nil {
		return ErrPricing
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, openCodeConsoleCatalog, nil)
	if err != nil {
		return ErrPricing
	}
	// The pricing check is public and carries no account headers or cookies.
	public := &http.Client{
		Transport:     client.Transport,
		Timeout:       client.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := public.Do(req)
	if err != nil {
		return ErrPricing
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ErrPricing
	}
	const maxCatalogBytes = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	var doc struct {
		Object string
		Data   []struct {
			ID          string
			OwnedBy     string `json:"owned_by"`
			Type        string
			Limit       struct{ Context, Input, Output int64 }
			Modalities  struct{ Input, Output []string }
			Cost        json.RawMessage
			Multipliers []json.RawMessage
			API         map[string]struct {
				BaseURL string `json:"base_url"`
			}
		}
	}
	if err != nil || len(body) > maxCatalogBytes || json.Unmarshal(body, &doc) != nil || doc.Object != "list" {
		return ErrPricing
	}
	matched := false
	for _, m := range doc.Data {
		if m.ID != OpenCodeConsoleModel {
			continue
		}
		if matched || m.OwnedBy != OpenCodeConsoleProvider || m.Type != "chat" ||
			m.Limit.Context != price.Context || m.Limit.Output != price.Output || m.Limit.Input < 0 || m.Limit.Input > price.Context ||
			!slices.Equal(m.Modalities.Input, []string{"text"}) || !slices.Equal(m.Modalities.Output, []string{"text"}) ||
			len(m.Multipliers) != 0 || len(m.API) != 1 || m.API["chat-completions"].BaseURL != opencodeConsoleBaseURL ||
			!openCodeConsolePriceMatches(m.Cost, price) {
			return ErrPricing
		}
		matched = true
	}
	if !matched {
		return ErrPricing
	}
	return nil
}

func openCodeConsolePriceMatches(raw json.RawMessage, price rates) bool {
	var cost struct {
		Text struct {
			Input struct {
				Price json.RawMessage
				Cache struct{ Read json.RawMessage }
			}
			Output struct{ Price json.RawMessage }
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // Additional prices, context tiers and cache writes need review.
	if dec.Decode(&cost) != nil {
		return false
	}
	in, errIn := ParseUSD(string(cost.Text.Input.Price))
	out, errOut := ParseUSD(string(cost.Text.Output.Price))
	cached, errCache := ParseUSD(string(cost.Text.Input.Cache.Read))
	return errIn == nil && errOut == nil && errCache == nil &&
		in == price.InputRate*1_000_000 && out == price.OutputRate*1_000_000 && cached == price.CachedRate*1_000_000
}

// A fresh public check may cover queueing before a hold, but never a stale plan.
const openCodeConsolePlanTTL = time.Minute
