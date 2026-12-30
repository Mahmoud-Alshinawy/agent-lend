package proxypolicy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func readReq(t *testing.T, raw string) *http.Request {
	t.Helper()
	r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatalf("ReadRequest(%q): %v", raw, err)
	}
	return r
}

func TestMatchAllowlist(t *testing.T) {
	claude, codex := ClaudeUpstream(), CodexUpstream()
	cases := []struct {
		up   Upstream
		line string
		ok   bool
	}{
		{claude, "POST /v1/messages?beta=true", true},
		{claude, "POST /v1/messages/count_tokens?beta=true", true},
		{claude, "GET /v1/models", true},
		{claude, "GET /v1/messages", false},
		{claude, "POST /v1/messages?beta=true&x=1", false},
		{claude, "POST /v1/messages/", false},
		{claude, "POST /v1//messages", false},
		{claude, "POST /v1/./messages", false},
		{claude, "POST /v1/../v1/messages", false},
		{claude, "POST /v1/%6dessages", false},
		{claude, "POST /v1/messages%2F..%2Fx", false},
		{claude, "POST http://evil.example/v1/messages", false},
		{claude, "POST /api/oauth/usage", false},
		{claude, "POST /v1/files", false},
		{codex, "POST /responses", true},
		{codex, "POST /responses/compact", true},
		{codex, "GET /models", true},
		{codex, "POST /backend-api/wham/usage", false},
		{codex, "DELETE /responses", false},
	}
	for _, c := range cases {
		method, target, _ := strings.Cut(c.line, " ")
		r := readReq(t, method+" "+target+" HTTP/1.1\r\nHost: x\r\n\r\n")
		_, err := c.up.Match(r)
		if (err == nil) != c.ok {
			t.Errorf("%s %s: err=%v, want ok=%v", c.up.Agent, c.line, err, c.ok)
		}
	}
}

func TestTargetHostPinned(t *testing.T) {
	up := ClaudeUpstream()
	r := readReq(t, "POST /v1/messages?beta=true HTTP/1.1\r\nHost: evil.example\r\n\r\n")
	rt, err := up.Match(r)
	if err != nil {
		t.Fatal(err)
	}
	u := up.Target(rt, r.URL.RawQuery)
	if u.String() != "https://api.anthropic.com/v1/messages?beta=true" {
		t.Fatalf("target = %s", u)
	}
	cx := CodexUpstream()
	r = readReq(t, "POST /responses HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")
	rt, _ = cx.Match(r)
	if got := cx.Target(rt, "").String(); got != "https://chatgpt.com/backend-api/codex/responses" {
		t.Fatalf("codex target = %s", got)
	}
	oc, err := OpenCodeUpstream("deepseek", nil)
	if err != nil {
		t.Fatal(err)
	}
	r = readReq(t, "POST /chat/completions HTTP/1.1\r\nHost: x\r\n\r\n")
	rt, _ = oc.Match(r)
	if got := oc.Target(rt, "").String(); got != "https://api.deepseek.com/chat/completions" {
		t.Fatalf("deepseek target = %s", got)
	}
	if _, err := OpenCodeUpstream("nope", nil); err == nil {
		t.Fatal("unknown provider accepted")
	}
}

func TestValidateEndpoint(t *testing.T) {
	bad := []string{"http://api.example.com", "https://u:p@api.example.com", "https://api.example.com/v1?k=1", "https://api.example.com/#x", "ftp://x", "https://"}
	for _, b := range bad {
		if ValidateEndpoint(Endpoint{BaseURL: b, Wire: WireOpenAI}) == nil {
			t.Errorf("%q accepted", b)
		}
	}
	if err := ValidateEndpoint(Endpoint{BaseURL: "https://api.example.com/v1", Wire: WireOpenAI}); err != nil {
		t.Fatal(err)
	}
	if ValidateEndpoint(Endpoint{BaseURL: "https://api.example.com/v1", Wire: WireCodex}) == nil {
		t.Error("codex wire accepted for a custom endpoint")
	}
}

