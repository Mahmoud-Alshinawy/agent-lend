package lender

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// newCutHarness is a Codex plan with paid credits on and an uncapped lease, at
// used percent of both limits. probes counts the readings.
func newCutHarness(t *testing.T, used float64) (m *meteredProvider, id string, probes *atomic.Int32) {
	t.Helper()
	m = newMeteredProvider(t, "codex", "none", true)
	m.used, m.credits = used, true
	run := m.d.proxy.creds.run
	probes = &atomic.Int32{}
	m.d.proxy.creds.run = func(ctx context.Context, c refreshCmd) ([]byte, error) {
		probes.Add(1)
		return run(ctx, c)
	}
	id = m.conn.requestLease(protocol.LeaseRequest{RequestID: "uncapped", Agent: "codex", Mode: protocol.ModeProxy, MaxHours: 1}).LeaseID
	return m, id, probes
}

// cutPrompt sends a prompt whose reply ends in the middle.
func (m *meteredProvider) cutPrompt(id string, status int) {
	m.t.Helper()
	reply := m.up.handle
	m.up.handle = func(*http.Request, []byte) *http.Response {
		return respond(status, map[string]string{"Content-Type": "text/event-stream"}, strings.NewReader("data: {\"type\":\"response.in_progress\",\"response\":{}}\n\n"))
	}
	old := m.leaseID
	m.leaseID = id
	resp, body := m.do("POST", "/responses", nil, `{"model":"gpt-5","input":"hi"}`)
	m.leaseID, m.up.handle = old, reply
	if resp.StatusCode != status {
		m.t.Fatalf("cut prompt: %d %s", resp.StatusCode, body)
	}
	eventually(m.t, "the request to end", func() bool {
		m.d.quota.mu.Lock()
		defer m.d.quota.mu.Unlock()
		for _, h := range m.d.quota.holds["codex"] {
			if h.endedAt.IsZero() {
				return false
			}
		}
		return true
	})
}

func TestCutRequestDoesNotBlockNextPrompt(t *testing.T) {
	t.Parallel()
	for _, used := range []float64{20, 50, 60} {
		for _, status := range []int{200, 502} {
			t.Run(fmt.Sprintf("%g/%d", used, status), func(t *testing.T) {
				t.Parallel()
				m, id, probes := newCutHarness(t, used)
				m.d.proxy.slotWait = 30 * time.Second
				for range 3 {
					m.cutPrompt(id, status)
					m.clock.Advance(3 * time.Second)
					// Time passes while the prompt waits for a reading.
					done := make(chan struct{})
					go func() {
						for {
							select {
							case <-done:
								return
							case <-time.After(20 * time.Millisecond):
								m.clock.Advance(time.Second)
							}
						}
					}()
					m.cost = 0.1
					s := m.prompt(id)
					close(done)
					if s != 200 {
						t.Fatalf("the next prompt got %d", s)
					}
				}
				if n := probes.Load(); n > 5 {
					t.Errorf("%d readings", n)
				}
			})
		}
	}
}

// The next prompt is refused truthfully when it can't wait, and when the cut
// request really used the plan up.
func TestCutRequestRefusals(t *testing.T) {
	t.Parallel()
	m, id, probes := newCutHarness(t, 60)
	m.d.proxy.slotWait = 50 * time.Millisecond
	m.clock.Advance(usageProbeSoon)
	m.cutPrompt(id, 200)
	m.leaseID = id
	n := probes.Load()
	for range 5 {
		resp, body := m.do("POST", "/responses", nil, `{"model":"gpt-5","input":"hi"}`)
		if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "10" || strings.Contains(body, "could not be read") || !strings.Contains(body, "try again in 10 seconds") ||
			resp.Header.Get(protocol.HeaderRefusal) != proxypolicy.RefusalCredits {
			t.Fatalf("%d %q %s", resp.StatusCode, resp.Header.Get("Retry-After"), body)
		}
	}
	if probes.Load() != n {
		t.Errorf("%d readings that could not help", probes.Load()-n)
	}
	m.lenderWorks(5)
	m.clock.Advance(planSettle + time.Second)
	resp, body := m.do("POST", "/responses", nil, `{"model":"gpt-5","input":"hi"}`)
	if resp.StatusCode != 429 || !strings.Contains(body, "too large for what is left") {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	// Borrowers can't make the lender ask all the time.
	for range 10 {
		m.clock.Advance(time.Second)
		_, _ = m.do("POST", "/responses", nil, `{"model":"gpt-5","input":"hi"}`)
	}
	if probes.Load() > n+1 {
		t.Errorf("%d readings in 10 seconds", probes.Load()-n)
	}
}
