package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
)

// relay is the network between a borrower and its lender.
type relay struct {
	ln net.Listener

	mu     sync.Mutex
	target string
	down   bool
	conns  []net.Conn
	stall  *atomic.Bool // of the connections made so far
	dials  int
}

func startRelay(t *testing.T, target string) *relay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{ln: ln, target: target, stall: new(atomic.Bool)}
	t.Cleanup(func() { _ = ln.Close(); r.cut() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			r.serve(c)
		}
	}()
	return r
}

func (r *relay) addr() string { return r.ln.Addr().String() }

func (r *relay) serve(c net.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dials++
	if r.down {
		_ = c.Close()
		return
	}
	s, err := net.Dial("tcp", r.target)
	if err != nil {
		_ = c.Close()
		return
	}
	r.conns = append(r.conns, c, s)
	stall := r.stall
	pass := func(dst, src net.Conn) {
		defer func() { _ = dst.Close(); _ = src.Close() }()
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			if stall.Load() {
				continue
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go pass(c, s)
	go pass(s, c)
}

// cut drops every connection and refuses new ones until restore.
func (r *relay) cut() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down = true
	for _, c := range r.conns {
		_ = c.Close()
	}
	r.conns = nil
}

func (r *relay) restore(target string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down = false
	if target != "" {
		r.target = target
	}
}

// freeze silently loses all data of the current connections, as after a
// laptop slept or changed networks. New ones work.
func (r *relay) freeze() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stall.Store(true)
	r.stall = new(atomic.Bool)
}

func (r *relay) dialled() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dials
}

// serveRelayed starts proxy-serve on a lease whose lender is behind a relay.
func serveRelayed(t *testing.T, p *apiPair, ctx context.Context) (s *apiStream, r *relay, url, secret, leaseID string) {
	t.Helper()
	r = startRelay(t, p.daemon.Addr())
	p.setEndpoints(t, config.PeerEndpoints{LAN: r.addr()})
	s = p.borrower.stream(t, ctx, "api", "proxy-serve", "--peer", p.lenderID, "--agent", "claude")
	s.expect("awaiting_approval")
	ready := s.expect("ready")
	url, secret = ready["proxy_url"].(string), ready["secret"].(string)
	leaseID = ready["lease"].(map[string]any)["lease_id"].(string)
	if c := proxyRequest(t, url, secret); c != http.StatusOK {
		t.Fatalf("first request = %d", c)
	}
	return s, r, url, secret, leaseID
}

