package service

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// nativeApprover stands in for the OS dialog. It blocks until answered or
// its context ends, and records every call.
type nativeApprover struct {
	calls  atomic.Int32
	answer chan platform.ApprovalOutcome
	called chan platform.ApprovalRequest
}

func newNativeApprover() *nativeApprover {
	return &nativeApprover{answer: make(chan platform.ApprovalOutcome, 4), called: make(chan platform.ApprovalRequest, 4)}
}

func (n *nativeApprover) RequestApproval(ctx context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	n.calls.Add(1)
	n.called <- req
	select {
	case o := <-n.answer:
		return platform.ApprovalResult{Outcome: o, Backend: "native"}, nil
	case <-ctx.Done():
		return platform.ApprovalResult{Outcome: platform.TimedOut, Backend: "native"}, nil
	}
}
func (n *nativeApprover) Notify(context.Context, platform.Notification) error { return nil }
func (n *nativeApprover) CreateEphemeralDir(prefix string) (*platform.EphemeralDir, error) {
	d, err := os.MkdirTemp("", prefix)
	return &platform.EphemeralDir{Path: d}, err
}

func startApprovalDaemon(t *testing.T) (*Daemon, config.Paths, *nativeApprover) {
	t.Helper()
	paths := testPaths(t)
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	native := newNativeApprover()
	d, err := StartDaemon(context.Background(), DaemonOptions{Paths: paths, Config: &cfg, Lender: lender.DaemonOptions{Platform: native, TimerInterval: time.Hour}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop() })
	return d, paths, native
}

// watcher subscribes and forwards events until its context ends.
type watcher struct {
	events chan PendingApprovalEvent
	cancel context.CancelFunc
	done   chan error
}

func watch(t *testing.T, d *Daemon, paths config.Paths) *watcher {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := &watcher{events: make(chan PendingApprovalEvent, 16), cancel: cancel, done: make(chan error, 1)}
	before := d.broker.watcherCount()
	go func() {
		w.done <- WatchApprovals(ctx, paths, func(ev PendingApprovalEvent) error {
			w.events <- ev
			return nil
		})
	}()
	if ev := w.next(t); ev.Type != ApprovalEventSubscribed {
		t.Fatalf("first event = %+v, want subscribed", ev)
	}
	waitFor(t, func() bool { return d.broker.watcherCount() > before })
	t.Cleanup(cancel)
	return w
}

func (w *watcher) next(t *testing.T) PendingApprovalEvent {
	t.Helper()
	select {
	case ev := <-w.events:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no approval event")
	}
	return PendingApprovalEvent{}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition never became true")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type approvalResult struct {
	res platform.ApprovalResult
	err error
}

func request(d *Daemon, timeout time.Duration) chan approvalResult {
	out := make(chan approvalResult, 1)
	go func() {
		res, err := d.broker.RequestApproval(context.Background(), platform.ApprovalRequest{
			Title: "agent-lend: Lease request from bob", Body: "Borrower: bob", ApproveLabel: "Approve Lease", Timeout: timeout,
			Details: &platform.ApprovalDetails{PeerID: "peer-1", PeerName: "bob", Agent: "claude", Mode: "proxy", FiveHourPct: 10, WeeklyPct: 5, MaxTokens: 1000, DurationSeconds: 3600},
		})
		out <- approvalResult{res, err}
	}()
	return out
}

func result(t *testing.T, ch chan approvalResult) platform.ApprovalResult {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.res
	case <-time.After(5 * time.Second):
		t.Fatal("approval never resolved")
	}
	return platform.ApprovalResult{}
}

func TestApprovals_NoWatcherUsesNativeDialog(t *testing.T) {
	t.Parallel()
	d, _, native := startApprovalDaemon(t)
	ch := request(d, time.Minute)
	<-native.called
	native.answer <- platform.Denied
	if res := result(t, ch); res.Outcome != platform.Denied || res.Backend != "native" {
		t.Fatalf("result = %+v", res)
	}
}

func TestApprovals_InAppDecision(t *testing.T) {
	t.Parallel()
	d, paths, native := startApprovalDaemon(t)
	w := watch(t, d, paths)
	w2 := watch(t, d, paths)

	ch := request(d, time.Minute)
	ev := w.next(t)
	if ev.Type != ApprovalEventPending || ev.Approval == nil {
		t.Fatalf("event = %+v", ev)
	}
	ap := ev.Approval
	if ap.PeerID != "peer-1" || ap.PeerName != "bob" || ap.Agent != "claude" || ap.Mode != "proxy" || ap.FiveHourPct != 10 ||
		ap.WeeklyPct != 5 || ap.MaxTokens != 1000 || ap.DurationSeconds != 3600 || ap.Body != "Borrower: bob" ||
		ap.ApproveLabel != "Approve Lease" || ap.ExpiresAt.Before(time.Now()) {
		t.Fatalf("pending approval = %+v", ap)
	}
	if ev2 := w2.next(t); ev2.Approval == nil || ev2.Approval.ID != ap.ID {
		t.Fatalf("second watcher event = %+v", ev2)
	}
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpDecideApproval, ApprovalID: "apr_missing", Approved: true}); err == nil {
		t.Error("deciding an unknown approval succeeded")
	}
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpDecideApproval, ApprovalID: ap.ID, Approved: true}); err != nil {
		t.Fatal(err)
	}
	if res := result(t, ch); !res.Approved() || res.Backend != InAppApprovalBackend {
		t.Fatalf("result = %+v", res)
	}
	for _, x := range []*watcher{w, w2} {
		if ev := x.next(t); ev.Type != ApprovalEventResolved || ev.ID != ap.ID || ev.Outcome != string(platform.ApprovedOnce) {
			t.Errorf("resolved event = %+v", ev)
		}
	}
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpDecideApproval, ApprovalID: ap.ID, Approved: false}); err == nil {
		t.Error("deciding a resolved approval succeeded")
	}

	// Denial.
	ch = request(d, time.Minute)
	ap = w.next(t).Approval
	_ = w2.next(t)
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpDecideApproval, ApprovalID: ap.ID}); err != nil {
		t.Fatal(err)
	}
	if res := result(t, ch); res.Outcome != platform.Denied {
		t.Fatalf("denied result = %+v", res)
	}
	if n := native.calls.Load(); n != 0 {
		t.Errorf("native dialog shown %d times while a watcher was connected", n)
	}
}

