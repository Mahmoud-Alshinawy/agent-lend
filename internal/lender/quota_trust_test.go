package lender

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func trustRule(rule config.AutoApprovePolicy) func(*config.Peer) {
	rule.Enabled = true
	return func(p *config.Peer) { p.AutoApprove = &rule }
}

// However many requests a trusted borrower sends at once, and on however many
// connections, what it gets without asking stays within the rule.
func TestTrust_ConcurrentRequestsShareTheLimit(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		rule config.AutoApprovePolicy
		req  protocol.LeaseRequest
	}{
		"5h":     {config.AutoApprovePolicy{MaxFiveHourPct: 30}, protocol.LeaseRequest{FiveHourPct: 10}},
		"weekly": {config.AutoApprovePolicy{MaxWeeklyPct: 30}, protocol.LeaseRequest{WeeklyPct: 10}},
		"hours":  {config.AutoApprovePolicy{MaxHours: 3}, protocol.LeaseRequest{MaxHours: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newServerHarness(t, harnessOpts{noLease: true})
			h.d.plat = &denyingPlatform{fakePlatform: h.plat}
			if err := h.editPeer(trustRule(tt.rule)); err != nil {
				t.Fatal(err)
			}
			tt.req.Agent, tt.req.Mode = "claude", protocol.ModeProxy
			if tt.req.MaxHours == 0 {
				tt.req.MaxHours = 0.1
			}
			conns := []*borrowerConn{h.conn, h.connect(), h.connect(), h.connect()}
			for i, bc := range conns {
				for j := range 2 {
					tt.req.RequestID = fmt.Sprint(i, "-", j)
					if err := bc.ctrl.WriteMessage(protocol.MsgLeaseRequest, tt.req.RequestID, tt.req); err != nil {
						t.Fatal(err)
					}
				}
			}
			approved := 0
			for _, bc := range conns {
				for range 2 {
					if a, _ := protocol.DecodePayload[protocol.LeaseApproval](bc.next(protocol.MsgLeaseApproval)); a.Approved {
						approved++
					}
				}
			}
			if approved != 3 {
				t.Errorf("%d leases without asking, want 3", approved)
			}
		})
	}
}

func TestTrust_RenewingStaysAutomaticUntilTheLimitIsUsed(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	deny := &denyingPlatform{fakePlatform: h.plat}
	h.d.plat = deny
	h.d.approvals.pause = 0
	if err := h.editPeer(trustRule(config.AutoApprovePolicy{MaxFiveHourPct: 10, MaxWeeklyPct: 20, MaxHours: 1})); err != nil {
		t.Fatal(err)
	}
	request := func(agent string) protocol.LeaseApproval {
		return h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", Agent: agent, Mode: protocol.ModeProxy, FiveHourPct: 10, WeeklyPct: 10, MaxHours: 1})
	}
	// finish ends a lease after it used some of its 5h cap.
	finish := func(id string, used float64) {
		t.Helper()
		q := h.d.quota
		q.mu.Lock()
		q.leases[id].UsedFiveHourPct = used
		q.leases[id].FiveHourResetsAt = h.clock.Now().Add(2 * time.Hour)
		q.mu.Unlock()
		if _, err := q.ReleaseLease(id, "done"); err != nil {
			t.Fatal(err)
		}
	}
	for i, step := range []struct{ used, cap5h float64 }{{0, 10}, {4, 10}, {5.5, 6}} {
		got := request("claude")
		rec, _ := h.d.quota.GetLease(got.LeaseID)
		if !got.Approved || rec.FiveHourCapPct != step.cap5h || deny.asked.Load() != 0 {
			t.Fatalf("lease %d = %+v with 5h cap %v, want %v; %d dialogs", i, got, rec.FiveHourCapPct, step.cap5h, deny.asked.Load())
		}
		// The first lease still runs, so another needs the lender.
		if i == 0 {
			if again := request("claude"); again.Approved || deny.asked.Load() != 1 {
				t.Fatalf("second running lease = %+v, %d dialogs", again, deny.asked.Load())
			}
			deny.asked.Store(0)
		}
		finish(got.LeaseID, step.used)
	}
	// 9.5% of 10% is used.
	if got := request("claude"); got.Approved || deny.asked.Load() != 1 {
		t.Errorf("request over the used limit = %+v, %d dialogs", got, deny.asked.Load())
	}
	// Once the window has reset, it starts again.
	h.clock.Advance(2*time.Hour + time.Minute)
	if got := request("claude"); !got.Approved || deny.asked.Load() != 1 {
		t.Errorf("request after the reset = %+v, %d dialogs", got, deny.asked.Load())
	}
}

