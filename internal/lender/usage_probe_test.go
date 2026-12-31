package lender

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestParseClaudeOAuthUsage(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	body := []byte(`{"five_hour":{"utilization":18.5,"resets_at":"2026-12-17T18:00:00Z"},"seven_day":{"utilization":42,"resets_at":"2026-12-23T00:00:00Z"}}`)
	w, _ := proxypolicy.ParseClaudeUsage(body, now)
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
	d := &Server{quota: q}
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

// newProbeServer returns a lender whose Claude usage endpoint is answer.
func newProbeServer(t *testing.T, now *time.Time, answer func(*http.Request) (*http.Response, error)) (*Server, *bytes.Buffer) {
	t.Helper()
	q, err := NewQuotaEngine(nil, 25)
	if err != nil {
		t.Fatal(err)
	}
	q.now = func() time.Time { return *now }
	c := newCredStore(t.TempDir(), "claude", "codex", "opencode", "seed", nil)
	c.now = q.now
	c.readFile = func(string) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-secret","expiresAt":%d}}`, now.Add(24*time.Hour).UnixMilli())), nil
	}
	logs := &bytes.Buffer{}
	d := &Server{quota: q, logger: log.New(logs, "", 0)}
	d.proxy = &apiProxy{d: d, creds: c, liveProbes: true, claudeUsageURL: "https://usage.test/usage", client: &http.Client{Transport: roundTripFunc(answer)}}
	return d, logs
}

func usageAnswer(status int) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"five_hour":{"utilization":19},"seven_day":{"utilization":7},"echo":"tok-secret"}`))}
}

func TestUsageProbeRetriesFailuresWithBackoff(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	calls, status := 0, 500
	d, logs := newProbeServer(t, &now, func(*http.Request) (*http.Response, error) {
		calls++
		if status == 0 {
			return nil, errors.New("connection reset, token tok-secret")
		}
		return usageAnswer(status), nil
	})
	probe := func(want int, when string) {
		t.Helper()
		d.proxy.probeAccountUsage(context.Background(), "claude")
		if calls != want {
			t.Fatalf("%s: %d provider calls, want %d", when, calls, want)
		}
	}
	probe(1, "first")
	for i, wait := range []time.Duration{5, 10, 20, 40, 60, 60} {
		if i == 2 {
			status = 0
		}
		now = now.Add(wait*time.Second - time.Millisecond)
		probe(i+1, "before the wait ends")
		now = now.Add(time.Millisecond)
		probe(i+2, "after the wait")
	}
	if n := strings.Count(logs.String(), "\n"); n != 1 || !strings.Contains(logs.String(), "status 500") {
		t.Errorf("logs while failing: %q", logs.String())
	}

	status = 200
	now = now.Add(time.Minute)
	probe(8, "recovery")
	if r := d.quota.FreshReading("claude"); r.FiveHour == nil || r.FiveHour.UsedPct != 19 {
		t.Errorf("reading = %+v", r)
	}
	now = now.Add(59 * time.Second)
	probe(8, "cooldown after success")
	status = 500
	now = now.Add(time.Second)
	probe(9, "after the cooldown")
	now = now.Add(5 * time.Second)
	probe(10, "backoff starts over")
	if n := strings.Count(logs.String(), "\n"); n != 3 || strings.Contains(logs.String(), "tok-secret") {
		t.Errorf("logs: %q", logs.String())
	}
}

func TestUsageProbeRunsOnceAtATime(t *testing.T) {
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	started, release := make(chan struct{}, 8), make(chan struct{})
	d, _ := newProbeServer(t, &now, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return usageAnswer(500), nil
	})
	var wg sync.WaitGroup
	probe := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.proxy.probeAccountUsage(context.Background(), "claude")
		}()
	}
	probe()
	<-started
	for i := 0; i < 7; i++ {
		probe()
	}
	close(release)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Errorf("%d probes ran", n)
	}
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
