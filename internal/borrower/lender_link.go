package borrower

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	// redialMin and redialMax bound the pause between two dials.
	redialMin = time.Second
	redialMax = 30 * time.Second
	// linkWait is how long a request that was not sent waits for a connection.
	linkWait = 20 * time.Second
	// probeAfter is how long a connection may be silent before a new request
	// checks it first, and probeWait how long the check may take.
	probeAfter = 5 * time.Second
	probeWait  = 5 * time.Second
	// A jump of the wall clock by wakeGap between two ticks means this computer
	// slept longer than the lender keeps a silent connection.
	wakeTick = 5 * time.Second
	wakeGap  = time.Minute
	wakeWait = 10 * time.Second
)

// LeaseOverError reports that dialing again is pointless: the lease ended or
// the lender no longer knows this machine.
type LeaseOverError struct{ Reason string }

func (e *LeaseOverError) Error() string { return "the lease has ended: " + e.Reason }

// NotConnectedError reports a request that was not sent, because the lender
// could not be reached in time.
type NotConnectedError struct{ Cause error }

func (e *NotConnectedError) Error() string {
	msg := "no connection to the lender, still trying to reconnect. This request was not sent"
	if e.Cause != nil {
		msg += fmt.Sprintf(" (%v)", e.Cause)
	}
	return msg
}

// Redial opens a new connection for the lease of a LenderLink and returns the
// lease's current status. It returns a *LeaseOverError when it can't ever work.
type Redial func(ctx context.Context) (*Conn, protocol.LeaseStatus, error)

// LinkState is the kind of a LinkUpdate.
type LinkState int

const (
	// LinkEvent carries an unsolicited message of the lender.
	LinkEvent LinkState = iota
	// LinkLost means the connection dropped. The link is dialing again.
	LinkLost
	// LinkRestored means there is a new connection, and carries the status.
	LinkRestored
	// LinkOver means the link gave up for the given reason. It is the last one.
	LinkOver
)

// LinkUpdate is something that happened on a LenderLink, in order.
type LinkUpdate struct {
	State  LinkState
	Event  protocol.Envelope
	Status protocol.LeaseStatus
	Reason string
}

// LenderLink keeps one lease connected to its lender for a whole run. When the
// connection drops it dials again, one dial at a time, until it is closed or
// the lease is over.
type LenderLink struct {
	leaseID string
	redial  Redial
	ctx     context.Context
	cancel  context.CancelFunc
	updates chan LinkUpdate
	kick    chan struct{}
	workers sync.WaitGroup

	mu      sync.Mutex
	conn    *Conn         // nil while disconnected
	changed chan struct{} // closed when conn or over changes
	over    *LeaseOverError
	lastErr error
}

// NewLenderLink takes over conn. Updates must be read until Close.
func NewLenderLink(conn *Conn, leaseID string, redial Redial) *LenderLink {
	ctx, cancel := context.WithCancel(context.Background())
	l := &LenderLink{
		leaseID: leaseID, redial: redial, ctx: ctx, cancel: cancel, conn: conn,
		updates: make(chan LinkUpdate, eventBuffer),
		kick:    make(chan struct{}, 1),
		changed: make(chan struct{}),
	}
	l.workers.Go(func() { l.run(conn) })
	return l
}

// Updates delivers the lender's messages and changes of the connection.
func (l *LenderLink) Updates() <-chan LinkUpdate { return l.updates }

// Conn is the current connection, or nil while there is none.
func (l *LenderLink) Conn() *Conn {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == nil || l.conn.down() {
		return nil
	}
	return l.conn
}

// Close ends the connection and any dial in progress, and waits for both.
func (l *LenderLink) Close() error {
	l.cancel()
	l.workers.Wait()
	return nil
}

func (l *LenderLink) set(conn *Conn, over *LeaseOverError) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.conn, l.over = conn, over
	close(l.changed)
	l.changed = make(chan struct{})
}

func (l *LenderLink) send(u LinkUpdate) {
	select {
	case l.updates <- u:
	case <-l.ctx.Done():
	}
}

func (l *LenderLink) run(conn *Conn) {
	for conn != nil {
		ended := l.follow(conn)
		_ = conn.Close()
		if l.ctx.Err() != nil {
			l.set(nil, nil)
			return
		}
		if ended != "" {
			// The reader of Updates has seen the message that said so.
			l.set(nil, &LeaseOverError{ended})
			return
		}
		l.set(nil, nil)
		l.send(LinkUpdate{State: LinkLost})
		conn = l.reconnect()
	}
}

