package apiproxy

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
}

func (b *ProviderBiller) NewScanner(plan USDPlan, status int, h http.Header) USDScanner {
	s := &billingScanner{UsageScanner: NewUsageScanner(h.Get("Content-Type")), plan: plan.(*pricePlan), bad: status != 200, fields: make(map[string]json.RawMessage)}
	s.onEvent = s.consume
	return s
}

func (s *billingScanner) consume(data []byte) {
	if bytes.Equal(data, []byte("[DONE]")) {
		if s.plan.Provider != "anthropic" {
			s.terminal = true
		}
		return
	}
	type payload struct {
		Model string
		Usage map[string]json.RawMessage
	}
	var e struct {
		payload
		Type              string
		Response, Message *payload
	}
	if json.Unmarshal(data, &e) != nil || e.Type == "error" {
		s.bad = true
		return
	}
	row := e.payload
	switch e.Type {
	case "message_start":
		if e.Message != nil {
			row = *e.Message
		}
	case "message_delta":
		s.delta = true
	case "message_stop":
		s.terminal = s.delta
	case "response.completed", "response.incomplete":
		if e.Response != nil {
			row = *e.Response
			s.terminal = true
		}
	}
	if row.Model != "" && !slices.Contains(s.plan.IDs, row.Model) {
		s.bad = true
	}
	if len(row.Usage) == 0 {
		return
	}
	// Cumulative snapshots replace counters. Anthropic's final delta can
	// omit the original input counters. Regressing totals are ambiguous.
	for k, v := range row.Usage {
		if prev := s.fields[k]; prev != nil && !bytes.Equal(prev, v) {
			var a, b int64
			if json.Unmarshal(prev, &a) != nil || json.Unmarshal(v, &b) != nil || b < a {
				s.bad = true
			}
		}
		s.fields[k] = v
	}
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
