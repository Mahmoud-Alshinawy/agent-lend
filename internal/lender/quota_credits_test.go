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
	w, _ := proxypolicy.ParseClaudeUsage([]byte(`{"five_hour":{"utilization":108},"seven_day":{"utilization":-1}}`), time.Now())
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

func usageBody(five, week float64, extra string) string {
	return fmt.Sprintf(`{"five_hour":{"utilization":%g},"seven_day":{"utilization":%g},"extra_usage":{"is_enabled":true}%s}`, five, week, extra)
}

// reportUsage makes every reply carry usage headers, as fractions.
func (h *proxyHarness) reportUsage(five, week string) {
	h.up.mu.Lock()
	defer h.up.mu.Unlock()
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{fiveHourUsed: five, weeklyUsedHdr: week, overageStatus: "allowed"},
			strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
}

func (h *proxyHarness) secondLease() string {
	h.t.Helper()
	appr := h.conn.requestLease(protocol.LeaseRequest{RequestID: "second", Agent: "claude", Mode: protocol.ModeProxy, MaxHours: 1})
	if !appr.Approved {
		h.t.Fatalf("second lease: %+v", appr)
	}
	return appr.LeaseID
}

func (h *serverHarness) claudeEntry() AgentAvailability {
	h.t.Helper()
	list, err := h.d.LendableAgents(h.t.Context(), false)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, a := range list {
		if a.Name == "claude" {
			return a
		}
	}
	h.t.Fatal("claude is not listed")
	return AgentAvailability{}
}

func TestCreditsOnStillLends(t *testing.T) {
	h := newProxyHarness(t, nil)
	useFakeUsage(h.d, creditsBody(true, 20))
	h.reportUsage("0.10", "0.20")
	const note = "Paid credits are on. Borrowers can use only your plan's included usage; lending stops at 75% of the 5-hour limit and 90% of the weekly limit"
	if a := h.claudeEntry(); !a.Available || len(a.Modes) == 0 || !strings.Contains(a.Detail, note) || len(a.Fixes) != 0 {
		t.Errorf("catalog = %+v", a)
	}
	h.secondLease()
	h.plat.mu.Lock()
	body := h.plat.lastReq.Body
	h.plat.mu.Unlock()
	if !strings.Contains(body, note) {
		t.Errorf("dialog = %q", body)
	}
	for range 3 {
		h.wantServed("credits on, usage low")
	}
	if rec := h.lease(); rec.State != protocol.LeaseActive {
		t.Errorf("lease %s %q", rec.State, rec.PauseCause)
	}

	if notes := h.d.quota.CreditNotes(); len(notes) != 1 || !strings.HasPrefix(notes[0], "Claude: "+note) {
		t.Errorf("status notes = %q", notes)
	}

	// The lender opts in: `agent-lend config set` applies without a restart.
	h.d.configPath = filepath.Join(t.TempDir(), "lender.json")
	cfg := h.d.cfg
	cfg.AllowUsageCredits = true
	if err := config.SaveLenderConfig(h.d.configPath, cfg); err != nil {
		t.Fatal(err)
	}
	if a := h.claudeEntry(); !a.Available || !strings.Contains(a.Detail, "borrowers can cost you money") {
		t.Errorf("catalog after opting in = %+v", a)
	}
}

