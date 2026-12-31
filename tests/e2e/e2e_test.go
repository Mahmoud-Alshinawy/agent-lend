package e2e

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const stepTimeout = 15 * time.Second

type world struct {
	lenderPaths   config.Paths
	borrowerPaths config.Paths
	plat          *fakePlatform
	daemon        *daemon.Daemon
}

// join pairs the borrower through the daemon's control channel and returns
// the saved lender record.
func (w *world) join(t *testing.T) config.Peer {
	t.Helper()
	ctx := context.Background()
	resp, err := daemon.Call(ctx, w.lenderPaths, daemon.ControlRequest{Op: daemon.OpPair})
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	info := resp.Pair
	if info.LAN != w.daemon.Addr() || info.SPKIPin != w.daemon.SPKIPin() {
		t.Fatalf("pair info %+v does not match daemon %s %s", info, w.daemon.Addr(), w.daemon.SPKIPin())
	}
	ep := borrower.Endpoints{LAN: info.LAN, SPKIPin: info.SPKIPin}
	peer, err := borrower.Join(ctx, ep, info.Code, "borrower-laptop", "", borrower.DialOptions{})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if peer.Name != "lender-box" || peer.Token == "" {
		t.Fatalf("joined peer = %+v", peer)
	}
	if _, err := borrower.Join(ctx, ep, info.Code, "intruder", "", borrower.DialOptions{}); err == nil {
		t.Fatal("pairing code was accepted twice")
	}
	if err := borrower.SaveLender(w.borrowerPaths.PeersPath(), peer); err != nil {
		t.Fatal(err)
	}
	return peer
}

// awaitEvent reads borrower notifications until one matches.
func awaitEvent(t *testing.T, conn *borrower.Conn, typ protocol.MessageType, leaseID string) protocol.Envelope {
	t.Helper()
	timeout := time.After(stepTimeout)
	for {
		select {
		case env, ok := <-conn.Events():
			if !ok {
				t.Fatalf("connection closed while waiting for %s", typ)
			}
			if env.Type != typ {
				continue
			}
			switch typ {
			case protocol.MsgLeaseRevoke:
				if m, _ := protocol.DecodePayload[protocol.LeaseRevoke](env); m.LeaseID == leaseID {
					return env
				}
			case protocol.MsgLeasePause:
				if m, _ := protocol.DecodePayload[protocol.LeasePause](env); m.LeaseID == leaseID {
					return env
				}
			case protocol.MsgLeaseUsage:
				if m, _ := protocol.DecodePayload[protocol.LeaseStatus](env); m.LeaseID == leaseID {
					return env
				}
			}
		case <-timeout:
			t.Fatalf("no %s for %s", typ, leaseID)
		}
	}
}

func (w *world) leaseState(leaseID string) protocol.LeaseState {
	rec, _ := w.daemon.Quota().GetLease(leaseID)
	return rec.State
}

// lenderUsage reports the lender's own use of its Claude account.
func (w *world) lenderUsage(fiveHourPct float64, fiveHourReset time.Time, weeklyPct float64, weeklyReset time.Time) {
	w.daemon.Quota().ObserveExternal("claude", proxypolicy.Windows{
		FiveHour: &proxypolicy.Window{UsedPct: fiveHourPct, ResetsAt: fiveHourReset},
		SevenDay: &proxypolicy.Window{UsedPct: weeklyPct, ResetsAt: weeklyReset},
	})
}

