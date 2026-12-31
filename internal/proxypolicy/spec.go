// Package proxypolicy holds the proxy-mode policy shared by lender and borrower:
// which upstream each agent may reach, which methods and paths are allowed,
// which headers cross the boundary, how borrower identity is rewritten, how
// usage is read from responses, and how refusals look in each agent's own
// error format.
package proxypolicy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// Wire is the API dialect of an upstream.
type Wire string

const (
	// WireAnthropic is the Anthropic Messages API.
	WireAnthropic Wire = "anthropic"
	// WireOpenAI is the OpenAI Responses / Chat Completions API.
	WireOpenAI Wire = "openai"
	// WireCodex is the ChatGPT Codex backend (Responses dialect).
	WireCodex Wire = "codex"
)

// Limits shared by both sides.
const (
	// MaxRequestBody caps one proxied request body.
	MaxRequestBody = 32 << 20
	// MaxInFlight caps concurrent upstream requests per lease.
	MaxInFlight = 4
	// MaxQueued caps a lease's requests being read, queued or in flight,
	// so a borrower can hold at most MaxQueued bodies in lender memory.
	MaxQueued = 8
)

// Route is one allowed method and exact path, relative to the upstream base.
type Route struct {
	Method string
	Path   string
	// Model marks endpoints whose JSON body must name an allowed model.
	Model bool
	// Query lists the query keys passed through; any other key is refused.
	Query []string
	// Base optionally overrides Upstream.Base for fixed multi-dialect upstreams
	// such as OpenCode Go (openai, anthropic, google).
	Base *url.URL
}

// Upstream is a fixed destination: the borrower never chooses the host.
type Upstream struct {
	Agent    string
	Provider string
	Wire     Wire
	Base     *url.URL
	Routes   []Route
}

// Endpoint configures one OpenCode provider.
type Endpoint struct {
	BaseURL string `json:"base_url"`
	Wire    Wire   `json:"wire"`
}

const (
	// OpenCodeConsoleProvider identifies the pay-as-you-go Console API.
	OpenCodeConsoleProvider = "opencode"
	opencodeConsoleBaseURL  = "https://opencode.ai/inference/openai/v1"
	// OpenCodeGoProvider identifies the Go subscription endpoint.
	OpenCodeGoProvider = "opencode-go"
	// OpenCodeGoModel is the Go plan's default Chat Completions model name.
	OpenCodeGoModel            = "kimi-k3"
	opencodeGoBaseURL          = "https://opencode.ai/inference/go/openai/v1"
	opencodeGoAnthropicBaseURL = "https://opencode.ai/inference/go/anthropic/v1"
	opencodeGoGoogleBaseURL    = "https://opencode.ai/inference/go/google/v1beta"
)

// DefaultOpenCodeEndpoints are built in so a lender only lists provider names.
var DefaultOpenCodeEndpoints = map[string]Endpoint{
	OpenCodeConsoleProvider: {BaseURL: opencodeConsoleBaseURL, Wire: WireOpenAI},
	"anthropic":             {BaseURL: "https://api.anthropic.com", Wire: WireAnthropic},
	"openai":                {BaseURL: "https://api.openai.com/v1", Wire: WireOpenAI},
	"deepseek":              {BaseURL: "https://api.deepseek.com", Wire: WireOpenAI},
	"openrouter":            {BaseURL: "https://openrouter.ai/api/v1", Wire: WireOpenAI},
	OpenCodeGoProvider:      {BaseURL: opencodeGoBaseURL, Wire: WireOpenAI},
}

var anthropicRoutes = []Route{
	{Method: http.MethodPost, Path: "/v1/messages", Model: true, Query: []string{"beta"}},
	{Method: http.MethodPost, Path: "/v1/messages/count_tokens", Model: true, Query: []string{"beta"}},
	{Method: http.MethodGet, Path: "/v1/models", Query: []string{"beta", "limit", "after_id", "before_id"}},
}

var openAIRoutes = []Route{
	{Method: http.MethodPost, Path: "/responses", Model: true},
	{Method: http.MethodPost, Path: "/chat/completions", Model: true},
	{Method: http.MethodGet, Path: "/models"},
}

var openCodeGoRoutes = []Route{
	{Method: http.MethodPost, Path: "/responses", Model: true},
	{Method: http.MethodPost, Path: "/chat/completions", Model: true},
	{Method: http.MethodPost, Path: "/messages", Model: true, Query: []string{"beta"}, Base: mustURL(opencodeGoAnthropicBaseURL)},
	{Method: http.MethodPost, Path: "/interactions", Model: true, Base: mustURL(opencodeGoGoogleBaseURL)},
	{Method: http.MethodGet, Path: "/models"},
}

