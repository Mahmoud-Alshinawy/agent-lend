package lender

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// A trusted friend that requests and releases leases in a loop.
func TestTrust_LeaseLoop(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	p := &hookPlatform{fakePlatform: h.plat, notes: make(chan platform.Notification, 1000), answer: func(context.Context) (platform.ApprovalResult, error) {
		return platform.ApprovalResult{Outcome: platform.Denied}, nil
	}}
	h.d.plat = p
	h.d.approvals.pause = 0
	if err := h.editPeer(trustRule(config.AutoApprovePolicy{MaxHours: 1})); err != nil {
		t.Fatal(err)
	}
	round := func() bool {
		got := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", Agent: "claude", Mode: protocol.ModeProxy, MaxHours: 1})
		if got.Approved {
			if _, err := h.d.quota.ReleaseLease(got.LeaseID, "done"); err != nil {
				t.Fatal(err)
			}
		}
		return got.Approved
	}
	for i := range maxAutoLeases {
		if !round() {
			t.Fatalf("lease %d was not automatic", i)
		}
	}
	if round() {
		t.Error("the loop went on without asking the lender")
	}
	h.plat.mu.Lock()
	body := h.plat.lastReq.Body
	h.plat.mu.Unlock()
	if !strings.Contains(body, askedTooMany) {
		t.Errorf("the dialog does not say why it is shown:\n%s", body)
	}
	if n := <-p.notes; !strings.Contains(n.Body, "Approved claude lease for") {
		t.Errorf("first notification = %q", n.Body)
	}
	if n := len(p.notes); n != 0 {
		t.Errorf("%d more notifications at once, want them merged", n)
	}
	// None is hidden: what was not shown yet is shown when the daemon stops.
	_ = h.d.Stop()
	if n := <-p.notes; !strings.Contains(n.Body, "Approved 29 more leases for") {
		t.Errorf("summary = %q", n.Body)
	}
	// Later it is automatic again.
	h.clock.Advance(autoLeaseWindow + time.Second)
	if h.d.quota.TooManyLeases(h.peerID) {
		t.Error("still too many leases after the window")
	}
}

func TestGrantNotices_MergesPerFriend(t *testing.T) {
	t.Parallel()
	shown := make(chan string, 20)
	g := newGrantNotices(func(body string) { shown <- body })
	g.pause = 200 * time.Millisecond
	next := func() string {
		select {
		case s := <-shown:
			return s
		case <-time.After(5 * time.Second):
			t.Fatal("no notification")
			return ""
		}
	}
	g.granted("a", "ann", "ann 1")
	g.granted("b", "ben", "ben 1")
	g.granted("a", "ann", "ann 2")
	g.granted("a", "ann", "ann 3")
	g.granted("b", "ben", "ben 2")
	got := []string{next(), next(), next(), next()}
	slices.Sort(got)
	want := []string{"Approved 2 more leases for ann. See agent-lend status.", "ann 1", "ben 1", "ben 2"}
	if !slices.Equal(got, want) {
		t.Errorf("shown = %q, want %q", got, want)
	}
	// After a quiet pause the next one is shown at once again.
	time.Sleep(3 * g.pause)
	g.granted("a", "ann", "ann 4")
	if s := next(); s != "ann 4" {
		t.Errorf("shown = %q", s)
	}
	g.stop()
}

func TestQuota_ForgetsOldEndedLeases(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	path := t.TempDir() + "/leases.json"
	open := func() *QuotaEngine {
		e, err := NewQuotaEngine(NewLeaseStore(path), 25, WithQuotaClock(clock.Now))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := open()
	rule := &config.AutoApprovePolicy{Enabled: true, MaxWeeklyPct: 10}
	create := func(id, peer string, life time.Duration, rule *config.AutoApprovePolicy) error {
		exp := clock.Now().Add(life)
		_, err := e.CreateLease(LeaseCreateParams{ID: id, PeerID: peer, Agent: "claude", Mode: protocol.ModeProxy, WeeklyCapPct: 4, AllowRollover: true, ExpiresAt: &exp, AutoApproveRule: rule})
		return err
	}
	end := func(id string) {
		t.Helper()
		if _, err := e.ReleaseLease(id, "done"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"active", "paused"} {
		if err := create(id, "other", 100*24*time.Hour, nil); err != nil {
			t.Fatal(err)
		}
	}
	e.leases["paused"].State, e.leases["paused"].PauseCause = protocol.LeasePaused, PauseLenderReserve
	if err := create("old friend", "quiet", time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	end("old friend")
	// This one used 9.5% of the 10% the friend may have in a week.
	if err := create("used", "p", time.Hour, rule); err != nil {
		t.Fatal(err)
	}
	e.leases["used"].UsedWeeklyPct = 9.5
	end("used")

	last := ""
	for i := range 300 {
		clock.Advance(5 * time.Minute)
		last = "loop-" + time.Duration(i).String()
		if err := create(last, "p", time.Hour, nil); err != nil {
			t.Fatal(err)
		}
		end(last)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(e.leases); n > keptEndedLeases+12+5 || info.Size() > 120<<10 {
		t.Errorf("%d leases in %d bytes after 300 rounds", n, info.Size())
	}
	for range 2 {
		for _, id := range []string{"active", "paused", "old friend", "used", last} {
			if _, ok := e.GetLease(id); !ok {
				t.Errorf("%s was forgotten", id)
			}
		}
		if err := create("over", "p", time.Hour, rule); err == nil {
			t.Error("the limit of the week was forgotten")
		}
		e = open() // and the same after a restart
	}
	clock.Advance(7 * 24 * time.Hour)
	if err := create("next week", "p", time.Hour, rule); err != nil {
		t.Errorf("a week later: %v", err)
	}
	if _, ok := e.GetLease("used"); ok {
		t.Error("a lease that counts for nothing any more was kept")
	}
}