func TestEndToEnd(t *testing.T) {
	base := runtime.NumGoroutine()
	now := time.Now().UTC()
	fiveHourReset := now.Add(4 * time.Hour).Truncate(time.Second)
	weeklyReset := now.Add(72 * time.Hour).Truncate(time.Second)
	up := &e2eUpstream{reset: fiveHourReset}
	w, peer, _ := proxyWorld(t, up, noAdapters)
	ctx := context.Background()

	conn, err := borrower.Connect(ctx, peer, borrower.DialOptions{})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	request := func(r protocol.LeaseRequest) (protocol.LeaseApproval, error) {
		r.Agent, r.Mode, r.MaxHours = "claude", protocol.ModeProxy, 1
		return conn.RequestLease(ctx, r)
	}

	leaseA, err := request(protocol.LeaseRequest{WeeklyPct: 50, FiveHourPct: 40})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if body := w.plat.lastRequest().Body; !strings.Contains(body, "borrower-laptop") || !strings.Contains(body, "50.0%") {
		t.Errorf("lender approval dialog body = %q", body)
	}
	if leaseA.ExpiresAt == nil || time.Until(*leaseA.ExpiresAt) > time.Hour+time.Minute {
		t.Errorf("lease expiry %v not bounded by --hours 1", leaseA.ExpiresAt)
	}
	proxyA := leaseProxy(t, conn, leaseA.LeaseID, proxypolicy.WireAnthropic)

	t.Run("lease outlives the borrower's proxy", func(t *testing.T) {
		px := leaseProxy(t, conn, leaseA.LeaseID, proxypolicy.WireAnthropic)
		claudeGeneration(t, px, http.StatusOK)
		_ = px.Close()
		if st := w.leaseState(leaseA.LeaseID); st != protocol.LeaseActive {
			t.Errorf("lease state after the CLI exited = %s, want active", st)
		}
	})

	t.Run("5h reserve pauses then resumes", func(t *testing.T) {
		// 80% of the 5h window used crosses the 25% lender reserve.
		w.lenderUsage(80, fiveHourReset, 20, weeklyReset)
		if st := w.leaseState(leaseA.LeaseID); st != protocol.LeasePaused {
			t.Fatalf("lease state = %s, want paused", st)
		}
		awaitEvent(t, conn, protocol.MsgLeasePause, leaseA.LeaseID)
		claudeGeneration(t, proxyA, http.StatusTooManyRequests)

		// A new 5h window resumes the lease.
		fiveHourReset = fiveHourReset.Add(5 * time.Hour)
		up.setReset(fiveHourReset)
		w.lenderUsage(1, fiveHourReset, 20, weeklyReset)
		if st := w.leaseState(leaseA.LeaseID); st != protocol.LeaseActive {
			t.Fatalf("lease state after new window = %s, want active", st)
		}
		claudeGeneration(t, proxyA, http.StatusOK)
	})

	var leaseB protocol.LeaseApproval
	t.Run("weekly reset stops a lease unless rollover was allowed", func(t *testing.T) {
		var err error
		leaseB, err = request(protocol.LeaseRequest{WeeklyPct: 50, AllowRollover: true})
		if err != nil {
			t.Fatal(err)
		}
		w.lenderUsage(1, fiveHourReset, 0, weeklyReset.Add(7*24*time.Hour))
		awaitEvent(t, conn, protocol.MsgLeaseRevoke, leaseA.LeaseID)
		if st := w.leaseState(leaseA.LeaseID); st != protocol.LeaseExpired {
			t.Errorf("lease A = %s, want expired at weekly reset", st)
		}
		if st := w.leaseState(leaseB.LeaseID); st != protocol.LeaseActive {
			t.Errorf("lease B = %s, want active (rollover allowed)", st)
		}
		claudeGeneration(t, proxyA, http.StatusForbidden)
	})

	t.Run("lender revoke through the control channel", func(t *testing.T) {
		proxyB := leaseProxy(t, conn, leaseB.LeaseID, proxypolicy.WireAnthropic)
		claudeGeneration(t, proxyB, http.StatusOK)
		resp, err := daemon.Call(ctx, w.lenderPaths, daemon.ControlRequest{Op: daemon.OpRevoke, LeaseID: leaseB.LeaseID, Reason: "need it back"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Lease.State != string(protocol.LeaseRevoked) || resp.Lease.Peer != "borrower-laptop" {
			t.Errorf("revoke reply = %+v", resp.Lease)
		}
		env := awaitEvent(t, conn, protocol.MsgLeaseRevoke, leaseB.LeaseID)
		if m, _ := protocol.DecodePayload[protocol.LeaseRevoke](env); !strings.Contains(m.Reason, "need it back") {
			t.Errorf("revoke reason = %q", m.Reason)
		}
		claudeGeneration(t, proxyB, http.StatusForbidden)
		status, err := daemon.Call(ctx, w.lenderPaths, daemon.ControlRequest{Op: daemon.OpStatus})
		if err != nil || len(status.Status.Leases) != 2 {
			t.Fatalf("status = %+v, %v", status.Status, err)
		}
	})

	t.Run("borrower release", func(t *testing.T) {
		leaseC, err := request(protocol.LeaseRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.ReleaseLease(ctx, leaseC.LeaseID, ""); err != nil {
			t.Fatal(err)
		}
		if st := w.leaseState(leaseC.LeaseID); st != protocol.LeaseReleased {
			t.Errorf("lease C = %s, want released", st)
		}
		if err := conn.ReleaseLease(ctx, "lease-unknown", ""); err == nil {
			t.Error("releasing an unknown lease succeeded")
		}
	})

	t.Run("denied lease", func(t *testing.T) {
		w.plat.mu.Lock()
		w.plat.approve = false
		w.plat.mu.Unlock()
		if _, err := request(protocol.LeaseRequest{}); err == nil || !strings.Contains(err.Error(), "denied") {
			t.Errorf("request = %v, want denial", err)
		}
	})

	_ = proxyA.Close()
	_ = conn.Close()
	_ = w.daemon.Stop()
	http.DefaultClient.CloseIdleConnections()
	if _, err := daemon.Call(ctx, w.lenderPaths, daemon.ControlRequest{Op: daemon.OpStatus}); !errors.Is(err, daemon.ErrDaemonNotRunning) {
		t.Errorf("control channel still answers after Stop: %v", err)
	}
	checkNoGoroutineLeak(t, base)
}

// noAdapters lends Claude only, so agent detection never runs real binaries.
var noAdapters = adapters.NewRegistry()
