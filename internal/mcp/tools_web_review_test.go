package mcp

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/platform"
)

func TestWebFetch_HardBlocksNAT64AndIPv6Zone(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"fe80::1%eth0",
		"::1%lo",
		"64:ff9b::169.254.169.254",
		"64:ff9b::a9fe:a9fe",
		"169.254.169.254",
	} {
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("ParseAddr(%q): %v", raw, err)
		}
		if ip.Zone() == "" && !isHardBlocked(ip) {
			t.Errorf("isHardBlocked(%q) = false, want true", raw)
		}
		if isPublicAddr(ip) {
			t.Errorf("isPublicAddr(%q) = true, want false", raw)
		}
	}
}

func TestWebFetch_PrivateIPApprovalPinnedToResolvedAddr(t *testing.T) {
	t.Parallel()
	// Simulate DNS rebinding between the pre-approval lookup and the post-approval
	// retry: first returns 10.0.0.1, second flips to 10.0.0.2.
	call := 0
	resolver := func(_ context.Context, _ string) ([]netip.Addr, error) {
		call++
		if call == 1 {
			return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("10.0.0.2")}, nil
	}
	f := newFixture(t, fixtureOpts{
		mode:    gate.ModeAsk,
		outcome: platform.ApprovedOnce,
		server:  Options{lookupIP: resolver},
	})
	text, isErr := f.call(t, "web_fetch", map[string]any{"url": "http://rebind.example/secret"})
	if !isErr {
		t.Fatalf("expected error on rebinding private IP, got: %s", text)
	}
	if !strings.Contains(text, "changed") && !strings.Contains(text, "denied") && !strings.Contains(text, "private") {
		t.Fatalf("unexpected error text: %s", text)
	}
}
