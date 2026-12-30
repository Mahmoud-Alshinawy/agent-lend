package proxypolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"
)

var errUncertain = errors.New("missing or inconsistent provider usage")

type billingScanner struct {
	*UsageScanner
	plan                 *pricePlan
	fields               map[string]json.RawMessage
	bad, terminal, delta bool
	family               uint8 // 0=unset, 1=input/output, 2=prompt/completion
}

func (b *ProviderBiller) NewScanner(plan USDPlan, status int, h http.Header) USDScanner {
	if p, ok := plan.(*openCodeConsolePlan); ok {
		s := &openCodeConsoleScanner{UsageScanner: NewUsageScanner(h.Get("Content-Type")), plan: p, bad: status != http.StatusOK}
		s.onEvent = s.consume
		return s
	}
	s := &billingScanner{UsageScanner: NewUsageScanner(h.Get("Content-Type")), plan: plan.(*pricePlan), bad: status != 200, fields: make(map[string]json.RawMessage)}
	s.onEvent = s.consume
	return s
}

func (s *billingScanner) consume(data []byte) {
	if s.bad || s.terminal {
		s.bad = true
		return
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		if s.plan.Provider != "anthropic" {
			s.terminal = true
		}
		return
	}
	top, err := ParseBody(data)
	if err != nil || hasCaseVariantKey(top, "type", "model", "usage", "response", "message", "error") {
		s.bad = true
		return
	}
	if errRaw, ok := top["error"]; ok && !isJSONNull(errRaw) {
		s.bad = true
		return
	}
	var eventType string
	if rawType, ok := top["type"]; ok && !isJSONNull(rawType) {
		if json.Unmarshal(rawType, &eventType) != nil {
			s.bad = true
			return
		}
	}
	if eventType == "error" || eventType == "response.failed" {
		s.bad = true
		return
	}
	rowObj := top
	switch eventType {
	case "message_start":
		if rawMsg, ok := top["message"]; ok && !isJSONNull(rawMsg) {
			mm, err := ParseBody(rawMsg)
			if err != nil || hasCaseVariantKey(mm, "model", "usage", "error") {
				s.bad = true
				return
			}
			if errRaw, ok := mm["error"]; ok && !isJSONNull(errRaw) {
				s.bad = true
				return
			}
			rowObj = mm
		}
	case "message_delta":
		s.delta = true
	case "message_stop":
		s.terminal = s.delta
		if !s.terminal {
			s.bad = true
			return
		}
	case "response.completed", "response.incomplete":
		if rawResp, ok := top["response"]; ok && !isJSONNull(rawResp) {
			rm, err := ParseBody(rawResp)
			if err != nil || hasCaseVariantKey(rm, "model", "usage", "error") {
				s.bad = true
				return
			}
			if errRaw, ok := rm["error"]; ok && !isJSONNull(errRaw) {
				s.bad = true
				return
			}
			rowObj = rm
			s.terminal = true
		}
	}
	if rawModel, ok := rowObj["model"]; ok && !isJSONNull(rawModel) {
		var model string
		if json.Unmarshal(rawModel, &model) != nil || (model != "" && !slices.Contains(s.plan.IDs, model)) {
			s.bad = true
			return
		}
	}
	rawUsage, hasUsage := rowObj["usage"]
	if !hasUsage || isJSONNull(rawUsage) {
		return
	}
	usageMap, err := ParseBody(rawUsage)
	if err != nil || hasCaseVariantKey(usageMap,
		"input_tokens", "output_tokens", "prompt_tokens", "completion_tokens",
		"prompt_cache_hit_tokens", "prompt_cache_miss_tokens",
		"cache_read_input_tokens", "cache_creation_input_tokens", "cache_creation",
		"input_tokens_details", "prompt_tokens_details", "cost", "is_byok",
	) {
		s.bad = true
		return
	}
	if len(usageMap) == 0 {
		return
	}
	// Reject mixed or switching token counter families.
	hasIO := hasNonNullKey(usageMap, "input_tokens") || hasNonNullKey(usageMap, "output_tokens") || hasNonNullKey(usageMap, "input_tokens_details")
	hasPC := hasNonNullKey(usageMap, "prompt_tokens") || hasNonNullKey(usageMap, "completion_tokens") || hasNonNullKey(usageMap, "prompt_tokens_details")
	if hasIO && hasPC {
		s.bad = true
		return
	}
	if hasIO {
		if s.family == 2 {
			s.bad = true
			return
		}
		s.family = 1
	} else if hasPC {
		if s.family == 1 {
			s.bad = true
			return
		}
		s.family = 2
	}
	// Validate nested objects strictly against duplicate/case-variant keys.
	if sub, ok := usageMap["cache_creation"]; ok && !isJSONNull(sub) {
		sm, err := ParseBody(sub)
		if err != nil || hasCaseVariantKey(sm, "ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens") {
			s.bad = true
			return
		}
	}
	for _, detKey := range []string{"input_tokens_details", "prompt_tokens_details"} {
		if sub, ok := usageMap[detKey]; ok && !isJSONNull(sub) {
			sm, err := ParseBody(sub)
			if err != nil || hasCaseVariantKey(sm, "cached_tokens") {
				s.bad = true
				return
			}
		}
	}
	// Cumulative snapshots replace counters. Anthropic's final delta can
	// omit the original input counters. Regressing totals are ambiguous.
	for k, v := range usageMap {
		if prev := s.fields[k]; prev != nil && !bytes.Equal(prev, v) {
			var a, b int64
			if json.Unmarshal(prev, &a) != nil || json.Unmarshal(v, &b) != nil || b < a {
				s.bad = true
			}
		}
		s.fields[k] = v
	}
}