var codexRoutes = []Route{
	{Method: http.MethodPost, Path: "/responses", Model: true},
	{Method: http.MethodPost, Path: "/responses/compact", Model: true},
	{Method: http.MethodGet, Path: "/models", Query: []string{"client_version"}},
}

// ClaudeUpstream is Claude Code's fixed upstream.
func ClaudeUpstream() Upstream {
	return Upstream{Agent: "claude", Wire: WireAnthropic, Base: mustURL("https://api.anthropic.com"), Routes: anthropicRoutes}
}

// CodexUpstream is Codex's fixed upstream (ChatGPT plan login).
func CodexUpstream() Upstream {
	return Upstream{Agent: "codex", Wire: WireCodex, Base: mustURL("https://chatgpt.com/backend-api/codex"), Routes: codexRoutes}
}

// OpenCodeUpstream resolves an OpenCode provider from the built-in defaults
// and the lender's extra endpoints. The Console and Go endpoints are fixed.
func OpenCodeUpstream(provider string, extra map[string]Endpoint) (Upstream, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == OpenCodeConsoleProvider {
		for id := range extra {
			if strings.EqualFold(strings.TrimSpace(id), provider) {
				return Upstream{}, errors.New("OpenCode Console has a fixed proxy endpoint")
			}
		}
		return Upstream{
			Agent:    "opencode",
			Provider: OpenCodeConsoleProvider,
			Wire:     WireOpenAI,
			Base:     mustURL(opencodeConsoleBaseURL),
			Routes:   []Route{{Method: http.MethodPost, Path: "/chat/completions", Model: true}},
		}, nil
	}
	if provider == OpenCodeGoProvider {
		return Upstream{
			Agent:    OpenCodeGoProvider,
			Provider: OpenCodeGoProvider,
			Wire:     WireOpenAI,
			Base:     mustURL(opencodeGoBaseURL),
			Routes:   openCodeGoRoutes,
		}, nil
	}
	ep, ok := extra[provider]
	if !ok {
		ep, ok = DefaultOpenCodeEndpoints[provider]
	}
	if !ok {
		return Upstream{}, fmt.Errorf("no proxy endpoint is known for OpenCode provider %q; add it to opencode_provider_endpoints", provider)
	}
	if err := ValidateEndpoint(ep); err != nil {
		return Upstream{}, fmt.Errorf("opencode provider %q: %w", provider, err)
	}
	u, _ := url.Parse(strings.TrimRight(ep.BaseURL, "/"))
	routes := openAIRoutes
	if ep.Wire == WireAnthropic {
		routes = anthropicRoutes
	}
	return Upstream{Agent: "opencode", Provider: provider, Wire: ep.Wire, Base: u, Routes: routes}, nil
}

// ValidateEndpoint checks a configured endpoint: https, a host, no
// credentials, query or fragment, and a known wire.
func ValidateEndpoint(ep Endpoint) error {
	if ep.Wire != WireAnthropic && ep.Wire != WireOpenAI {
		return fmt.Errorf("wire must be %q or %q", WireAnthropic, WireOpenAI)
	}
	u, err := url.Parse(ep.BaseURL)
	if err != nil {
		return fmt.Errorf("base_url: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return errors.New("base_url must be an https URL with a host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("base_url must not carry credentials, a query or a fragment")
	}
	return nil
}

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}

// ErrPath reports a request outside the allowlist.
var ErrPath = errors.New("path not allowed")

// Match returns the route a request may use, or ErrPath. Paths must be exact
// and unencoded: no "..", no "//", no percent-encoding, no absolute-form URI.
func (u Upstream) Match(r *http.Request) (Route, error) {
	if r.URL == nil || r.URL.IsAbs() || r.URL.Host != "" || r.URL.User != nil {
		return Route{}, ErrPath
	}
	p := r.URL.Path
	if u.Wire == WireGemini && r.URL.RawQuery != "alt=sse" {
		return Route{}, ErrPath
	}
	raw := r.URL.EscapedPath()
	if r.RequestURI != "" {
		raw, _, _ = strings.Cut(r.RequestURI, "?")
	}
	if r.URL.RawPath != "" || strings.Contains(raw, "%") || raw != p {
		return Route{}, ErrPath
	}
	if p == "" || !strings.HasPrefix(p, "/") || strings.Contains(p, "//") || strings.Contains(p, "/.") || strings.Contains(p, "\\") {
		return Route{}, ErrPath
	}
	for _, rt := range u.Routes {
		if rt.Method != r.Method || rt.Path != p {
			continue
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return Route{}, ErrPath
		}
		for k := range q {
			if !contains(rt.Query, k) {
				return Route{}, ErrPath
			}
		}
		return rt, nil
	}
	return Route{}, ErrPath
}