func TestOpenCodeGoUpstream(t *testing.T) {
	const base = "https://opencode.ai/inference/go/openai/v1"
	if ep := DefaultOpenCodeEndpoints["opencode-go"]; ep.BaseURL != base || ep.Wire != WireOpenAI {
		t.Fatalf("OpenCode Go default = %+v", ep)
	}
	up, err := OpenCodeUpstream(" OpenCode-Go ", map[string]Endpoint{
		"opencode-go": {BaseURL: "https://other.example/v1", Wire: WireAnthropic},
	})
	if err != nil {
		t.Fatal(err)
	}
	if up.Agent != "opencode-go" || up.Provider != "opencode-go" || up.Wire != WireOpenAI {
		t.Fatalf("OpenCode Go upstream = %+v", up)
	}
	for _, line := range []string{
		"POST /chat/completions?x=1", "GET /chat/completions",
		"GET /usage", "POST /embeddings", "POST /v1/messages",
	} {
		r := readReq(t, line+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if _, err := up.Match(r); err == nil {
			t.Errorf("OpenCode Go accepted %s", line)
		}
	}
	for _, line := range []string{"POST /chat/completions", "POST /responses", "GET /models"} {
		r := readReq(t, line+" HTTP/1.1\r\nHost: x\r\n\r\n")
		if _, err := up.Match(r); err != nil {
			t.Errorf("OpenCode Go rejected %s: %v", line, err)
		}
	}
	r := readReq(t, "POST /chat/completions HTTP/1.1\r\nHost: x\r\n\r\n")
	route, err := up.Match(r)
	if err != nil || !route.Model {
		t.Fatalf("OpenCode Go Chat Completions route = %+v, err = %v", route, err)
	}
	if got := up.Target(route, r.URL.RawQuery).String(); got != base+"/chat/completions" {
		t.Errorf("OpenCode Go target = %s", got)
	}
	if DefaultUSDModel(OpenCodeGoProvider) != "" || HasUSDModel(OpenCodeGoProvider, OpenCodeGoModel) {
		t.Fatal("OpenCode Go is eligible for USD billing")
	}
}

func TestOpenCodeGoRequestHeaders(t *testing.T) {
	goUpstream, err := OpenCodeUpstream(OpenCodeGoProvider, nil)
	if err != nil {
		t.Fatal(err)
	}
	openAI, err := OpenCodeUpstream("openai", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		up     Upstream
		native string
		custom string
		want   string
	}{
		{name: "native", up: goUpstream, native: "native-session", custom: "custom-session", want: "native-session"},
		{name: "custom", up: goUpstream, custom: "custom-session", want: "custom-session"},
		{name: "absent", up: goUpstream},
		{name: "other provider", up: openAI, custom: "custom-session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			h.Set("User-Agent", "opencode/1.0")
			h.Set("Authorization", "Bearer borrower")
			if tc.native != "" {
				h.Set("X-OpenCode-Session", tc.native)
			}
			if tc.custom != "" {
				h.Set("X-Session-Id", tc.custom)
			}
			out := RequestHeaders(h)
			tc.up.RewriteHeaders(out, Identity{})
			if got := out.Get("X-OpenCode-Session"); got != tc.want {
				t.Errorf("X-OpenCode-Session = %q, want %q", got, tc.want)
			}
			if out.Get("User-Agent") != "opencode/1.0" || out.Get("Authorization") != "" {
				t.Errorf("unexpected proxied headers %v", HeaderNames(out))
			}
		})
	}
}

func TestRequestHeadersStripBorrowerAuth(t *testing.T) {
	in := http.Header{}
	for k, v := range map[string]string{
		"Authorization":       "Bearer borrower",
		"X-Api-Key":           "borrower-key",
		"Cookie":              "a=b",
		"Proxy-Authorization": "Basic x",
		"Host":                "evil",
		"Connection":          "keep-alive, X-Hop",
		"X-Hop":               "1",
		"Chatgpt-Account-Id":  "borrower-account",
		"X-Some-Token":        "t",
		"Anthropic-Version":   "2023-06-01",
		"Anthropic-Beta":      "foo",
		"Content-Type":        "application/json",
		"Accept":              "text/event-stream",
	} {
		in.Set(k, v)
	}
	out := RequestHeaders(in)
	for _, k := range []string{"Authorization", "X-Api-Key", "Cookie", "Proxy-Authorization", "Host", "Connection", "X-Hop", "Chatgpt-Account-Id", "X-Some-Token"} {
		if out.Get(k) != "" {
			t.Errorf("%s kept", k)
		}
	}
	for _, k := range []string{"Anthropic-Version", "Anthropic-Beta", "Content-Type", "Accept"} {
		if out.Get(k) == "" {
			t.Errorf("%s dropped", k)
		}
	}
}

