package proxypolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var errFeature = errors.New("unsupported USD request or billing feature")
var ErrInsufficient = errors.New("not enough available budget for this request")

type pricePlan struct {
	rates
	now          func() time.Time
	start, until time.Time
	prefix       []byte
	maxOut       int64
	inputRate    USD
}

func (p *pricePlan) Bound(available USD) (USDBound, error) {
	if !p.now().Before(p.until) {
		return USDBound{}, ErrPricing
	}
	// Count estimates cannot cap billable input. Reserve the whole documented
	// context at the most expensive permitted input/cache tariff.
	return boundedOutput(available, p.Context, p.inputRate, p.maxOut, p.OutputRate, p.prefix, "}")
}

// Preflight has already normalized the request. Insert exactly the limit we
// reserve, rounding down to whole tokens under the ledger lock.
func boundedOutput(available USD, context int64, inputRate USD, maxOut int64, outputRate USD, prefix []byte, suffix string) (USDBound, error) {
	input, err := USD(0).AddTokens(context, inputRate)
	if err != nil || outputRate <= 0 || maxOut <= 0 {
		return USDBound{}, ErrPricing
	}
	minimum, err := input.AddTokens(1, outputRate)
	if err != nil {
		return USDBound{}, ErrPricing
	}
	if err := requireBudget(available, minimum); err != nil {
		return USDBound{}, err
	}
	n := min(maxOut, int64((available-input)/outputRate))
	amount, err := input.AddTokens(n, outputRate)
	if err != nil {
		return USDBound{}, err
	}
	return USDBound{Body: append(prefix[:len(prefix):len(prefix)], fmt.Sprintf("%d%s", n, suffix)...), MaxCharge: amount}, nil
}

func requireBudget(available, minimum USD) error {
	if available >= minimum {
		return nil
	}
	// Round the minimum up and available funds down to whole cents.
	cents := (minimum-1)/Cent + 1
	return fmt.Errorf("%w: need $%d.%02d in whole cents, %s available; request not sent", ErrInsufficient, cents/100, cents%100, available/Cent*Cent)
}

// Limit admission to single-generation text, local function tools, and
// explicit known features. Re-encode nested objects to eliminate ambiguity.
func safeContent(v any) bool {
	switch x := v.(type) {
	case []any:
		for _, child := range x {
			if !safeContent(child) {
				return false
			}
		}
	case map[string]any:
		for k, val := range x {
			switch k {
			case "type":
				switch val {
				case "text", "input_text", "output_text", "message", "function", "function_call", "function_call_output", "tool_use", "tool_result", "thinking", "redacted_thinking", "reasoning", "summary_text", "custom", "ephemeral", "json_schema", "json_object", "auto", "any", "tool", "none", "enabled", "disabled", "adaptive":
				default:
					return false
				}
			case "parameters", "input_schema", "schema", "arguments", "input": // opaque function schemas and tool arguments
				continue
			case "image_url", "file_id", "file_data", "audio", "image", "video", "source", "url":
				return false
			default:
				if !safeContent(val) {
					return false
				}
			}
		}
	}
	return true
}

