package lender

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestStatusLineServer_AuthenticatedRoundTrip(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	eng, err := NewQuotaEngine(nil, 25, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{
		ID:           "lease-sl",
		PeerID:       "peer-1",
		WeeklyCapPct: 25,
	}); err != nil {
		t.Fatalf("CreateLease: %v", err)
	}

	secret, err := generateIPCSecret()
	if err != nil {
		t.Fatalf("generateIPCSecret: %v", err)
	}
	srv, err := StartStatusLineServer(dir, "lease-sl", "sess-sl", secret, eng)
	if err != nil {
		t.Fatalf("StartStatusLineServer: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// Authorized HandleStatusLine call.
	t.Setenv(EnvStatusLineAddr, srv.Addr())
	t.Setenv(EnvIPCSecret, secret)

	payload := `{"session_id":"sess-sl","cost":{"total_cost_usd":0.42},"rate_limits":{"five_hour":{"utilization":30,"resets_at":"2026-06-01T12:00:00Z"},"seven_day":{"utilization":15,"resets_at":"2026-06-06T10:00:00Z"}}}`
	var out bytes.Buffer
	if err := HandleStatusLine(context.Background(), strings.NewReader(payload), &out); err != nil {
		t.Fatalf("HandleStatusLine: %v", err)
	}
	got := strings.TrimSpace(out.String())
	if !strings.HasPrefix(got, "[agent-lend]") || !strings.Contains(got, "5h 30.0%") {
		t.Fatalf("unexpected status bar output: %q", got)
	}

	// Wrong secret must produce empty output (server closes conn without replying).
	t.Setenv(EnvIPCSecret, "deadbeef")
	out.Reset()
	_ = HandleStatusLine(context.Background(), strings.NewReader(payload), &out)
	if out.Len() != 0 {
		t.Fatalf("expected empty response for unauthorized statusline client, got %q", out.String())
	}
}
