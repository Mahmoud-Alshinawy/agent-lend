package borrower

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/crypto"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// fakeLender answers heartbeats and rejects lease releases over the real
// TLS 1.3 + Yamux + control-stream framing.
type fakeLender struct {
	ln  net.Listener
	pin string
	wg  sync.WaitGroup
	// agents, when set, answers agents.list. Unset, the fake behaves like a
	// lender that predates agents.list.
	agents *protocol.AgentsListResponse
}

func startFakeLender(t *testing.T) *fakeLender {
	t.Helper()
	return startFakeLenderWithAgents(t, nil)
}

func startFakeLenderWithAgents(t *testing.T, agents *protocol.AgentsListResponse) *fakeLender {
	t.Helper()
	_, _, cert, err := crypto.GenerateSelfSignedCert("fake-lender", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := crypto.SPKIFingerprintFromTLSCert(cert)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", crypto.NewServerTLSConfig(cert))
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeLender{ln: ln, pin: pin, agents: agents}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				f.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	return f
}

func (f *fakeLender) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	mux, err := protocol.NewServerSession(c, nil)
	if err != nil {
		return
	}
	defer func() { _ = mux.Close() }()
	stream, _, err := protocol.AcceptTypedStream(mux)
	if err != nil {
		return
	}
	codec := protocol.NewControlCodec(stream)
	for {
		env, err := codec.ReadEnvelope()
		if err != nil {
			return
		}
		switch env.Type {
		case protocol.MsgHeartbeat:
			_ = codec.WriteMessage(protocol.MsgHeartbeatAck, env.ID, protocol.HeartbeatAck{})
		case protocol.MsgLeaseRelease:
			_ = codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{Code: "not_found", Message: "lease not found"})
		case protocol.MsgAgentsList:
			if f.agents != nil {
				_ = codec.WriteMessage(protocol.MsgAgentsListResponse, env.ID, f.agents)
				continue
			}
			fallthrough
		default:
			// What every lender does with a message type it doesn't know.
			_ = codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{Code: "unsupported_message", Message: "unsupported control message type"})
		}
	}
}

// blackhole accepts TCP connections and never speaks TLS.
func blackhole(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	return ln.Addr().String()
}

func TestDial_FallsBackFromLANToTailscale(t *testing.T) {
	t.Parallel()
	f := startFakeLender(t)
	lan := blackhole(t)

	start := time.Now()
	c, err := Dial(context.Background(), Endpoints{LAN: lan, Tailscale: f.ln.Addr().String(), SPKIPin: f.pin},
		DialOptions{LANTimeout: 200 * time.Millisecond, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	if c.Endpoint() != f.ln.Addr().String() {
		t.Errorf("connected to %s, want the Tailscale endpoint", c.Endpoint())
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("fallback took %v; the LAN attempt should be bounded by LANTimeout", elapsed)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Errorf("Ping: %v", err)
	}
}

func TestDial_PrefersLANWhenReachable(t *testing.T) {
	t.Parallel()
	f := startFakeLender(t)
	c, err := Dial(context.Background(), Endpoints{LAN: f.ln.Addr().String(), Tailscale: blackhole(t), SPKIPin: f.pin}, DialOptions{})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	if c.Endpoint() != f.ln.Addr().String() {
		t.Errorf("connected to %s, want LAN", c.Endpoint())
	}
}

func TestDial_RejectsWrongPin(t *testing.T) {
	t.Parallel()
	f := startFakeLender(t)
	other := startFakeLender(t)
	_, err := Dial(context.Background(), Endpoints{LAN: f.ln.Addr().String(), SPKIPin: other.pin}, DialOptions{})
	if err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("Dial with wrong pin = %v, want SPKI mismatch", err)
	}
}

func TestDial_NoEndpoints(t *testing.T) {
	t.Parallel()
	f := startFakeLender(t)
	if _, err := Dial(context.Background(), Endpoints{SPKIPin: f.pin}, DialOptions{}); err == nil {
		t.Fatal("Dial with no endpoints succeeded")
	}
}

func TestConn_ReleaseLeaseReportsLenderError(t *testing.T) {
	t.Parallel()
	f := startFakeLender(t)
	c, err := Dial(context.Background(), Endpoints{LAN: f.ln.Addr().String(), SPKIPin: f.pin}, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	err = c.ReleaseLease(context.Background(), "lease-x", "", false)
	if err == nil || !strings.Contains(err.Error(), "lease not found") {
		t.Fatalf("ReleaseLease = %v, want lender error", err)
	}
}

func TestConn_CallAfterClose(t *testing.T) {
	t.Parallel()
	f := startFakeLender(t)
	c, err := Dial(context.Background(), Endpoints{LAN: f.ln.Addr().String(), SPKIPin: f.pin}, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	<-c.Done()
	if err := c.Ping(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Ping after Close = %v, want ErrClosed", err)
	}
	if _, ok := <-c.Events(); ok {
		t.Error("Events still open after Close")
	}
}

func TestDialErrorsStayDistinct(t *testing.T) {
	t.Parallel()
	_, err := Dial(t.Context(), Endpoints{LAN: "lan:1", Tailscale: "tail:2", SPKIPin: "sha256:" + strings.Repeat("a", 64)}, DialOptions{NetDialer: func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr == "lan:1" {
			return nil, crypto.ErrSPKIMismatch
		}
		return nil, errors.New("DNS failed")
	}})
	if !errors.Is(err, crypto.ErrSPKIMismatch) || !strings.Contains(err.Error(), " | tail:2: DNS failed") || !strings.Contains(err.Error(), "--peer") {
		t.Fatal(err)
	}
}