// Target builds the upstream URL for an allowed route. The host and base
// path always come from u; only the route path and allowed query are added.
func (u Upstream) Target(rt Route, rawQuery string) *url.URL {
	base := u.Base
	if rt.Base != nil {
		base = rt.Base
	}
	t := *base
	t.Path = strings.TrimRight(base.Path, "/") + rt.Path
	t.RawPath = ""
	t.RawQuery = ""
	if rawQuery != "" {
		q, _ := url.ParseQuery(rawQuery)
		keep := url.Values{}
		for k, v := range q {
			if contains(rt.Query, k) {
				keep[k] = v
			}
		}
		t.RawQuery = keep.Encode()
	}
	return &t
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// droppedRequestHeaders never reach the upstream.
var droppedRequestHeaders = map[string]bool{
	"Authorization": true, "Proxy-Authorization": true, "X-Api-Key": true, "Api-Key": true,
	"Cookie": true, "Host": true, "Accept-Encoding": true, "Content-Length": true,
	"Connection": true, "Proxy-Connection": true, "Keep-Alive": true, "Te": true,
	"Trailer": true, "Transfer-Encoding": true, "Upgrade": true, "Forwarded": true,
	"X-Real-Ip": true, "Via": true, "Chatgpt-Account-Id": true, "Openai-Organization": true,
	"Openai-Project": true, "X-Opencode-Project": true, "X-Goog-Api-Key": true,
	// Claude Code sends this to keep going past the plan limit.
	"Anthropic-Usage-Limit": true,
}

// droppedResponseHeaders never reach the borrower.
var droppedResponseHeaders = map[string]bool{
	"Set-Cookie": true, "Set-Cookie2": true, "Content-Length": true, "Content-Encoding": true,
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Te": true,
	"Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	"Anthropic-Organization-Id": true, "Anthropic-Workspace-Id": true,
	"Openai-Organization": true, "Openai-Project": true, "Alt-Svc": true,
}

func secretLooking(name string) bool {
	l := strings.ToLower(name)
	for _, s := range []string{"auth", "api-key", "apikey", "token", "secret", "cookie", "password", "credential"} {
		if strings.Contains(l, s) {
			return true
		}
	}
	return strings.HasPrefix(l, "proxy-") || strings.HasPrefix(l, "x-forwarded-")
}

// connectionTokens lists headers named in Connection (hop-by-hop by RFC 9110).
func connectionTokens(h http.Header) map[string]bool {
	out := map[string]bool{}
	for _, v := range h.Values("Connection") {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				out[http.CanonicalHeaderKey(t)] = true
			}
		}
	}
	return out
}

// RequestHeaders copies the borrower's headers that may go upstream.
func RequestHeaders(in http.Header) http.Header {
	hop := connectionTokens(in)
	out := http.Header{}
	for k, v := range in {
		ck := http.CanonicalHeaderKey(k)
		if droppedRequestHeaders[ck] || hop[ck] || secretLooking(ck) {
			continue
		}
		out[ck] = append([]string(nil), v...)
	}
	return out
}

// ResponseHeaders copies the upstream headers that may reach the borrower.
func ResponseHeaders(in http.Header) http.Header {
	hop := connectionTokens(in)
	out := http.Header{}
	for k, v := range in {
		ck := http.CanonicalHeaderKey(k)
		if droppedResponseHeaders[ck] || hop[ck] {
			continue
		}
		out[ck] = append([]string(nil), v...)
	}
	return out
}

// HeaderNames lists header names, sorted (for metadata-only logging/tests).
func HeaderNames(h http.Header) []string {
	out := make([]string, 0, len(h))
	for k := range h {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ErrorBody renders a refusal in the wire's own error JSON.
func ErrorBody(w Wire, status int, message string) []byte {
	var b []byte
	switch w {
	case WireGemini:
		return geminiError(status, message)
	case WireAnthropic:
		b, _ = json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": anthropicErrorType(status), "message": message}})
	default:
		t, code := openAIErrorType(status)
		b, _ = json.Marshal(map[string]any{"error": map[string]any{"message": message, "type": t, "code": code, "param": nil}})
	}
	return b
}

func anthropicErrorType(status int) string {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func openAIErrorType(status int) (string, string) {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		return "invalid_request_error", "invalid_request"
	case http.StatusUnauthorized:
		return "invalid_request_error", "invalid_api_key"
	case http.StatusForbidden:
		return "permission_error", "forbidden"
	case http.StatusTooManyRequests:
		return "rate_limit_exceeded", "rate_limit_exceeded"
	default:
		return "server_error", "server_error"
	}
}
