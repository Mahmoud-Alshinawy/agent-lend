package borrower

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestAgyLaunch(t *testing.T) {
	p := LaunchParams{ProxyURL: "http://127.0.0.1:1234", Secret: "local-secret", AgentArgs: []string{"--effort", "low", "--continue"}, BaseEnv: []string{"HOME=/private", "GEMINI_API_KEY=personal", "Google_Gemini_Base_Url=other", "GOOGLE_API_KEY=personal"}}
	spec, err := agyLaunch("agy", p)
	if err != nil || !strings.Contains(spec.Args[1], `"modelProvider":"gemini"`) || spec.Args[3] != liteLabel || strings.Join(spec.Env, " ") != "HOME=/private GEMINI_API_KEY=local-secret GOOGLE_GEMINI_BASE_URL="+p.ProxyURL {
		t.Fatal(spec, err)
	}
	if p.BaseEnv[1] != "GEMINI_API_KEY=personal" {
		t.Fatal("changed borrower environment")
	}
	for _, args := range [][]string{{"login"}, {"--settings", "{}"}, {"--remote-agent"}, {"--model", "gemini-4-neon"}, {"--model=gemini-3.6-flash", "--model=gemini-3.1-pro"}} {
		if _, _, err := AgyArgs("", args); err == nil {
			t.Error(args)
		}
	}
}
func TestAgyResumeModel(t *testing.T) {
	for _, tc := range []struct {
		model string
		args  []string
		want  string
	}{
		{"", nil, proxypolicy.GeminiFlash},
		{proxypolicy.GeminiLite, nil, liteLabel},
		{"", []string{"--model", "gemini-3.1-pro-high"}, "gemini-3.1-pro-high"},
		{"", []string{"--model=gemini-3.1-flash-lite"}, liteLabel},
	} {
		spec, err := agyLaunch("agy", LaunchParams{LeaseModel: proxypolicy.GeminiFlash, Model: tc.model, AgentArgs: tc.args})
		if err != nil || len(spec.Args) != 4 || spec.Args[2] != "--model" || spec.Args[3] != tc.want {
			t.Fatalf("resume with %+v: %v, %v", tc, spec.Args, err)
		}
	}
}

func TestAgyLocalAuth(t *testing.T) {
	p := LocalProxy{secret: "secret", opts: LocalProxyOptions{Wire: proxypolicy.WireGemini}}
	for _, path := range []string{"/api/hello", StatusPath, proxypolicy.GeminiPath(proxypolicy.GeminiLite)} {
		for _, key := range []string{"", "bad"} {
			r := httptest.NewRequest("GET", path, nil)
			r.Header.Set("Authorization", "Bearer secret")
			r.Header.Set("x-goog-api-key", key)
			w := httptest.NewRecorder()
			p.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatal(path, w.Code)
			}
			r.Header.Set("x-goog-api-key", "secret")
			if !p.authorized(r) {
				t.Fatal("valid key refused")
			}
			r.Header.Add("x-goog-api-key", "secret")
			if p.authorized(r) {
				t.Fatal("duplicate key accepted")
			}
		}
	}
}

func TestGeminiIndicator(t *testing.T) {
	board := NewStatusBoard("bad\033]0;title\a", "agy")
	balance := protocol.Balance{Version: 1, Limit: 5 * proxypolicy.Dollar, Calculated: 127 * proxypolicy.Cent}
	board.ApplyLeaseStatus(protocol.LeaseStatus{Balance: balance, Provider: "gemini", Mode: "proxy"})
	if !strings.Contains(usdBar(board.Get(), 80), "CONNECTING") {
		t.Fatal("claimed routing too early")
	}
	board.update(func(s *ProxyStatus) { s.Routed = true })
	want := "◈ BORROWED · Gemini · $1.27 / $5.00 · $3.73 remaining"
	if FormatTitle(board.Get(), "") != want || !strings.Contains(usdBar(board.Get(), 80), want) {
		t.Fatal(usdBar(board.Get(), 80))
	}
	balance.Calculated = balance.Limit
	balance.Sequence++
	board.ApplyLeaseStatus(protocol.LeaseStatus{Balance: balance, Provider: "gemini", State: protocol.LeaseExpired})
	if !strings.Contains(usdBar(board.Get(), 90), "BUDGET EXHAUSTED") {
		t.Fatal("missing exhaustion")
	}
	p := LocalProxy{secret: "s", opts: LocalProxyOptions{Board: board, Wire: proxypolicy.WireGemini}}
	for range 4 {
		r := httptest.NewRequest("POST", proxypolicy.GeminiPath(proxypolicy.GeminiLite)+"?alt=sse", nil)
		r.Header.Set("x-goog-api-key", "s")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "exhausted") {
			t.Error(w.Code, w.Body.String())
		}
	}
}
