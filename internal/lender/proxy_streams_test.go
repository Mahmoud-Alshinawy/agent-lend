package lender

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestProxyRequestHeaderLimit(t *testing.T) {
	h := newProxyHarness(t, nil)
	s := h.open("no-such-lease")
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(20 * time.Second))
	go func() {
		_, _ = io.WriteString(s, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nX-A: ")
		chunk := []byte(strings.Repeat("a", 64<<10))
		for i := 0; i < 256; i++ {
			if _, err := s.Write(chunk); err != nil {
				return
			}
		}
	}()
	resp, err := http.ReadResponse(bufio.NewReader(s), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("status %d", resp.StatusCode)
	}

	// Large headers under the limit and a body far over it still pass.
	body := `{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"` + strings.Repeat("b", 2<<20) + `"}]}`
	resp, out := h.do("POST", "/v1/messages", map[string]string{"X-A": strings.Repeat("a", 200<<10)}, body)
	if resp.StatusCode != 200 || len(h.up.last().body) < 2<<20 {
		t.Errorf("large request: status %d: %.200s", resp.StatusCode, out)
	}
}

func TestReadRequestHeaderDeadline(t *testing.T) {
	c := &deadlineConn{}
	if _, err := readRequest(c); err == nil {
		t.Fatal("empty request accepted")
	}
	if left := time.Until(c.first); left <= 0 || left > proxyRequestHeaderTimeout {
		t.Errorf("header deadline in %s", left)
	}
}

type deadlineConn struct {
	net.Conn
	first time.Time
}

func (c *deadlineConn) Read([]byte) (int, error) {
	if c.first.IsZero() {
		return 0, errors.New("read before a deadline was set")
	}
	return 0, io.EOF
}

func (c *deadlineConn) SetReadDeadline(t time.Time) error {
	if c.first.IsZero() {
		c.first = t
	}
	return nil
}

func TestProxyIdleStreamsKeepSharedSlotsFree(t *testing.T) {
	h := newProxyHarness(t, nil)
	p := h.d.proxy
	peerStreams := func() int {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.peerStreams[h.peerID]
	}
	waitStreams := func(want int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); peerStreams() != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d open streams, want %d", peerStreams(), want)
			}
		}
	}
	var held []net.Conn
	defer func() {
		for _, s := range held {
			s.Close()
		}
	}()
	for i := 0; i < proxyMaxPeerStreams; i++ {
		s := h.open("no-such-lease")
		_, _ = io.WriteString(s, "G")
		held = append(held, s)
	}
	waitStreams(proxyMaxPeerStreams)
	if n := len(p.handlers); n != 0 {
		t.Errorf("idle streams hold %d shared slots", n)
	}

	// One more is refused at once, and a stream that ends makes room.
	for i := 0; i < 10; i++ {
		resp, _ := h.do("GET", "/v1/models", nil, "")
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(protocol.HeaderRefusal) != proxypolicy.RefusalBusy {
			t.Fatalf("stream over the limit: status %d", resp.StatusCode)
		}
	}
	// Another peer still gets an answer about its own request.
	mine, theirs := net.Pipe()
	defer mine.Close()
	_ = mine.SetDeadline(time.Now().Add(5 * time.Second))
	p.startStream(&peerConn{peer: config.Peer{ID: "other-peer"}}, theirs, "no-such-lease")
	if _, err := io.WriteString(mine, "GET /v1/models HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if resp, err := http.ReadResponse(bufio.NewReader(mine), nil); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("other peer: %v %v", resp, err)
	}
	held[0].Close()
	held = held[1:]
	waitStreams(proxyMaxPeerStreams - 1)
	if resp, out := h.do("GET", "/v1/models", nil, ""); resp.StatusCode != 200 {
		t.Errorf("status %d: %s", resp.StatusCode, out)
	}
}
