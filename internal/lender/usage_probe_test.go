package lender

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestParseClaudeOAuthUsage(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	body := []byte(`{"five_hour":{"utilization":18.5,"resets_at":"2026-12-17T18:00:00Z"},"seven_day":{"utilization":42,"resets_at":"2026-12-23T00:00:00Z"}}`)
	w := parseClaudeOAuthUsage(body, now)
	if w.FiveHour == nil || w.FiveHour.UsedPct != 18.5 || !w.FiveHour.ResetsAt.Equal(time.Date(2026, 12, 17, 18, 0, 0, 0, time.UTC)) {
		t.Fatalf("FiveHour = %+v", w.FiveHour)
	}
	if w.SevenDay == nil || w.SevenDay.UsedPct != 42 || !w.SevenDay.ResetsAt.Equal(time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("SevenDay = %+v", w.SevenDay)
	}
}

func TestClaudeExpiredTokenFallbackRefresh(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	writeCreds := func(tok string, exp time.Time) {
		raw, _ := json.Marshal(map[string]any{
			"claudeAiOauth": map[string]any{"accessToken": tok, "expiresAt": exp.UnixMilli()},
		})
		if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Already expired token: auth status does not renew it, so fallback runs.
	writeCreds("expired-tok", now.Add(-10*time.Minute))

	c := newCredStore(dir, "claude", "codex", "opencode", "seed", nil)
	c.now = func() time.Time { return now }
	var cmds []string
	c.run = func(_ context.Context, rc refreshCmd) ([]byte, error) {
		cmds = append(cmds, rc.name+" "+strings.Join(rc.args, " "))
		if len(rc.args) > 0 && rc.args[0] == "-p" {
			writeCreds("fresh-tok", now.Add(2*time.Hour))
		}
		return nil, nil
	}
	cr, err := c.get(context.Background(), proxypolicy.ClaudeUpstream())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cr.headers["Authorization"] != "Bearer fresh-tok" {
		t.Fatalf("Authorization = %q, want fresh-tok", cr.headers["Authorization"])
	}
	if len(cmds) != 2 || cmds[0] != "claude auth status --json" || !strings.HasPrefix(cmds[1], "claude -p ") {
		t.Fatalf("cmds = %q", cmds)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProbeAccountUsageRecordsClaudeAndCodex(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	raw, _ := json.Marshal(map[string]any{
		"claudeAiOauth": map[string]any{"accessToken": "tok-live", "expiresAt": now.Add(time.Hour).UnixMilli()},
	})
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	q, err := NewQuotaEngine(nil, 25)
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}
	q.now = func() time.Time { return now }
	d := &Daemon{quota: q}
	c := newCredStore(dir, "claude", "codex", "opencode", "seed", nil)
	c.now = func() time.Time { return now }
	c.run = func(_ context.Context, rc refreshCmd) ([]byte, error) {
		if rc.name == "codex" && strings.Contains(string(rc.stdin), "account/rateLimits/read") {
			reset := now.Add(2 * time.Hour).Unix()
			return []byte(`{"id":2,"result":{"rateLimits":{"limitId":"codex","primary":{"windowDurationMins":300,"usedPercent":31,"resetsAt":` +
				jsonNumber(reset) + `},"secondary":{"windowDurationMins":10080,"usedPercent":12}}}}` + "\n"), nil
		}
		return nil, nil
	}
	var gotAuth, gotBeta string
	d.proxy = &apiProxy{
		d:              d,
		creds:          c,
		liveProbes:     true,
		claudeUsageURL: "https://usage.test/api/oauth/usage",
		client: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotAuth = r.Header.Get("Authorization")
				gotBeta = r.Header.Get("anthropic-beta")
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"five_hour":{"utilization":19,"resets_at":"2026-12-17T18:00:00Z"},"seven_day":{"utilization":7,"resets_at":"2026-12-23T00:00:00Z"}}`)),
				}, nil
			}),
		},
	}

	cr := d.refreshAccountUsage(context.Background(), "claude")
	if gotAuth != "Bearer tok-live" || gotBeta != "oauth-2025-04-20" {
		t.Fatalf("claude headers auth=%q beta=%q", gotAuth, gotBeta)
	}
	if cr.FiveHour == nil || cr.FiveHour.UsedPct != 19 || cr.SevenDay == nil || cr.SevenDay.UsedPct != 7 {
		t.Fatalf("claude reading = %+v", cr)
	}

	cx := d.refreshAccountUsage(context.Background(), "codex")
	if cx.FiveHour == nil || cx.FiveHour.UsedPct != 31 || cx.SevenDay == nil || cx.SevenDay.UsedPct != 12 {
		t.Fatalf("codex reading = %+v", cx)
	}
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