// follow passes on messages until the connection or the link ends. It returns
// why the lease ended, if the lender said so.
func (l *LenderLink) follow(conn *Conn) (ended string) {
	tick := time.NewTicker(wakeTick)
	defer tick.Stop()
	last := time.Now().Round(0)
	for {
		select {
		case <-l.ctx.Done():
			return ended
		case ev, ok := <-conn.Events():
			if !ok {
				return ended
			}
			if why := leaseEnd(ev, l.leaseID); why != "" {
				ended = why
			}
			l.send(LinkUpdate{State: LinkEvent, Event: ev})
		case <-tick.C:
			now := time.Now().Round(0)
			if now.Sub(last) > wakeGap {
				l.workers.Go(func() {
					if !conn.answers(l.ctx, wakeWait) {
						_ = conn.Close()
					}
				})
			}
			last = now
		}
	}
}

// leaseEnd returns the reason when ev ends the lease.
func leaseEnd(ev protocol.Envelope, leaseID string) string {
	switch ev.Type {
	case protocol.MsgLeaseRevoke:
		var rv protocol.LeaseRevoke
		if json.Unmarshal(ev.Payload, &rv) == nil && rv.LeaseID == leaseID {
			return firstNonBlank(CleanText(rv.Reason, 120), "ended by the lender")
		}
	case protocol.MsgLeaseUsage, protocol.MsgLeaseStatus:
		var st protocol.LeaseStatus
		if json.Unmarshal(ev.Payload, &st) == nil && st.LeaseID == leaseID && LeaseEnded(st.State) {
			return firstNonBlank(CleanText(st.Reason, 120), "lease "+string(st.State))
		}
	}
	return ""
}

// LeaseEnded reports whether a lease in this state can't be used again.
func LeaseEnded(s protocol.LeaseState) bool {
	switch s {
	case protocol.LeaseRevoked, protocol.LeaseExpired, protocol.LeaseReleased:
		return true
	}
	return false
}

// reconnect dials until it works. It returns nil when the link is closed or
// the lease is over.
func (l *LenderLink) reconnect() *Conn {
	delay := redialMin
	for {
		conn, st, err := l.redial(l.ctx)
		if l.ctx.Err() != nil {
			if err == nil {
				_ = conn.Close()
			}
			return nil
		}
		if err == nil {
			l.mu.Lock()
			l.lastErr = nil
			l.mu.Unlock()
			l.set(conn, nil)
			l.send(LinkUpdate{State: LinkRestored, Status: st})
			return conn
		}
		var over *LeaseOverError
		if errors.As(err, &over) {
			l.set(nil, over)
			l.send(LinkUpdate{State: LinkOver, Reason: over.Reason})
			return nil
		}
		l.mu.Lock()
		l.lastErr = err
		l.mu.Unlock()

		if !l.sleep(redialMin) {
			return nil
		}
		// A request that needs the connection ends the rest of the pause.
		rest := time.NewTimer(time.Duration(float64(delay-redialMin) * (0.8 + 0.4*rand.Float64())))
		select {
		case <-l.ctx.Done():
			rest.Stop()
			return nil
		case <-l.kick:
			rest.Stop()
			delay = redialMin
		case <-rest.C:
			delay = min(2*delay, redialMax)
		}
	}
}

func (l *LenderLink) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-l.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Wait returns the connection, waiting for a new one while there is none.
func (l *LenderLink) Wait(ctx context.Context) (*Conn, error) {
	for {
		l.mu.Lock()
		conn, over, changed, cause := l.conn, l.over, l.changed, l.lastErr
		l.mu.Unlock()
		if over != nil {
			return nil, over
		}
		if conn != nil && !conn.down() {
			return conn, nil
		}
		select {
		case l.kick <- struct{}{}:
		default:
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, &NotConnectedError{cause}
		case <-l.ctx.Done():
			return nil, ErrClosed
		}
	}
}

// openAPI opens a stream for one request. No part of the request is sent
// before it returns, so it is free to try again on a new connection.
func (l *LenderLink) openAPI(ctx context.Context) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, linkWait)
	defer cancel()
	for {
		conn, err := l.Wait(ctx)
		if err != nil {
			return nil, err
		}
		if conn.silence() > probeAfter && !conn.answers(ctx, probeWait) {
			if ctx.Err() != nil {
				return nil, &NotConnectedError{errors.New("the lender does not answer")}
			}
			// Another request may still get its reply over a stalled
			// connection. Then the keep-alive decides when it is dead.
			if conn.requests.Load() == 0 {
				_ = conn.Close()
			}
			continue
		}
		stream, err := conn.openStream(protocol.StreamAPI, l.leaseID)
		if err == nil {
			conn.requests.Add(1)
			return &requestStream{Conn: stream, done: sync.OnceFunc(func() { conn.requests.Add(-1) })}, nil
		}
		_ = conn.Close()
	}
}

// requestStream counts as a request in progress until it is closed.
type requestStream struct {
	net.Conn
	done func()
}

func (s *requestStream) Close() error {
	defer s.done()
	return s.Conn.Close()
}
