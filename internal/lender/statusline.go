package lender

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	maxStatusLinePayloadBytes = 64 * 1024
	statusLineIOTimeout       = 5 * time.Second
)

// StatusLineServer accepts authenticated local IPC telemetry updates from `agent-lend _statusline`,
// feeds them into QuotaEngine, and replies with a formatted live status bar line.
type StatusLineServer struct {
	ln        *ipcListener
	secret    string
	leaseID   string
	sessionID string
	quota     *QuotaEngine

	wg        sync.WaitGroup
	closeOnce sync.Once
}

// StartStatusLineServer creates an authenticated local IPC listener for a session's statusLine hook.
func StartStatusLineServer(dir, leaseID, sessionID, secret string, quota *QuotaEngine) (*StatusLineServer, error) {
	if secret == "" {
		return nil, errors.New("statusline IPC secret must not be empty")
	}
	if quota == nil {
		return nil, errors.New("quota engine must not be nil")
	}
	ln, err := listenLocalIPC(dir, "sl-"+sessionID)
	if err != nil {
		return nil, err
	}
	s := &StatusLineServer{
		ln:        ln,
		secret:    secret,
		leaseID:   leaseID,
		sessionID: sessionID,
		quota:     quota,
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// Addr returns the local IPC address (Unix socket path or Windows named pipe).
func (s *StatusLineServer) Addr() string {
	return s.ln.AddrString()
}

// Close stops accepting connections and removes the local IPC endpoint.
func (s *StatusLineServer) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.ln.Close()
		s.wg.Wait()
	})
	return err
}

func (s *StatusLineServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() { _ = c.Close() }()
			s.handleConn(c)
		}(conn)
	}
}

func (s *StatusLineServer) handleConn(conn net.Conn) {
	br, err := verifyIPCAuth(conn, s.secret)
	if err != nil {
		return
	}

	_ = conn.SetDeadline(time.Now().Add(statusLineIOTimeout))
	line, err := readBoundedLine(br, maxStatusLinePayloadBytes)
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	line = strings.TrimSpace(line)
	if line != "" {
		var payload StatusLinePayload
		if err := json.Unmarshal([]byte(line), &payload); err == nil {
			sid := payload.SessionID
			if sid == "" {
				sid = s.sessionID
			}
			_, _ = s.quota.IngestStatusLine(s.leaseID, sid, payload)
		}
	}

	bar := s.quota.FormatStatusBar(s.leaseID)
	_, _ = io.WriteString(conn, bar+"\n")
}

// HandleStatusLine implements the `agent-lend _statusline` helper command invoked by Claude Code.
// It reads the statusLine JSON payload from stdin, forwards it over the authenticated local IPC
// endpoint configured via environment variables, and writes the returned status bar to stdout.
func HandleStatusLine(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	addr := os.Getenv(EnvStatusLineAddr)
	secret := os.Getenv(EnvIPCSecret)
	if addr == "" || secret == "" {
		return errors.New("missing statusline IPC environment configuration")
	}

	raw, err := io.ReadAll(io.LimitReader(stdin, maxStatusLinePayloadBytes))
	if err != nil {
		return fmt.Errorf("read statusline stdin: %w", err)
	}
	compact := strings.ReplaceAll(strings.TrimSpace(string(raw)), "\n", " ")

	dialCtx, cancel := context.WithTimeout(ctx, statusLineIOTimeout)
	defer cancel()

	conn, err := dialLocalIPC(dialCtx, addr)
	if err != nil {
		return fmt.Errorf("dial statusline IPC: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if err := writeIPCAuth(conn, secret); err != nil {
		return fmt.Errorf("authenticate statusline IPC: %w", err)
	}

	_ = conn.SetDeadline(time.Now().Add(statusLineIOTimeout))
	if _, err := io.WriteString(conn, compact+"\n"); err != nil {
		return fmt.Errorf("write statusline payload: %w", err)
	}

	resp, err := io.ReadAll(io.LimitReader(conn, 4096))
	if err != nil {
		return fmt.Errorf("read statusline response: %w", err)
	}
	_, err = stdout.Write(resp)
	return err
}
