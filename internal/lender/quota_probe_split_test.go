package lender

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// meteredProvider is a provider account whose usage rises with each request.
// headers says how much of a request its own reply already shows.
type meteredProvider struct {
	*proxyHarness
	agent   string
	headers string // "none", "input" or "all"
	tokens  bool   // replies report what the request really cost, not almost nothing
	mu      sync.Mutex
	used    float64 // percent of both windows
	cost    float64
	credits bool // Codex only
	reset   time.Time
}

func newMeteredProvider(t *testing.T, agent, headers string, tokens bool) *meteredProvider {
	t.Helper()
	m := &meteredProvider{agent: agent, headers: headers, tokens: tokens, used: 10, cost: 3}
	if agent == "codex" {
		reg := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewCodex(), res: installed("codex")})
		m.proxyHarness = &proxyHarness{serverHarness: newServerHarness(t, harnessOpts{
			adapters: reg, lease: protocol.LeaseRequest{Agent: "codex", Mode: protocol.ModeProxy, WeeklyPct: 90, FiveHourPct: 90},
		}), up: &fakeUpstream{}}
		m.d.proxy.creds.readFile = func(string) ([]byte, error) { return []byte(`{"tokens":{"access_token":"fake-token"}}`), nil }
		m.d.proxy.client.Transport = m.up
		m.d.proxy.creds.run = func(context.Context, refreshCmd) ([]byte, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			w := func(mins int) string {
				return fmt.Sprintf(`{"usedPercent":%g,"windowDurationMins":%d,"resetsAt":%d}`, m.used, mins, m.reset.Unix())
			}
			return fmt.Appendf(nil, `{"id":2,"result":{"rateLimits":{"limitId":"codex","credits":{"hasCredits":%t,"unlimited":false},"primary":%s,"secondary":%s}}}`, m.credits, w(300), w(10080)), nil
		}
		m.d.proxy.liveProbes = true
	} else {
		m.proxyHarness = newProxyHarness(t, nil)
		next := m.up
		m.d.proxy.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "usage.test" {
				return next.RoundTrip(r)
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			at := m.reset.Format(time.RFC3339)
			return respond(200, nil, strings.NewReader(fmt.Sprintf(
				`{"five_hour":{"utilization":%g,"resets_at":%q},"seven_day":{"utilization":%g,"resets_at":%q},"extra_usage":null}`, m.used, at, m.used, at))), nil
		})
		m.d.proxy.liveProbes, m.d.proxy.claudeUsageURL = true, "https://usage.test"
	}
	m.reset = m.clock.Now().Add(4 * time.Hour).Truncate(time.Second)
	m.up.handle = m.reply
	return m
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (m *meteredProvider) reply(*http.Request, []byte) *http.Response {
	m.mu.Lock()
	defer m.mu.Unlock()
	shown := m.used + map[string]float64{"none": 0, "input": 2, "all": 3}[m.headers]*m.cost/3
	m.used += m.cost
	input, output := 3, 4
	if m.tokens { // two thirds of the cost is input
		size := planClaudeMeasured
		if m.agent == "codex" {
			size = planCodexTokens
		}
		input = int(float64(size) * m.cost * 2 / 300)
		output = int(float64(size) * m.cost / 300 / 5)
	}
	if m.agent == "codex" {
		at := fmt.Sprint(m.reset.Unix())
		return respond(200, map[string]string{
			"Content-Type": "text/event-stream", "X-Codex-Credits-Has-Credits": fmt.Sprint(m.credits),
			"X-Codex-Primary-Window-Minutes": "300", "X-Codex-Primary-Used-Percent": fmt.Sprint(shown), "X-Codex-Primary-Reset-At": at,
			"X-Codex-Secondary-Window-Minutes": "10080", "X-Codex-Secondary-Used-Percent": fmt.Sprint(shown), "X-Codex-Secondary-Reset-At": at,
		}, strings.NewReader(fmt.Sprintf("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":%d,\"output_tokens\":%d}}}\n\n", input, output)))
	}
	used := fmt.Sprintf("%.4f", shown/100)
	return respond(200, map[string]string{
		fiveHourUsed: used, weeklyUsedHdr: used, overageStatus: "rejected",
		"Anthropic-Ratelimit-Unified-5h-Reset": fmt.Sprint(m.reset.Unix()), "Anthropic-Ratelimit-Unified-7d-Reset": fmt.Sprint(m.reset.Unix()),
	}, strings.NewReader(fmt.Sprintf(`{"type":"message","usage":{"input_tokens":%d,"output_tokens":%d}}`, input, output)))
}