func TestApprovals_TimeoutWhileWatched(t *testing.T) {
	t.Parallel()
	d, paths, native := startApprovalDaemon(t)
	w := watch(t, d, paths)
	ch := request(d, 150*time.Millisecond)
	_ = w.next(t)
	if res := result(t, ch); res.Outcome != platform.TimedOut {
		t.Fatalf("result = %+v", res)
	}
	if ev := w.next(t); ev.Type != ApprovalEventResolved || ev.Outcome != string(platform.TimedOut) {
		t.Errorf("resolved = %+v", ev)
	}
	if native.calls.Load() != 0 {
		t.Error("native dialog shown on in-app timeout")
	}
}

func TestApprovals_LastWatcherLeavingFallsBackToNative(t *testing.T) {
	t.Parallel()
	d, paths, native := startApprovalDaemon(t)
	w := watch(t, d, paths)
	ch := request(d, time.Minute)
	pending := w.next(t).Approval

	w.cancel()
	if err := <-w.done; err != nil {
		t.Errorf("watch ended with %v", err)
	}
	select {
	case req := <-native.called:
		if req.Body != "Borrower: bob" || req.Timeout <= 0 || req.Timeout > time.Minute {
			t.Errorf("native request = %+v", req)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("native dialog never shown after the watcher left")
	}
	// A watcher that reconnects sees the request and can still answer it,
	// which closes the native dialog.
	w2 := watch(t, d, paths)
	again := w2.next(t)
	if again.Type != ApprovalEventPending || again.Approval.ID != pending.ID {
		t.Fatalf("replayed event = %+v", again)
	}
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpDecideApproval, ApprovalID: pending.ID, Approved: true}); err != nil {
		t.Fatal(err)
	}
	if res := result(t, ch); !res.Approved() || res.Backend != InAppApprovalBackend {
		t.Fatalf("result = %+v", res)
	}

	// Native answers when nobody reconnects.
	w2.cancel()
	<-w2.done
	waitFor(t, func() bool { return d.broker.watcherCount() == 0 })
	w3 := watch(t, d, paths)
	ch = request(d, time.Minute)
	_ = w3.next(t)
	w3.cancel()
	<-native.called
	native.answer <- platform.ApprovedOnce
	if res := result(t, ch); !res.Approved() || res.Backend != "native" {
		t.Fatalf("native fallback result = %+v", res)
	}
}

func TestApprovals_ConcurrentRequestsAndWatchers(t *testing.T) {
	t.Parallel()
	d, paths, _ := startApprovalDaemon(t)
	w := watch(t, d, paths)
	const n = 8
	chans := make([]chan approvalResult, n)
	for i := range chans {
		chans[i] = request(d, time.Minute)
	}
	ids := map[string]bool{}
	for len(ids) < n {
		ev := w.next(t)
		if ev.Type == ApprovalEventPending {
			ids[ev.Approval.ID] = true
		}
	}
	var wg sync.WaitGroup
	for id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Call(context.Background(), paths, ControlRequest{Op: OpDecideApproval, ApprovalID: id, Approved: true}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for _, ch := range chans {
		if res := result(t, ch); !res.Approved() {
			t.Errorf("result = %+v", res)
		}
	}
}

func TestApprovals_StopEndsPendingWithoutNativeDialog(t *testing.T) {
	t.Parallel()
	d, paths, native := startApprovalDaemon(t)
	w := watch(t, d, paths)
	ch := request(d, time.Minute)
	_ = w.next(t)
	_ = d.Stop()
	if res := result(t, ch); res.Outcome != platform.TimedOut {
		t.Fatalf("result = %+v", res)
	}
	select {
	case <-w.done: // the daemon closed the stream
	case <-time.After(5 * time.Second):
		t.Fatal("watch stream stayed open after Stop")
	}
	if native.calls.Load() != 0 {
		t.Error("native dialog shown during shutdown")
	}
}

func TestShutdownOp(t *testing.T) {
	t.Parallel()
	d, paths, _ := startApprovalDaemon(t)
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpShutdown}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.ShutdownRequested():
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown not signalled")
	}
}
