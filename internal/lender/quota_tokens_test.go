package lender

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestTokenLeaseAdmission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, usage string
		complete    bool
	}{
		{"missing", `{"status":"completed"}`, false},
		{"reported", `{"usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":80},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":15}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTokenHarness(t, 180)
			up := &fakeUpstream{handle: func(*http.Request, []byte) *http.Response {
				return respond(200, map[string]string{"Content-Type": "text/event-stream"}, strings.NewReader(`data: {"type":"codex.rate_limits","rate_limits":{"primary":{"window_minutes":10080,"used_percent":52}}}

data: {"type":"response.completed","response":`+tc.usage+"}\n\n"))
			}}
			h.d.proxy.client.Transport = up
			send := func(input string) int {
				t.Helper()
				resp, _ := h.do("POST", "/responses", nil, `{"model":"gpt-5","input":"`+input+`","max_output_tokens":9999}`)
				return resp.StatusCode
			}
			if send(strings.Repeat("a", 200)) != 403 || up.n() != 0 {
				t.Fatal("oversized request dispatched")
			}
			if send("hi") != 200 {
				t.Fatal("first request rejected")
			}
			if strings.Contains(string(up.last().body), "9999") {
				t.Fatal("unbounded output")
			}
			eventually(t, "settled", func() bool { r, _ := h.d.quota.GetLease(h.leaseID); return r.TokenUsage.Requests == 1 })
			r, _ := h.d.quota.GetLease(h.leaseID)
			u := h.d.proxyLeaseStatus(r).TokenUsage
			if u.Pending || (u.Incomplete == 0) != tc.complete {
				t.Fatalf("usage = %+v", u)
			}
			if tc.complete && (u.Input != 120 || u.Cached != 80 || u.Output != 30 || u.Reasoning != 15 || r.UsedInputTokens+r.UsedOutputTokens != 150) {
				t.Fatalf("usage = %+v", u)
			}
			if send("hi") != 403 || up.n() != 1 {
				t.Fatal("request dispatched after partial usage or insufficient remaining tokens")
			}
		})
	}
}

func TestTokenLeaseRestart(t *testing.T) {
	t.Parallel()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	e, err := NewQuotaEngine(store, 25)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.CreateLease(LeaseCreateParams{ID: "lease", PeerID: "alice", Agent: "codex", Mode: protocol.ModeProxy, MaxTokens: 10000})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.beginTokenRequest("lease"); err != nil {
		t.Fatal(err)
	}
	if e.beginTokenRequest("lease") == nil {
		t.Fatal("accepted competing reservation")
	}
	e, err = NewQuotaEngine(store, 25)
	if err != nil {
		t.Fatal(err)
	}
	if e.beginTokenRequest("lease") == nil {
		t.Fatal("lost pending reservation after restart")
	}
	if r, _ := e.GetLease("lease"); !r.TokenUsage.Pending || r.TokenUsage.InFlight {
		t.Fatalf("crash left a live request: %+v", r.TokenUsage)
	}
	if err := e.cancelTokenRequest("lease"); err != nil {
		t.Fatal(err)
	}
	if err := e.beginTokenRequest("lease"); err != nil {
		t.Fatal(err)
	}
}

func TestTokenLeaseLegacy(t *testing.T) {
	t.Parallel()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	if err := store.Save([]LeaseRecord{{ID: "old", PeerID: "alice", Agent: "codex", Mode: protocol.ModeProxy, State: protocol.LeaseActive, MaxTokens: 1000, UsedInputTokens: 500, UsedOutputTokens: 50}}); err != nil {
		t.Fatal(err)
	}
	e, err := NewQuotaEngine(store, 25)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := e.GetLease("old")
	if !rec.TokenUsage.Legacy || rec.TokenUsage.Input != 500 || rec.TokenUsage.Output != 50 || rec.TokenUsage.Requests != 0 {
		t.Fatalf("unexpected totals %+v", rec.TokenUsage)
	}
}

func TestTokenRequestBound(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{"input":"hi"}`, `{"input":"<&>","max_output_tokens":200}`, `{"input":"ok","max_output_tokens":7}`} {
		got, err := limitTokenRequest(LeaseRecord{MaxTokens: 120, UsedInputTokens: 20}, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Limit int64 `json:"max_output_tokens"`
		}
		if err := json.Unmarshal(got, &result); err != nil || result.Limit < 1 || result.Limit+int64(len(got)) > 100 || (strings.Contains(body, ":7") && result.Limit != 7) {
			t.Fatalf("bad bound for %s: %s (%v)", body, got, err)
		}
	}
}

func TestRejectExpandedTokenInput(t *testing.T) {
	for _, body := range []string{
		`{"input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.invalid"}]}]}`,
		`{"input":[{"type":"function_call_output","output":[{"type":"input_file","file_id":"x"}]}]}`,
		`{"input":[{"type":"item_reference","id":"x"}]}`,
		`{"input":[{"type":"compaction","encrypted_content":"..."}]}`,
		`{"input":"hi","previous_response_id":"x"}`,
		`{"input":"hi","conversation":"x"}`,
		`{"input":"hi","prompt":{"id":"x"}}`,
		`{"input":"hi","context_management":[{"type":"compaction"}]}`,
		`{"input":"hi","tools":[{"type":"web_search"}]}`,
		`{"input":"hi","tools":[{"type":"mcp"}]}`,
		`{"input":"hi","background":true}`,
	} {
		if _, err := limitTokenRequest(LeaseRecord{MaxTokens: 1000}, []byte(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestCancelTokenPersistence(t *testing.T) {
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	e, err := NewQuotaEngine(store, 25)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.CreateLease(LeaseCreateParams{ID: "lease", PeerID: "alice", Agent: "codex", Mode: protocol.ModeProxy, MaxTokens: 1000})
	if err != nil {
		t.Fatal(err)
	}
	path := store.path
	store.path = t.TempDir()
	if e.beginTokenRequest("lease") == nil {
		t.Fatal("reserved without persistence")
	}
	store.path = path
	if err := e.beginTokenRequest("lease"); err != nil {
		t.Fatal(err)
	}
	store.path = t.TempDir()
	if e.cancelTokenRequest("lease") == nil {
		t.Fatal("released without persistence")
	}
	store.path = path
	if e.beginTokenRequest("lease") == nil {
		t.Fatal("failed release erased reservation")
	}
}

type tokenTransport func(*http.Request) (*http.Response, error)

func (f tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newTokenHarness(t *testing.T, limit int64) *proxyHarness {
	t.Helper()
	reg := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewCodex(), res: installed("codex")})
	h := &proxyHarness{serverHarness: newServerHarness(t, harnessOpts{adapters: reg, lease: protocol.LeaseRequest{Agent: "codex", Mode: protocol.ModeProxy, MaxTokens: limit}})}
	h.d.proxy.creds.readFile = func(string) ([]byte, error) { return []byte(`{"tokens":{"access_token":"fake-token"}}`), nil }
	return h
}

const tokenBody = `{"model":"gpt-5","input":"hi"}`
const tokenFinal = "data: " + `{"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":10}}}` + "\n\n"

type tokenCutoff struct{}

func (tokenCutoff) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestTokenOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		body    string
		blocked bool
		total   int64
	}{
		{"unsupported bound", 400, `{"error":"unsupported max_output_tokens"}`, false, 0},
		{"rejection", 403, "", false, 0},
		{"timeout", 408, "", true, 0},
		{"transport", 0, "", true, 0},
		{"upstream", 503, "", true, 0},
		{"before final", 200, "data: {}\n", true, 0},
		{"after final", 200, tokenFinal + tokenFinal, false, 110},
		{"zero", 200, `data: {"type":"response.completed","response":{"usage":{"input_tokens":0,"output_tokens":0}}}`, false, 0},
		{"failed settlement", 200, tokenFinal, true, 110},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTokenHarness(t, 500)
			e := h.d.quota
			var calls atomic.Int32
			bad := t.TempDir()
			store := e.store
			h.d.proxy.client.Transport = tokenTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				calls.Add(1)
				if tc.name == "failed settlement" {
					e.mu.Lock()
					e.store = NewLeaseStore(bad)
					e.mu.Unlock()
				}
				if tc.code == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				return respond(tc.code, map[string]string{"Content-Type": "text/event-stream", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Used-Percent": "10"}, io.MultiReader(strings.NewReader(tc.body), tokenCutoff{})), nil
			})
			h.do("POST", "/responses", nil, tokenBody)
			waitTokenIdle(t, h)
			e.mu.Lock()
			e.store = store
			e.mu.Unlock()
			rec, _ := e.GetLease(h.leaseID)
			u := rec.TokenUsage
			if (u.Pending || u.Incomplete > 0) != tc.blocked || u.InFlight || u.Total() != tc.total || calls.Load() != 1 {
				t.Fatalf("usage %+v calls %d", u, calls.Load())
			}
			h.do("POST", "/responses", nil, tokenBody)
			waitTokenIdle(t, h)
			if (calls.Load() == 1) != tc.blocked {
				t.Fatalf("upstream calls %d", calls.Load())
			}
		})
	}
}

