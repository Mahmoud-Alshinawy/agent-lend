package lender

import (
	"fmt"
	"io"
	"net/http"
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
	overageStatus = "Anthropic-Ratelimit-Unified-Overage-Status"
	overageInUse  = "Anthropic-Ratelimit-Unified-Overage-In-Use"
	fiveHourUsed  = "Anthropic-Ratelimit-Unified-5h-Utilization"
	weeklyUsedHdr = "Anthropic-Ratelimit-Unified-7d-Utilization"
)

// fakeUsage answers the Claude usage endpoint and passes everything else on.
type fakeUsage struct {
	next   http.RoundTripper
	body   atomic.Value // string; "" fails the probe
	probes atomic.Int32
}

func (f *fakeUsage) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "usage.test" {
		return f.next.RoundTrip(r)
	}
	f.probes.Add(1)
	body := f.body.Load().(string)
	if body == "" {
		return respond(500, nil, http.NoBody), nil
	}
	return respond(200, nil, strings.NewReader(body)), nil
}

func creditsBody(on bool, week float64) string {
	return fmt.Sprintf(`{"five_hour":{"utilization":10},"seven_day":{"utilization":%g},"extra_usage":{"is_enabled":%t}}`, week, on)
}

func useFakeUsage(d *Server, body string) *fakeUsage {
	f := &fakeUsage{next: d.proxy.client.Transport}
	f.body.Store(body)
	d.proxy.client.Transport, d.proxy.liveProbes, d.proxy.claudeUsageURL = f, true, "https://usage.test"
	return f
}

func (h *proxyHarness) generate() (*http.Response, string) {
	h.t.Helper()
	return h.do("POST", "/v1/messages", borrowerHeaders, borrowerBody("claude-haiku-4-5"))
}

func (h *proxyHarness) wantRefusal(what, kind string) {
	h.t.Helper()
	calls := h.up.n()
	resp, body := h.generate()
	if resp.StatusCode < 400 || resp.Header.Get(protocol.HeaderRefusal) != kind || h.up.n() != calls {
		h.t.Fatalf("%s: got %d %q %s, upstream calls +%d", what, resp.StatusCode, resp.Header.Get(protocol.HeaderRefusal), body, h.up.n()-calls)
	}
}

func (h *proxyHarness) wantServed(what string) {
	h.t.Helper()
	if resp, body := h.generate(); resp.StatusCode != 200 {
		h.t.Fatalf("%s: %d %s", what, resp.StatusCode, body)
	}
}

func (h *proxyHarness) lease() LeaseRecord {
	rec, _ := h.d.quota.GetLease(h.leaseID)
	return rec
}

func TestParseClaudeOAuthCredits(t *testing.T) {
	for body, want := range map[string]proxypolicy.Credits{
		`{"extra_usage":{"is_enabled":true}}`:                           proxypolicy.CreditsOn,
		`{"extra_usage":{"is_enabled":false},"spend":{"enabled":true}}`: proxypolicy.CreditsOff,
		`{"extra_usage":null}`:                                          proxypolicy.CreditsOff,
		`{"extra_usage":null,"spend":{"enabled":true}}`:                 proxypolicy.CreditsOn,
		`{"spend":{"enabled":false}}`:                                   proxypolicy.CreditsOff,
		`{"extra_usage":{}}`:                                            proxypolicy.CreditsUnknown,
		`{"extra_usage":"new shape","five_hour":{"utilization":1}}`:     proxypolicy.CreditsUnknown,
		`{"five_hour":{"utilization":1},"seven_day":{"utilization":1}}`: proxypolicy.CreditsUnknown,
		`not json`: proxypolicy.CreditsUnknown,
	} {
		if got := parseClaudeOAuthCredits([]byte(body)); got != want {
			t.Errorf("%s: %d, want %d", body, got, want)
		}
	}
	w := parseClaudeOAuthUsage([]byte(`{"five_hour":{"utilization":108},"seven_day":{"utilization":-1}}`), time.Now())
	if w.FiveHour == nil || w.FiveHour.UsedPct != 100 || w.SevenDay != nil {
		t.Errorf("usage above the limit: %+v", w)
	}
}