func hasNonNullKey(m map[string]json.RawMessage, k string) bool {
	v, ok := m[k]
	return ok && !isJSONNull(v)
}

// Peak rates are the safe side of holiday and boundary uncertainty.
func peakPossible(start, end time.Time) bool {
	if end.Before(start) || end.Sub(start) > 7*24*time.Hour {
		return true
	}
	for t := start.UTC().Truncate(time.Hour); !t.After(end); t = t.Add(time.Hour) {
		h := t.Hour()
		if t.Weekday() != time.Saturday && t.Weekday() != time.Sunday && (h >= 1 && h < 4 || h >= 6 && h < 10) {
			return true
		}
	}
	return false
}

func (s *billingScanner) Finish() (USDUsage, error) {
	s.Close()
	p := s.plan
	if s.bad || s.dropped || s.sse && !s.terminal || len(s.fields) == 0 {
		return USDUsage{}, errUncertain
	}
	var u struct {
		Input      *int64 `json:"input_tokens"`
		Output     *int64 `json:"output_tokens"`
		Prompt     *int64 `json:"prompt_tokens"`
		Completion *int64 `json:"completion_tokens"`
		Hit        *int64 `json:"prompt_cache_hit_tokens"`
		Miss       *int64 `json:"prompt_cache_miss_tokens"`
		CacheRead  int64  `json:"cache_read_input_tokens"`
		Creation   int64  `json:"cache_creation_input_tokens"`
		Write      struct {
			Short int64 `json:"ephemeral_5m_input_tokens"`
			Long  int64 `json:"ephemeral_1h_input_tokens"`
		} `json:"cache_creation"`
		InputDetails struct {
			Cached int64 `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		PromptDetails struct {
			Cached int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		Cost json.Number `json:"cost"`
		BYOK bool        `json:"is_byok"`
	}
	raw, _ := json.Marshal(s.fields)
	if json.Unmarshal(raw, &u) != nil {
		return USDUsage{}, errUncertain
	}
	if (u.Input != nil || u.Output != nil) && (u.Prompt != nil || u.Completion != nil) {
		return USDUsage{}, errUncertain
	}
	if u.Prompt != nil {
		u.Input, u.Output = u.Prompt, u.Completion
	}
	if u.Input == nil || u.Output == nil || *u.Input < 0 || *u.Output < 0 || *u.Input > p.Context || *u.Output > p.Output {
		return USDUsage{}, errUncertain
	}
	in, out := *u.Input, *u.Output
	result := USDUsage{Input: in, Output: out}
	if p.Provider == "openrouter" {
		cost, err := ParseUSD(u.Cost.String())
		if err != nil || u.BYOK || cost <= 0 {
			return USDUsage{}, errUncertain
		}
		result.Charge = cost
		result.Confirmed = true
		return result, nil
	}
	cached := int64(0)
	short, long := int64(0), int64(0)
	r := p.rates
	switch p.Provider {
	case "anthropic":
		cached, short, long = u.CacheRead, u.Write.Short, u.Write.Long
		if cached < 0 || short < 0 || long < 0 || cached > p.Context-in || short > p.Context-in-cached || long > p.Context-in-cached-short || short+long != u.Creation {
			return USDUsage{}, errUncertain
		}
		result.Input += cached + short + long
	case "deepseek":
		if u.Hit == nil || u.Miss == nil || *u.Hit < 0 || *u.Hit > in || *u.Miss != in-*u.Hit {
			return USDUsage{}, errUncertain
		}
		cached = *u.Hit
		in -= cached
		if !peakPossible(p.start, p.now()) {
			r.InputRate /= 2
			r.OutputRate /= 2
			r.CachedRate /= 2
		}
	case "openai":
		cached = u.InputDetails.Cached
		if u.Prompt != nil {
			cached = u.PromptDetails.Cached
		}
		if cached < 0 || cached > in {
			return USDUsage{}, errUncertain
		}
		in -= cached
	}
	// Reasoning is a component of completion/output tokens, never additive.
	for _, part := range []struct {
		n    int64
		rate USD
	}{{in, r.InputRate}, {out, r.OutputRate}, {cached, r.CachedRate}, {short, r.Write5}, {long, r.Write60}} {
		amount, err := result.Charge.AddTokens(part.n, part.rate)
		if err != nil {
			return USDUsage{}, err
		}
		result.Charge = amount
	}
	if result.Charge <= 0 {
		return USDUsage{}, errUncertain
	}
	return result, nil
}
