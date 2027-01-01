// Package borrower is the borrower side of agent-lend: it dials a lender over
// SPKI-pinned TLS 1.3 + Yamux, pairs, requests leases, and runs the borrower's
// own agent CLI against a local proxy that carries its API calls to the lender.
package borrower

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/trust"
	"github.com/hashicorp/yamux"
)

const (
	// DefaultLANTimeout bounds each LAN attempt before falling back to Tailscale.
	DefaultLANTimeout = 1500 * time.Millisecond
	// DefaultConnectTimeout bounds the final (Tailscale) attempt.
	DefaultConnectTimeout = 10 * time.Second

	eventBuffer = 64
)

// ErrClosed is returned by calls made after the connection has closed.
var ErrClosed = errors.New("connection to lender closed")

// ErrLenderUnreachable means no endpoint of the lender answered (it is
// offline, asleep or firewalled). It is not returned when an endpoint
// answered with the wrong identity.
var ErrLenderUnreachable = errors.New("could not reach lender")

// DialOptions tunes how a lender is reached.
type DialOptions struct {
	// LANTimeout bounds each LAN attempt (default 1.5s).
	LANTimeout time.Duration
	// Timeout bounds the Tailscale attempt (default 10s).
	Timeout time.Duration
	// PreferTailscale tries the Tailscale endpoint before LAN.
	PreferTailscale bool
	// Identity, when set, shows the lender this machine's own certificate, so
	// it can recognise the machine when it pairs again.
	Identity *tls.Certificate
	// NetDialer overrides the TCP dialer (tests).
	NetDialer func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Endpoints is where a lender can be reached and the SPKI pin every endpoint
// must present.
type Endpoints struct {
	LAN       string
	Tailscale string
	SPKIPin   string
}

// Conn is an established, multiplexed connection to a lender. Replies to
// requests are matched by envelope ID; unsolicited messages (lease pause,
// revoke, session close) are delivered on Events.
type Conn struct {
	raw      *heardConn
	mux      *yamux.Session
	codec    *protocol.ControlCodec
	endpoint string
	// requests counts the model requests in progress.
	requests atomic.Int64

	mu      sync.Mutex
	waiters map[string]chan protocol.Envelope
	closed  bool

	events chan protocol.Envelope
	done   chan struct{}
	once   sync.Once
}

// heardConn notes when the lender was last heard. It keeps wall-clock time,
// which goes on while this computer sleeps.
type heardConn struct {
	net.Conn
	reads atomic.Int64
	last  atomic.Int64
}

func (h *heardConn) Read(b []byte) (int, error) {
	n, err := h.Conn.Read(b)
	if n > 0 {
		h.last.Store(time.Now().UnixNano())
		h.reads.Add(1)
	}
	return n, err
}

// Dial connects to the first reachable endpoint. LAN is tried first with a
// short timeout, then Tailscale, unless PreferTailscale reverses the order.
// Each endpoint must present the pinned SPKI.
func Dial(ctx context.Context, ep Endpoints, opts DialOptions) (*Conn, error) {
	var tlsOpts []trust.ClientTLSOption
	if opts.Identity != nil {
		tlsOpts = append(tlsOpts, trust.WithClientCertificate(*opts.Identity))
	}
	tlsCfg, err := trust.NewClientTLSConfig(ep.SPKIPin, tlsOpts...)
	if err != nil {
		return nil, err
	}
	lanTimeout := opts.LANTimeout
	if lanTimeout <= 0 {
		lanTimeout = DefaultLANTimeout
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultConnectTimeout
	}

	type attempt struct {
		addr    string
		timeout time.Duration
	}
	var attempts []attempt
	pe := config.PeerEndpoints{LAN: ep.LAN, Tailscale: ep.Tailscale}
	for _, addr := range pe.Ordered(opts.PreferTailscale) {
		t := timeout
		if addr == ep.LAN {
			t = lanTimeout
		}
		attempts = append(attempts, attempt{addr, t})
	}
	if len(attempts) == 0 {
		return nil, errors.New("lender has no LAN or Tailscale endpoint")
	}

	var failures error
	for _, a := range attempts {
		c, err := dialOne(ctx, a.addr, a.timeout, tlsCfg, opts.NetDialer)
		if err == nil {
			return c, nil
		}
		failure := fmt.Errorf("%s: %w", a.addr, err)
		if failures == nil {
			failures = failure
		} else {
			failures = fmt.Errorf("%w | %w", failures, failure)
		}
		if ctx.Err() != nil {
			break
		}
	}
	hint := "check the lender address, daemon and firewall with agent-lend doctor"
	if errors.Is(failures, trust.ErrSPKIMismatch) {
		hint = "identity check failed; verify the lender and address with agent-lend peers and select the correct --peer"
	}
	if errors.Is(failures, trust.ErrSPKIMismatch) {
		return nil, fmt.Errorf("could not reach lender: %w (%s)", failures, hint)
	}
	return nil, fmt.Errorf("%w: %w (%s)", ErrLenderUnreachable, failures, hint)
}

func dialOne(ctx context.Context, addr string, timeout time.Duration, tlsCfg *tls.Config,
	netDial func(context.Context, string, string) (net.Conn, error)) (*Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if netDial == nil {
		var d net.Dialer
		netDial = d.DialContext
	}
	rawTCP, err := netDial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	tlsConn := tls.Client(rawTCP, tlsCfg.Clone())
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawTCP.Close()
		return nil, err
	}
	if tlsConn.ConnectionState().Version != tls.VersionTLS13 {
		_ = tlsConn.Close()
		return nil, errors.New("lender did not negotiate TLS 1.3")
	}

	raw := &heardConn{Conn: tlsConn}
	raw.last.Store(time.Now().UnixNano())
	mux, err := protocol.NewClientSession(raw, nil)
	if err != nil {
		_ = tlsConn.Close()
		return nil, err
	}
	ctrl, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamControl})
	if err != nil {
		_ = mux.Close()
		return nil, err
	}
	c := &Conn{
		raw:      raw,
		mux:      mux,
		codec:    protocol.NewControlCodec(ctrl),
		endpoint: addr,
		waiters:  make(map[string]chan protocol.Envelope),
		events:   make(chan protocol.Envelope, eventBuffer),
		done:     make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// Endpoint reports which address the connection was established to.
func (c *Conn) Endpoint() string { return c.endpoint }

// Events delivers unsolicited control messages. It is closed when the
// connection ends.
func (c *Conn) Events() <-chan protocol.Envelope { return c.events }

// Done is closed once the connection has ended.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Close tears down the connection and every stream on it.
func (c *Conn) Close() error {
	c.shutdown()
	return nil
}

// down reports whether the connection has ended, even if Done is not closed yet.
func (c *Conn) down() bool { return c.mux.IsClosed() }

// silence is how long ago the lender was last heard.
func (c *Conn) silence() time.Duration {
	d := time.Since(time.Unix(0, c.raw.last.Load()))
	if d < 0 {
		// The clock was set back, so the time is unknown.
		return 24 * time.Hour
	}
	return d
}

// answers pings the lender. Anything heard from it while waiting counts too.
func (c *Conn) answers(ctx context.Context, wait time.Duration) bool {
	before := c.raw.reads.Load()
	pong := make(chan error, 1)
	go func() {
		_, err := c.mux.Ping()
		pong <- err
	}()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case err := <-pong:
		return err == nil
	case <-ctx.Done():
	case <-t.C:
	}
	return c.raw.reads.Load() != before
}