func TestCodexAccountCredits(t *testing.T) {
	for limits, want := range map[string]proxypolicy.Credits{
		`"credits":{"hasCredits":true,"unlimited":false}`:  proxypolicy.CreditsOn,
		`"credits":{"hasCredits":false,"unlimited":true}`:  proxypolicy.CreditsOn,
		`"credits":{"hasCredits":false,"unlimited":false}`: proxypolicy.CreditsOff,
		`"credits":null`:    proxypolicy.CreditsOff,
		`"limitId":"codex"`: proxypolicy.CreditsUnknown,
	} {
		raw := []byte(`{"id":1,"result":{}}` + "\n" + `{"id":2,"result":{"rateLimits":{` + limits + `}}}`)
		if got := codexAccountCredits(raw); got != want {
			t.Errorf("%s: %d, want %d", limits, got, want)
		}
	}
}

func TestUsageCreditsRefuseLeaseBeforeDialog(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	useFakeUsage(h.d, creditsBody(true, 20))
	req := protocol.LeaseRequest{RequestID: "r", Mode: protocol.ModeProxy, MaxHours: 1}
	if appr := h.conn.requestLease(req); appr.Approved || appr.Reason != creditsOnReason("claude") {
		t.Fatalf("approval = %+v", appr)
	}
	if popup := h.popupTitle(); popup != "" {
		t.Errorf("the lender was asked: %q", popup)
	}
	claude := func() AgentAvailability {
		list, err := h.d.LendableAgents(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range list {
			if a.Name == "claude" {
				return a
			}
		}
		t.Fatal("claude is not listed")
		return AgentAvailability{}
	}
	if a := claude(); a.Available || a.Reason != creditsOnReason("claude") || len(a.Modes) != 0 ||
		!strings.Contains(strings.Join(a.Fixes, "\n"), "Settings > Usage") || !strings.Contains(strings.Join(a.Fixes, "\n"), "lender.allow_usage_credits true") {
		t.Errorf("catalog = %+v", a)
	}

	// The lender opts in: `agent-lend config set` applies without a restart.
	h.d.configPath = filepath.Join(t.TempDir(), "lender.json")
	cfg := h.d.cfg
	cfg.AllowUsageCredits = true
	if err := config.SaveLenderConfig(h.d.configPath, cfg); err != nil {
		t.Fatal(err)
	}
	if a := claude(); !a.Available {
		t.Errorf("catalog after opting in = %+v", a)
	}
	if appr := h.conn.requestLease(req); !appr.Approved {
		t.Fatalf("approval after opting in = %+v", appr)
	}
	h.plat.mu.Lock()
	body := h.plat.lastReq.Body
	h.plat.mu.Unlock()
	if !strings.Contains(body, "this lease can cost you money") {
		t.Errorf("dialog = %q", body)
	}
}

func TestUsageCreditsTurnedOnWhileLenderDecides(t *testing.T) {
	t.Parallel()
	q, err := NewQuotaEngine(nil, 25)
	if err != nil {
		t.Fatal(err)
	}
	q.ObserveCredits("claude", proxypolicy.CreditsOn, time.Time{})
	if _, err := q.CreateLease(LeaseCreateParams{ID: "l", PeerID: "p", Mode: protocol.ModeProxy}); err != errUsageCreditsOn {
		t.Errorf("err = %v", err)
	}
	// API keys are billed on their own.
	if _, err := q.CreateLease(LeaseCreateParams{ID: "k", PeerID: "p", Agent: "opencode", Mode: protocol.ModeProxy, MaxUSD: 1, Budget: 100 * proxypolicy.Cent}); err != nil {
		t.Errorf("API-key lease: %v", err)
	}
}

func TestUsageCreditsPauseAndResumeLease(t *testing.T) {
	h := newProxyHarness(t, nil)
	usage := useFakeUsage(h.d, creditsBody(false, 20))
	h.wantServed("credits off")

	usage.body.Store(creditsBody(true, 20))
	h.clock.Advance(freshReadingAge + time.Second)
	h.d.checkCredits() // the daemon's timer, with nothing running
	eventually(t, "pause", func() bool { return h.lease().PauseCause == PauseUsageCredits })
	h.wantRefusal("credits on", proxypolicy.RefusalCredits)
	var p protocol.LeasePause
	env := h.conn.next(protocol.MsgLeasePause)
	if p, _ = protocol.DecodePayload[protocol.LeasePause](env); !p.Paused || p.ResetsAt != nil || p.Reason != creditsOnReason("claude") {
		t.Errorf("pause = %+v", p)
	}
	if st := h.d.proxyLeaseStatus(h.lease()); st.Reason != creditsOnReason("claude") || st.ResetsAt != nil || st.FiveHourResetsAt != nil || !st.FiveHourKnown {
		t.Errorf("status = %+v", st)
	}

	// Neither a window reading nor a window reset ends this pause.
	h.d.quota.ObserveExternal("claude", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 5, ResetsAt: h.clock.Now().Add(time.Minute)}})
	h.clock.Advance(2 * time.Minute)
	h.d.quota.CheckTimers()
	if rec := h.lease(); rec.State != protocol.LeasePaused || rec.PauseCause != PauseUsageCredits {
		t.Fatalf("lease = %s %q", rec.State, rec.PauseCause)
	}

	// The borrower's next request notices that they are off again.
	usage.body.Store(creditsBody(false, 20))
	h.clock.Advance(usageProbeCooldown + time.Second)
	h.wantServed("credits off again")
	if n := usage.probes.Load(); n > 4 {
		t.Errorf("%d probes", n)
	}
}

