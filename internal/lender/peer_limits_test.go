package lender

import (
	"context"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// openDialogs shows dialogs that stay open until they are answered or withdrawn.
type openDialogs struct {
	*fakePlatform
	open   atomic.Int32
	answer chan platform.ApprovalOutcome
}

func (p *openDialogs) RequestApproval(ctx context.Context, _ platform.ApprovalRequest) (platform.ApprovalResult, error) {
	p.open.Add(1)
	defer p.open.Add(-1)
	select {
	case o := <-p.answer:
		return platform.ApprovalResult{Outcome: o}, nil
	case <-ctx.Done():
		return platform.ApprovalResult{Outcome: platform.Denied}, nil // as notify-send does
	}
}

func TestApprovals_OneFriendCannotFloodTheScreen(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	dialogs := &openDialogs{fakePlatform: h.plat, answer: make(chan platform.ApprovalOutcome)}
	h.d.plat = dialogs
	req := protocol.LeaseRequest{RequestID: "r", Agent: "claude", Mode: protocol.ModeProxy}
	ask := func(bc *borrowerConn) {
		t.Helper()
		if err := bc.ctrl.WriteMessage(protocol.MsgLeaseRequest, "r", req); err != nil {
			t.Fatal(err)
		}
	}
	first, second := h.connect(), h.connect()
	ask(first)
	ask(second)
	eventually(t, "two dialogs", func() bool { return dialogs.open.Load() == 2 })
	for range 20 {
		if got := h.connect().requestLease(req); got.Reason != "you already have 2 requests waiting for the lender's answer; wait for one or cancel it" {
			t.Fatalf("request over the limit = %+v", got)
		}
	}
	if n := dialogs.open.Load(); n != 2 {
		t.Fatalf("%d dialogs open", n)
	}

	// Leaving withdraws the dialog and makes room at once. That is no denial.
	_ = first.mux.Close()
	eventually(t, "dialog withdrawn", func() bool { return dialogs.open.Load() == 1 })
	eventually(t, "place freed", func() bool {
		h.d.approvals.mu.Lock()
		defer h.d.approvals.mu.Unlock()
		return h.d.approvals.total == 1
	})
	third := h.connect()
	ask(third)
	eventually(t, "a new dialog", func() bool { return dialogs.open.Load() == 2 })

	// After a denial the friend has to wait, on every connection.
	dialogs.answer <- platform.Denied
	eventually(t, "answered", func() bool { return dialogs.open.Load() == 1 })
	eventually(t, "denial recorded", func() bool {
		return strings.HasPrefix(h.connect().requestLease(req).Reason, "the lender just declined a request from you; try again in ")
	})
	if n := dialogs.open.Load(); n != 1 {
		t.Errorf("%d dialogs open after a denial", n)
	}
}

func TestApprovalQueue_LimitsEveryoneTogether(t *testing.T) {
	t.Parallel()
	q := newApprovalQueue()
	for i := range maxApprovals {
		if why := q.enter(string(rune('a' + i))); why != "" {
			t.Fatalf("friend %d: %s", i, why)
		}
	}
	if why := q.enter("z"); why != "the lender has too many requests waiting for an answer; try again in a minute" {
		t.Errorf("one too many: %q", why)
	}
	q.pause = 50 * time.Millisecond
	q.leave("a", true)
	if q.enter("a") == "" {
		t.Error("asked again right after a denial")
	}
	if why := q.enter("z"); why != "" {
		t.Errorf("another friend after a denial: %s", why)
	}
	q.leave("z", false)
	eventually(t, "the pause to end", func() bool { return q.enter("a") == "" })
}

// flood sends agents.list and pair.reverse until the lender hangs up, without
// ever reading a reply.
func flood(h *serverHarness) error {
	mux, ctrl := dialTestClient(h.t, h.d.Addr(), h.d.SPKIPin())
	defer mux.Close()
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "a", protocol.AuthRequest{PeerID: h.peerID, Token: h.token})
	if _, err := ctrl.ReadEnvelope(); err != nil {
		return err
	}
	pad := map[string]string{"pad": strings.Repeat("x", 900_000)}
	id := strings.Repeat("i", maxControlID)
	for i := 0; ; i++ {
		var err error
		switch {
		case i%100 == 0:
			err = ctrl.WriteMessage(protocol.MsgAgentsList, id, pad)
		case i%2 == 0:
			err = ctrl.WriteMessage(protocol.MsgPairReverse, id, protocol.ReverseInvite{SPKIPin: "x"})
		default:
			err = ctrl.WriteMessage(protocol.MsgAgentsList, id, nil)
		}
		if err != nil {
			return nil
		}
	}
}

func TestPeerLimits_FriendThatNeverReadsIsDisconnected(t *testing.T) {
	h := newServerHarness(t, harnessOpts{noLease: true, tune: func(d *Server) { d.replyTimeout = time.Second }})
	goroutines := runtime.NumGoroutine()
	var peak atomic.Int64
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
				peak.Store(max(peak.Load(), int64(runtime.NumGoroutine())))
			}
		}
	}()
	const conns = 4
	var wg sync.WaitGroup
	for range conns {
		wg.Go(func() {
			if err := flood(h); err != nil {
				t.Error(err)
			}
		})
	}
	hungUp := make(chan struct{})
	go func() { wg.Wait(); close(hungUp) }()
	select {
	case <-hungUp:
	case <-time.After(30 * time.Second):
		t.Fatal("still connected")
	}
	close(done)
	// Client and server share this process: about 20 goroutines a connection.
	if n := peak.Load() - int64(goroutines); n > conns*(2*maxConnTasks+30) {
		t.Errorf("%d goroutines for %d connections", n, conns)
	}
	h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", Agent: "claude", Mode: protocol.ModeProxy})
}