func TestPlanStopLines(t *testing.T) {
	const reserve, weekly = proxypolicy.RefusalReserve, proxypolicy.RefusalForbidden
	for _, tc := range []struct {
		name       string
		reserve    int
		credits    proxypolicy.Credits
		allow      bool
		five, week float64
		refused    string
	}{
		{"on, below the reserve", 25, proxypolicy.CreditsOn, false, 74, 20, ""},
		{"on, at the reserve", 25, proxypolicy.CreditsOn, false, 75, 20, reserve},
		{"on, low reserve, below the minimum", 5, proxypolicy.CreditsOn, false, 79, 20, ""},
		{"on, low reserve, at the minimum", 5, proxypolicy.CreditsOn, false, 80, 20, reserve},
		{"on, below the weekly line", 25, proxypolicy.CreditsOn, false, 10, 89, ""},
		{"on, at the weekly line", 25, proxypolicy.CreditsOn, false, 10, 90, weekly},
		{"unknown, low reserve", 5, proxypolicy.CreditsUnknown, false, 80, 20, reserve},
		{"unknown, weekly", 25, proxypolicy.CreditsUnknown, false, 10, 90, weekly},
		{"off, low reserve", 5, proxypolicy.CreditsOff, false, 94, 20, ""},
		{"off, at the low reserve", 5, proxypolicy.CreditsOff, false, 95, 20, reserve},
		{"off, weekly", 25, proxypolicy.CreditsOff, false, 10, 94, ""},
		{"off, at the weekly line", 25, proxypolicy.CreditsOff, false, 10, 95, weekly},
		{"allowed, low reserve", 5, proxypolicy.CreditsOn, true, 94, 20, ""},
		{"allowed, weekly", 25, proxypolicy.CreditsOn, true, 10, 94, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newProxyHarness(t, func(c *config.LenderConfig) { c.ReservePct, c.AllowUsageCredits = tc.reserve, tc.allow })
			extra := map[proxypolicy.Credits]string{
				proxypolicy.CreditsOn: `,"extra_usage":{"is_enabled":true}`, proxypolicy.CreditsOff: `,"extra_usage":null`,
			}[tc.credits]
			useFakeUsage(h.d, fmt.Sprintf(`{"five_hour":{"utilization":%g},"seven_day":{"utilization":%g}%s}`, tc.five, tc.week, extra))
			if tc.refused == "" {
				h.wantServed("below the line")
			} else {
				h.wantRefusal("at the line", tc.refused)
			}
		})
	}
}

// The lender works on the same account between two readings.
func TestLenderUseBetweenReadings(t *testing.T) {
	h := newProxyHarness(t, nil)
	usage := useFakeUsage(h.d, usageBody(60, 20, ""))
	h.wantServed("room left")
	usage.body.Store(usageBody(77, 20, ""))
	h.clock.Advance(planWatchAge + time.Second)
	h.wantRefusal("after the lender's own work", proxypolicy.RefusalReserve)
	if h.lease().PauseCause != PauseLenderReserve {
		t.Errorf("lease = %+v", h.lease())
	}
}

func TestPlanReadings(t *testing.T) {
	h := newProxyHarness(t, nil)
	usage := useFakeUsage(h.d, "")
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{fiveHourUsed: "0.10", weeklyUsedHdr: "0.20"}, strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	h.wantRefusal("nothing known", proxypolicy.RefusalCredits)
	if h.lease().State != protocol.LeaseActive {
		t.Error("a failed check paused the lease")
	}
	// The credit state stays unknown; the plan's usage is enough.
	reset := h.clock.Now().Add(4 * time.Hour)
	at := fmt.Sprintf(`"resets_at":%q`, reset.Format(time.RFC3339))
	usage.body.Store(`{"five_hour":{"utilization":10,` + at + `},"seven_day":{"utilization":20,` + at + `}}`)
	h.clock.Advance(usageProbeCooldown + time.Second)
	probes := usage.probes.Load()
	for range 5 {
		h.wantServed("usage known")
	}
	if n := usage.probes.Load() - probes; n > 1 {
		t.Errorf("%d probes for one reading", n)
	}

	// Well below the limits, failing checks are tolerated for a while.
	usage.body.Store("")
	h.clock.Advance(creditsTrustAge - time.Minute)
	h.wantServed("recent reading")
	h.clock.Advance(creditsTrustAge + time.Minute)
	h.wantRefusal("old reading", proxypolicy.RefusalCredits)

	// Close to one they are not.
	usage.body.Store(usageBody(65, 20, ""))
	h.clock.Advance(usageProbeCooldown + time.Second)
	h.wantServed("close, just read")
	usage.body.Store("")
	h.clock.Advance(planWatchAge + time.Second)
	h.wantRefusal("close, not read", proxypolicy.RefusalCredits)

	// Only one window is readable.
	usage.body.Store(`{"five_hour":{"utilization":66},"seven_day":"new shape"}`)
	h.clock.Advance(creditsTrustAge)
	h.wantRefusal("no weekly reading", proxypolicy.RefusalCredits)
}