func waitTokenIdle(t *testing.T, h *proxyHarness) {
	t.Helper()
	p := h.d.proxy
	eventually(t, "request settled", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.leases[h.leaseID].admitted == 0
	})
}

func TestTokenQueue(t *testing.T) {
	h := newTokenHarness(t, 240)
	started, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var count atomic.Int32
	up := &fakeUpstream{handle: func(*http.Request, []byte) *http.Response {
		if count.Add(1) == 1 {
			close(started)
			<-release
		}
		return respond(200, map[string]string{"Content-Type": "text/event-stream", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Used-Percent": "10"}, strings.NewReader(tokenFinal))
	}}
	p := h.d.proxy
	p.client.Transport = up
	done := make(chan int, 2)
	send := func() { resp, _ := h.do("POST", "/responses", nil, tokenBody); done <- resp.StatusCode }
	go send()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch timeout")
	}
	go send()
	eventually(t, "queued", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.leases[h.leaseID].active) == 2
	})
	rec, _ := h.d.quota.GetLease(h.leaseID)
	if up.n() != 1 || !rec.TokenUsage.InFlight {
		t.Fatalf("calls %d usage %+v", up.n(), rec.TokenUsage)
	}
	close(release)
	for i := 0; i < 2; i++ {
		select {
		case status := <-done:
			if status != 200 {
				t.Fatalf("status %d", status)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timeout")
		}
	}
	waitTokenIdle(t, h)
	var req struct {
		Limit int64 `json:"max_output_tokens"`
	}
	body := up.last().body
	if err := json.Unmarshal(body, &req); err != nil || req.Limit < 1 || req.Limit+int64(len(body)) > 130 || up.n() != 2 {
		t.Fatalf("second body %s calls %d", body, up.n())
	}
}

