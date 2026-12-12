package mcp

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	maxFetchBodyBytes  = 5 << 20
	defaultFetchLength = 100_000
	maxFetchLength     = 1 << 20
	maxFetchRedirects  = 5
)

type webFetchInput struct {
	URL       string `json:"url" jsonschema:"http or https URL to fetch from the borrower's network"`
	MaxLength int    `json:"max_length,omitempty" jsonschema:"maximum characters of text to return (default 100000)"`
}

// ipResolver resolves a host name to IP addresses.
type ipResolver func(ctx context.Context, host string) ([]netip.Addr, error)

func defaultResolver(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// errPrivateAddress is returned by the dialer when a hop resolves to a local or
// private address that the borrower has not approved for this request.
type errPrivateAddress struct {
	host string
	addr netip.Addr
}

func (e *errPrivateAddress) Error() string {
	return fmt.Sprintf("%s resolves to local/private address %s", e.host, e.addr)
}

type privateApprovalKey struct{}

// hardBlockedAddrs are cloud metadata endpoints that are never reachable, even with approval.
var hardBlockedAddrs = []netip.Addr{
	netip.MustParseAddr("169.254.169.254"),
	netip.MustParseAddr("169.254.170.2"),
	netip.MustParseAddr("100.100.100.200"),
	netip.MustParseAddr("fd00:ec2::254"),
}

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 can reach embedded IPv4 targets
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

var nat64WellKnownPrefix = netip.MustParsePrefix("64:ff9b::/96")

// isPublicAddr reports whether addr is a globally routable unicast address.
// IPv4-mapped IPv6 addresses are judged by their IPv4 form and IPv6 zones are
// rejected as non-public.
func isPublicAddr(addr netip.Addr) bool {
	if addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

func isHardBlocked(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	for _, b := range hardBlockedAddrs {
		if addr == b {
			return true
		}
	}
	// Also hard-block NAT64-embedded cloud metadata IPv4 addresses (64:ff9b::169.254.169.254).
	if addr.Is6() && nat64WellKnownPrefix.Contains(addr) {
		b := addr.As16()
		embedded := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		for _, hb := range hardBlockedAddrs {
			if embedded == hb {
				return true
			}
		}
	}
	return false
}

func (s *Server) registerWebTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: protocol.ToolWebFetch,
		Description: "Fetch an http(s) URL from the borrower's network and return its text (HTML is reduced to text). " +
			"Body is capped at 5MB and requests time out after 30s. Localhost and private-network addresses " +
			"need the borrower's approval.",
		Annotations: &mcp.ToolAnnotations{Title: "Fetch URL", ReadOnlyHint: true, OpenWorldHint: boolPtr(true)},
	}, s.webFetch)
}

func (s *Server) webFetch(ctx context.Context, _ *mcp.CallToolRequest, in webFetchInput) (*mcp.CallToolResult, any, error) {
	u, err := url.Parse(strings.TrimSpace(in.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, nil, fmt.Errorf("invalid URL %q: only absolute http and https URLs are supported", in.URL)
	}
	if u.User != nil {
		return nil, nil, errors.New("URLs with embedded credentials are not allowed")
	}
	maxLen := clampLimit(in.MaxLength, defaultFetchLength, maxFetchLength)

	if err := s.gate.CheckWebFetch(ctx, u.String(), ""); err != nil {
		return nil, nil, toolError(err)
	}
	resp, body, err := s.doFetch(ctx, u.String())
	var private *errPrivateAddress
	if errors.As(err, &private) {
		target := fmt.Sprintf("%s -> %s", private.host, private.addr)
		if err := s.gate.CheckWebFetch(ctx, u.String(), target); err != nil {
			return nil, nil, toolError(fmt.Errorf("%v: %w", private, err))
		}
		// Bind the retry approval strictly to the exact private IP the borrower approved.
		resp, body, err = s.doFetch(context.WithValue(ctx, privateApprovalKey{}, private.addr.Unmap().WithZone("")), u.String())
	}
	if err != nil {
		return nil, nil, fmt.Errorf("fetch %s: %w", u, err)
	}
	return renderFetch(resp, body, maxLen), nil, nil
}

func (s *Server) doFetch(ctx context.Context, rawURL string) (*http.Response, []byte, error) {
	client := s.fetchClient()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "agent-lend-web-fetch/1.0")
	req.Header.Set("Accept", "text/html,text/plain,application/json,*/*;q=0.8")
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBodyBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > maxFetchBodyBytes {
		return nil, nil, fmt.Errorf("response body exceeds %d bytes", maxFetchBodyBytes)
	}
	return resp, body, nil
}