func TestResponseHeadersDropOrgIDs(t *testing.T) {
	in := http.Header{}
	for _, k := range []string{"Set-Cookie", "Anthropic-Organization-Id", "Openai-Organization", "Openai-Project", "Content-Length", "Content-Encoding"} {
		in.Set(k, "x")
	}
	in.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.2")
	out := ResponseHeaders(in)
	for _, k := range []string{"Set-Cookie", "Anthropic-Organization-Id", "Openai-Organization", "Openai-Project", "Content-Length", "Content-Encoding"} {
		if out.Get(k) != "" {
			t.Errorf("%s kept", k)
		}
	}
	if out.Get("Anthropic-Ratelimit-Unified-5h-Utilization") == "" {
		t.Error("rate-limit header dropped")
	}
}

// TestIdentityRewriteLeak checks that no borrower identifier from a real
// Claude Code or Codex request survives the rewrite.
func TestIdentityRewriteLeak(t *testing.T) {
	const (
		borrowerDevice  = "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"
		borrowerAccount = "11111111-2222-3333-4444-555555555555"
		borrowerInstall = "99999999-8888-7777-6666-555555555555"
		session         = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		borrowerPath    = "/home/borrower/secret-project"
	)
	id := Identity{ClaudeDeviceID: "lender-device", ClaudeAccountUUID: "lender-account", CodexInstallationID: "lender-install"}

	uid, _ := json.Marshal(map[string]string{"device_id": borrowerDevice, "account_uuid": borrowerAccount, "session_id": session})
	claudeBody, _ := json.Marshal(map[string]any{
		"model":    "claude-sonnet-4-5",
		"metadata": map[string]any{"user_id": string(uid), "extra": borrowerPath},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	out, err := RewriteBody(WireAnthropic, claudeBody, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{borrowerDevice, borrowerAccount, borrowerPath} {
		if bytes.Contains(out, []byte(leak)) {
			t.Errorf("claude body leaks %q: %s", leak, out)
		}
	}
	for _, want := range []string{"lender-device", "lender-account", session, `"content":"hi"`} {
		if !bytes.Contains(out, []byte(want)) && !bytes.Contains(out, []byte(strings.ReplaceAll(want, `"`, `\"`))) {
			t.Errorf("claude body lost %q: %s", want, out)
		}
	}

	turn, _ := json.Marshal(map[string]any{"installation_id": borrowerInstall, "workspaces": map[string]any{borrowerPath: map[string]any{}}, "turn_id": "t1"})
	codexBody, _ := json.Marshal(map[string]any{
		"model": "gpt-5",
		"client_metadata": map[string]any{
			"x-codex-installation-id": borrowerInstall,
			"x-codex-turn-metadata":   string(turn),
			"session_id":              session,
			"hostname":                "borrower-laptop",
		},
	})
	out, err = RewriteBody(WireCodex, codexBody, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{borrowerInstall, borrowerPath, "borrower-laptop"} {
		if bytes.Contains(out, []byte(leak)) {
			t.Errorf("codex body leaks %q: %s", leak, out)
		}
	}
	if !bytes.Contains(out, []byte(session)) || !bytes.Contains(out, []byte("lender-install")) {
		t.Errorf("codex body lost session or lender id: %s", out)
	}

	h := http.Header{}
	h.Set("X-Codex-Turn-Metadata", string(turn))
	RewriteHeaders(WireCodex, h, id)
	if v := h.Get("X-Codex-Turn-Metadata"); strings.Contains(v, borrowerInstall) || strings.Contains(v, borrowerPath) || !strings.Contains(v, "lender-install") {
		t.Errorf("turn metadata header = %q", v)
	}
	h.Set("X-Codex-Turn-Metadata", "not json "+borrowerPath)
	RewriteHeaders(WireCodex, h, id)
	if h.Get("X-Codex-Turn-Metadata") != "" {
		t.Error("unparseable turn metadata kept")
	}

	oai, _ := json.Marshal(map[string]any{"model": "m", "user": "borrower@example.com", "safety_identifier": "x", "metadata": map[string]any{"a": "b"}})
	out, _ = RewriteBody(WireOpenAI, oai, id)
	if bytes.Contains(out, []byte("borrower@example.com")) || bytes.Contains(out, []byte("safety_identifier")) {
		t.Errorf("openai body = %s", out)
	}

	plain := []byte(`{"model":"m", "messages":[]}`)
	if out, _ := RewriteBody(WireAnthropic, plain, id); string(out) != `{"messages":[],"model":"m"}` {
		t.Errorf("body without identifiers not re-encoded: %s", out)
	}
	if _, err := RewriteBody(WireAnthropic, []byte("{nope"), id); err == nil {
		t.Error("bad JSON accepted")
	}
}

func TestUsageParsing(t *testing.T) {
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.42")
	h.Set("Anthropic-Ratelimit-Unified-5h-Reset", "1765540800")
	h.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.1")
	w := ParseClaudeHeaders(h)
	if w.FiveHour == nil || w.FiveHour.UsedPct < 41.9 || w.FiveHour.UsedPct > 42.1 || w.FiveHour.ResetsAt.Unix() != 1765540800 {
		t.Fatalf("claude 5h = %+v", w.FiveHour)
	}
	if w.SevenDay == nil || w.SevenDay.UsedPct < 9.9 {
		t.Fatalf("claude 7d = %+v", w.SevenDay)
	}

	now := time.Unix(1765500000, 0)
	h = http.Header{}
	h.Set("X-Codex-Primary-Used-Percent", "96")
	h.Set("X-Codex-Primary-Window-Minutes", "10080")
	h.Set("X-Codex-Primary-Reset-After-Seconds", "3600")
	h.Set("X-Codex-Secondary-Used-Percent", "12")
	h.Set("X-Codex-Secondary-Window-Minutes", "300")
	w = ParseCodexHeaders(h, now)
	if w.SevenDay == nil || w.SevenDay.UsedPct != 96 || w.FiveHour == nil || w.FiveHour.UsedPct != 12 {
		t.Fatalf("codex windows = %+v %+v", w.FiveHour, w.SevenDay)
	}

	s := NewUsageScanner("text/event-stream")
	stream := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":5,\"output_tokens\":1}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n"
	for i := 0; i < len(stream); i += 7 {
		n, err := s.Write([]byte(stream[i:min(i+7, len(stream))]))
		if err != nil || n != min(7, len(stream)-i) {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	s.Close()
	if s.InputTokens < 10 || s.OutputTokens != 7 {
		t.Fatalf("anthropic usage = %d/%d", s.InputTokens, s.OutputTokens)
	}

	s = NewUsageScanner("text/event-stream")
	_, _ = s.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":20}}}\n\n"))
	s.Close()
	if s.InputTokens != 100 || s.OutputTokens != 20 {
		t.Fatalf("responses usage = %d/%d", s.InputTokens, s.OutputTokens)
	}

	// Codex's backend may stream without declaring text/event-stream.
	for _, ct := range []string{"", "application/octet-stream", "application/json"} {
		s = NewUsageScanner(ct)
		_, _ = s.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\"}\n\nevent: response.completed\n"))
		_, _ = s.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":5000,\"output_tokens\":6}}}\n\n"))
		s.Close()
		if s.InputTokens != 5000 || s.OutputTokens != 6 {
			t.Fatalf("undeclared SSE (%q) usage = %d/%d", ct, s.InputTokens, s.OutputTokens)
		}
	}

	s = NewUsageScanner("application/json")
	_, _ = s.Write([]byte(`{"usage":{"prompt_tokens":3,"completion_tokens":4}}`))
	s.Close()
	if s.InputTokens != 3 || s.OutputTokens != 4 {
		t.Fatalf("chat usage = %d/%d", s.InputTokens, s.OutputTokens)
	}
}

