package lender

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const (
	lenderToken    = "sk-ant-oat01-LENDER-SECRET-TOKEN-0123456789"
	lenderToken2   = "sk-ant-oat01-LENDER-REFRESHED-TOKEN-987654"
	borrowerToken  = "al-BORROWER-PROXY-SECRET-abcdef"
	borrowerDevice = "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"
)

type upstreamCall struct {
	req  *http.Request
	body []byte
}

// fakeUpstream stands in for api.anthropic.com and friends.
type fakeUpstream struct {
	mu     sync.Mutex
	calls  []upstreamCall
	handle func(r *http.Request, body []byte) *http.Response
}

func (f *fakeUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, upstreamCall{r, body})
	h := f.handle
	f.mu.Unlock()
	resp := h(r, body)
	resp.Request = r
	return resp, nil
}

func (f *fakeUpstream) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeUpstream) last() upstreamCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func respond(status int, hdr map[string]string, body io.Reader) *http.Response {
	h := http.Header{}
	for k, v := range hdr {
		h.Set(k, v)
	}
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/json")
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(body), ProtoMajor: 1, ProtoMinor: 1}
}

type proxyHarness struct {
	*serverHarness
	up        *fakeUpstream
	token     atomic.Value
	refreshes atomic.Int32
}

func newProxyHarness(t *testing.T, cfg func(*config.LenderConfig)) *proxyHarness {
	t.Helper()
	h := newServerHarness(t, harnessOpts{cfg: cfg, lease: protocol.LeaseRequest{Agent: "claude", Mode: protocol.ModeProxy, MaxHours: 2}})
	ph := &proxyHarness{serverHarness: h, up: &fakeUpstream{handle: func(*http.Request, []byte) *http.Response {
		return respond(200, nil, strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}}}
	ph.token.Store(lenderToken)
	p := h.d.proxy
	p.client.Transport = ph.up
	p.slotWait = 300 * time.Millisecond
	p.creds.now = time.Now
	p.creds.readFile = func(path string) ([]byte, error) {
		if filepath.Base(path) == ".credentials.json" {
			exp := time.Now().Add(time.Hour).UnixMilli()
			return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, ph.token.Load().(string), exp)), nil
		}
		return nil, os.ErrNotExist
	}
	p.creds.run = func(context.Context, refreshCmd) ([]byte, error) {
		ph.refreshes.Add(1)
		ph.token.Store(lenderToken2)
		return nil, nil
	}
	return ph
}