func TestUsageCreditsResumeRespectsReserve(t *testing.T) {
	t.Parallel()
	q, _ := NewQuotaEngine(nil, 25)
	if _, err := q.CreateLease(LeaseCreateParams{ID: "l", PeerID: "p", Mode: protocol.ModeProxy}); err != nil {
		t.Fatal(err)
	}
	q.ObserveCredits("claude", proxypolicy.CreditsOn, time.Time{})
	q.ObserveExternal("claude", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 80, ResetsAt: time.Now().Add(time.Hour)}})
	q.ObserveCredits("claude", proxypolicy.CreditsOff, time.Time{})
	if rec, _ := q.GetLease("l"); rec.State != protocol.LeasePaused || rec.PauseCause != PauseLenderReserve {
		t.Errorf("lease = %s %q", rec.State, rec.PauseCause)
	}
	// An answer asked for before credits were last seen on is out of date.
	asked := time.Now().Add(-time.Second)
	q.ObserveCredits("claude", proxypolicy.CreditsOn, time.Time{})
	q.ObserveCredits("claude", proxypolicy.CreditsOff, asked)
	if !q.CreditsBlock("claude") {
		t.Error("an older answer turned credits off")
	}
}

func TestUsageCreditsPauseSurvivesRestart(t *testing.T) {
	t.Parallel()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	q, _ := NewQuotaEngine(store, 25)
	if _, err := q.CreateLease(LeaseCreateParams{ID: "l", PeerID: "p", Mode: protocol.ModeProxy}); err != nil {
		t.Fatal(err)
	}
	q.ObserveCredits("claude", proxypolicy.CreditsOn, time.Time{})
	q, err := NewQuotaEngine(store, 25)
	if err != nil {
		t.Fatal(err)
	}
	if rec, _ := q.GetLease("l"); rec.PauseCause != PauseUsageCredits {
		t.Fatalf("after restart: %s %q", rec.State, rec.PauseCause)
	}
	q.ObserveCredits("claude", proxypolicy.CreditsOff, time.Time{})
	if rec, _ := q.GetLease("l"); rec.State != protocol.LeaseActive {
		t.Errorf("not resumed: %s %q", rec.State, rec.PauseCause)
	}
}