func TestPeerLimits_Connections(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	conns := []*borrowerConn{h.conn}
	for len(conns) < maxPeerConns {
		conns = append(conns, h.connect())
	}
	login := func() protocol.AuthResponse {
		t.Helper()
		_, ctrl := dialTestClient(t, h.d.Addr(), h.d.SPKIPin())
		_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "a", protocol.AuthRequest{PeerID: h.peerID, Token: h.token})
		env, err := ctrl.ReadEnvelope()
		if err != nil {
			t.Fatal(err)
		}
		resp, _ := protocol.DecodePayload[protocol.AuthResponse](env)
		return resp
	}
	// It must not look like the end of the pairing.
	if got := login(); got.Authenticated || got.Code != "" || !strings.HasPrefix(got.Reason, "too many connections from this device (at most 32)") {
		t.Errorf("one connection too many = %+v", got)
	}
	_ = conns[3].mux.Close()
	eventually(t, "room for a new connection", func() bool { return login().Authenticated })
}

// Streams nobody accepts, or that the lender closed, still buffer what the
// friend sends.
func TestPeerLimits_OpenStreams(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	bc := h.connect()
	junk := make([]byte, 200<<10)
	for range 4 * maxPeerOpenStreams {
		s, err := bc.mux.OpenStream()
		if err != nil {
			break
		}
		_ = s.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, _ = s.Write(junk)
	}
	eventually(t, "the connection to be closed", bc.mux.IsClosed)
	if got := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", Agent: "claude", Mode: protocol.ModeProxy}); !got.Approved {
		t.Errorf("the friend's other connection: %+v", got)
	}
}

// Reconnecting must not leave the previous connection's unread data behind.
// Not parallel: it measures the heap.
func TestPeerLimits_ClosedConnectionsFreeTheirStreams(t *testing.T) {
	h := newServerHarness(t, harnessOpts{noLease: true})
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	junk := make([]byte, 200<<10)
	for range 10 {
		bc := h.connect()
		for range 2 * maxPeerOpenStreams {
			s, err := bc.mux.OpenStream()
			if err != nil {
				break
			}
			_ = s.SetWriteDeadline(time.Now().Add(5 * time.Second))
			_, _ = s.Write(junk)
		}
		eventually(t, "the connection to be closed", bc.mux.IsClosed)
	}
	const most = 60 << 20 // about two connections' worth
	eventually(t, "the closed connections' memory to be freed", func() bool { return heap() < before+most })
}

// A dozen agents with parallel subagents, while an app polls, must not come near
// any limit.
func TestPeerLimits_NormalUse(t *testing.T) {
	h := newProxyHarness(t, nil)
	h.up.handle = func(*http.Request, []byte) *http.Response {
		time.Sleep(20 * time.Millisecond)
		return respond(200, nil, strings.NewReader(`{"type":"message","usage":{"input_tokens":3,"output_tokens":4}}`))
	}
	d := h.d
	var conns, streams, requests, dialogs atomic.Int64
	peak := func(a *atomic.Int64, n int) { a.Store(max(a.Load(), int64(n))) }
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			for s, a := range map[*peerSlots]*atomic.Int64{d.peerConns: &conns, d.leaseRequests: &requests} {
				s.mu.Lock()
				peak(a, s.held[h.peerID])
				s.mu.Unlock()
			}
			d.approvals.mu.Lock()
			peak(&dialogs, d.approvals.total)
			d.approvals.mu.Unlock()
			peak(&streams, d.openStreams(h.peerID))
		}
	}()

	const agents, subagents = 12, 2
	var wg sync.WaitGroup
	for range agents {
		// The lender answers one dialog after the other.
		bc := h.connect()
		lease := bc.requestLease(protocol.LeaseRequest{RequestID: "r", Agent: "claude", Mode: protocol.ModeProxy, MaxHours: 1})
		if !lease.Approved {
			t.Fatalf("lease = %+v", lease)
		}
		for range subagents {
			wg.Go(func() {
				for range 5 {
					s, err := protocol.OpenTypedStream(bc.mux, protocol.StreamHeader{Type: protocol.StreamAPI, SessionID: lease.LeaseID})
					if err != nil {
						t.Error(err)
						return
					}
					_, _ = io.WriteString(s, "GET /v1/models HTTP/1.1\r\nHost: x\r\n\r\n")
					_ = s.SetReadDeadline(time.Now().Add(20 * time.Second))
					if out, _ := io.ReadAll(s); !strings.HasPrefix(string(out), "HTTP/1.1 200") {
						t.Errorf("reply = %.120q", out)
					}
					_ = s.Close()
				}
			})
		}
	}
	for range 10 { // polls, one after the other
		bc := h.connect()
		if err := bc.ctrl.WriteMessage(protocol.MsgAgentsList, "poll", nil); err != nil {
			t.Fatal(err)
		}
		bc.next(protocol.MsgAgentsListResponse)
		_ = bc.mux.Close()
	}
	wg.Wait()
	close(stop)
	<-sampled
	t.Logf("peak: %d/%d connections, %d/%d streams, %d/%d lease requests, %d/%d dialogs",
		conns.Load(), maxPeerConns, streams.Load(), maxPeerOpenStreams, requests.Load(), maxPeerLeaseRequests, dialogs.Load(), maxPeerApprovals)
	if conns.Load() > maxPeerConns*2/3 || streams.Load() > maxPeerOpenStreams*2/3 || requests.Load() > maxPeerLeaseRequests/2 || dialogs.Load() > maxPeerApprovals {
		t.Error("normal use comes close to a limit")
	}
}
