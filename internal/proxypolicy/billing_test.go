package proxypolicy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func init() { PriceClock = billingClock } // the built-in prices expire, these tests should not

func billingClock() time.Time { return builtInReview.Add(74 * time.Hour) }

func TestPriceListLifetime(t *testing.T) {
	for _, tc := range []struct {
		at      time.Time
		expired bool
	}{
		{builtInReview, false},
		{builtInReview.AddDate(0, 0, 179), false},
		{builtInReview.AddDate(0, 0, 180), true},
	} {
		_, _, err := lookupPrice("anthropic", "claude-haiku-4-5", tc.at)
		_, gemini := GeminiReserve(GeminiLite, tc.at)
		for _, err := range []error{err, gemini} {
			if errors.Is(err, ErrPricesExpired) != tc.expired || errors.Is(err, ErrPricing) != tc.expired {
				t.Errorf("%s: %v", tc.at, err)
			}
			if tc.expired && !strings.Contains(err.Error(), "update agent-lend on the lender") {
				t.Errorf("no advice in %q", err)
			}
		}
	}
	if _, _, err := lookupPrice("anthropic", "claude-sonnet-4-5", builtInReview); err == nil {
		t.Error("a retired model is offered")
	}
}

// The release workflow sets AGENT_LEND_RELEASE_CHECK. Older commits must still
// build and pass their tests without it.
func TestPricesFreshForRelease(t *testing.T) {
	if os.Getenv("AGENT_LEND_RELEASE_CHECK") == "" {
		t.Skip("only for releases")
	}
	if left := time.Until(BuiltInPricesExpire()); left < 60*24*time.Hour {
		t.Errorf("the built-in prices end in %d days: review pricing.json and gemini_billing.go, then change \"reviewed\"", int(left.Hours()/24))
	}
}

