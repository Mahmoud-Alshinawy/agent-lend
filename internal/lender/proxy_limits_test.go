package lender

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// cliRequest is a request captured from a real agent CLI (Claude Code 2.1.358,
// Codex 0.180.0, OpenCode 2.6.7) by pointing it at a local fake server. Long
// text and most tools are cut, identifiers are replaced.
type cliRequest struct {
	Method, Target string
	Headers        map[string]string
	Body           map[string]any
}

func readCLIRequest(t *testing.T, name string) cliRequest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "cli-requests", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var r cliRequest
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// setLogin gives the lender a login on plan and turns the lease into one for
// agent.
func (h *proxyHarness) setLogin(agent, plan string) {
	h.d.proxy.creds.readFile = func(path string) ([]byte, error) {
		switch filepath.Base(path) {
		case ".credentials.json":
			return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d,"subscriptionType":%q}}`, lenderToken, time.Now().Add(time.Hour).UnixMilli(), plan)), nil
		case "auth.json":
			return []byte(fmt.Sprintf(`{"tokens":{"access_token":%q,"account_id":"a"}}`, lenderToken)), nil
		}
		return nil, os.ErrNotExist
	}
	q := h.d.quota
	q.mu.Lock()
	q.leases[h.leaseID].Agent = agent
	q.mu.Unlock()
}

// Default CLI requests must arrive upstream complete, with and without a
// model allowlist.
func TestProxyForwardsRealCLIRequests(t *testing.T) {
	for _, tt := range []struct{ name, agent string }{
		{"claude", "claude"}, {"claude-1m", "claude"}, {"opencode-anthropic", "claude"},
		{"codex", "codex"}, {"codex-fast", "codex"}, {"opencode-openai", "codex"},
	} {
		for _, listed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/listed=%v", tt.name, listed), func(t *testing.T) {
				r := readCLIRequest(t, tt.name)
				h := newProxyHarness(t, func(c *config.LenderConfig) {
					if listed {
						c.AllowedModels = []string{r.Body["model"].(string)}
					}
				})
				h.setLogin(tt.agent, "pro")
				body, _ := json.Marshal(r.Body)
				resp, out := h.do(r.Method, r.Target, r.Headers, string(body))
				if resp.StatusCode != 200 || h.up.n() != 1 {
					t.Fatalf("status %d: %s", resp.StatusCode, out)
				}
				var sent map[string]any
				if err := json.Unmarshal(h.up.last().body, &sent); err != nil {
					t.Fatal(err)
				}
				for _, m := range []map[string]any{sent, r.Body} { // rewritten identity
					delete(m, "metadata")
					delete(m, "client_metadata")
				}
				if !reflect.DeepEqual(sent, r.Body) {
					t.Errorf("body changed:\n got %v\nwant %v", sent, r.Body)
				}
				got := h.up.last().req.Header.Get("Anthropic-Beta")
				for _, b := range strings.Split(r.Headers["anthropic-beta"], ",") {
					if paid := strings.HasPrefix(b, "context-1m-"); strings.Contains(got, b) == paid && b != "" {
						t.Errorf("beta %s forwarded = %v (got %s)", b, !paid, got)
					}
				}
			})
		}
	}
}

func TestProxyOtherModelsNeedAllowlist(t *testing.T) {
	h := newProxyHarness(t, func(c *config.LenderConfig) { c.AllowedModels = []string{"claude-haiku-4-5"} })
	send := func(extra string) (*http.Response, string) {
		return h.do("POST", "/v1/messages", borrowerHeaders, `{"model":"claude-haiku-4-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}],`+extra+`}`)
	}
	resp, out := send(`"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-5"}]`)
	if resp.StatusCode != http.StatusForbidden || h.up.n() != 0 || !strings.Contains(out, "claude-opus-5-5") {
		t.Errorf("advisor: status %d, %d upstream calls: %s", resp.StatusCode, h.up.n(), out)
	}
	resp, _ = send(`"fallbacks":[{"model":"claude-opus-5-5"},{"model":"claude-haiku-4-5"}]`)
	if resp.StatusCode != 200 {
		t.Fatalf("fallbacks: status %d", resp.StatusCode)
	}
	if b := string(h.up.last().body); strings.Contains(b, "opus") || !strings.Contains(b, `"fallbacks":[{"model":"claude-haiku-4-5"}]`) {
		t.Errorf("fallbacks forwarded: %s", b)
	}
}

func TestProxyClaudePlanSkipsPaidCredits(t *testing.T) {
	h := newProxyHarness(t, nil)
	h.setLogin("claude", "pro")
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{"Anthropic-Ratelimit-Unified-5h-Utilization": "0.10", "Anthropic-Ratelimit-Unified-7d-Utilization": "0.10"},
			strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	hdr := map[string]string{"Content-Type": "application/json", "Anthropic-Beta": "claude-code-20250219,fast-mode-2026-02-01"}
	resp, out := h.do("POST", "/v1/messages", hdr, `{"model":"claude-opus-5-5","speed":"fast","messages":[]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	c := h.up.last()
	if beta := c.req.Header.Get("Anthropic-Beta"); strings.Contains(string(c.body), "speed") || strings.Contains(beta, "fast-mode") || !strings.Contains(beta, "claude-code-20250219") {
		t.Errorf("fast mode forwarded: beta %q body %s", beta, c.body)
	}
	n := h.up.n()
	for _, body := range []string{
		`{"model":"claude-fable-5-2","messages":[]}`,
		`{"model":"claude-opus-5-5","tools":[{"type":"advisor_20260301","model":"claude-fable-5-2"}],"messages":[]}`,
	} {
		if resp, out = h.do("POST", "/v1/messages", hdr, body); resp.StatusCode != http.StatusForbidden || !strings.Contains(out, "usage credits") {
			t.Errorf("Fable on Pro: status %d: %s", resp.StatusCode, out)
		}
	}
	if h.up.n() != n {
		t.Error("a paid request reached upstream")
	}
	h.setLogin("claude", "max")
	if resp, out = h.do("POST", "/v1/messages", hdr, `{"model":"claude-fable-5-2","messages":[]}`); resp.StatusCode != 200 {
		t.Errorf("Fable on Max: status %d: %s", resp.StatusCode, out)
	}
}

func TestOpenCodeGoPinnedModelCoversNestedModels(t *testing.T) {
	h := newProxyHarness(t, nil)
	up, _ := proxypolicy.OpenCodeUpstream(proxypolicy.OpenCodeGoProvider, nil)
	r := readCLIRequest(t, "opencode-go")
	model := r.Body["model"].(string)
	l := h.d.proxy.requestLimits(LeaseRecord{Agent: openCodeGo, Model: model}, up)
	body, _ := json.Marshal(r.Body)
	if _, err := l.Apply(body); err != nil {
		t.Errorf("default request: %v", err)
	}
	if _, err := l.Apply([]byte(`{"model":"` + model + `","tools":[{"type":"advisor_20260301","model":"other"}]}`)); err == nil {
		t.Error("a nested model outside the lease was accepted")
	}
}