func (p *apiPair) setEndpoints(t *testing.T, e config.PeerEndpoints) {
	t.Helper()
	err := config.UpdatePeers(p.borrower.paths.PeersPath(), func(store *config.PeerStore) (bool, error) {
		for i := range store.Peers {
			store.Peers[i].Endpoints = e
		}
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// skipUsage returns the next event that is not a usage update.
func (s *apiStream) skipUsage() map[string]any {
	s.t.Helper()
	for {
		if m := s.next(); m["type"] != "usage" {
			return m
		}
	}
}

func (s *apiStream) want(typ, reason string) {
	s.t.Helper()
	m := s.skipUsage()
	got, _ := m["reason"].(string)
	if m["type"] != typ || !strings.Contains(got, reason) {
		s.t.Fatalf("event = %v, want %s with %q", m, typ, reason)
	}
}

func TestReconnect_AfterNetworkDrop(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	s, r, url, secret, _ := serveRelayed(t, p, t.Context())
	r.cut()
	s.want("paused", "reconnecting")
	time.AfterFunc(2*time.Second, func() { r.restore("") })
	// Sent while the network is down, it waits and then works.
	if c := proxyRequest(t, url, secret); c != http.StatusOK {
		t.Errorf("request after the drop = %d", c)
	}
	s.want("resumed", "")
	if c := proxyRequest(t, url, secret); c != http.StatusOK {
		t.Errorf("request after reconnecting = %d", c)
	}
	s.send(`{"cmd":"release"}`)
	s.want("ended", "released by borrower")
}

func TestReconnect_AfterLenderRestart(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	s, r, url, secret, leaseID := serveRelayed(t, p, t.Context())
	if err := p.daemon.Stop(); err != nil {
		t.Fatal(err)
	}
	s.want("paused", "reconnecting")
	d := startAPILender(t, p.lender, approveAll{})
	r.restore(d.Addr())
	if c := proxyRequest(t, url, secret); c != http.StatusOK {
		t.Errorf("request after the restart = %d", c)
	}
	s.want("resumed", "")
	s.send(`{"cmd":"stop"}`)
	s.want("stopped", "")
	if _, ok, _ := borrower.NewLeaseBook(p.borrower.paths.DataDir).Find(leaseID); !ok {
		t.Error("the lease was forgotten")
	}
}

// The LAN address stops working and only the other one is left.
func TestReconnect_FallsBackToTailscale(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	s, r, url, secret, _ := serveRelayed(t, p, t.Context())
	p.setEndpoints(t, config.PeerEndpoints{LAN: r.addr(), Tailscale: p.daemon.Addr()})
	r.cut()
	if c := proxyRequest(t, url, secret); c != http.StatusOK {
		t.Errorf("request = %d", c)
	}
	s.send(`{"cmd":"stop"}`)
}

// A connection that died in silence is noticed before a request is sent on it.
func TestReconnect_AfterSilentLoss(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	s, r, url, secret, _ := serveRelayed(t, p, t.Context())
	r.freeze()
	time.Sleep(6 * time.Second)
	if c := proxyRequest(t, url, secret); c != http.StatusOK {
		t.Errorf("request = %d", c)
	}
	s.send(`{"cmd":"stop"}`)
}

func TestReconnect_StopsWhenLeaseIsOver(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		end    func(*testing.T, *apiPair, string)
		reason string
	}{
		"revoked": {func(t *testing.T, p *apiPair, id string) {
			var out map[string]any
			p.lender.apiJSON(t, &out, "api", "revoke", "--lease", id, "--reason", "need it back")
		}, "lease revoked"},
		"removed by the lender": {func(t *testing.T, p *apiPair, _ string) {
			var out map[string]any
			p.lender.apiJSON(t, &out, "api", "peer", "remove", "--peer", p.borrowerID)
		}, "removed this device"},
		"removed here": {func(t *testing.T, p *apiPair, _ string) {
			err := config.UpdatePeers(p.borrower.paths.PeersPath(), func(s *config.PeerStore) (bool, error) {
				return s.Remove(p.lenderID), nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}, "removed on this device"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newAPIPair(t)
			s, r, _, _, leaseID := serveRelayed(t, p, t.Context())
			r.cut()
			s.want("paused", "reconnecting")
			// Let the dial that is already on its way fail.
			time.Sleep(300 * time.Millisecond)
			tc.end(t, p, leaseID)
			r.restore("")
			s.want("ended", tc.reason)
			if c := s.exit(); c != exitOK {
				t.Errorf("exit %d", c)
			}
			if _, ok, _ := borrower.NewLeaseBook(p.borrower.paths.DataDir).Find(leaseID); ok {
				t.Error("the lease is still in the lease book")
			}
		})
	}
}

func TestReconnect_ReleaseAndStopWhileOffline(t *testing.T) {
	t.Parallel()
	p := newAPIPair(t)
	s, r, _, _, leaseID := serveRelayed(t, p, t.Context())
	r.cut()
	s.want("paused", "reconnecting")
	// Still trying, but not in a tight loop.
	before := r.dialled()
	time.Sleep(3 * time.Second)
	if n := r.dialled() - before; n < 1 || n > 4 {
		t.Errorf("%d dials in 3 seconds", n)
	}
	start := time.Now()
	s.send(`{"cmd":"stop"}`)
	s.want("stopped", "")
	s.exit()
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("stopping took %s", d)
	}

	r.restore("")
	s = p.borrower.stream(t, t.Context(), "api", "proxy-serve", "--resume", leaseID)
	s.expect("ready")
	r.cut()
	s.want("paused", "reconnecting")
	s.send(`{"cmd":"release"}`)
	s.want("ended", "lender offline")
	s.exit()
	if _, ok, _ := borrower.NewLeaseBook(p.borrower.paths.DataDir).Find(leaseID); ok {
		t.Error("the released lease is still in the lease book")
	}
}

// A request that may have reached the lender is never sent a second time.
func TestReconnect_NeverRepeatsARequest(t *testing.T) {
	t.Parallel()
	var requests atomic.Int64
	l := startScriptedLender(t, func(stream net.Conn, hangUp func()) {
		defer func() { _ = stream.Close() }()
		req, err := http.ReadRequest(bufio.NewReader(stream))
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		if requests.Add(1) == 1 {
			hangUp()
			return
		}
		_, _ = io.WriteString(stream, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
	})
	h := newHarness(t)
	h.write(t, h.paths.ConfigDir, "borrower.json", contractBorrower)
	h.write(t, h.paths.ConfigDir, "peers.json", `{"version":1,"peers":[{"id":"p1","name":"friend","role":"lender","endpoints":{"lan":"`+l.addr+`"},"spki_pin":"`+l.pin+`","token":"secret","added_at":"2026-01-02T03:04:05Z","last_seen_at":"0001-01-01T00:00:00Z"}]}`)
	h.write(t, h.paths.DataDir, "borrowed.json", `{"leases":[`+contractServeLease+`]}`)
	s := h.stream(t, t.Context(), "api", "proxy-serve", "--resume", "l1")
	ready := s.expect("ready")
	url := ready["proxy_url"].(string)
	post := func() (int, string) {
		req, _ := http.NewRequest(http.MethodPost, url+"/responses", strings.NewReader(`{"model":"m"}`))
		req.Header.Set("Authorization", "Bearer "+ready["secret"].(string))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// The lender hangs up once it has the first request.
	if code, body := post(); code != http.StatusBadGateway || !strings.Contains(body, "did not send it again") {
		t.Errorf("cut request = %d %s", code, body)
	}
	if code, _ := post(); code != http.StatusOK {
		t.Errorf("next request = %d", code)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("the lender got %d requests, want 2", n)
	}
	s.send(`{"cmd":"stop"}`)
	s.exit()
}

// `use` keeps one agent process working across a drop.
func TestReconnect_RunningAgent(t *testing.T) {
	t.Parallel()
	p := newProcessPair(t, approveAll{})
	cmd := p.command("prompts", "use", "claude", "--5h", "10", "--", "-p", "x")
	var errs lockedBuffer
	cmd.Stderr = &errs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	prompt := func(n string) string {
		if err := os.WriteFile(filepath.Join(p.dir, "go"+n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return p.file(t, "reply"+n)
	}
	if got := prompt("1"); !strings.HasPrefix(got, "200 ") {
		t.Fatalf("first prompt: %s", got)
	}
	p.relay.cut()
	time.AfterFunc(2*time.Second, func() { p.relay.restore("") })
	if got := prompt("2"); !strings.HasPrefix(got, "200 ") {
		t.Errorf("second prompt: %s", got)
	}
	if err := <-done; err != nil || !strings.Contains(errs.String(), "2 requests") || !strings.Contains(errs.String(), "Lease active.") {
		t.Errorf("agent-lend: %v\n%s", err, errs.String())
	}
}

// Dropping the connection again and again leaves nothing running.
func TestReconnect_LeaksNothing(t *testing.T) {
	p := newAPIPair(t)
	base := runtime.NumGoroutine()
	s, r, url, secret, _ := serveRelayed(t, p, t.Context())
	for range 5 {
		r.cut()
		s.want("paused", "reconnecting")
		r.restore("")
		if c := proxyRequest(t, url, secret); c != http.StatusOK {
			t.Fatalf("request = %d", c)
		}
		s.want("resumed", "")
	}
	s.send(`{"cmd":"stop"}`)
	s.want("stopped", "")
	s.exit()
	_ = s.stdin.Close()
	r.cut()
	_ = r.ln.Close()
	http.DefaultClient.CloseIdleConnections()
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		n := runtime.NumGoroutine()
		if n <= base+2 {
			return
		}
		if time.Now().After(end) {
			buf := make([]byte, 1<<20)
			t.Fatalf("%d goroutines, %d before\n%s", n, base, buf[:runtime.Stack(buf, true)])
		}
	}
}
