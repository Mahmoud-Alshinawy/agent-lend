package proxypolicy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSubscriptionUsage(t *testing.T) {
	t.Parallel()
	start := "data: " + `{"type":"message_start","message":{"usage":{"input_tokens":20,"cache_creation_input_tokens":80,"cache_read_input_tokens":900,"output_tokens":1}}}` + "\n\n"
	finish := "data: " + `{"type":"message_delta","usage":{"output_tokens":11}}` + "\n\n"
	codex := "data: " + `{"type":"response.completed","response":{"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":900},"output_tokens":11,"output_tokens_details":{"reasoning_tokens":7}}}}` + "\n\n"
	for _, tc := range []struct {
		name, body                               string
		input, cached, writes, output, reasoning int64
		complete                                 bool
	}{
		{"claude", start + finish + finish, 1000, 900, 80, 11, 0, true},
		{"claude interrupted", start, 1000, 900, 80, 1, 0, false},
		{"codex repeated final", codex + codex, 1000, 900, 0, 11, 7, true},
		{"codex missing", `data: {"type":"response.completed","response":{}}`, 0, 0, 0, 0, 0, false},
		{"confirmed zero", `data: {"type":"response.completed","response":{"usage":{"input_tokens":0,"output_tokens":0}}}`, 0, 0, 0, 0, 0, true},
		{"invalid cache", `data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":2},"output_tokens":1}}}`, 0, 0, 0, 0, 0, false},
		{"chat completions stream", "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4,\"opencode\":{\"billing_source\":\"go\"}}}\n\ndata: [DONE]\n\n", 12, 0, 0, 4, 0, true},
		{"chat completions missing completion", "data: {\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":12}}\n\n", 12, 0, 0, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewUsageScanner("text/event-stream")
			for i := 0; i < len(tc.body); i += 5 {
				_, _ = io.WriteString(s, tc.body[i:min(i+5, len(tc.body))])
			}
			s.Close()
			if s.InputTokens != tc.input || s.CachedInputTokens != tc.cached || s.CacheWriteTokens != tc.writes || s.OutputTokens != tc.output || s.ReasoningTokens != tc.reasoning || s.CompleteUsage() != tc.complete {
				t.Fatalf("usage = %+v", s)
			}
		})
	}
}

func TestFinalMissingInput(t *testing.T) {
	s := NewUsageScanner("text/event-stream")
	_, _ = io.WriteString(s, `data: {"type":"response.created","response":{"usage":{"input_tokens":0}}}
data: {"type":"response.completed","response":{"usage":{"output_tokens":5}}}
`)
	s.Close()
	if s.CompleteUsage() {
		t.Fatal("non-final input masked missing final counter")
	}
}

func TestPartialFinalEvents(t *testing.T) {
	s := NewUsageScanner("text/event-stream")
	_, _ = io.WriteString(s, `data: {"type":"response.completed","response":{"usage":{"input_tokens":10}}}
data: {"type":"response.completed","response":{"usage":{"output_tokens":5}}}
`)
	s.Close()
	if s.CompleteUsage() {
		t.Fatal("two incomplete final events were combined into a confirmed total")
	}
}

func TestUsageScannerHardening(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{
			name: "post terminal mutation after response.completed",
			body: "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":20}}}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":99}}}\n\n",
		},
		{
			name: "post DONE mutation",
			body: "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n" +
				"data: [DONE]\n\n" +
				"data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n",
		},
		{
			name: "nested top-level error object",
			body: "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5},\"error\":{\"message\":\"boom\"}}\n\n",
		},
		{
			name: "nested response error object",
			body: "data: {\"type\":\"response.completed\",\"response\":{\"error\":{\"message\":\"boom\"},\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n",
		},
		{
			name: "mixed token families in single event",
			body: "data: {\"usage\":{\"input_tokens\":10,\"prompt_tokens\":20,\"output_tokens\":5,\"completion_tokens\":5}}\n\n",
		},
		{
			name: "family switch across events",
			body: "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":4,\"output_tokens\":1}}}\n\n" +
				"data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n",
		},
		{
			name: "duplicate JSON key in usage",
			body: "data: {\"usage\":{\"prompt_tokens\":10,\"prompt_tokens\":1,\"completion_tokens\":5}}\n\n",
		},
		{
			name: "case variant JSON key",
			body: "data: {\"Usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewUsageScanner("text/event-stream")
			_, _ = io.WriteString(s, tc.body)
			s.Close()
			if s.CompleteUsage() {
				t.Fatalf("accepted invalid stream %q: %+v", tc.name, s)
			}
		})
	}
}

