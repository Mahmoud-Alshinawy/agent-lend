package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/platform"
)

func callParams(name string, args map[string]any) *mcp.CallToolParams {
	return &mcp.CallToolParams{Name: name, Arguments: args}
}

func newWebServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><head><style>.x{}</style><script>alert(1)</script></head><body><h1>Title &amp; more</h1><p>Hello world</p></body></html>")
	})
	mux.HandleFunc("/bin", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte{0, 1, 2})
	})
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	})
	mux.HandleFunc("/to-file", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestWebFetchLocalhostNeedsApproval(t *testing.T) {
	t.Parallel()
	srv := newWebServer(t)
	f := newFixture(t, fixtureOpts{mode: gate.ModeAsk, outcome: platform.Denied})
	text, isErr := f.call(t, "web_fetch", map[string]any{"url": srv.URL + "/page"})
	if !isErr || !strings.Contains(text, "local/private") || !strings.Contains(text, "denied") {
		t.Fatalf("expected denial: %s", text)
	}
	if f.approver.count() != 1 {
		t.Fatalf("prompts = %d", f.approver.count())
	}

	f2 := newFixture(t, fixtureOpts{mode: gate.ModeAsk, outcome: platform.ApprovedOnce})
	if text, isErr := f2.call(t, "web_fetch", map[string]any{"url": srv.URL + "/page"}); isErr || !strings.Contains(text, "Hello world") {
		t.Fatalf("approved fetch failed: %s", text)
	}
}

func TestWebFetchAllowedLocalhost(t *testing.T) {
	t.Parallel()
	srv := newWebServer(t)
	f := newFixture(t, fixtureOpts{mode: gate.ModeAsk, outcome: platform.Denied, allowLocalhost: true})

	text, isErr := f.call(t, "web_fetch", map[string]any{"url": srv.URL + "/page"})
	if isErr {
		t.Fatal(text)
	}
	if !strings.Contains(text, "Title & more") || !strings.Contains(text, "Hello world") || strings.Contains(text, "alert") || strings.Contains(text, "<p>") {
		t.Errorf("html not reduced:\n%s", text)
	}
	if f.approver.count() != 0 {
		t.Error("prompted despite AllowLocalhostFetch")
	}

	if text, _ = f.call(t, "web_fetch", map[string]any{"url": srv.URL + "/bin"}); !strings.Contains(text, "3 bytes of application/octet-stream") {
		t.Errorf("binary body:\n%s", text)
	}
	if text, isErr = f.call(t, "web_fetch", map[string]any{"url": srv.URL + "/loop"}); !isErr || !strings.Contains(text, "redirects") {
		t.Errorf("redirect loop: %s", text)
	}
	if text, isErr = f.call(t, "web_fetch", map[string]any{"url": srv.URL + "/to-file"}); !isErr || !strings.Contains(text, "scheme") {
		t.Errorf("file redirect: %s", text)
	}
	if text, _ = f.call(t, "web_fetch", map[string]any{"url": srv.URL + "/page", "max_length": 5}); !strings.Contains(text, "Truncated at 5") {
		t.Errorf("max_length: %s", text)
	}
}

// A public-looking host that resolves to loopback (DNS rebinding) is caught at dial time.
func TestWebFetchDNSRebinding(t *testing.T) {
	t.Parallel()
	srv := newWebServer(t)
	u, _ := url.Parse(srv.URL)
	resolver := func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "rebind.example":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "mixed.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("::ffff:10.0.0.1")}, nil
		case "metadata.example":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		}
		return nil, fmt.Errorf("no such host %s", host)
	}
	f := newFixture(t, fixtureOpts{mode: gate.ModeAsk, outcome: platform.Denied, server: Options{lookupIP: resolver}})

	for _, host := range []string{"rebind.example", "mixed.example"} {
		text, isErr := f.call(t, "web_fetch", map[string]any{"url": "http://" + host + ":" + u.Port() + "/page"})
		if !isErr || !strings.Contains(text, "local/private") {
			t.Errorf("%s: expected private-address denial, got %s", host, text)
		}
	}

	f.approver.mu.Lock()
	bodies := make([]string, len(f.approver.requests))
	for i, r := range f.approver.requests {
		bodies[i] = r.Body
	}
	f.approver.mu.Unlock()
	if len(bodies) != 2 || !strings.Contains(bodies[0], "rebind.example -> 127.0.0.1") || !strings.Contains(bodies[1], "mixed.example -> 10.0.0.1") {
		t.Errorf("approval dialogs must name the private host and address:\n%q", bodies)
	}

	f2 := newFixture(t, fixtureOpts{allowLocalhost: true, server: Options{lookupIP: resolver}})
	text, isErr := f2.call(t, "web_fetch", map[string]any{"url": "http://metadata.example/latest"})
	if !isErr || !strings.Contains(text, "metadata") {
		t.Errorf("metadata not hard-blocked: %s", text)
	}
}

func TestWebFetchRejectsBadURLs(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureOpts{})
	for _, raw := range []string{"file:///etc/passwd", "ftp://x/y", "/relative", "http://user:pw@example.com/", "gopher://x"} {
		if text, isErr := f.call(t, "web_fetch", map[string]any{"url": raw}); !isErr {
			t.Errorf("%s accepted: %s", raw, text)
		}
	}
}

func TestIsPublicAddr(t *testing.T) {
	t.Parallel()
	tests := map[string]bool{
		"8.8.8.8":                true,
		"2606:4700::1111":        true,
		"127.0.0.1":              false,
		"10.1.2.3":               false,
		"172.16.0.1":             false,
		"192.168.1.1":            false,
		"169.254.1.1":            false,
		"100.64.0.1":             false,
		"0.0.0.0":                false,
		"::1":                    false,
		"fd00::1":                false,
		"fe80::1":                false,
		"::ffff:127.0.0.1":       false,
		"::ffff:8.8.8.8":         true,
		"64:ff9b::7f00:1":        false,
		"224.0.0.1":              false,
		"255.255.255.255":        false,
		"198.18.0.1":             false,
		"ff02::1":                false,
		"::":                     false,
		"2001:db8::1":            true,
		"::ffff:169.254.169.254": false,
	}
	for s, want := range tests {
		if got := isPublicAddr(netip.MustParseAddr(s)); got != want {
			t.Errorf("isPublicAddr(%s) = %v, want %v", s, got, want)
		}
	}
	if !isHardBlocked(netip.MustParseAddr("::ffff:169.254.169.254")) {
		t.Error("mapped metadata address not hard-blocked")
	}
}