func TestScrubberAcrossChunks(t *testing.T) {
	secret := "sk-ant-oat01-SECRETSECRET"
	var out bytes.Buffer
	s := NewScrubber(&out, secret, "short")
	msg := "before " + secret + " middle " + secret + " after"
	for i := 0; i < len(msg); i += 3 {
		_, _ = s.Write([]byte(msg[i:min(i+3, len(msg))]))
		s.Flush()
	}
	_ = s.Close()
	if strings.Contains(out.String(), "SECRET") {
		t.Fatalf("secret leaked: %q", out.String())
	}
	if out.String() != "before "+Redacted+" middle "+Redacted+" after" {
		t.Fatalf("scrubbed = %q", out.String())
	}
	if got := ScrubString("x "+secret, secret); got != "x "+Redacted {
		t.Fatalf("ScrubString = %q", got)
	}
}

func TestRefusalMessage(t *testing.T) {
	now := time.Date(2026, 12, 12, 13, 18, 0, 0, time.Local)
	at := now.Add(72 * time.Minute)
	got := RefusalMessage(RefusalReserve, at, now)
	want := "agent-lend: lender's 5h window is at its reserve; resumes at 14:30 (in 1h 12m)"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	var body map[string]any
	if err := json.Unmarshal(ErrorBody(WireAnthropic, 429, got), &body); err != nil || body["type"] != "error" {
		t.Fatalf("anthropic error body = %v %v", body, err)
	}
	if err := json.Unmarshal(ErrorBody(WireOpenAI, 429, got), &body); err != nil || body["error"] == nil {
		t.Fatalf("openai error body = %v %v", body, err)
	}
}

