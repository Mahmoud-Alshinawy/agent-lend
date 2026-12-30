package proxypolicy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const consoleTestRow = `{"id":"minimax-m2.7","owned_by":"opencode","type":"chat",` +
	`"limit":{"context":204800,"output":131072},"modalities":{"input":["text"],"output":["text"]},` +
	`"cost":{"text":{"input":{"price":0.3,"cache":{"read":0.06}},"output":{"price":1.2}}},` +
	`"api":{"chat-completions":{"base_url":"https://opencode.ai/inference/openai/v1"}}}`

func consoleTestClient(t *testing.T, catalog string) *http.Client {
	t.Helper()
	return &http.Client{Transport: pricingTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.String() != openCodeConsoleCatalog || len(r.Header) != 0 || r.Body != nil {
			t.Fatalf("unexpected catalog request: %s %s %v", r.Method, r.URL, HeaderNames(r.Header))
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(catalog))}, nil
	})}
}

func consoleTestRequest(extra string) USDRequest {
	return USDRequest{Method: http.MethodPost, Path: "/chat/completions", Model: OpenCodeConsoleModel,
		Body: []byte(`{"model":"minimax-m2.7","messages":[{"role":"user","content":"hello"}]` + extra + `}`)}
}

func TestOpenCodeConsoleUpstream(t *testing.T) {
	if ep, ok := DefaultOpenCodeEndpoints[OpenCodeConsoleProvider]; !ok || ep != (Endpoint{BaseURL: opencodeConsoleBaseURL, Wire: WireOpenAI}) {
		t.Fatalf("default Console endpoint = %+v, %v", ep, ok)
	}
	up, err := OpenCodeUpstream(OpenCodeConsoleProvider, nil)
	if err != nil || up.Provider != "opencode" || up.Agent != "opencode" || up.Wire != WireOpenAI {
		t.Fatalf("upstream = %+v, %v", up, err)
	}
	route, err := up.Match(httptest.NewRequest(http.MethodPost, "/chat/completions", nil))
	if err != nil || !route.Model || up.Target(route, "").String() != "https://opencode.ai/inference/openai/v1/chat/completions" {
		t.Fatalf("route = %+v, %v", route, err)
	}
	for _, path := range []string{"/responses", "/models", "/embeddings", "/chat/completions?service_tier=priority", "/chat%2fcompletions"} {
		if _, err := up.Match(httptest.NewRequest(http.MethodPost, path, nil)); err == nil {
			t.Errorf("accepted %s", path)
		}
	}
	for _, id := range []string{"opencode", " OpenCode "} {
		if _, err := OpenCodeUpstream(OpenCodeConsoleProvider, map[string]Endpoint{id: {BaseURL: "https://example.org", Wire: WireOpenAI}}); err == nil {
			t.Errorf("accepted an override of the paid endpoint under %q", id)
		}
	}
	if DefaultUSDModel(OpenCodeConsoleProvider) != OpenCodeConsoleModel || !HasUSDModel(OpenCodeConsoleProvider, OpenCodeConsoleModel) ||
		HasUSDModel(OpenCodeConsoleProvider, OpenCodeGoModel) || HasUSDModel(OpenCodeGoProvider, OpenCodeConsoleModel) {
		t.Fatal("paid model is missing or aliases a subscription model")
	}
}

