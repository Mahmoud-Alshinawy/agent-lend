package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// A friend that ended many leases must not make the lender's commands fail.
func TestStatusAndRevoke_AfterManyEndedLeases(t *testing.T) {
	t.Parallel()
	for _, ended := range []int{3, 600} {
		t.Run(fmt.Sprint(ended), func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			if err := h.paths.EnsureDirs(); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			expires := now.Add(time.Hour)
			leases := []lender.LeaseRecord{{ID: "lease-running", PeerID: "p", Agent: "claude", Mode: protocol.ModeProxy, State: protocol.LeaseActive, CreatedAt: now.Add(-time.Hour), ExpiresAt: &expires}}
			for i := range ended {
				leases = append(leases, lender.LeaseRecord{ID: fmt.Sprintf("lease-%024d", i), PeerID: "p", Agent: "claude", Mode: protocol.ModeProxy, State: protocol.LeaseReleased, CreatedAt: now, EndedAt: &now})
			}
			if err := lender.NewLeaseStore(h.paths.LeasesPath()).Save(leases); err != nil {
				t.Fatal(err)
			}
			startTestLender(t, h)
			if code := h.run(t, "", "status"); code != exitOK || !strings.Contains(h.stdout.String(), "lease-running") {
				t.Errorf("status = %d\n%s%.300s", code, h.stderr.String(), h.stdout.String())
			}
			var overview struct {
				Daemon struct {
					Running bool `json:"running"`
				} `json:"daemon"`
			}
			h.apiJSON(t, &overview, "api", "overview", "--skip-doctor")
			if !overview.Daemon.Running {
				t.Error("overview says the daemon is not running")
			}
			if code := h.run(t, "", "revoke"); code != exitOK || !strings.Contains(h.stdout.String(), "Revoked lease lease-running") {
				t.Errorf("revoke = %d\n%s%s", code, h.stderr.String(), h.stdout.String())
			}
		})
	}
}