func TestTokenLeaseShapes(t *testing.T) {
	const image = `{"model":"gpt-5","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.invalid"}]}]}`
	const text = `{"model":"gpt-5","input":[{"role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"function_call","arguments":"{}"},{"type":"function_call_output","output":"ok"}],"tools":[{"type":"function","name":"example"}],"max_output_tokens":7}`
	for _, limit := range []int64{0, 1000} {
		h := newTokenHarness(t, limit)
		up := &fakeUpstream{handle: func(*http.Request, []byte) *http.Response {
			return respond(200, map[string]string{"Content-Type": "text/event-stream", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Used-Percent": "10"}, strings.NewReader(tokenFinal))
		}}
		h.d.proxy.client.Transport = up
		for _, tc := range []struct{ path, body string }{{"/responses", image}, {"/responses/compact", tokenBody}, {"/responses", text}} {
			before := up.n()
			resp, _ := h.do("POST", tc.path, nil, tc.body)
			waitTokenIdle(t, h)
			if limit > 0 && tc.body != text {
				if resp.StatusCode != 403 || up.n() != before {
					t.Fatalf("unbounded %s dispatched", tc.path)
				}
				continue
			}
			if resp.StatusCode != 200 || up.n() != before+1 {
				t.Fatalf("limit %d path %s status %d", limit, tc.path, resp.StatusCode)
			}
			if tc.body == text && !strings.Contains(string(up.last().body), `"max_output_tokens":7`) {
				t.Fatal("smaller bound lost")
			}
			if limit == 0 && tc.body != text && strings.Contains(string(up.last().body), "max_output_tokens") {
				t.Fatal("bound added to unrestricted request")
			}
		}
	}
}

// Codex offers the provider's web search by default. A token limit can't bound
// it, so the request runs without it.
func TestTokenLeaseDropsWebSearch(t *testing.T) {
	t.Parallel()
	h := newTokenHarness(t, 100_000)
	up := &fakeUpstream{handle: func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{"Content-Type": "text/event-stream", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Used-Percent": "10"}, strings.NewReader(tokenFinal))
	}}
	h.d.proxy.client.Transport = up
	const body = `{"model":"gpt-5","tool_choice":"auto","input":"hi","tools":[{"type":"function","name":"f"},{"type":"tool_search","execution":"client"},{"type":"web_search","external_web_access":false}]}`
	resp, out := h.do("POST", "/responses", nil, body)
	waitTokenIdle(t, h)
	if resp.StatusCode != 200 || strings.Contains(string(up.last().body), "web_search") || !strings.Contains(string(up.last().body), `"tool_search"`) {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	// One that must run can't be left out.
	if resp, _ := h.do("POST", "/responses", nil, strings.Replace(body, `"auto"`, `{"type":"web_search"}`, 1)); resp.StatusCode != 403 {
		t.Errorf("required search: %d", resp.StatusCode)
	}
}

func TestLimitTokenRequestCodex0177Payload(t *testing.T) {
	t.Parallel()
	codexBody := `{"model":"gpt-5","stream":true,"store":false,"parallel_tool_calls":true,"tool_choice":"auto","prompt_cache_key":"k","reasoning":{"effort":"medium","summary":"auto"},"text":{"verbosity":"low"},"include":["reasoning.encrypted_content"],"client_metadata":{"ide":"cli"},"input":[` +
		`{"id":"t0","role":"developer","type":"additional_tools","tools":[{"type":"namespace","name":"functions","description":"local","tools":[{"type":"custom","name":"apply_patch"},{"type":"function","name":"exec_command"}]},{"type":"namespace","name":"clock","tools":[{"type":"function","name":"now"}]}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"say ok"}]},` +
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}]},` +
		`{"type":"custom_tool_call","name":"apply_patch","input":"*** Begin Patch\n*** End Patch"},` +
		`{"type":"reasoning","id":"rs_1","summary":[],"content":null,"encrypted_content":"gAAAAABfake"},` +
		`{"type":"tool_search_call","call_id":"c","execution":"client","arguments":{"query":"x"}},` +
		`{"type":"tool_search_output","call_id":"c","execution":"client","tools":[{"type":"function","name":"found"}]},` +
		`{"type":"custom_tool_call_output","output":"ok"}` +
		`]}`
	got, err := limitTokenRequest(LeaseRecord{MaxTokens: int64(len(codexBody)) + 200}, []byte(codexBody))
	if err != nil {
		t.Fatalf("limitTokenRequest(codex 0.177.4 payload) error = %v", err)
	}
	var parsed struct {
		MaxOutput int64 `json:"max_output_tokens"`
	}
	if err := json.Unmarshal(got, &parsed); err != nil || parsed.MaxOutput < 1 || parsed.MaxOutput+int64(len(got)) > int64(len(codexBody))+200 {
		t.Fatalf("invalid bounded payload: %s (%v)", got, err)
	}

	rejected := []struct {
		name string
		body string
	}{
		{"hosted web_search inside additional_tools", `{"input":[{"type":"additional_tools","tools":[{"type":"web_search"}]}]}`},
		{"hosted mcp inside namespace", `{"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"ns","tools":[{"type":"mcp"}]}]}]}`},
		{"deeply nested namespace", `{"input":[{"type":"additional_tools","tools":[{"type":"namespace","tools":[{"type":"namespace","tools":[{"type":"namespace","tools":[{"type":"function"}]}]}]}]}]}`},
		{"reasoning with unreadable encrypted_content", `{"input":[{"type":"reasoning","encrypted_content":{"file_id":"x"}}]}`},
		{"hosted tool search", `{"input":"hi","tools":[{"type":"tool_search"}]}`},
		{"hosted tool found by a search", `{"input":[{"type":"tool_search_output","tools":[{"type":"mcp"}]}]}`},
		{"custom_tool_call with non-text", `{"input":[{"type":"custom_tool_call","input":[{"type":"input_image","image_url":"https://x"}]}]}`},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := limitTokenRequest(LeaseRecord{MaxTokens: 50000}, []byte(tc.body)); err == nil {
				t.Fatalf("accepted unsafe payload %q", tc.name)
			}
		})
	}
}
