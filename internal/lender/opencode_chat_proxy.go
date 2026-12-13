package lender

import (
	"crypto/subtle"
	"net"
	"net/http"
	"strings"

	"github.com/agent-lend/agent-lend/internal/config"
)

func chatAuthorized(h http.Header, key string) bool {
	v := h.Get("X-Api-Key")
	if v == "" {
		v = strings.TrimPrefix(h.Get("Authorization"), "Bearer ")
	}
	return key != "" && subtle.ConstantTimeCompare([]byte(v), []byte(key)) == 1
}

// The isolated adapter gets only a per-session loopback capability. Remote
// StreamAPI callers cannot opt into this entry point.
func (p *apiProxy) chatListener(r LeaseRecord) (net.Listener, string, error) {
	key, err := randomID("chat")
	if err != nil {
		return nil, "", err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			p.d.mu.Lock()
			if p.d.stopped {
				p.d.mu.Unlock()
				_ = conn.Close()
				return
			}
			p.d.wg.Add(1)
			p.d.mu.Unlock()
			go func() { defer p.d.wg.Done(); p.serveStream(config.Peer{ID: r.PeerID}, conn, r.ID, key) }()
		}
	}()
	return ln, key, nil
}