func TestOpenCodeConsoleReservesFullCatalogLimits(t *testing.T) {
	now := billingClock()
	b := ProviderBiller{Provider: OpenCodeConsoleProvider, Now: func() time.Time { return now },
		Client: consoleTestClient(t, `{"object":"list","data":[`+consoleTestRow+`]}`)}
	plan, err := b.Preflight(t.Context(), consoleTestRequest(`,"stream":true,"max_completion_tokens":4,"stream_options":{"include_usage":false}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	const want USD = 218726400000
	if _, err := plan.Bound(want - 1); !errors.Is(err, ErrInsufficient) || !strings.Contains(err.Error(), "$0.22") {
		t.Fatalf("insufficient budget error = %v", err)
	}
	bound, err := plan.Bound(want)
	if err != nil || bound.MaxCharge != want {
		t.Fatalf("bound = %+v, %v", bound, err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(bound.Body, &body); err != nil {
		t.Fatal(err)
	}
	if string(body["max_tokens"]) != "4" || body["max_completion_tokens"] != nil || string(body["stream_options"]) != `{"include_usage":true}` {
		t.Fatalf("forwarded request = %s", bound.Body)
	}
	now = now.Add(openCodeConsolePlanTTL)
	if _, err := plan.Bound(Dollar); !errors.Is(err, ErrPricing) {
		t.Fatalf("expired catalog validation: %v", err)
	}
}

func TestOpenCodeConsoleRejectsUnsafeRequestsBeforeCatalogLookup(t *testing.T) {
	b := ProviderBiller{Provider: OpenCodeConsoleProvider, Client: &http.Client{Transport: pricingTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected catalog request")
		return nil, nil
	})}}
	for _, extra := range []string{
		`,"model":"kimi-k3"`,
		`,"stream":"true"`,
		`,"n":2`,
		`,"service_tier":"auto"`,
		`,"provider":{"only":["other"]}`,
		`,"tools":[{"type":"web_search"}]`,
		`,"tools":[{"type":"function","function":{"type":"image_url"}}]`,
		`,"max_tokens":5,"max_completion_tokens":4`,
	} {
		if _, err := b.Preflight(t.Context(), consoleTestRequest(extra), nil); err == nil {
			t.Errorf("accepted %s", extra)
		}
	}
	otherRoute := consoleTestRequest("")
	otherRoute.Path = "/responses"
	if _, err := b.Preflight(t.Context(), otherRoute, nil); err == nil {
		t.Error("accepted Responses route")
	}
}

func TestOpenCodeConsoleCatalogDrift(t *testing.T) {
	for _, tc := range []struct{ name, row string }{
		{"unlisted", ""},
		{"duplicate", consoleTestRow + "," + consoleTestRow},
		{"higher context", strings.Replace(consoleTestRow, "204800", "204801", 1)},
		{"higher output price", strings.Replace(consoleTestRow, "1.2", "1.3", 1)},
		{"cache write", strings.Replace(consoleTestRow, `"read":0.06`, `"read":0.06,"write":0.3`, 1)},
		{"tiered price", strings.Replace(consoleTestRow, `"api":`, `"multipliers":[{"factor":{"text":2}}],"api":`, 1)},
		{"nontext", strings.Replace(consoleTestRow, `["text"]`, `["text","image/png"]`, 1)},
		{"other endpoint", strings.Replace(consoleTestRow, "/inference/openai/", "/inference/go/openai/", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := ProviderBiller{Provider: OpenCodeConsoleProvider, Client: consoleTestClient(t, `{"object":"list","data":[`+tc.row+`]}`)}
			if _, err := b.Preflight(t.Context(), consoleTestRequest(""), nil); !errors.Is(err, ErrPricing) {
				t.Fatalf("pricing error = %v", err)
			}
		})
	}
}

func TestOpenCodeConsoleCatalogTransportFailures(t *testing.T) {
	for _, tc := range []struct {
		name, body, location string
		status               int
	}{
		{"http error", "", "", http.StatusInternalServerError},
		{"redirect", "", "https://example.org/models", http.StatusFound},
		{"not json", "{", "", http.StatusOK},
		{"not list", `{"object":"models","data":[]}`, "", http.StatusOK},
		{"oversized", `{"object":"list","data":[` + strings.Repeat(" ", 1<<20) + `]}`, "", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := ProviderBiller{Provider: OpenCodeConsoleProvider, Client: &http.Client{Transport: pricingTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.String() != openCodeConsoleCatalog || len(r.Header) != 0 || r.Body != nil {
					t.Fatalf("unexpected catalog request: %s %s %v", r.Method, r.URL, HeaderNames(r.Header))
				}
				h := make(http.Header)
				if tc.location != "" {
					h.Set("Location", tc.location)
				}
				return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}
			if _, err := b.Preflight(t.Context(), consoleTestRequest(""), nil); !errors.Is(err, ErrPricing) {
				t.Fatalf("pricing error = %v", err)
			}
		})
	}
	if _, err := (&ProviderBiller{Provider: OpenCodeConsoleProvider}).Preflight(t.Context(), consoleTestRequest(""), nil); !errors.Is(err, ErrPricing) {
		t.Fatalf("nil HTTP client pricing error = %v", err)
	}
}

func TestUsageScannerOpenCodeBillingSource(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body, want string
	}{
		{"JSON balance", "application/json", `{"usage":{"prompt_tokens":2,"completion_tokens":1,"opencode":{"billing_source":"balance"}}}`, "balance"},
		{"SSE final balance", "text/event-stream", "data: {\"choices\":[],\"usage\":null}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"opencode\":{\"billing_source\":\"balance\"}}}\n\ndata: [DONE]\n\n", "balance"},
		{"paid source survives Go", "text/event-stream", "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"opencode\":{\"billing_source\":\"balance\"}}}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"opencode\":{\"billing_source\":\"go\"}}}\n\ndata: [DONE]\n\n", "balance"},
		{"non-Go source survives go-plus", "text/event-stream", "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"opencode\":{\"billing_source\":\"free\"}}}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"opencode\":{\"billing_source\":\"go-plus\"}}}\n\ndata: [DONE]\n\n", "free"},
		{"subscription needs both counts", "text/event-stream", "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"opencode\":{\"billing_source\":\"go\"}}}\n\ndata: [DONE]\n\n", ""},
		{"subscription with both counts", "text/event-stream", "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"opencode\":{\"billing_source\":\"go\"}}}\n\ndata: [DONE]\n\n", "go"},
		{"balance overrides earlier Go", "text/event-stream", "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"opencode\":{\"billing_source\":\"go\"}}}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"opencode\":{\"billing_source\":\"balance\"}}}\n\ndata: [DONE]\n\n", "balance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewUsageScanner(tc.contentType)
			for i := 0; i < len(tc.body); i += 5 {
				_, _ = io.WriteString(s, tc.body[i:min(i+5, len(tc.body))])
			}
			s.Close()
			if s.OpenCodeBillingSource != tc.want {
				t.Fatalf("billing source = %q, want %q", s.OpenCodeBillingSource, tc.want)
			}
		})
	}
}

func TestOpenCodeConsoleAuthoritativeFinalCharge(t *testing.T) {
	b := ProviderBiller{Provider: OpenCodeConsoleProvider, Client: consoleTestClient(t, `{"object":"list","data":[`+consoleTestRow+`]}`)}
	const final = `{"model":"minimax-m2.7","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"cost":0.0000039,"opencode":{"billing_source":"balance","list_cost":0.0000039}}}`
	const done = "\ndata: [DONE]\n\n"
	const start = `data: {"model":"minimax-m2.7","choices":[{}],"usage":null}` + "\n\n"
	for _, tc := range []struct {
		name, body string
		sse        bool
		charge     USD
	}{
		{"JSON", final, false, 3900000},
		{"SSE", start + "data: " + final + done, true, 3900000},
		{"excess precision is rounded up", strings.Replace(final, `0.0000039,"opencode"`, `0.00000389999999999,"opencode"`, 1), false, 3900000},
		{"confirmed overrun reaches ledger", strings.ReplaceAll(final, "0.0000039", "0.23"), false, 230000000000},
		{"interrupted", start + "data: " + final, true, 0},
		{"only terminal", done, true, 0},
		{"usage before more chunks", "data: " + final + "\n" + start + done, true, 0},
		{"multiple final usages", "data: " + final + "\n" + "data: " + final + done, true, 0},
		{"SSE error", "data: {\"error\":{}}\ndata: " + final + done, true, 0},
		{"wrong model", strings.Replace(final, "minimax-m2.7", "kimi-k3", 1), false, 0},
		{"Go subscription", strings.Replace(final, `"balance"`, `"go"`, 1), false, 0},
		{"free", strings.Replace(final, `"balance"`, `"free"`, 1), false, 0},
		{"BYOK", strings.Replace(final, `"balance"`, `"byok"`, 1), false, 0},
		{"missing charge", strings.Replace(final, `"cost":0.0000039,`, "", 1), false, 0},
		{"missing source", strings.Replace(final, `"billing_source":"balance",`, "", 1), false, 0},
		{"quoted charge", strings.Replace(final, `"cost":0.0000039`, `"cost":"0.0000039"`, 1), false, 0},
		{"estimated", strings.Replace(final, `"billing_source":`, `"estimated":true,"billing_source":`, 1), false, 0},
		{"ambiguous", strings.Replace(final, `"billing_source":`, `"billing_source":"byok","billing_source":`, 1), false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := ""
			h := make(http.Header)
			if tc.sse {
				extra = `,"stream":true`
				h.Set("Content-Type", "text/event-stream")
			}
			plan, err := b.Preflight(t.Context(), consoleTestRequest(extra), nil)
			if err != nil {
				t.Fatal(err)
			}
			s := b.NewScanner(plan, http.StatusOK, h)
			for start := 0; start < len(tc.body); start += 5 {
				_, _ = io.WriteString(s, tc.body[start:min(start+5, len(tc.body))])
			}
			usage, err := s.Finish()
			if tc.charge == 0 {
				if !errors.Is(err, errUncertain) {
					t.Fatalf("usage = %+v, %v", usage, err)
				}
				return
			}
			if err != nil || usage != (USDUsage{Input: 5, Output: 2, Charge: tc.charge, Confirmed: true}) {
				t.Fatalf("usage = %+v, %v", usage, err)
			}
		})
	}
}