// fetchClient builds an HTTP client whose dialer validates the resolved address of
// every connection (including each redirect hop), which defeats DNS rebinding.
// Environment proxies are ignored so the target address is always the one checked.
func (s *Server) fetchClient() *http.Client {
	resolve := s.opts.lookupIP
	if resolve == nil {
		resolve = defaultResolver
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	allowPrivate := func(ctx context.Context, ip netip.Addr) bool {
		approved, ok := ctx.Value(privateApprovalKey{}).(netip.Addr)
		return ok && approved.IsValid() && ip.Zone() == "" && ip.Unmap().WithZone("") == approved
	}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			var addrs []netip.Addr
			if ip, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
				addrs = []netip.Addr{ip}
			} else if addrs, err = resolve(ctx, host); err != nil {
				return nil, err
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("no addresses for %s", host)
			}
			// Every resolved address must pass, so a mixed public/private answer cannot be raced.
			for _, ip := range addrs {
				if isHardBlocked(ip) {
					return nil, fmt.Errorf("%s resolves to cloud metadata address %s, which is always blocked", host, ip)
				}
				if ip.Zone() != "" {
					return nil, fmt.Errorf("%s uses an IPv6 zone identifier (%s), which is not allowed", host, ip)
				}
				if !isPublicAddr(ip) && !allowPrivate(ctx, ip) {
					return nil, &errPrivateAddress{host: host, addr: ip.Unmap()}
				}
			}
			var lastErr error
			for _, ip := range addrs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		MaxIdleConns:          1,
		DisableKeepAlives:     true,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   s.opts.FetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxFetchRedirects {
				return fmt.Errorf("stopped after %d redirects", maxFetchRedirects)
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to unsupported scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
}

var (
	scriptStyleRE = regexp.MustCompile(`(?is)<(script|style|noscript|svg)\b.*?</(script|style|noscript|svg)\s*>`)
	commentRE     = regexp.MustCompile(`(?s)<!--.*?-->`)
	blockTagRE    = regexp.MustCompile(`(?i)</?(p|div|br|li|tr|h[1-6]|section|article|header|footer|pre|blockquote|table)\b[^>]*>`)
	tagRE         = regexp.MustCompile(`(?s)<[^>]*>`)
	spaceRE       = regexp.MustCompile(`[ \t\r\f\v]+`)
	blankLinesRE  = regexp.MustCompile(`\n\s*\n+`)
)

// htmlToText is a lightweight reduction of HTML to readable text.
func htmlToText(s string) string {
	s = scriptStyleRE.ReplaceAllString(s, "")
	s = commentRE.ReplaceAllString(s, "")
	s = blockTagRE.ReplaceAllString(s, "\n")
	s = tagRE.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = spaceRE.ReplaceAllString(s, " ")
	s = blankLinesRE.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func renderFetch(resp *http.Response, body []byte, maxLen int) *mcp.CallToolResult {
	ct := resp.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(ct)
	if mediaType == "" {
		mediaType = http.DetectContentType(body)
		mediaType, _, _ = mime.ParseMediaType(mediaType)
	}
	header := fmt.Sprintf("URL: %s\nStatus: %s\nContent-Type: %s\n\n", resp.Request.URL, resp.Status, ct)

	switch {
	case mediaType == "image/png" || mediaType == "image/jpeg" || mediaType == "image/webp":
		return &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.TextContent{Text: header},
			&mcp.ImageContent{MIMEType: mediaType, Data: body},
		}}
	case !isTextual(mediaType):
		return textResult(header + fmt.Sprintf("[%d bytes of %s content not shown]", len(body), mediaType))
	}

	text := string(body)
	if mediaType == "text/html" || mediaType == "application/xhtml+xml" {
		text = htmlToText(text)
	}
	if len(text) > maxLen {
		text = text[:maxLen] + fmt.Sprintf("\n\n[Truncated at %d characters.]", maxLen)
	}
	return textResult(header + text)
}

func isTextual(mediaType string) bool {
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/json", "application/xml", "application/xhtml+xml", "application/javascript",
		"application/ld+json", "application/rss+xml", "application/atom+xml", "application/x-yaml", "application/yaml":
		return true
	}
	return strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
}
