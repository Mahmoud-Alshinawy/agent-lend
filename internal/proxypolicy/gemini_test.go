package proxypolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const textRequest = `{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"maxOutputTokens":65536,"thinkingConfig":{"includeThoughts":true,"thinkingBudget":-1}},"tools":[{"functionDeclarations":[{"name":"read_file","parametersJsonSchema":{"type":"object"}}]}]}`

var geminiTestTime = time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

func testPlan(t *testing.T, m string) USDPlan {
	t.Helper()
	plan, err := (GeminiBiller{Now: func() time.Time { return geminiTestTime }}).Preflight(context.Background(), USDRequest{Method: "POST", Path: GeminiPath(m), Model: m, Body: []byte(textRequest)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestGeminiBounds(t *testing.T) {
	for _, tc := range []struct {
		model string
		cost  USD
	}{{GeminiLite, 360448000000}, {GeminiFlash, 1032192000000}, {GeminiPro, 5373952000000}} {
		p := testPlan(t, tc.model)
		b, err := p.Bound(tc.cost)
		if err != nil || b.MaxCharge != tc.cost || !strings.Contains(string(b.Body), `"candidateCount":1`) {
			t.Errorf("%s: %d %v", tc.model, b.MaxCharge, err)
		}
		reduced, err := p.Bound(tc.cost - 1)
		if err != nil || reduced.MaxCharge >= tc.cost || !strings.Contains(string(reduced.Body), `"maxOutputTokens":65535`) || !json.Valid(reduced.Body) {
			t.Fatalf("did not reduce output: %s, %v", reduced.Body, err)
		}
		minimum, err := GeminiReserve(tc.model, geminiTestTime)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.Bound(minimum - 1); err == nil {
			t.Fatal("underfunded request")
		}
		one, err := p.Bound(minimum)
		if err != nil || one.MaxCharge != minimum || !strings.Contains(string(one.Body), `"maxOutputTokens":1}`) {
			t.Fatalf("single-token boundary: %s, %v", one.Body, err)
		}
	}
	for _, tc := range []struct {
		at   time.Time
		rate USD
	}{
		{geminiTestTime, 750000}, {flashChange, 1500000},
	} {
		r, err := geminiPrice(GeminiFlash, 10, tc.at)
		if err != nil || r.input != tc.rate {
			t.Fatal(r, err)
		}
	}
	if _, err := GeminiReserve(GeminiLite, flashChange.AddDate(0, 1, 0)); err == nil {
		t.Fatal("stale price accepted")
	}
}

func TestGeminiRoute(t *testing.T) {
	u := GeminiUpstream()
	path := GeminiPath(GeminiLite)
	for _, s := range []string{path, path + "?key=a", path + "?alt=sse&alt=sse", path + "?alt=sse&userProject=evil", strings.Replace(path, "3", "%33", 1) + "?alt=sse", "/v1beta/models/unpriced:streamGenerateContent?alt=sse", "/v1beta/files?alt=sse", "https://other.invalid" + path + "?alt=sse"} {
		r, _ := http.NewRequest("POST", s, nil)
		if _, err := u.Match(r); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
	r, _ := http.NewRequest("POST", path+"?alt=sse", nil)
	r.Host = "evil.invalid"
	rt, err := u.Match(r)
	if err != nil || u.Target(rt, r.URL.RawQuery).String() != "https://generativelanguage.googleapis.com"+path+"?alt=sse" {
		t.Fatal(rt, err)
	}
	r.Method = "GET"
	if _, err = u.Match(r); err == nil {
		t.Fatal("accepted GET")
	}
}

func TestGeminiFeatures(t *testing.T) {
	for _, s := range []string{
		`"generationConfig":{"candidateCount":2}`, `"generationConfig":{"candidateCount":1,"candidateCount":3}`, `"generationConfig":{"responseModalities":["IMAGE"]}`,
		`"tools":[{"googleSearch":{}}]`, `"tools":[{"urlContext":{}}]`, `"cachedContent":"secret"`, `"serviceTier":"PRIORITY"`, `"model":"other"`, `"systemInstruction":{"parts":[{"fileData":{}}]}`, `"systemInstruction":{"parts":[{"functionResponse":{"parts":[{"inlineData":{}}]}}]}`,
	} {
		if _, err := geminiBody([]byte(`{"contents":[{"parts":[{"text":"x"}]}],` + s + "}")); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestGeminiUsage(t *testing.T) {
	for _, tc := range []struct {
		prompt int64
		rate   USD
	}{{199999, 2000000}, {200000, 2000000}, {200001, 4000000}} {
		s := GeminiBiller{}.NewScanner(testPlan(t, GeminiPro), 200, http.Header{"Content-Type": {"text/event-stream"}})
		row := fmt.Sprintf(`data: {"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":%d,"cachedContentTokenCount":80000,"candidatesTokenCount":3000,"thoughtsTokenCount":2000,"totalTokenCount":%d}}`, tc.prompt, tc.prompt+5000) + "\n\n"
		for _, b := range []byte(row + row) {
			_, _ = s.Write([]byte{b})
		}
		u, err := s.Finish()
		outRate := USD(12000000)
		if tc.prompt > 200000 {
			outRate = 18000000
		}
		want := USD(tc.prompt-80000)*tc.rate + 80000*tc.rate/10 + 5000*outRate
		if err != nil || u.Charge != want || u.Input != tc.prompt || u.Output != 5000 || u.Confirmed {
			t.Fatal(u, err)
		}
	}
	for _, row := range []string{"", `{"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`, `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"totalTokenCount":3}}`, `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"cachedContentTokenCount":3,"totalTokenCount":2}}`} {
		s := GeminiBiller{}.NewScanner(testPlan(t, GeminiLite), 200, http.Header{"Content-Type": {"text/event-stream"}})
		fmt.Fprintf(s, "data: %s\n\n", row)
		if _, err := s.Finish(); err == nil {
			t.Fatal("ambiguous usage accepted", row)
		}
	}
}

func TestGeminiSmallBalance(t *testing.T) {
	b := GeminiBiller{Now: func() time.Time { return geminiTestTime }}
	for _, tc := range []struct{ requested, want int64 }{{65536, 25237}, {500, 500}} {
		body := strings.Replace(textRequest, "65536", fmt.Sprint(tc.requested), 1)
		p, err := b.Preflight(t.Context(), USDRequest{"POST", GeminiPath(GeminiLite), GeminiLite, []byte(body)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		bound, err := p.Bound(30 * Cent)
		var got struct {
			GenerationConfig struct {
				MaxOutputTokens int64
				CandidateCount  int
			}
		}
		if err != nil || json.Unmarshal(bound.Body, &got) != nil || got.GenerationConfig.MaxOutputTokens != tc.want || got.GenerationConfig.CandidateCount != 1 || bound.MaxCharge != 262144000000+USD(tc.want)*1500000 || bound.MaxCharge > 30*Cent {
			t.Fatalf("bound=%+v err=%v", bound, err)
		}
	}
}