// TestPrepareBodyStrict covers parser-difference bypasses of the model
// allowlist: the model checked must be the model forwarded.
func TestPrepareBodyStrict(t *testing.T) {
	id := Identity{ClaudeDeviceID: "d", CodexInstallationID: "i"}
	bad := []string{
		`{"model":"claude-opus-x","Model":"claude-haiku-allowed"}`,
		`{"MODEL":"a","model":"b"}`,
		`{"mod\u0065L":"a","model":"b"}`,
		`{"model":"allowed","model":"other"}`,
		`{"model":"a","metadata":{},"metadata":{}}`,
		`["model","x"]`,
		`"model"`,
		`null`,
		`{"model":"a"} {"model":"b"}`,
		`{"model":"a"`,
		`{"model":7}`,
		`{"messages":[]}`,
		`{"model":"   "}`,
	}
	for _, b := range bad {
		if m, out, err := PrepareBody(WireAnthropic, []byte(b), id, true); err == nil {
			t.Errorf("%s accepted: model=%q out=%s", b, m, out)
		}
	}
	// Escaped model names are normalised, so upstream sees what was checked.
	m, out, err := PrepareBody(WireAnthropic, []byte(`{"model":"claude-\u0068aiku","messages":[]}`), id, true)
	if err != nil || m != "claude-haiku" || string(out) != `{"messages":[],"model":"claude-haiku"}` {
		t.Errorf("escaped model: %q %s %v", m, out, err)
	}
	// With and without an identity rewrite, the forwarded body is the
	// re-encoded one and carries exactly the checked model.
	for _, in := range []string{
		`{"model":"claude-haiku","metadata":{"user_id":"x"},"stream":true}`,
		`{"stream":true,  "model":"claude-haiku"}`,
	} {
		m, out, err := PrepareBody(WireAnthropic, []byte(in), id, true)
		if err != nil || m != "claude-haiku" {
			t.Fatalf("%s: %q %v", in, m, err)
		}
		got, err := ParseBody(out)
		if err != nil {
			t.Fatal(err)
		}
		var fwd string
		_ = json.Unmarshal(got["model"], &fwd)
		if fwd != m || bytes.Equal(out, []byte(in)) {
			t.Errorf("%s forwarded as %s", in, out)
		}
	}
}