func TestTrustRoom(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	in := func(d time.Duration) *time.Time { u := now.Add(d); return &u }
	running := func(change func(*LeaseRecord)) *LeaseRecord {
		r := &LeaseRecord{PeerID: "p", Agent: "claude", AutoApproved: true, State: protocol.LeaseActive, FiveHourCapPct: 6, WeeklyCapPct: 6, ExpiresAt: in(time.Hour)}
		if change != nil {
			change(r)
		}
		return r
	}
	ended := func(change func(*LeaseRecord)) *LeaseRecord {
		return running(func(r *LeaseRecord) {
			r.State, r.EndedAt = protocol.LeaseExpired, in(-time.Minute)
			change(r)
		})
	}
	rule := config.AutoApprovePolicy{Enabled: true, MaxHours: 2, MaxFiveHourPct: 10, MaxWeeklyPct: 10}
	for _, tt := range []struct {
		name  string
		lease *LeaseRecord
		ok    bool
		five  float64
	}{
		{"running", running(nil), false, 0},
		{"running, small", running(func(r *LeaseRecord) { r.FiveHourCapPct, r.WeeklyCapPct = 5, 5 }), true, 5},
		{"running, approved by hand", running(func(r *LeaseRecord) { r.AutoApproved = false }), true, 5},
		{"running, someone else's", running(func(r *LeaseRecord) { r.PeerID = "q" }), true, 5},
		{"running, other account", running(func(r *LeaseRecord) { r.Agent = "codex" }), true, 5},
		{"running, other account, too long", running(func(r *LeaseRecord) { r.Agent, r.ExpiresAt = "codex", in(2*time.Hour) }), false, 0},
		{"running without a cap", running(func(r *LeaseRecord) { r.FiveHourCapPct = 0 }), false, 0},
		{"ended unused", ended(func(*LeaseRecord) {}), true, 5},
		{"ended, window running", ended(func(r *LeaseRecord) { r.UsedFiveHourPct, r.FiveHourResetsAt = 7, now.Add(time.Hour) }), true, 3},
		{"ended, window over", ended(func(r *LeaseRecord) { r.UsedFiveHourPct, r.FiveHourResetsAt = 7, now.Add(-time.Second) }), true, 5},
		{"ended, window unknown", ended(func(r *LeaseRecord) { r.UsedFiveHourPct = 7 }), true, 3},
		{"ended long ago, window unknown", ended(func(r *LeaseRecord) { r.UsedFiveHourPct, r.EndedAt = 7, in(-6*time.Hour) }), true, 5},
		{"ended, limit used up", ended(func(r *LeaseRecord) { r.UsedFiveHourPct = 10 }), false, 0},
		{"ended, weekly used up", ended(func(r *LeaseRecord) { r.UsedWeeklyPct, r.EndedAt = 10, in(-6*24*time.Hour) }), false, 0},
		{"ended, use not measured", ended(func(r *LeaseRecord) { r.TokenUsage.Incomplete = 1 }), true, 4},
	} {
		e := &QuotaEngine{leases: map[string]*LeaseRecord{"x": tt.lease}}
		p := LeaseCreateParams{PeerID: "p", FiveHourCapPct: 5, WeeklyCapPct: 5, ExpiresAt: in(time.Hour), AutoApproveRule: &rule}
		if five, _, ok := e.trustRoomLocked(p, "claude", now); ok != tt.ok || ok && five != tt.five {
			t.Errorf("%s: 5h cap %v, %v; want %v, %v", tt.name, five, ok, tt.five, tt.ok)
		}
	}
	// A tiny request must not turn into a cap of 0, which means no cap.
	e := &QuotaEngine{leases: map[string]*LeaseRecord{"x": ended(func(r *LeaseRecord) { r.UsedFiveHourPct = 10 })}}
	if five, _, ok := e.trustRoomLocked(LeaseCreateParams{PeerID: "p", FiveHourCapPct: 1e-10, AutoApproveRule: &rule}, "claude", now); ok {
		t.Errorf("tiny request got a 5h cap of %v", five)
	}
}

type denyingPlatform struct {
	*fakePlatform
	asked atomic.Int32
}

func (p *denyingPlatform) RequestApproval(context.Context, platform.ApprovalRequest) (platform.ApprovalResult, error) {
	p.asked.Add(1)
	return platform.ApprovalResult{Outcome: platform.Denied}, nil
}