func TestUsageCreditsUnknown(t *testing.T) {
	h := newProxyHarness(t, nil)
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{fiveHourUsed: "0.10", weeklyUsedHdr: "0.20"}, strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	usage := useFakeUsage(h.d, "")
	h.wantRefusal("nothing known", proxypolicy.RefusalCredits)
	if h.lease().State != protocol.LeaseActive {
		t.Error("a failed check paused the lease")
	}

	usage.body.Store(creditsBody(false, 20))
	h.clock.Advance(usageProbeCooldown + time.Second)
	h.wantServed("credits off")

	// Checks start failing: the last answer holds for a while.
	usage.body.Store("")
	h.clock.Advance(creditsTrustAge - time.Minute)
	h.wantServed("recent answer")
	h.clock.Advance(freshReadingAge + time.Minute)
	h.wantRefusal("old answer, usage unknown", proxypolicy.RefusalCredits)

	// Fresh usage well below the limits is enough. Near one it is not.
	set := func(week float64) {
		h.d.quota.ObserveExternal("claude", proxypolicy.Windows{
			FiveHour: &proxypolicy.Window{UsedPct: 10}, SevenDay: &proxypolicy.Window{UsedPct: week},
		})
	}
	set(50)
	h.wantServed("old answer, room left")
	set(nearLimitPct)
	h.wantRefusal("old answer, near the limit", proxypolicy.RefusalCredits)
}

func TestUsageCreditsSeenInResponse(t *testing.T) {
	h := newProxyHarness(t, nil)
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{overageStatus: "allowed"}, strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	h.wantServed("the response that reports it")
	h.wantRefusal("the next request", proxypolicy.RefusalCredits)
}

// startStream opens a generation and returns once its first bytes arrived.
func (h *proxyHarness) startStream(leaseID string) io.ReadCloser {
	h.t.Helper()
	s := h.open(leaseID)
	body := borrowerBody("claude-haiku-4-5")
	fmt.Fprintf(s, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	_ = s.SetReadDeadline(time.Now().Add(5 * time.Second))
	first := make([]byte, 12)
	if _, err := io.ReadFull(s, first); err != nil || string(first) != "HTTP/1.1 200" {
		h.t.Fatalf("stream: %q %v", first, err)
	}
	return s
}

func TestUsageCreditsInUseStopsAccount(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowed=%t", allow), func(t *testing.T) {
			h := newProxyHarness(t, func(c *config.LenderConfig) { c.AllowUsageCredits = allow })
			other := h.conn.requestLease(protocol.LeaseRequest{RequestID: "second", Agent: "claude", Mode: protocol.ModeProxy, MaxHours: 1})
			if !other.Approved {
				t.Fatalf("second lease: %+v", other)
			}
			_, release := slowUpstream(h)
			defer release()
			a, b := h.startStream(h.leaseID), h.startStream(other.LeaseID)
			defer a.Close()
			defer b.Close()

			h.up.mu.Lock()
			h.up.handle = func(*http.Request, []byte) *http.Response {
				return respond(200, map[string]string{overageInUse: "true"}, strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
			}
			h.up.mu.Unlock()
			resp, _ := h.generate()
			if allow {
				release()
				for _, s := range []io.Reader{a, b} {
					if rest, _ := io.ReadAll(s); !strings.Contains(string(rest), "message_stop") {
						t.Errorf("cut although allowed: %q", rest)
					}
				}
				if resp.StatusCode != 200 || h.lease().State != protocol.LeaseActive {
					t.Errorf("status %d, lease %s", resp.StatusCode, h.lease().State)
				}
				return
			}
			if resp.StatusCode != 429 || resp.Header.Get(protocol.HeaderRefusal) != proxypolicy.RefusalCredits {
				t.Errorf("the charged request: %d", resp.StatusCode)
			}
			for _, s := range []io.Reader{a, b} {
				if rest, _ := io.ReadAll(s); strings.Contains(string(rest), "message_stop") {
					t.Error("a running request finished")
				}
			}
			for _, id := range []string{h.leaseID, other.LeaseID} {
				if rec, _ := h.d.quota.GetLease(id); rec.PauseCause != PauseUsageCredits {
					t.Errorf("lease %s: %s %q", id, rec.State, rec.PauseCause)
				}
			}
		})
	}
}