func TestExactBudget(t *testing.T) {
	for _, raw := range []string{"", "0", "0.001", "1.0000000000001", "-1", "1e-2", "NaN", "+Inf", "Infinity", "abc", "$1", "9223373", "1.2.3"} {
		if _, err := ParseBudget(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for raw, want := range map[string]USD{"0.01": Cent, "2.50": 250 * Cent, "1e-12": 1, "0.000000123456": 123456} {
		got, err := ParseUSD(raw)
		if err != nil || got != want {
			t.Fatalf("%s: %d %v", raw, got, err)
		}
	}
}

func TestBillingUsage(t *testing.T) {
	for _, tc := range []struct {
		provider, model, path, body string
		want                        USD
	}{
		{"deepseek", "deepseek-flash", "/chat/completions", `{"usage":{"prompt_tokens":13,"prompt_cache_hit_tokens":10,"prompt_cache_miss_tokens":3,"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":3}}}`, 6960000},
		{"deepseek", "deepseek-v4-pro", "/chat/completions", `{"usage":{"prompt_tokens":1,"prompt_cache_hit_tokens":1,"prompt_cache_miss_tokens":0,"completion_tokens":1}}`, 4004000},
		{"openai", "gpt-4.1-mini", "/responses", "data: " + `{"type":"response.completed","response":{"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":3}}}`, 7600000},
		{"openai", "gpt-4.1-mini", "/chat/completions", `data: {"usage":{"prompt_tokens":5,"completion_tokens":2}}
data: {"usage":{"prompt_tokens":5,"completion_tokens":2}}
data: [DONE]
`, 5200000},
		{"anthropic", "claude-haiku-4-5", "/v1/messages", `data: {"type":"message_start","message":{"usage":{"input_tokens":4,"output_tokens":1,"cache_read_input_tokens":5,"cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3}}}}
data: {"type":"message_delta","usage":{"output_tokens":2}}
data: {"type":"message_delta","usage":{"output_tokens":2}}
data: {"type":"message_stop"}
`, 23000000},
	} {
		t.Run(tc.model+tc.path, func(t *testing.T) {
			b := ProviderBiller{Provider: tc.provider, Now: billingClock}
			plan, err := b.Preflight(t.Context(), USDRequest{"POST", tc.path, tc.model, []byte(`{"model":"` + tc.model + `"}`)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			h := http.Header{}
			if strings.HasPrefix(tc.body, "data:") {
				h.Set("Content-Type", "text/event-stream")
			}
			s := b.NewScanner(plan, 200, h)
			for _, c := range []byte(tc.body) {
				s.Write([]byte{c})
			}
			got, err := s.Finish()
			if err != nil || got.Charge != tc.want || got.Confirmed {
				t.Fatalf("%+v (%d), %v", got, got.Charge, err)
			}
		})
	}
}

func TestSmallDeepSeekBudget(t *testing.T) {
	b := ProviderBiller{Provider: "deepseek", Now: billingClock}
	for _, amount := range []USD{50 * Cent, Dollar} {
		for _, maxTokens := range []string{"8192", "99999999"} {
			body := []byte(`{"model":"deepseek-flash","stream":true,"max_tokens":` + maxTokens + `,"messages":[{"role":"user","content":"List files and summarize changes"}],"tools":[{"type":"function","function":{"name":"ls","parameters":{"type":"object"}}}]}`)
			p, err := b.Preflight(context.Background(), USDRequest{"POST", "/chat/completions", "deepseek-flash", body}, nil)
			if err != nil {
				t.Fatal(err)
			}
			bound, err := p.Bound(amount)
			var out struct {
				Max int64 `json:"max_tokens"`
			}
			if err != nil || json.Unmarshal(bound.Body, &out) != nil || out.Max < 8192 || bound.MaxCharge > amount || !strings.Contains(string(bound.Body), "include_usage") {
				t.Fatalf("%s: %+v %v", amount, bound, err)
			}
			if _, err := p.Bound(Cent); err == nil {
				t.Fatal("unsafe input allowance")
			}
			t.Logf("approved %s, bounded output %d, reserved %d picoUSD", amount, out.Max, bound.MaxCharge)
		}
	}
}

func TestBillingUnknownAndInterruption(t *testing.T) {
	b := ProviderBiller{Provider: "openai", Now: billingClock}
	for _, extra := range []string{`"model":"unknown"`, `"model":"gpt-4.1-mini","n":2`, `"model":"gpt-4.1-mini","cost":0`, `"model":"gpt-4.1-mini","tools":[{"type":"web_search"}]`, `"model":"gpt-4.1-mini","previous_response_id":"x"`} {
		if _, err := b.Preflight(t.Context(), USDRequest{"POST", "/responses", "gpt-4.1-mini", []byte("{" + extra + "}")}, nil); err == nil {
			t.Error(extra)
		}
	}
	if _, _, err := lookupPrice("openai", "unknown", billingClock()); err == nil {
		t.Fatal("unknown model")
	}
	if _, _, err := lookupPrice("openai", "gpt-4.1-mini", billingClock().AddDate(0, 0, 180)); !errors.Is(err, ErrPricesExpired) {
		t.Fatal("expired pricing")
	}
	for _, raw := range []string{"", `data: {"usage":{"prompt_tokens":1,"completion_tokens":2}}`, "data: [DONE]\n"} {
		s := b.NewScanner(&pricePlan{}, 200, http.Header{"Content-Type": {"text/event-stream"}})
		io.WriteString(s, raw)
		if _, err := s.Finish(); err == nil {
			t.Fatal("partial usage accepted")
		}
	}
}

type pricingTransport func(*http.Request) (*http.Response, error)

func (f pricingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestRouterAuthoritativeCharge(t *testing.T) {
	now := billingClock()
	calls := 0
	b := ProviderBiller{Provider: "openrouter", Now: func() time.Time { return now }, Client: &http.Client{Transport: pricingTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "" || r.URL.Host != "openrouter.ai" {
			t.Fatal("unexpected metadata request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"endpoints":[{"provider_name":"OpenAI","context_length":1047576,"pricing":{"prompt":"0.0000004","completion":"0.0000016","web_search":"0.01","discount":0,"input_cache_read":"0.0000001"}}]}}`))}, nil
	})}}
	for _, delay := range []int{0, 2, 16} {
		now = billingClock().Add(time.Duration(delay) * time.Minute)
		plan, err := b.Preflight(t.Context(), USDRequest{"POST", "/chat/completions", "openai/gpt-4.1-mini", []byte(`{"model":"openai/gpt-4.1-mini","usage":{"include":true},"max_completion_tokens":500}`)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		s := b.NewScanner(plan, 200, nil)
		io.WriteString(s, `{"usage":{"prompt_tokens":8,"completion_tokens":2,"cost":0.000004123456,"cost_details":{"upstream_inference_cost":1}}}`)
		u, err := s.Finish()
		if err != nil || u.Charge != 4123456 || !u.Confirmed {
			t.Fatalf("%+v %v", u, err)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestAnthropicCacheReservation(t *testing.T) {
	b := ProviderBiller{Provider: "anthropic", Now: billingClock}
	for _, tc := range []struct {
		extra  string
		cached bool
	}{
		{`"messages":[{"role":"user","content":"hello"}]`, false},
		{`"cache_control":{"type":"ephemeral"}`, true},
		{`"system":[{"type":"text","text":"a","cache\u005fcontrol":{"type":"ephemeral","ttl":"1h"}}]`, true},
	} {
		body := []byte(`{"model":"claude-haiku-4-5","max_tokens":100,` + tc.extra + "}")
		p, err := b.Preflight(t.Context(), USDRequest{"POST", "/v1/messages", "claude-haiku-4-5", body}, nil)
		if err != nil {
			t.Fatal(err)
		}
		bound, err := p.Bound(25 * Cent)
		if tc.cached {
			if !errors.Is(err, ErrInsufficient) || !strings.Contains(err.Error(), "$0.41") {
				t.Fatal("did not reserve cache writes", err)
			}
		} else if err != nil || bound.MaxCharge != 205300000000 {
			t.Fatal(bound.MaxCharge, err)
		}
	}
}
