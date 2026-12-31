package lender

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
)

const (
	// defaultMaxUnauthConns is far more than friends need. A waiting connection
	// costs little, and the more fit, the longer a friend that logs in slowly
	// keeps its slot while another host keeps connecting.
	defaultMaxUnauthConns = 128
	// loginMaxBytes is what a connection may send before it has logged in. A
	// login or pairing takes a few KB; without a limit an unpaired host could
	// fill every stream buffer of its connection.
	loginMaxBytes = 64 << 10
)

var errLoginTooLong = errors.New("too much data before login")

// How far a connection got with logging in.
const (
	loginSilent int32 = iota
	loginTalking
	loginEncrypted // the TLS handshake is done
)

// loginConn is an accepted connection below its TLS layer.
type loginConn struct {
	net.Conn
	source string
	stage  atomic.Int32
	left   atomic.Int64
	done   atomic.Bool // logged in; no byte limit any more
}

func newLoginConn(c net.Conn) *loginConn {
	lc := &loginConn{Conn: c, source: sourceOf(c.RemoteAddr())}
	lc.left.Store(loginMaxBytes)
	return lc
}

func (c *loginConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && !c.done.Load() {
		c.stage.CompareAndSwap(loginSilent, loginTalking)
		if c.left.Add(-int64(n)) < 0 {
			return 0, errLoginTooLong
		}
	}
	return n, err
}

// sourceOf names who is connecting: an IPv4 address, or an IPv6 /64, because one
// host can use every address of its /64.
func sourceOf(addr net.Addr) string {
	ap, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return addr.String()
	}
	ip := ap.Addr().Unmap().WithZone("")
	if ip.Is4() {
		return ip.String()
	}
	p, _ := ip.Prefix(64)
	return p.String()
}

// loginSlots holds the connections that have not logged in yet. When it is full
// it gives up an old one instead of refusing the new one, so hosts that
// connect and wait cannot keep friends out. One source may hold only half of the
// slots; several friends behind one router share a source.
type loginSlots struct {
	max, perSource int

	mu     sync.Mutex
	conns  []*loginConn // oldest first
	closed bool
}

func newLoginSlots(limit int) *loginSlots {
	return &loginSlots{max: limit, perSource: max(1, limit/2)}
}

// add takes a slot for c. The caller must close the connection it returns, if
// any: it lost its slot to c, or is c itself after closeAll.
func (s *loginSlots) add(c *loginConn) (dropped *loginConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return c
	}
	held := map[string]int{}
	busiest := 0
	for _, o := range s.conns {
		held[o.source]++
		busiest = max(busiest, held[o.source])
	}
	switch {
	case held[c.source] >= s.perSource:
		dropped = s.dropLocked(func(o *loginConn) bool { return o.source == c.source })
	case len(s.conns) >= s.max:
		dropped = s.dropLocked(func(o *loginConn) bool { return held[o.source] == busiest })
	}
	s.conns = append(s.conns, c)
	return dropped
}

// dropLocked removes the oldest of the matching connections that got least far.
// A friend sends its first bytes at once, so silent connections go first.
func (s *loginSlots) dropLocked(match func(*loginConn) bool) *loginConn {
	at := -1
	for i, o := range s.conns {
		if match(o) && (at < 0 || o.stage.Load() < s.conns[at].stage.Load()) {
			at = i
		}
	}
	if at < 0 {
		return nil
	}
	c := s.conns[at]
	s.conns = slices.Delete(s.conns, at, at+1)
	return c
}

// remove frees c's slot, if it still has one.
func (s *loginSlots) remove(c *loginConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.Index(s.conns, c); i >= 0 {
		s.conns = slices.Delete(s.conns, i, i+1)
	}
}

func (s *loginSlots) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, c := range s.conns {
		_ = c.Close()
	}
}