func (b *ProviderBiller) Preflight(ctx context.Context, req USDRequest, _ CountTokensFunc) (USDPlan, error) {
	now := b.Now
	if now == nil {
		now = PriceClock
	}
	start := now()
	if req.Method != "POST" || req.Model == "" {
		return nil, errFeature
	}
	r, until, err := lookupPrice(b.Provider, req.Model, start)
	if err != nil {
		return nil, err
	}
	key := "max_tokens"
	switch r.Provider {
	case "anthropic":
		if req.Path != "/v1/messages" {
			return nil, errFeature
		}
	case "deepseek", "openrouter", OpenCodeConsoleProvider:
		if req.Path != "/chat/completions" {
			return nil, errFeature
		}
	case "openai":
		switch req.Path {
		case "/responses":
			key = "max_output_tokens"
		case "/chat/completions":
			key = "max_completion_tokens"
		default:
			return nil, errFeature
		}
	default:
		return nil, ErrPricing
	}
	raw, err := ParseBody(req.Body)
	if err != nil {
		return nil, errFeature
	}
	maxOut := r.Output
	found := false
	for k, v := range raw {
		if r.Provider == OpenCodeConsoleProvider && !openCodeConsoleChatField(k) {
			return nil, errFeature
		}
		switch k {
		case "model":
			var m string
			if json.Unmarshal(v, &m) != nil || m != req.Model {
				return nil, errFeature
			}
		case "max_tokens", "max_completion_tokens", "max_output_tokens":
			if found || json.Unmarshal(v, &maxOut) != nil || maxOut < 1 {
				return nil, errFeature
			}
			found = true
			maxOut = min(maxOut, r.Output)
			delete(raw, k)
		case "stream_options", "usage": // rebuild usage controls on the lender
			delete(raw, k)
		case "n":
			if string(v) != "1" {
				return nil, errFeature
			}
		case "service_tier":
			if string(v) != `"default"` && string(v) != `"auto"` {
				return nil, errFeature
			}
			delete(raw, k)
		case "store":
			if string(v) != "false" {
				return nil, errFeature
			}
		case "stream", "messages", "input", "instructions", "system", "temperature", "top_p", "top_k", "stop", "stop_sequences", "seed", "frequency_penalty", "presence_penalty", "tools", "tool_choice", "parallel_tool_calls", "metadata", "response_format", "reasoning", "reasoning_effort", "thinking", "text", "include", "prompt_cache_key", "cache_control", "output_config":
			var val any
			d := json.NewDecoder(bytes.NewReader(v))
			d.UseNumber()
			if d.Decode(&val) != nil || !safeContent(val) {
				return nil, errFeature
			}
			if r.Provider == OpenCodeConsoleProvider && k == "messages" {
				messages, ok := val.([]any)
				if !ok || len(messages) == 0 {
					return nil, errFeature
				}
			}
			if k == "tools" {
				tools, ok := val.([]any)
				if !ok && val != nil {
					return nil, errFeature
				}
				for _, t := range tools {
					tool, ok := t.(map[string]any)
					if !ok {
						return nil, errFeature
					}
					if r.Provider == "anthropic" {
						if tool["type"] != nil && tool["type"] != "custom" {
							return nil, errFeature
						}
					} else if tool["type"] != "function" {
						return nil, errFeature
					}
				}
			}
			raw[k], err = json.Marshal(val)
			if err != nil {
				return nil, errFeature
			}
		default:
			return nil, errFeature
		}
	}
	if raw["model"] == nil {
		return nil, errFeature
	}
	if req.Path == "/chat/completions" && string(raw["stream"]) == "true" {
		raw["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	if r.Provider == OpenCodeConsoleProvider {
		return b.openCodeConsolePreflight(ctx, raw, r, found, maxOut, now, until)
	}
	if (r.Provider == "openai" || r.Provider == "openrouter") && (r.IDs[0] == "gpt-4.1-mini" || r.IDs[0] == "openai/gpt-4.1-mini") {
		// OpenCode may send reasoning hints on auxiliary requests even for
		// non-reasoning models. GPT-4.1 rejects these parameters.
		delete(raw, "reasoning")
		delete(raw, "reasoning_effort")
	}
	if r.Provider == "openai" {
		raw["service_tier"] = json.RawMessage(`"default"`)
	}
	if r.Provider == "openrouter" {
		expiry, err := b.router(ctx, r, start)
		if err != nil {
			return nil, err
		}
		if expiry.Before(until) {
			until = expiry
		}
		price := func(v USD) string { return fmt.Sprintf("%d.%06d", v/1000000, v%1000000) }
		raw["provider"] = json.RawMessage(fmt.Sprintf(`{"only":["openai"],"allow_fallbacks":false,"require_parameters":true,"max_price":{"prompt":%s,"completion":%s,"request":0}}`, price(r.InputRate), price(r.OutputRate)))
	}
	body, err := json.Marshal(raw)
	if err != nil {
		return nil, errFeature
	}
	prefix := append(body[:len(body)-1], []byte(`,"`+key+`":`)...)
	// All keys (including nested ones) are decoded and re-encoded above.
	// Without a cache breakpoint there is no Anthropic cache write. Keep the
	// settlement rates intact so an unexpected write still gets reported.
	inputRate := r.InputRate
	if r.Provider == "anthropic" && bytes.Contains(body, []byte(`"cache_control":`)) {
		inputRate = max(inputRate, r.Write5, r.Write60)
	}
	return &pricePlan{r, now, start, until, prefix, maxOut, inputRate}, nil
}