func TestSavedReadingNeedsConfirming(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	engine := func() *QuotaEngine {
		q, err := NewQuotaEngine(store, 25, WithQuotaClock(clock.Now))
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	windows := proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 10}, SevenDay: &proxypolicy.Window{UsedPct: 10}}
	r := newPlanRequest("claude", "max", "claude-opus-4-8", []byte(`{"max_tokens":1000}`))
	q := engine()
	if _, err := q.CreateLease(LeaseCreateParams{ID: "l", PeerID: "p", Mode: protocol.ModeProxy}); err != nil {
		t.Fatal(err)
	}
	q.ObserveExternal("claude", windows)
	if h, a := q.beginPlan("claude", r, true, true); h == nil {
		t.Fatalf("before the restart: %+v", a)
	}
	clock.Advance(time.Second)
	q = engine()
	if h, a := q.beginPlan("claude", r, true, true); h != nil || a.state != planUnread || !strings.Contains(a.message, "try again") {
		t.Fatalf("after the restart: %+v", a)
	}
	q.ObserveExternal("claude", windows)
	if h, a := q.beginPlan("claude", r, true, true); h == nil {
		t.Fatalf("after a reading: %+v", a)
	}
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

func TestCreditsInUseStopsAccountUntilReset(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowed=%t", allow), func(t *testing.T) {
			h := newProxyHarness(t, func(c *config.LenderConfig) { c.AllowUsageCredits = allow })
			usage := useFakeUsage(h.d, usageBody(10, 20, ""))
			other := h.secondLease()
			_, release := slowUpstream(h)
			defer release()
			a, b := h.startStream(h.leaseID), h.startStream(other)
			defer a.Close()
			defer b.Close()

			reply := func(inUse string) {
				h.up.mu.Lock()
				defer h.up.mu.Unlock()
				h.up.handle = func(*http.Request, []byte) *http.Response {
					return respond(200, map[string]string{overageInUse: inUse}, strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
				}
			}
			reply("true")
			full := func(five float64, reset time.Duration) string {
				return fmt.Sprintf(`{"five_hour":{"utilization":%g,"resets_at":%q},"seven_day":{"utilization":40},"extra_usage":{"is_enabled":true}}`,
					five, h.clock.Now().Add(reset).Format(time.RFC3339))
			}
			usage.body.Store(full(100, 20*time.Minute))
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
			for _, id := range []string{h.leaseID, other} {
				if rec, _ := h.d.quota.GetLease(id); rec.PauseCause != PauseUsageCredits {
					t.Errorf("lease %s: %s %q", id, rec.State, rec.PauseCause)
				}
			}
			if st := h.d.proxyLeaseStatus(h.lease()); st.Reason != creditsInUseReason("claude") || st.ResetsAt != nil {
				t.Errorf("status = %+v", st)
			}

			// Still over the limit.
			reply("false")
			h.clock.Advance(usageProbeCooldown + time.Second)
			h.wantRefusal("limit still full", proxypolicy.RefusalCredits)
			// The limit reset. The daemon's timer notices, with nothing running.
			h.clock.Advance(20 * time.Minute)
			usage.body.Store(full(1, 5*time.Hour))
			h.d.checkCredits()
			eventually(t, "resume", func() bool { return h.lease().State == protocol.LeaseActive })
			h.wantServed("after the reset")
		})
	}
}

func TestCreditsPauseSurvivesRestart(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	store := NewLeaseStore(filepath.Join(t.TempDir(), "leases.json"))
	q, _ := NewQuotaEngine(store, 25, WithQuotaClock(clock.Now))
	if _, err := q.CreateLease(LeaseCreateParams{ID: "l", PeerID: "p", Mode: protocol.ModeProxy}); err != nil {
		t.Fatal(err)
	}
	q.ObserveCredits("claude", proxypolicy.CreditsInUse, time.Time{})
	if _, err := q.CreateLease(LeaseCreateParams{ID: "new", PeerID: "p", Mode: protocol.ModeProxy}); err != errUsageCreditsInUse {
		t.Errorf("new lease while charged: %v", err)
	}
	q, err := NewQuotaEngine(store, 25, WithQuotaClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	q.ObserveCredits("claude", proxypolicy.CreditsOn, time.Time{})
	if rec, _ := q.GetLease("l"); rec.PauseCause != PauseUsageCredits {
		t.Fatalf("after restart: %s %q", rec.State, rec.PauseCause)
	}
	clock.Advance(time.Second)
	q.ObserveExternal("claude", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 2}, SevenDay: &proxypolicy.Window{UsedPct: 30}})
	if rec, _ := q.GetLease("l"); rec.State != protocol.LeaseActive {
		t.Errorf("not resumed: %s %q", rec.State, rec.PauseCause)
	}
}

