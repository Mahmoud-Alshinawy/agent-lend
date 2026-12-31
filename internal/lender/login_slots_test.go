package lender

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

type addrConn struct {
	net.Conn
	addr string
}

func (c addrConn) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(c.addr))
}

func TestSourceOf(t *testing.T) {
	t.Parallel()
	for addr, want := range map[string]string{
		"192.0.2.7:5000":              "192.0.2.7",
		"[::ffff:192.0.2.7]:5000":     "192.0.2.7",
		"[2001:db8:1:2:aaaa::1]:5000": "2001:db8:1:2::/64",
		"[2001:db8:1:2:bbbb::2]:6000": "2001:db8:1:2::/64",
		"[2001:db8:1:3::1]:5000":      "2001:db8:1:3::/64",
		"[fe80::1234:5678%eth0]:5000": "fe80::/64",
		"127.0.0.1:1":                 "127.0.0.1",
	} {
		if got := sourceOf(net.TCPAddrFromAddrPort(netip.MustParseAddrPort(addr))); got != want {
			t.Errorf("sourceOf(%s) = %s, want %s", addr, got, want)
		}
	}
}

func TestLoginSlots(t *testing.T) {
	t.Parallel()
	conn := func(ip string, stage int32) *loginConn {
		c := newLoginConn(addrConn{addr: ip + ":1"})
		c.stage.Store(stage)
		return c
	}
	s := newLoginSlots(8)
	// A friend that is logging in, then a host that connects and waits.
	friend := conn("192.0.2.1", loginTalking)
	s.add(friend)
	var idle []*loginConn
	for i := range 20 {
		c := conn("192.0.2.66", loginSilent)
		dropped := s.add(c)
		if i < 4 && dropped != nil || i >= 4 && dropped != idle[i-4] {
			t.Fatalf("connection %d dropped %+v, want the source's oldest", i, dropped)
		}
		idle = append(idle, c)
	}
	// Behind the same router, the one that talks stays.
	neighbour := conn("192.0.2.66", loginTalking)
	s.add(neighbour)
	for range 20 {
		if d := s.add(conn("192.0.2.66", loginSilent)); d == neighbour || d == friend {
			t.Fatal("dropped a connection that was logging in")
		}
	}
	// When everything is full, the busiest source makes room.
	for i := range 20 {
		if d := s.add(conn(netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}).String(), loginSilent)); d == friend || i < 3 && d != nil || i >= 3 && d == nil {
			t.Fatalf("host %d dropped %+v", i, d)
		}
	}
	s.remove(friend)
	s.remove(friend)
	if len(s.conns) != 7 {
		t.Errorf("%d slots in use, want 7", len(s.conns))
	}
}

// A host that is not paired holds as many connections as it can, from the same
// address as the friend.
func TestLogin_IdleHostCannotKeepFriendsOut(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	stop := make(chan struct{})
	defer close(stop)
	for range 100 {
		go func() {
			for {
				c, err := net.Dial("tcp", h.d.Addr())
				if err == nil {
					go func() { <-stop; _ = c.Close() }()
					_, _ = c.Read(make([]byte, 1))
					_ = c.Close()
				}
				select {
				case <-stop:
					return
				case <-time.After(200 * time.Millisecond):
				}
			}
		}()
	}
	eventually(t, "the slots of that address to fill up", func() bool {
		h.d.logins.mu.Lock()
		defer h.d.logins.mu.Unlock()
		return len(h.d.logins.conns) >= defaultMaxUnauthConns/2
	})
	for range 30 {
		bc := h.connect() // fails the test if it is refused
		_ = bc.mux.Close()
	}
	// Those already logged in are not affected.
	_ = h.conn.ctrl.WriteMessage(protocol.MsgHeartbeat, "", protocol.Heartbeat{})
	h.conn.next(protocol.MsgHeartbeatAck)
}

func TestLogin_DataBeforeLoginIsLimited(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	mux, _ := dialTestClient(t, h.d.Addr(), h.d.SPKIPin())
	sent := 0
	for range 30 {
		s, err := mux.OpenStream()
		if err != nil {
			break
		}
		_ = s.SetWriteDeadline(time.Now().Add(5 * time.Second))
		n, err := s.Write(make([]byte, 100<<10))
		sent += n
		if err != nil {
			break
		}
	}
	eventually(t, "the connection to be closed", mux.IsClosed)
	t.Logf("%d bytes went out before the lender hung up", sent)
}

func TestLogin_SilentConnectionIsClosedSoon(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true, tune: func(d *Server) { d.handshakeTimeout = 2 * time.Second }})
	c, err := net.Dial("tcp", h.d.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("the lender sent something")
	}
	if d := time.Since(start); d > 1900*time.Millisecond {
		t.Errorf("closed after %s", d)
	}
}

// A connection that logs in while the server stops is in neither list Stop goes
// through; Stop used to wait for it forever.
func TestLogin_WhileStoppingIsClosed(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	if err := h.d.Stop(); err != nil {
		t.Fatal(err)
	}
	pc := &peerConn{closeCh: make(chan struct{})}
	h.d.registerPeerConn("late", pc)
	if !pc.isClosed() {
		t.Error("a connection that logged in late stays open")
	}
	late := &loginConn{source: "late"}
	if h.d.logins.add(late) != late {
		t.Error("a connection accepted late may wait for its login")
	}
}