// lenderWorks is the lender using the account.
func (m *meteredProvider) lenderWorks(pct float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used += pct
}

// prompt sends one generation on a lease and waits until it is counted.
func (m *meteredProvider) prompt(leaseID string) int {
	m.t.Helper()
	before, _ := m.d.quota.GetLease(leaseID)
	old := m.leaseID
	m.leaseID = leaseID
	defer func() { m.leaseID = old }()
	path, body := "/v1/messages", borrowerBody("claude-opus-4-8")
	if m.agent == "codex" {
		path, body = "/responses", `{"model":"gpt-5","input":"hi"}`
	}
	resp, _ := m.do("POST", path, borrowerHeaders, body)
	if resp.StatusCode == 200 {
		eventually(m.t, "accounting", func() bool {
			r, _ := m.d.quota.GetLease(leaseID)
			return r.TokenUsage.Requests > before.TokenUsage.Requests
		})
	}
	return resp.StatusCode
}

// askForLease makes the borrower request a lease, which reads the account.
func (m *meteredProvider) askForLease(n int) string {
	m.t.Helper()
	return m.conn.requestLease(protocol.LeaseRequest{RequestID: fmt.Sprint("again-", n), Agent: m.agent, Mode: protocol.ModeProxy, MaxHours: 1, WeeklyPct: 90, FiveHourPct: 90}).LeaseID
}

func (m *meteredProvider) counted(ids ...string) (five, week float64) {
	for _, id := range ids {
		r, _ := m.d.quota.GetLease(id)
		five, week = five+r.UsedFiveHourPct, week+r.UsedWeeklyPct
	}
	return five, week
}

func eachProvider(t *testing.T, run func(t *testing.T, m *meteredProvider)) {
	for _, agent := range []string{"claude", "codex"} {
		for _, headers := range []string{"none", "input", "all"} {
			for _, tokens := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/tokens=%t", agent, headers, tokens), func(t *testing.T) {
					t.Parallel()
					run(t, newMeteredProvider(t, agent, headers, tokens))
				})
			}
		}
	}
}

// Asking for leases between prompts must not hide what the prompts used.
func TestLeaseRequestsDoNotEraseUsage(t *testing.T) {
	t.Parallel()
	for _, asks := range []bool{false, true} { // false is the control
		t.Run(fmt.Sprintf("asks=%t", asks), func(t *testing.T) {
			t.Parallel()
			eachProvider(t, func(t *testing.T, m *meteredProvider) {
				m.askForLease(0) // the account is read before the first prompt
				for i := range 5 {
					if s := m.prompt(m.leaseID); s != 200 {
						t.Fatalf("prompt %d: %d", i, s)
					}
					m.clock.Advance(61 * time.Second)
					if asks {
						m.askForLease(i + 1)
					}
					m.clock.Advance(59 * time.Second)
				}
				five, week := m.counted(m.leaseID)
				if five < 12-1e-6 || week < 12-1e-6 || five > 15+1e-6 || week > 15+1e-6 {
					t.Errorf("counted %.2f%% and %.2f%% of 15%%", five, week)
				}
				if (m.headers == "all" || asks && m.tokens) && math.Abs(five-15) > 0.01 {
					t.Errorf("counted %.2f%% of 15%%, all of it seen", five)
				}
			})
		})
	}
}

// The lender uses 2% after each of four 3% prompts. Without any probe, 15% is
// counted for the 12%.
func TestLenderUseNotChargedByProbes(t *testing.T) {
	t.Parallel()
	eachProvider(t, func(t *testing.T, m *meteredProvider) {
		m.askForLease(0)
		for i := range 4 {
			m.prompt(m.leaseID)
			m.clock.Advance(time.Minute)
			m.lenderWorks(2)
			m.clock.Advance(time.Second)
			m.askForLease(i + 1)
			m.clock.Advance(59 * time.Second)
		}
		// Long after the last prompt, all use is the lender's.
		m.clock.Advance(20 * time.Minute)
		m.lenderWorks(5)
		m.askForLease(10)
		five, week := m.counted(m.leaseID)
		// What the readings of the four prompts add up to.
		most := map[string]float64{"none": 15, "input": 17, "all": 18}[m.headers]
		if five < 12-1e-6 || five > most+1e-6 || week < 12-1e-6 || week > most+1e-6 {
			t.Errorf("counted %.2f%% and %.2f%% for 12%%, without probes %g%%", five, week, most)
		}
	})
}