func (c *Conn) shutdown() {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		_ = c.mux.Close()
		_ = c.raw.Close()
	})
}

func (c *Conn) readLoop() {
	defer func() {
		c.shutdown()
		c.mu.Lock()
		for id, ch := range c.waiters {
			close(ch)
			delete(c.waiters, id)
		}
		c.mu.Unlock()
		close(c.events)
		close(c.done)
	}()
	for {
		env, err := c.codec.ReadEnvelope()
		if err != nil {
			return
		}
		if env.ID != "" {
			c.mu.Lock()
			ch, ok := c.waiters[env.ID]
			delete(c.waiters, env.ID)
			c.mu.Unlock()
			if ok {
				ch <- env
				continue
			}
		}
		select {
		case c.events <- env:
		default:
			// A consumer that stopped reading must not stall replies.
		}
	}
}

// openStream opens a typed data stream for a session.
func (c *Conn) openStream(t protocol.StreamType, sessionID string) (*yamux.Stream, error) {
	return protocol.OpenTypedStream(c.mux, protocol.StreamHeader{Type: t, SessionID: sessionID})
}

// expect registers interest in the reply to id before the request is sent.
func (c *Conn) expect(id string) (chan protocol.Envelope, error) {
	ch := make(chan protocol.Envelope, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	c.waiters[id] = ch
	return ch, nil
}

func (c *Conn) forget(id string) {
	c.mu.Lock()
	delete(c.waiters, id)
	c.mu.Unlock()
}

func (c *Conn) await(ctx context.Context, id string, ch chan protocol.Envelope) (protocol.Envelope, error) {
	select {
	case env, ok := <-ch:
		if !ok {
			return protocol.Envelope{}, ErrClosed
		}
		if env.Type == protocol.MsgError {
			msg, _ := protocol.DecodePayload[protocol.ErrorMessage](env)
			return env, &LenderError{Code: msg.Code, Message: msg.Message}
		}
		return env, nil
	case <-ctx.Done():
		c.forget(id)
		return protocol.Envelope{}, ctx.Err()
	}
}

// call sends a request and waits for the reply carrying the same ID.
func (c *Conn) call(ctx context.Context, t protocol.MessageType, payload any) (protocol.Envelope, error) {
	id := newID("m")
	ch, err := c.expect(id)
	if err != nil {
		return protocol.Envelope{}, err
	}
	if err := c.codec.WriteMessage(t, id, payload); err != nil {
		// A lender that answers and hangs up at once (pairing does) can end
		// the session before the write returns. The answer still counts:
		// dropping it would report a pairing that worked as failed.
		select {
		case <-c.done:
		case <-time.After(time.Second):
		case <-ctx.Done():
		}
		c.forget(id)
		select {
		case env, ok := <-ch:
			if ok {
				ch <- env
				return c.await(ctx, id, ch)
			}
		default:
		}
		return protocol.Envelope{}, err
	}
	return c.await(ctx, id, ch)
}

// Pair redeems a single-use pairing code. It must be the first request on a
// fresh connection. The returned token is the borrower's bearer credential.
func (c *Conn) Pair(ctx context.Context, code, myName string, reverse *protocol.ReverseInvite) (protocol.PairResponse, error) {
	env, err := c.call(ctx, protocol.MsgPairRequest, protocol.PairRequest{Code: code, PeerName: myName, Reverse: reverse})
	if err != nil {
		return protocol.PairResponse{}, err
	}
	resp, err := protocol.DecodePayload[protocol.PairResponse](env)
	if err != nil {
		return resp, err
	}
	if !resp.Accepted {
		return resp, fmt.Errorf("pairing rejected: %s", resp.Reason)
	}
	return resp, nil
}

// Authenticate proves the borrower's identity with its bearer token and
// returns the lender's display name.
func (c *Conn) Authenticate(ctx context.Context, peerID, token string) (string, error) {
	env, err := c.call(ctx, protocol.MsgAuthRequest, protocol.AuthRequest{PeerID: peerID, Token: token})
	if err != nil {
		return "", err
	}
	resp, err := protocol.DecodePayload[protocol.AuthResponse](env)
	if err != nil {
		return "", err
	}
	if !resp.Authenticated {
		if resp.Code == protocol.AuthCodeUnpaired {
			return "", ErrUnpaired
		}
		return "", fmt.Errorf("authentication rejected: %s", resp.Reason)
	}
	return resp.LenderName, nil
}

// RequestLease asks the lender for a lease and waits for the lender's
// decision, which may take as long as the lender's approval dialog.
func (c *Conn) RequestLease(ctx context.Context, req protocol.LeaseRequest) (protocol.LeaseApproval, error) {
	if protocol.UsesUSD(req.Agent, req.Mode) {
		if err := req.ValidateUSD(); err != nil {
			return protocol.LeaseApproval{}, err
		}
	}
	if req.RequestID == "" {
		req.RequestID = newID("req")
	}
	env, err := c.call(ctx, protocol.MsgLeaseRequest, req)
	if err != nil {
		return protocol.LeaseApproval{}, err
	}
	resp, err := protocol.DecodePayload[protocol.LeaseApproval](env)
	if err != nil {
		return resp, err
	}
	if !resp.Approved {
		return resp, fmt.Errorf("lease denied: %s", resp.Reason)
	}
	if protocol.UsesUSD(req.Agent, req.Mode) && (resp.USDVersion != protocol.USDVersion || resp.Budget != req.Budget || resp.Agent != req.Agent || (resp.Mode == protocol.ModeProxy) != (req.Mode == protocol.ModeProxy)) {
		_ = c.ReleaseLease(ctx, resp.LeaseID, "USD enforcement unsupported")
		return resp, fmt.Errorf("lender did not confirm the approved USD budget")
	}
	return resp, nil
}

// ReleaseLease ends a lease early. The lender only replies on failure, so a
// heartbeat round trip is used as a barrier to collect that failure.
func (c *Conn) ReleaseLease(ctx context.Context, leaseID, reason string) error {
	id := newID("rel")
	ch, err := c.expect(id)
	if err != nil {
		return err
	}
	defer c.forget(id)
	if err := c.codec.WriteMessage(protocol.MsgLeaseRelease, id, protocol.LeaseRelease{LeaseID: leaseID, Reason: reason}); err != nil {
		return err
	}
	if err := c.Ping(ctx); err != nil {
		return err
	}
	select {
	case env, ok := <-ch:
		if ok && env.Type == protocol.MsgError {
			msg, _ := protocol.DecodePayload[protocol.ErrorMessage](env)
			return fmt.Errorf("release %s: %s", leaseID, msg.Message)
		}
	default:
	}
	return nil
}

// LeaseStatus asks the lender about one of this borrower's leases.
func (c *Conn) LeaseStatus(ctx context.Context, leaseID string) (protocol.LeaseStatus, error) {
	env, err := c.call(ctx, protocol.MsgLeaseStatus, protocol.LeaseStatus{LeaseID: leaseID})
	if err != nil {
		return protocol.LeaseStatus{}, err
	}
	if env.Type == protocol.MsgError {
		msg, _ := protocol.DecodePayload[protocol.ErrorMessage](env)
		return protocol.LeaseStatus{}, fmt.Errorf("lease status: %s", msg.Message)
	}
	return protocol.DecodePayload[protocol.LeaseStatus](env)
}

// Ping performs a heartbeat round trip.
func (c *Conn) Ping(ctx context.Context) error {
	_, err := c.call(ctx, protocol.MsgHeartbeat, protocol.Heartbeat{SentAt: time.Now().UTC()})
	return err
}

func newID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}
