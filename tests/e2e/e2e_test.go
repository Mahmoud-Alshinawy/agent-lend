package e2e

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/client"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/service"
)

const stepTimeout = 15 * time.Second

type world struct {
	lenderPaths   config.Paths
	borrowerPaths config.Paths
	project       string
	plat          *fakePlatform
	runner        *mockRunner
	daemon        *service.Daemon
	approver      *fakeApprover
}

func newWorld(t *testing.T, script claudeScript) *world {
	t.Helper()
	root := shortTempDir(t)
	w := &world{
		lenderPaths:   sidePaths(filepath.Join(root, "l")),
		borrowerPaths: sidePaths(filepath.Join(root, "b")),
		project:       filepath.Join(root, "proj"),
		plat:          &fakePlatform{base: filepath.Join(root, "eph"), approve: true},
		runner:        &mockRunner{script: script},
		approver:      &fakeApprover{},
	}
	if err := os.MkdirAll(w.project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.project, "hello.txt"), []byte("borrower-secret-sauce\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.borrowerPaths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-box"
	cfg.ReservePct = 25
	d, err := service.StartDaemon(context.Background(), service.DaemonOptions{
		Paths:  w.lenderPaths,
		Config: &cfg,
		Lender: lender.DaemonOptions{
			Platform: w.plat,
			LauncherOpts: []lender.LauncherOption{
				lender.WithPTYRunner(w.runner),
				lender.WithLaunchStagger(0),
				lender.WithCredentialsDir(filepath.Join(root, "no-creds")),
			},
			TimerInterval: 50 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("StartDaemon: %v", err)
	}
	w.daemon = d
	t.Cleanup(func() { _ = d.Stop() })
	return w
}

// join pairs the borrower through the daemon's control channel and returns
// the saved lender record.
func (w *world) join(t *testing.T) config.Peer {
	t.Helper()
	ctx := context.Background()
	resp, err := service.Call(ctx, w.lenderPaths, service.ControlRequest{Op: service.OpPair})
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	info := resp.Pair
	if info.LAN != w.daemon.Addr() || info.SPKIPin != w.daemon.SPKIPin() {
		t.Fatalf("pair info %+v does not match daemon %s %s", info, w.daemon.Addr(), w.daemon.SPKIPin())
	}
	ep := client.Endpoints{LAN: info.LAN, SPKIPin: info.SPKIPin}
	peer, err := client.Join(ctx, ep, info.Code, "borrower-laptop", "", client.DialOptions{})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if peer.Name != "lender-box" || peer.Token == "" {
		t.Fatalf("joined peer = %+v", peer)
	}
	if _, err := client.Join(ctx, ep, info.Code, "intruder", "", client.DialOptions{}); err == nil {
		t.Fatal("pairing code was accepted twice")
	}
	if err := client.SaveLender(w.borrowerPaths.PeersPath(), peer); err != nil {
		t.Fatal(err)
	}
	return peer
}

func (w *world) session(conn *client.Conn, leaseID string, term client.Terminal) client.SessionOptions {
	paths := w.borrowerPaths
	return client.SessionOptions{
		LeaseID:      leaseID,
		PeerName:     "lender-box",
		ProjectDir:   w.project,
		Mode:         gate.ModeAsk,
		Approver:     w.approver,
		AuditLogPath: paths.AuditLogPath(),
		AppPaths:     &paths,
		Terminal:     term,
	}
}

type sessionOutcome struct {
	res client.SessionResult
	err error
}

func startSession(conn *client.Conn, opts client.SessionOptions) <-chan sessionOutcome {
	ch := make(chan sessionOutcome, 1)
	go func() {
		res, err := client.RunSession(context.Background(), conn, opts)
		ch <- sessionOutcome{res, err}
	}()
	return ch
}

func awaitSession(t *testing.T, ch <-chan sessionOutcome) client.SessionResult {
	t.Helper()
	select {
	case out := <-ch:
		if out.err != nil {
			t.Fatalf("RunSession: %v", out.err)
		}
		return out.res
	case <-time.After(stepTimeout):
		t.Fatal("session did not end")
	}
	return client.SessionResult{}
}

// awaitEvent reads borrower notifications until one matches.
func awaitEvent(t *testing.T, conn *client.Conn, typ protocol.MessageType, leaseID string) protocol.Envelope {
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

func TestEndToEnd(t *testing.T) {
	base := runtime.NumGoroutine()
	start := time.Now()
	now := time.Now().UTC()
	fiveHourReset := now.Add(4 * time.Hour).Truncate(time.Second)
	weeklyReset := now.Add(72 * time.Hour).Truncate(time.Second)

	argv := []string{"echo", "ran-on-borrower"}
	if runtime.GOOS == "windows" {
		argv = []string{"cmd", "/c", "echo", "ran-on-borrower"}
	}
	w := newWorld(t, claudeScript{
		readFile:   "hello.txt",
		runArgv:    argv,
		statusLine: statusPayload(10, fiveHourReset, 20, weeklyReset, 0.25),
	})
	ctx := context.Background()

	// pair -> join
	peer := w.join(t)

	conn, err := client.Connect(ctx, peer, client.DialOptions{})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	// request -> approve
	leaseA, err := conn.RequestLease(ctx, protocol.LeaseRequest{WeeklyPct: 50, FiveHourPct: 40, MaxHours: 1})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if body := w.plat.lastRequest().Body; !strings.Contains(body, "borrower-laptop") || !strings.Contains(body, "50.0%") {
		t.Errorf("lender approval dialog body = %q", body)
	}
	if leaseA.ExpiresAt == nil || time.Until(*leaseA.ExpiresAt) > time.Hour+time.Minute {
		t.Errorf("lease expiry %v not bounded by --hours 1", leaseA.ExpiresAt)
	}

	t.Run("terminal with remote tools and status line", func(t *testing.T) {
		term := newPipeTerminal()
		done := startSession(conn, w.session(conn, leaseA.LeaseID, term))

		waitFor(t, "remote tool results", stepTimeout, func() bool {
			s := term.screen()
			return strings.Contains(s, "STATUS:") || strings.Contains(s, "ERROR:")
		})
		screen := term.screen()
		for _, want := range []string{"claude-mock ready", "TOOL:", "borrower-secret-sauce", "ran-on-borrower", "STATUS:"} {
			if !strings.Contains(screen, want) {
				t.Errorf("screen missing %q:\n%q", want, screen)
			}
		}
		if strings.Contains(screen, "\x1b]52") || strings.Contains(screen, "pwned") {
			t.Errorf("remote clipboard/title escape reached the borrower terminal: %q", screen)
		}
		if w.approver.count() != 1 {
			t.Errorf("borrower approvals = %d, want 1 (run_command in ask mode)", w.approver.count())
		}
		audit, err := os.ReadFile(w.borrowerPaths.AuditLogPath())
		if err != nil || !strings.Contains(string(audit), "run_command") {
			t.Errorf("audit log missing run_command: %v %s", err, audit)
		}

		term.typeKeys(t, "hello\r")
		waitFor(t, "echo", stepTimeout, func() bool { return strings.Contains(term.screen(), "echo:hello") })
		// Ctrl+C is forwarded and ends the line start; Enter re-arms the chord.
		term.typeKeys(t, "\x03\r~.")
		res := awaitSession(t, done)
		if !res.Disconnected {
			t.Errorf("result = %+v, want local disconnect", res)
		}
		proc := w.runner.started()[0]
		waitFor(t, "remote claude to stop", stepTimeout, proc.exited)
		if w.leaseState(leaseA.LeaseID) != protocol.LeaseActive {
			t.Errorf("lease state after disconnect = %s, want active", w.leaseState(leaseA.LeaseID))
		}
		_ = term.key.Close()
	})

	t.Run("remote exit code passes through", func(t *testing.T) {
		term := newPipeTerminal()
		done := startSession(conn, w.session(conn, leaseA.LeaseID, term))
		waitFor(t, "ready", stepTimeout, func() bool { return strings.Contains(term.screen(), "STATUS:") })
		term.typeKeys(t, "exit\r")
		if res := awaitSession(t, done); res.ExitCode != 7 {
			t.Errorf("exit code = %d, want 7", res.ExitCode)
		}
		_ = term.key.Close()
	})

	t.Run("5h reserve pauses then resumes", func(t *testing.T) {
		term := newPipeTerminal()
		done := startSession(conn, w.session(conn, leaseA.LeaseID, term))
		waitFor(t, "ready", stepTimeout, func() bool { return strings.Contains(term.screen(), "STATUS:") })

		// 80% of the 5h window used crosses the 25% lender reserve.
		if _, err := w.daemon.Quota().IngestStatusLine(leaseA.LeaseID, "", statusSample(80, fiveHourReset, 20, weeklyReset)); err != nil {
			t.Fatal(err)
		}
		res := awaitSession(t, done)
		if !strings.Contains(res.Reason, "reserve") {
			t.Errorf("session reason = %q, want reserve pause", res.Reason)
		}
		if st := w.leaseState(leaseA.LeaseID); st != protocol.LeasePaused {
			t.Fatalf("lease state = %s, want paused", st)
		}
		if _, err := client.RunSession(ctx, conn, w.session(conn, leaseA.LeaseID, newPipeTerminal())); err == nil {
			t.Error("opened a terminal on a paused lease")
		}

		// A new 5h window resumes the lease.
		fiveHourReset = fiveHourReset.Add(5 * time.Hour)
		if _, err := w.daemon.Quota().IngestStatusLine(leaseA.LeaseID, "", statusSample(1, fiveHourReset, 20, weeklyReset)); err != nil {
			t.Fatal(err)
		}
		if st := w.leaseState(leaseA.LeaseID); st != protocol.LeaseActive {
			t.Fatalf("lease state after new window = %s, want active", st)
		}
		_ = term.key.Close()
	})

	var leaseB protocol.LeaseApproval
	t.Run("weekly reset stops a lease unless rollover was allowed", func(t *testing.T) {
		var err error
		leaseB, err = conn.RequestLease(ctx, protocol.LeaseRequest{WeeklyPct: 50, MaxHours: 1, AllowRollover: true})
		if err != nil {
			t.Fatal(err)
		}
		weeklyReset = weeklyReset.Add(7 * 24 * time.Hour)
		if _, err := w.daemon.Quota().IngestStatusLine(leaseB.LeaseID, "", statusSample(1, fiveHourReset, 0, weeklyReset)); err != nil {
			t.Fatal(err)
		}
		awaitEvent(t, conn, protocol.MsgLeaseRevoke, leaseA.LeaseID)
		if st := w.leaseState(leaseA.LeaseID); st != protocol.LeaseExpired {
			t.Errorf("lease A = %s, want expired at weekly reset", st)
		}
		if st := w.leaseState(leaseB.LeaseID); st != protocol.LeaseActive {
			t.Errorf("lease B = %s, want active (rollover allowed)", st)
		}
	})

	t.Run("lender revoke through the control channel", func(t *testing.T) {
		term := newPipeTerminal()
		done := startSession(conn, w.session(conn, leaseB.LeaseID, term))
		waitFor(t, "ready", stepTimeout, func() bool { return strings.Contains(term.screen(), "STATUS:") })

		resp, err := service.Call(ctx, w.lenderPaths, service.ControlRequest{Op: service.OpRevoke, LeaseID: leaseB.LeaseID, Reason: "need it back"})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Lease.State != string(protocol.LeaseRevoked) || resp.Lease.Peer != "borrower-laptop" {
			t.Errorf("revoke reply = %+v", resp.Lease)
		}
		if res := awaitSession(t, done); !strings.Contains(res.Reason, "need it back") {
			t.Errorf("session reason = %q", res.Reason)
		}
		status, err := service.Call(ctx, w.lenderPaths, service.ControlRequest{Op: service.OpStatus})
		if err != nil || len(status.Status.Leases) != 2 {
			t.Fatalf("status = %+v, %v", status.Status, err)
		}
		_ = term.key.Close()
	})

	t.Run("borrower release", func(t *testing.T) {
		leaseC, err := conn.RequestLease(ctx, protocol.LeaseRequest{MaxHours: 1})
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
		if _, err := conn.RequestLease(ctx, protocol.LeaseRequest{MaxHours: 1}); err == nil || !strings.Contains(err.Error(), "denied") {
			t.Errorf("request = %v, want denial", err)
		}
	})

	t.Run("cleanup", func(t *testing.T) {
		_ = conn.Close()
		_ = w.daemon.Stop()
		for _, dir := range w.plat.createdDirs() {
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("ephemeral lease dir %s survived", dir)
			}
		}
		for _, p := range w.runner.started() {
			if !p.exited() {
				t.Error("a mock claude process outlived the daemon")
			}
		}
		if _, err := service.Call(ctx, w.lenderPaths, service.ControlRequest{Op: service.OpStatus}); !errors.Is(err, service.ErrDaemonNotRunning) {
			t.Errorf("control channel still answers after Stop: %v", err)
		}
	})
	checkNoGoroutineLeak(t, base)

	if elapsed := time.Since(start); elapsed > 60*time.Second {
		t.Errorf("e2e took %v, budget is 60s", elapsed)
	}
}