// A lease request during a long generation must not hide its use either.
func TestLeaseRequestDuringGeneration(t *testing.T) {
	t.Parallel()
	for _, tokens := range []bool{true, false} {
		t.Run(fmt.Sprintf("tokens=%t", tokens), func(t *testing.T) {
			t.Parallel()
			m := newMeteredProvider(t, "claude", "none", tokens)
			m.askForLease(0)
			reply := m.up.handle
			for i := range 3 {
				m.up.handle = func(r *http.Request, b []byte) *http.Response {
					resp := reply(r, b) // the account shows the use while the reply runs
					m.clock.Advance(61 * time.Second)
					m.askForLease(i + 1)
					return resp
				}
				m.prompt(m.leaseID)
				m.clock.Advance(time.Minute)
			}
			if five, _ := m.counted(m.leaseID); five < 6-1e-6 || five > 9.01 || tokens && five < 8.99 {
				t.Errorf("counted %.2f%% of 9%%", five)
			}
		})
	}
}

// Two friends share the account, one of them using three times as much.
func TestProbesSplitBetweenFriends(t *testing.T) {
	t.Parallel()
	for _, headers := range []string{"none", "input", "all"} {
		t.Run(headers, func(t *testing.T) {
			t.Parallel()
			m := newMeteredProvider(t, "claude", headers, true)
			other := m.askForLease(0)
			for i := range 4 {
				m.cost = 3
				m.prompt(m.leaseID)
				m.clock.Advance(61 * time.Second)
				m.askForLease(2*i + 1)
				m.cost = 1
				m.prompt(other)
				m.clock.Advance(61 * time.Second)
				m.askForLease(2*i + 2)
			}
			a, _ := m.counted(m.leaseID)
			b, _ := m.counted(other)
			if math.Abs(a-12) > 0.6 || math.Abs(b-4) > 0.6 {
				t.Errorf("counted %.2f%% and %.2f%%, want about 12%% and 4%%", a, b)
			}
		})
	}
}

// Prompts further apart than a fresh reading still count.
func TestSlowPromptsAreCounted(t *testing.T) {
	t.Parallel()
	for _, headers := range []string{"none", "input", "all"} {
		t.Run(headers, func(t *testing.T) {
			t.Parallel()
			m := newMeteredProvider(t, "claude", headers, true)
			m.askForLease(0)
			for range 5 {
				m.prompt(m.leaseID)
				m.clock.Advance(7 * time.Minute)
			}
			if five, _ := m.counted(m.leaseID); five < 11.9 || five > 15.1 {
				t.Errorf("counted %.2f%% of 15%%", five)
			}
		})
	}
}

// What a window owed ends with the window.
func TestProbeAfterResetChargesNothing(t *testing.T) {
	t.Parallel()
	m := newMeteredProvider(t, "claude", "none", true)
	m.askForLease(0)
	m.prompt(m.leaseID)
	m.clock.Advance(4*time.Hour + time.Minute)
	m.mu.Lock()
	m.used, m.reset = 1, m.clock.Now().Add(5*time.Hour).Truncate(time.Second)
	m.mu.Unlock()
	id := m.askForLease(1) // the weekly reset ended the first lease
	m.lenderWorks(4)
	m.clock.Advance(61 * time.Second)
	m.askForLease(2)
	for _, l := range []string{m.leaseID, id} {
		if r, _ := m.d.quota.GetLease(l); r.UsedFiveHourPct > 1e-6 && !r.IsTerminal() {
			t.Errorf("%+v", r)
		}
	}
}

// A percentage cap stops the lease whatever the headers say.
func TestCapHoldsDespiteLeaseRequests(t *testing.T) {
	t.Parallel()
	for _, headers := range []string{"none", "input", "all"} {
		t.Run(headers, func(t *testing.T) {
			t.Parallel()
			m := newMeteredProvider(t, "claude", headers, true)
			id := m.conn.requestLease(protocol.LeaseRequest{RequestID: "capped", Agent: "claude", Mode: protocol.ModeProxy, MaxHours: 1, FiveHourPct: 10}).LeaseID
			start, served := m.used, 0
			for i := range 8 {
				if m.prompt(id) == 200 {
					served++
				}
				m.clock.Advance(61 * time.Second)
				m.askForLease(i)
				m.clock.Advance(time.Second)
			}
			if m.used-start > 12+1e-6 || served != 4 {
				t.Errorf("a 10%% cap let %g%% through in %d prompts", m.used-start, served)
			}
		})
	}
}