func (h *proxyHarness) open(leaseID string) net.Conn {
	h.t.Helper()
	s, err := protocol.OpenTypedStream(h.conn.mux, protocol.StreamHeader{Type: protocol.StreamAPI, SessionID: leaseID})
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

// do sends one raw HTTP request on a new StreamAPI stream.
func (h *proxyHarness) do(method, target string, hdr map[string]string, body string) (*http.Response, string) {
	h.t.Helper()
	s := h.open(h.leaseID)
	defer s.Close()
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: %d\r\n", method, target, len(body))
	for k, v := range hdr {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n" + body)
	if _, err := io.WriteString(s, b.String()); err != nil {
		h.t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(s), nil)
	if err != nil {
		h.t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	return resp, string(out)
}

func borrowerBody(model string) string {
	uid, _ := json.Marshal(map[string]string{"device_id": borrowerDevice, "account_uuid": "borrower-account-uuid", "session_id": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"})
	b, _ := json.Marshal(map[string]any{"model": model, "max_tokens": 5, "metadata": map[string]any{"user_id": string(uid)}, "messages": []any{map[string]any{"role": "user", "content": "say PONG"}}})
	return string(b)
}

var borrowerHeaders = map[string]string{
	"Authorization":     "Bearer " + borrowerToken,
	"X-Api-Key":         borrowerToken,
	"Cookie":            "session=borrower-cookie",
	"Anthropic-Version": "2023-06-01",
	"Anthropic-Beta":    "claude-code-20250219",
	"Content-Type":      "application/json",
}

func TestProxyForwarderLeak(t *testing.T) {
	h := newProxyHarness(t, nil)
	h.up.handle = func(r *http.Request, body []byte) *http.Response {
		// A misbehaving upstream echoes the credential back.
		return respond(200, map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Utilization": "0.10",
			"Set-Cookie":                "upstream=1",
			"X-Echo":                    "Bearer " + lenderToken,
			"Anthropic-Organization-Id": "org-lender",
		}, strings.NewReader(`{"echo":"`+lenderToken+`","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	resp, body := h.do("POST", "/v1/messages?beta=true", borrowerHeaders, borrowerBody("claude-haiku-4-5"))
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	call := h.up.last()
	if call.req.URL.String() != "https://api.anthropic.com/v1/messages?beta=true" {
		t.Errorf("upstream URL = %s", call.req.URL)
	}
	if got := call.req.Header.Get("Authorization"); got != "Bearer "+lenderToken {
		t.Errorf("upstream Authorization = %q", got)
	}
	if !strings.Contains(call.req.Header.Get("Anthropic-Beta"), "oauth-2025-04-20") {
		t.Errorf("anthropic-beta = %q", call.req.Header.Get("Anthropic-Beta"))
	}
	var sent bytes.Buffer
	_ = call.req.Header.Write(&sent)
	sent.Write(call.body)
	for _, leak := range []string{borrowerToken, borrowerDevice, "borrower-account-uuid", "borrower-cookie"} {
		if strings.Contains(sent.String(), leak) {
			t.Errorf("upstream saw borrower value %q", leak)
		}
	}
	var got bytes.Buffer
	_ = resp.Header.Write(&got)
	got.WriteString(body)
	for _, leak := range []string{lenderToken, "upstream=1", "org-lender"} {
		if strings.Contains(got.String(), leak) {
			t.Errorf("borrower saw %q:\n%s", leak, got.String())
		}
	}
	if !strings.Contains(body, proxypolicy.Redacted) {
		t.Errorf("echoed token not redacted: %s", body)
	}

	// 401: one refresh, one retry with the new token; the error body is
	// scrubbed of both tokens.
	h.up.handle = func(r *http.Request, body []byte) *http.Response {
		if r.Header.Get("Authorization") == "Bearer "+lenderToken {
			return respond(401, nil, strings.NewReader(`{"error":"bad token `+lenderToken+`"}`))
		}
		return respond(401, nil, strings.NewReader(`{"error":"still bad `+r.Header.Get("Authorization")+`"}`))
	}
	before := h.up.n()
	resp, body = h.do("POST", "/v1/messages", borrowerHeaders, borrowerBody("claude-haiku-4-5"))
	if resp.StatusCode != 401 || h.refreshes.Load() != 1 || h.up.n()-before != 2 {
		t.Errorf("401 path: status %d refreshes %d calls %d", resp.StatusCode, h.refreshes.Load(), h.up.n()-before)
	}
	if strings.Contains(body, lenderToken) || strings.Contains(body, lenderToken2) {
		t.Errorf("error body leaks a token: %s", body)
	}
	// Refresh is rate limited: another 401 right away doesn't refresh again.
	h.do("POST", "/v1/messages", borrowerHeaders, borrowerBody("claude-haiku-4-5"))
	if h.refreshes.Load() != 1 {
		t.Errorf("refreshes = %d, want 1 (one per minute)", h.refreshes.Load())
	}

	logs := h.logs.String()
	for _, leak := range []string{lenderToken, lenderToken2, borrowerToken, "say PONG", borrowerDevice, "Anthropic-Beta"} {
		if strings.Contains(logs, leak) {
			t.Errorf("log contains %q", leak)
		}
	}
	if !strings.Contains(logs, `POST /v1/messages -> 200`) || !strings.Contains(logs, `model="claude-haiku-4-5"`) {
		t.Errorf("missing request log line:\n%s", logs)
	}
}

func TestProxyAllowlistAndModels(t *testing.T) {
	h := newProxyHarness(t, func(c *config.LenderConfig) { c.AllowedModels = []string{"claude-haiku-4-5"} })
	for _, target := range []string{"/v1/files", "/api/oauth/usage", "http://evil.example/v1/messages", "/v1/%6dessages", "/v1/../v1/messages"} {
		resp, _ := h.do("POST", target, borrowerHeaders, borrowerBody("claude-haiku-4-5"))
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status %d", target, resp.StatusCode)
		}
	}
	for _, body := range []string{
		borrowerBody("claude-opus-4-5"),
		`{"model":"claude-opus-4-5","Model":"claude-haiku-4-5"}`,
		`{"model":"claude-haiku-4-5","model":"claude-opus-4-5"}`,
		`["claude-haiku-4-5"]`,
		`not json`,
	} {
		resp, out := h.do("POST", "/v1/messages", borrowerHeaders, body)
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status %d %s", body, resp.StatusCode, out)
		}
	}
	if h.up.n() != 0 {
		t.Fatalf("refused requests reached upstream: %d", h.up.n())
	}
	resp, _ := h.do("POST", "/v1/messages", borrowerHeaders, `{"stream":false,  "model":"claude-haiku-4-5"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("allowed model refused: %d", resp.StatusCode)
	}
	var fwd map[string]any
	if err := json.Unmarshal(h.up.last().body, &fwd); err != nil || fwd["model"] != "claude-haiku-4-5" {
		t.Errorf("upstream body = %s", h.up.last().body)
	}
	// Bodies over 32 MiB are refused before anything is forwarded.
	s := h.open(h.leaseID)
	fmt.Fprintf(s, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", proxypolicy.MaxRequestBody+10)
	go func() { _, _ = io.Copy(s, io.LimitReader(zeroReader{}, proxypolicy.MaxRequestBody+10)) }()
	r, err := http.ReadResponse(bufio.NewReader(s), nil)
	if err != nil || r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %v %v", r, err)
	}
	s.Close()
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestProxyReserve429ThenResume(t *testing.T) {
	h := newProxyHarness(t, nil)
	resets := h.clock.Now().Add(72 * time.Minute)
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Utilization": "0.95",
			"Anthropic-Ratelimit-Unified-5h-Reset":       fmt.Sprint(resets.Unix()),
		}, strings.NewReader(`{"usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	if resp, body := h.do("POST", "/v1/messages", borrowerHeaders, borrowerBody("claude-haiku-4-5")); resp.StatusCode != 200 {
		t.Fatalf("first request: %d %s", resp.StatusCode, body)
	}
	eventually(t, "lease paused", func() bool {
		rec, _ := h.d.quota.GetLease(h.leaseID)
		return rec.State == protocol.LeasePaused
	})
	resp, body := h.do("POST", "/v1/messages", borrowerHeaders, borrowerBody("claude-haiku-4-5"))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("paused request: %d", resp.StatusCode)
	}
	want := "agent-lend: lender's 5h window is at its reserve; resumes at " + resets.Local().Format("15:04")
	if !strings.Contains(body, want) || resp.Header.Get(protocol.HeaderResetsAt) != fmt.Sprint(resets.Unix()) || resp.Header.Get("X-Should-Retry") != "false" {
		t.Errorf("429 = %v %s", resp.Header, body)
	}
	var e struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &e) != nil || e.Type != "error" || e.Error.Type != "rate_limit_error" {
		t.Errorf("not an Anthropic error body: %s", body)
	}
	// The lease is still open, and resumes after the reset.
	if rec, _ := h.d.quota.GetLease(h.leaseID); rec.IsTerminal() {
		t.Fatal("lease ended on pause")
	}
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, nil, strings.NewReader(`{}`))
	}
	h.clock.Advance(2 * time.Hour)
	h.d.quota.CheckTimers()
	if resp, _ := h.do("POST", "/v1/messages", borrowerHeaders, borrowerBody("claude-haiku-4-5")); resp.StatusCode != 200 {
		t.Fatalf("after reset: %d", resp.StatusCode)
	}
}

// slowUpstream holds every response until released.
func slowUpstream(h *proxyHarness) (started chan struct{}, release func()) {
	started = make(chan struct{}, 64)
	gate := make(chan struct{})
	var once sync.Once
	h.up.handle = func(*http.Request, []byte) *http.Response {
		pr, pw := io.Pipe()
		started <- struct{}{}
		go func() {
			_, _ = io.WriteString(pw, "event: message_start\ndata: {\"type\":\"message_start\"}\n\n")
			<-gate
			_, _ = io.WriteString(pw, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			_ = pw.Close()
		}()
		return respond(200, map[string]string{"Content-Type": "text/event-stream", "Anthropic-Ratelimit-Unified-5h-Utilization": "0.10"}, pr)
	}
	return started, func() { once.Do(func() { close(gate) }) }
}

func TestProxyConcurrencyCap(t *testing.T) {
	h := newProxyHarness(t, nil)
	started, release := slowUpstream(h)
	defer release()
	var wg sync.WaitGroup
	statuses := make(chan int, 8)
	for i := 0; i < proxypolicy.MaxInFlight+1; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := h.do("POST", "/v1/messages", borrowerHeaders, borrowerBody("claude-haiku-4-5"))
			statuses <- resp.StatusCode
		}()
	}
	for i := 0; i < proxypolicy.MaxInFlight; i++ {
		<-started
	}
	// The fifth waits for a slot and gets 429 after slotWait.
	select {
	case code := <-statuses:
		if code != http.StatusTooManyRequests {
			t.Errorf("queued request: %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued request never refused")
	}
	if h.up.n() != proxypolicy.MaxInFlight {
		t.Errorf("upstream calls = %d", h.up.n())
	}
	release()
	wg.Wait()
	close(statuses)
	for code := range statuses {
		if code != 200 {
			t.Errorf("in-flight request: %d", code)
		}
	}
}

func TestProxyAdmissionCapBoundsBodies(t *testing.T) {
	h := newProxyHarness(t, nil)
	var max atomic.Int32
	h.d.proxy.mu.Lock()
	h.d.proxy.admitHook = func(_ string, n int) {
		for {
			m := max.Load()
			if int32(n) <= m || max.CompareAndSwap(m, int32(n)) {
				return
			}
		}
	}
	h.d.proxy.mu.Unlock()
	const n = 20
	var streams []net.Conn
	refused := make(chan int, n)
	for i := 0; i < n; i++ {
		s := h.open(h.leaseID)
		streams = append(streams, s)
		// Announce a 30 MiB body and send none of it: admitted handlers sit
		// in ReadAll, holding their admission.
		fmt.Fprintf(s, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", 30<<20)
		go func(s net.Conn) {
			_ = s.SetReadDeadline(time.Now().Add(3 * time.Second))
			r, err := http.ReadResponse(bufio.NewReader(s), nil)
			if err == nil {
				refused <- r.StatusCode
			}
		}(s)
	}
	got := 0
	for got < n-proxypolicy.MaxQueued {
		select {
		case code := <-refused:
			if code != http.StatusTooManyRequests {
				t.Errorf("refusal status %d", code)
			}
			got++
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d of %d over-cap streams refused", got, n-proxypolicy.MaxQueued)
		}
	}
	if m := max.Load(); m > proxypolicy.MaxQueued || m == 0 {
		t.Errorf("max admitted = %d, cap %d", m, proxypolicy.MaxQueued)
	}
	for _, s := range streams {
		s.Close()
	}
}

func TestProxyRevokeCutsStreamsPauseDoesNot(t *testing.T) {
	h := newProxyHarness(t, nil)
	started, release := slowUpstream(h)
	defer release()

	stream := func() (*bufio.Reader, net.Conn) {
		s := h.open(h.leaseID)
		body := borrowerBody("claude-haiku-4-5")
		fmt.Fprintf(s, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		br := bufio.NewReader(s)
		resp, err := http.ReadResponse(br, nil)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("stream: %v %v", resp, err)
		}
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		if !strings.HasPrefix(line, "event: message_start") {
			t.Fatalf("first event = %q", line)
		}
		return bufio.NewReader(resp.Body), s
	}

	// A pause lets an in-flight stream finish.
	_, s1 := stream()
	<-started
	h.d.quota.mu.Lock()
	h.d.quota.leases[h.leaseID].State = protocol.LeasePaused
	h.d.quota.mu.Unlock()
	release()
	rest, err := io.ReadAll(s1)
	if err != nil || !strings.Contains(string(rest), "message_stop") {
		t.Errorf("paused stream cut: %q %v", rest, err)
	}
	s1.Close()
	h.d.quota.mu.Lock()
	h.d.quota.leases[h.leaseID].State = protocol.LeaseActive
	h.d.quota.mu.Unlock()

	// A revoke cuts a stream mid-response.
	started, release = slowUpstream(h)
	defer release()
	_, s2 := stream()
	<-started
	if _, err := h.d.RevokeLease(h.leaseID, "test"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(s2)
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("revoked stream still open")
	}
	s2.Close()
	if resp, _ := h.do("POST", "/v1/messages", borrowerHeaders, borrowerBody("claude-haiku-4-5")); resp.StatusCode != http.StatusForbidden {
		t.Errorf("request after revoke: %d", resp.StatusCode)
	}
}

func TestProxyRevokeAnswersQueuedRequest(t *testing.T) {
	h := newProxyHarness(t, nil)
	started, release := slowUpstream(h)
	defer release()
	h.d.proxy.slotWait = 10 * time.Second
	send := func() net.Conn {
		s := h.open(h.leaseID)
		body := borrowerBody("claude-haiku-4-5")
		fmt.Fprintf(s, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		_ = s.SetReadDeadline(time.Now().Add(3 * time.Second))
		return s
	}
	for i := 0; i < proxypolicy.MaxInFlight; i++ {
		defer send().Close()
		<-started
	}
	queued := send()
	defer queued.Close()
	eventually(t, "a queued request", func() bool {
		h.d.proxy.mu.Lock()
		defer h.d.proxy.mu.Unlock()
		return len(h.d.proxy.leases[h.leaseID].active) == proxypolicy.MaxInFlight+1
	})
	if _, err := h.d.RevokeLease(h.leaseID, "test"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(queued), nil)
	if err != nil {
		t.Fatalf("queued request was cut: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get(protocol.HeaderRefusal) != proxypolicy.RefusalEnded {
		t.Errorf("queued request: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestCredStoreRefreshWindowAndRateLimit(t *testing.T) {
	now := time.Now()
	exp := now.Add(6 * time.Minute)
	var runs atomic.Int32
	c := newCredStore(t.TempDir(), "claude", "codex", "opencode", "seed", nil)
	c.now = func() time.Time { return now }
	c.readFile = func(string) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-12345678","expiresAt":%d}}`, exp.UnixMilli())), nil
	}
	c.run = func(_ context.Context, rc refreshCmd) ([]byte, error) {
		runs.Add(1)
		if rc.name != "claude" || strings.Join(rc.args, " ") != "auth status --json" || len(rc.stdin) != 0 {
			t.Errorf("refresh command = %+v", rc)
		}
		time.Sleep(20 * time.Millisecond)
		return nil, nil
	}
	up := proxypolicy.ClaudeUpstream()
	// 6 minutes left: no refresh (Claude itself refreshes at 5).
	if _, err := c.get(context.Background(), up); err != nil || runs.Load() != 0 {
		t.Fatalf("6m left: err %v runs %d", err, runs.Load())
	}
	// 3 minutes left: concurrent callers share one refresh.
	exp = now.Add(3 * time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = c.get(context.Background(), up) }()
	}
	wg.Wait()
	if runs.Load() != 1 {
		t.Fatalf("runs = %d, want 1", runs.Load())
	}
	// Still expiring (the refresh didn't help): no second attempt within a minute.
	_, _ = c.get(context.Background(), up)
	if runs.Load() != 1 {
		t.Fatalf("runs = %d within a minute", runs.Load())
	}
	now = now.Add(61 * time.Second)
	_, _ = c.get(context.Background(), up)
	if runs.Load() != 2 {
		t.Fatalf("runs = %d after a minute", runs.Load())
	}
}

func TestCatalogAdvertisesProxyModes(t *testing.T) {
	cfg := config.DefaultLenderConfig()
	cfg.AllowedOpenCodeProviders = []string{"deepseek", "groq"}
	a := protocol.LendableAgent{Name: "opencode", Available: true, Providers: []string{"deepseek", "groq"}}
	setLendModes(&a, cfg)
	if strings.Join(a.Modes, ",") != "proxy" || strings.Join(a.ProxyProviders, ",") != "deepseek" || a.ProxyVersion != protocol.ProxyProtocolVersion {
		t.Errorf("opencode = %+v", a)
	}
	for _, name := range []string{"claude", "codex"} {
		a := protocol.LendableAgent{Name: name, Available: true}
		setLendModes(&a, cfg)
		if strings.Join(a.Modes, ",") != "proxy" {
			t.Errorf("%s modes = %v", name, a.Modes)
		}
	}
	a = protocol.LendableAgent{Name: "claude"}
	setLendModes(&a, cfg)
	if len(a.Modes) != 0 {
		t.Errorf("unavailable agent advertises %v", a.Modes)
	}
}