func TestWeeklyMarginStopsBeforeLimit(t *testing.T) {
	h := newProxyHarness(t, nil)
	week := "0.949"
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{
			fiveHourUsed: "0.10", weeklyUsedHdr: week,
			"Anthropic-Ratelimit-Unified-7d-Reset": fmt.Sprint(h.clock.Now().Add(48 * time.Hour).Unix()),
		}, strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	h.wantServed("first")
	week = "0.951"
	h.wantServed("below the margin")
	h.wantRefusal("inside the margin", proxypolicy.RefusalForbidden)
	// Usage can't have dropped before the reset, however old the reading.
	h.clock.Advance(time.Hour)
	h.wantRefusal("an hour later", proxypolicy.RefusalForbidden)
	r := UsageReading{SevenDay: &windowSnapshot{UsedPct: 95}}
	if reason, _ := h.d.quota.noQuotaReason(r); !strings.Contains(reason, "lending stops at 95% of the weekly limit") {
		t.Errorf("reason = %q", reason)
	}
}

func TestParallelRequestsNearWeeklyLimit(t *testing.T) {
	h := newProxyHarness(t, nil)
	h.d.proxy.slotWait = 5 * time.Second
	h.d.quota.ObserveExternal("claude", proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 10}, SevenDay: &proxypolicy.Window{UsedPct: 93},
	})
	var running, most, served, used atomic.Int32
	used.Store(93)
	h.up.handle = func(*http.Request, []byte) *http.Response {
		n := running.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		return respond(200, map[string]string{fiveHourUsed: "0.10", weeklyUsedHdr: fmt.Sprintf("0.%d", used.Add(1))},
			strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	// Two leases, each with every slot in use.
	other := h.conn.requestLease(protocol.LeaseRequest{RequestID: "second", Mode: protocol.ModeProxy, MaxHours: 1})
	if !other.Approved {
		t.Fatalf("second lease: %+v", other)
	}
	var wg sync.WaitGroup
	for i := range 2 * proxypolicy.MaxInFlight {
		id := h.leaseID
		if i%2 == 1 {
			id = other.LeaseID
		}
		s := h.open(id)
		wg.Go(func() {
			defer s.Close()
			body := borrowerBody("claude-haiku-4-5")
			fmt.Fprintf(s, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			if out, _ := io.ReadAll(s); strings.HasPrefix(string(out), "HTTP/1.1 200") {
				served.Add(1)
			}
		})
	}
	wg.Wait()
	// 93 -> 94 -> 95, then the margin stops the rest.
	if most.Load() != 1 || served.Load() != 2 || h.up.n() != 2 {
		t.Errorf("at once %d, served %d, upstream calls %d", most.Load(), served.Load(), h.up.n())
	}
}

func TestCodexCreditsPauseLease(t *testing.T) {
	t.Parallel()
	q, _ := NewQuotaEngine(nil, 25)
	for _, agent := range []string{"codex", "claude"} {
		if _, err := q.CreateLease(LeaseCreateParams{ID: agent, PeerID: "p", Agent: agent, Mode: protocol.ModeProxy}); err != nil {
			t.Fatal(err)
		}
	}
	d := &Server{quota: q}
	p := &apiProxy{d: d}
	d.proxy = p
	resp := respond(200, map[string]string{
		"X-Codex-Credits-Has-Credits": "true", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Used-Percent": "100",
	}, http.NoBody)
	c := responseCredits(proxypolicy.CodexUpstream(), resp, time.Now())
	if c != proxypolicy.CreditsInUse || !p.observeCredits("codex", c, time.Now(), nil) {
		t.Fatalf("credits = %d", c)
	}
	if rec, _ := q.GetLease("codex"); rec.PauseCause != PauseUsageCredits {
		t.Errorf("codex: %s %q", rec.State, rec.PauseCause)
	}
	if rec, _ := q.GetLease("claude"); rec.State != protocol.LeaseActive {
		t.Errorf("claude: %s %q", rec.State, rec.PauseCause)
	}
}