func TestBillingAndGeminiScannerHardening(t *testing.T) {
	t.Parallel()
	biller := &ProviderBiller{Provider: "openai", Now: func() time.Time { return time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC) }}
	plan, err := biller.Preflight(context.Background(), USDRequest{
		Method: "POST",
		Path:   "/chat/completions",
		Model:  "gpt-4.1-mini",
		Body:   []byte(`{"model":"gpt-4.1-mini","messages":[{"role":"user","content":"hi"}],"stream":true}`),
	}, nil)
	if err != nil {
		t.Fatalf("Preflight() error = %v", err)
	}

	billingBad := []struct {
		name string
		body string
	}{
		{
			name: "post DONE mutation",
			body: "data: {\"model\":\"gpt-4.1-mini\",\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\ndata: {\"model\":\"gpt-4.1-mini\",\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":1}}\n\n",
		},
		{
			name: "nested error object",
			body: "data: {\"model\":\"gpt-4.1-mini\",\"error\":{\"message\":\"fail\"},\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
		},
		{
			name: "mixed counter families",
			body: "data: {\"model\":\"gpt-4.1-mini\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
		},
		{
			name: "duplicate key in usage",
			body: "data: {\"model\":\"gpt-4.1-mini\",\"usage\":{\"prompt_tokens\":100,\"prompt_tokens\":1,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
		},
		{
			name: "case variant usage key",
			body: "data: {\"model\":\"gpt-4.1-mini\",\"usage\":{\"Prompt_Tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n",
		},
	}
	for _, tc := range billingBad {
		t.Run("billing/"+tc.name, func(t *testing.T) {
			s := biller.NewScanner(plan, 200, http.Header{"Content-Type": {"text/event-stream"}})
			_, _ = io.WriteString(s, tc.body)
			if u, err := s.Finish(); err == nil {
				t.Fatalf("accepted invalid billing stream %q: %+v", tc.name, u)
			}
		})
	}

	t.Run("gemini/case variant usageMetadata", func(t *testing.T) {
		s := GeminiBiller{}.NewScanner(testPlan(t, GeminiLite), 200, http.Header{"Content-Type": {"text/event-stream"}})
		_, _ = io.WriteString(s, "data: {\"candidates\":[{\"finishReason\":\"STOP\"}],\"UsageMetadata\":{\"promptTokenCount\":2,\"candidatesTokenCount\":3,\"totalTokenCount\":5}}\n\n")
		if u, err := s.Finish(); err == nil {
			t.Fatalf("accepted case-variant Gemini metadata: %+v", u)
		}
	})
	t.Run("gemini/case variant promptTokenCount", func(t *testing.T) {
		s := GeminiBiller{}.NewScanner(testPlan(t, GeminiLite), 200, http.Header{"Content-Type": {"text/event-stream"}})
		_, _ = io.WriteString(s, "data: {\"candidates\":[{\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"PromptTokenCount\":2,\"candidatesTokenCount\":3,\"totalTokenCount\":5}}\n\n")
		if u, err := s.Finish(); err == nil {
			t.Fatalf("accepted case-variant Gemini promptTokenCount: %+v", u)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMinUSDBudgetAndOpenRouterDiagnostics(t *testing.T) {
	t.Parallel()
	minOR, err := MinUSDBudget("openrouter", "openai/gpt-4.1-mini")
	if err != nil {
		t.Fatalf("MinUSDBudget(openrouter) error = %v", err)
	}
	if minOR != 42*Cent {
		t.Fatalf("MinUSDBudget(openrouter) = %s, want $0.42", minOR)
	}
	minZen, err := MinUSDBudget(OpenCodeConsoleProvider, OpenCodeConsoleModel)
	if err != nil {
		t.Fatalf("MinUSDBudget(opencode) error = %v", err)
	}
	if minZen != 22*Cent {
		t.Fatalf("MinUSDBudget(opencode) = %s, want $0.22", minZen)
	}

	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	// Optional null pricing fields should be ignored rather than triggering ErrPricing.
	okClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		body := `{"data":{"endpoints":[{"provider_name":"OpenAI","context_length":1047576,"pricing":{"prompt":"0.0000004","completion":"0.0000016","input_cache_read":"0.0000001","discount":null,"internal_reasoning":"0"}}]}}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewBufferString(body))}, nil
	})}
	b := &ProviderBiller{Provider: "openrouter", Client: okClient, Now: func() time.Time { return now }}
	if _, err := b.Preflight(context.Background(), USDRequest{
		Method: "POST",
		Path:   "/chat/completions",
		Model:  "openai/gpt-4.1-mini",
		Body:   []byte(`{"model":"openai/gpt-4.1-mini","messages":[{"role":"user","content":"hi"}]}`),
	}, nil); err != nil {
		t.Fatalf("Preflight with null optional pricing key failed: %v", err)
	}

	// Non-zero unknown pricing key must still wrap ErrPricing with diagnostic context.
	badClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		body := `{"data":{"endpoints":[{"provider_name":"OpenAI","context_length":1047576,"pricing":{"prompt":"0.0000004","completion":"0.0000016","request":"0.01"}}]}}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewBufferString(body))}, nil
	})}
	bBad := &ProviderBiller{Provider: "openrouter", Client: badClient, Now: func() time.Time { return now }}
	_, err = bBad.Preflight(context.Background(), USDRequest{
		Method: "POST",
		Path:   "/chat/completions",
		Model:  "openai/gpt-4.1-mini",
		Body:   []byte(`{"model":"openai/gpt-4.1-mini","messages":[{"role":"user","content":"hi"}]}`),
	}, nil)
	if !errors.Is(err, ErrPricing) || !strings.Contains(err.Error(), `"request"`) {
		t.Fatalf("Preflight error = %v, want wrapped ErrPricing naming unexpected key", err)
	}
}
