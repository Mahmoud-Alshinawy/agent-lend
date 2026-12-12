package protocol

import (
	"io"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	DefaultKeepAliveInterval = 15 * time.Second
	DefaultStreamTimeout     = 30 * time.Second
)

// DefaultYamuxConfig returns the shared Yamux configuration (15s keepalive, 30s timeouts).
func DefaultYamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.AcceptBacklog = 32
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = DefaultKeepAliveInterval
	cfg.ConnectionWriteTimeout = DefaultStreamTimeout
	cfg.StreamOpenTimeout = DefaultStreamTimeout
	cfg.StreamCloseTimeout = DefaultStreamTimeout
	cfg.LogOutput = io.Discard
	return cfg
}

// NewServerSession wraps conn in a server-side Yamux session using cfg (or DefaultYamuxConfig if nil).
func NewServerSession(conn io.ReadWriteCloser, cfg *yamux.Config) (*yamux.Session, error) {
	if cfg == nil {
		cfg = DefaultYamuxConfig()
	}
	return yamux.Server(conn, cfg)
}

// NewClientSession wraps conn in a client-side Yamux session using cfg (or DefaultYamuxConfig if nil).
func NewClientSession(conn io.ReadWriteCloser, cfg *yamux.Config) (*yamux.Session, error) {
	if cfg == nil {
		cfg = DefaultYamuxConfig()
	}
	return yamux.Client(conn, cfg)
}