// A charge that no limit explains would repeat with every try.
func TestModelChargedBelowLimits(t *testing.T) {
	h := newProxyHarness(t, nil)
	useFakeUsage(h.d, usageBody(10, 20, ""))
	charge := "true"
	h.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(200, map[string]string{overageInUse: charge}, strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	h.generate()
	charge = "false"
	h.clock.Advance(usageProbeCooldown + time.Second)
	h.wantRefusal("the same model", proxypolicy.RefusalCredits)
	if resp, body := h.do("POST", "/v1/messages", borrowerHeaders, borrowerBody("claude-sonnet-4-5")); resp.StatusCode != 200 {
		t.Errorf("another model: %d %s", resp.StatusCode, body)
	}
}

func TestModelWeeklyLimit(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	q, _ := NewQuotaEngine(nil, 25, WithQuotaClock(clock.Now))
	read := func(body string) {
		clock.Advance(time.Minute)
		w, models := proxypolicy.ParseClaudeUsage([]byte(body), clock.Now())
		q.observeModelLimits("claude", models, clock.Now(), true)
		q.ObserveExternal("claude", w)
	}
	try := func(model string) planAnswer {
		h, a := q.beginPlan("claude", newPlanRequest("claude", "max", model, []byte(`{"max_tokens":32000}`)), true, true)
		if h != nil {
			q.endPlan(h, 0)
		}
		return a
	}
	row := func(percent string) string {
		return usageBody(10, 20, `,"limits":[7,{"kind":"surprise"},{"kind":"weekly_scoped",`+percent+`"scope":{"model":{"display_name":"Fable"}}}]`)
	}
	for _, tc := range []struct {
		body  string
		fable planState
	}{
		{row(`"percent":89,`), planOK},
		{row(`"percent":90,`), planStop},
		{row(``), planUnread},
		{usageBody(10, 20, ""), planUnread},
	} {
		read(tc.body)
		if a := try("claude-fable-5"); a.state != tc.fable {
			t.Errorf("%s: fable %+v", tc.body, a)
		}
		if a := try("claude-opus-4-8"); a.state != planOK {
			t.Errorf("%s: opus %+v", tc.body, a)
		}
	}
	q.ObserveCredits("claude", proxypolicy.CreditsOff, time.Time{})
	if a := try("claude-fable-5"); a.state != planOK {
		t.Errorf("credits off: %+v", a)
	}
}

func TestCodexCreditsDoNotBlockLending(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	q, _ := NewQuotaEngine(nil, 25, WithQuotaClock(clock.Now))
	for _, agent := range []string{"codex", "claude"} {
		if _, err := q.CreateLease(LeaseCreateParams{ID: agent, PeerID: "p", Agent: agent, Mode: protocol.ModeProxy}); err != nil {
			t.Fatal(err)
		}
	}
	d := &Server{quota: q}
	p := &apiProxy{d: d}
	d.proxy = p
	reply := func(week int) (*http.Response, proxypolicy.Credits) {
		resp := respond(200, map[string]string{
			"X-Codex-Credits-Has-Credits": "true", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Used-Percent": fmt.Sprint(week),
		}, http.NoBody)
		q.ObserveExternal("codex", proxypolicy.ParseCodexHeaders(resp.Header, clock.Now()))
		return resp, responseCredits(proxypolicy.CodexUpstream(), resp, clock.Now())
	}
	_, c := reply(40)
	if c != proxypolicy.CreditsOn || p.observeCredits("codex", "gpt-5.5", c, clock.Now(), nil) {
		t.Fatalf("credits = %d", c)
	}
	r := newPlanRequest("codex", "plus", "gpt-5.5", []byte(`{}`))
	if h, a := q.beginPlan("codex", r, true, true); h == nil {
		t.Fatalf("weekly-only plan with credits: %+v", a)
	} else {
		q.endPlan(h, 0)
	}
	reply(90)
	if h, a := q.beginPlan("codex", r, true, true); h != nil || a.state != planStop {
		t.Errorf("at the weekly line: %+v", a)
	}
	_, c = reply(100)
	if c != proxypolicy.CreditsInUse || !p.observeCredits("codex", "gpt-5.5", c, clock.Now(), nil) {
		t.Fatalf("credits = %d", c)
	}
	if rec, _ := q.GetLease("codex"); rec.PauseCause != PauseUsageCredits {
		t.Errorf("codex: %s %q", rec.State, rec.PauseCause)
	}
	if rec, _ := q.GetLease("claude"); rec.State != protocol.LeaseActive {
		t.Errorf("claude: %s %q", rec.State, rec.PauseCause)
	}
}

func TestCreditStateMovesStopLine(t *testing.T) {
	t.Parallel()
	q, _ := NewQuotaEngine(nil, 5)
	if _, err := q.CreateLease(LeaseCreateParams{ID: "l", PeerID: "p", Mode: protocol.ModeProxy}); err != nil {
		t.Fatal(err)
	}
	want := func(what string, cause PauseCause) {
		t.Helper()
		if rec, _ := q.GetLease("l"); rec.PauseCause != cause {
			t.Errorf("%s: %s %q", what, rec.State, rec.PauseCause)
		}
	}
	q.ObserveExternal("claude", proxypolicy.Windows{FiveHour: &proxypolicy.Window{UsedPct: 85, ResetsAt: time.Now().Add(time.Hour)}})
	want("unknown", PauseLenderReserve)
	q.ObserveCredits("claude", proxypolicy.CreditsOff, time.Time{})
	want("off", PauseNone)
	q.ObserveCredits("claude", proxypolicy.CreditsOn, time.Time{})
	want("on", PauseLenderReserve)
	// An answer asked for before credits were last seen on is out of date.
	q.ObserveCredits("claude", proxypolicy.CreditsOff, time.Now().Add(-time.Minute))
	want("older answer", PauseLenderReserve)
	q.SetAllowCredits(true)
	want("allowed", PauseNone)
}

func TestWeeklyMarginStopsBeforeLimit(t *testing.T) {
	h := newProxyHarness(t, nil)
	h.d.quota.ObserveCredits("claude", proxypolicy.CreditsOff, time.Time{})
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
	if reason, _ := h.d.quota.noQuotaReason("claude", r); !strings.Contains(reason, "lending stops at 95% of the weekly limit") {
		t.Errorf("reason = %q", reason)
	}
}

func TestParallelRequestsNearLimit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		credits      proxypolicy.Credits
		live         bool
		start, serve int32
	}{
		// 93 -> 94 -> 95, then the margin stops the rest.
		{"credits off", proxypolicy.CreditsOff, false, 93, 2},
		{"credits on", proxypolicy.CreditsOn, true, 87, 3},
	} {
		t.Run(tc.name, func(t *testing.T) { testParallelNearLimit(t, tc.credits, tc.live, tc.start, tc.serve) })
	}
}

func testParallelNearLimit(t *testing.T, credits proxypolicy.Credits, live bool, start, serve int32) {
	h := newProxyHarness(t, nil)
	if live {
		useFakeUsage(h.d, usageBody(10, float64(start), ""))
	}
	h.d.quota.ObserveCredits("claude", credits, time.Time{})
	h.d.proxy.slotWait = 5 * time.Second
	h.d.quota.ObserveExternal("claude", proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: 10}, SevenDay: &proxypolicy.Window{UsedPct: float64(start)},
	})
	var running, most, served, used atomic.Int32
	used.Store(start)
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
	if most.Load() != 1 || served.Load() != serve || h.up.n() != int(serve) {
		t.Errorf("at once %d, served %d, upstream calls %d", most.Load(), served.Load(), h.up.n())
	}
}
