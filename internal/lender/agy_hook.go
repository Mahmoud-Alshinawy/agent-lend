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

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	EnvAgyHookAddr      = "AGENT_LEND_AGY_HOOK_ADDR"
	maxAgyHookIPCBytes  = 128 * 1024
	agyHookIPCIOTimeout = 5 * time.Second
)

// AgyHookServer serves authenticated local IPC requests from `agent-lend _agy-hook`,
// checking lease active state and feeding turn counts into QuotaEngine.
type AgyHookServer struct {
	ln        *ipcListener
	secret    string
	leaseID   string
	sessionID string
	quota     *QuotaEngine
	gates     []*CutoffGate
	tracker   adapters.AgyTurnTracker

	wg        sync.WaitGroup
	closeOnce sync.Once
}

// StartAgyHookServer creates a per-session authenticated local IPC listener for `_agy-hook`.
func StartAgyHookServer(dir, leaseID, sessionID, secret string, quota *QuotaEngine, gates ...*CutoffGate) (*AgyHookServer, error) {
	if secret == "" {
		return nil, errors.New("agy-hook IPC secret must not be empty")
	}
	if quota == nil {
		return nil, errors.New("quota engine must not be nil")
	}
	ln, err := listenLocalIPC(dir, "agy-"+sessionID)
	if err != nil {
		return nil, err
	}
	s := &AgyHookServer{
		ln:        ln,
		secret:    secret,
		leaseID:   leaseID,
		sessionID: sessionID,
		quota:     quota,
		gates:     gates,
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// Addr returns the local IPC address for AGENT_LEND_AGY_HOOK_ADDR.
func (s *AgyHookServer) Addr() string { return s.ln.AddrString() }

// Close stops accepting hook connections and removes the local IPC endpoint.
func (s *AgyHookServer) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.ln.Close()
		s.wg.Wait()
	})
	return err
}

func (s *AgyHookServer) acceptLoop() {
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

func (s *AgyHookServer) handleConn(conn net.Conn) {
	br, err := verifyIPCAuth(conn, s.secret)
	if err != nil {
		return
	}
	_ = conn.SetDeadline(time.Now().Add(agyHookIPCIOTimeout))
	line, err := readBoundedLine(br, maxAgyHookIPCBytes)
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	var ev adapters.AgyHookEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &ev); err != nil {
		resp, _ := json.Marshal(adapters.LeaseStatus{Active: false, Reason: "invalid hook event"})
		_, _ = conn.Write(append(resp, '\n'))
		return
	}

	// Check current status BEFORE recording a PreInvocation turn increment so
	// MaxTurns=N permits N full turns (and blocks turn N+1) instead of killing
	// turn N before it runs.
	status := s.currentStatus()
	if status.Active {
		if sample, ok := s.tracker.Observe(ev); ok {
			_, _ = s.quota.ingestAdapterSampleForSession(s.leaseID, s.sessionID, sample)
		}
	}
	resp, _ := json.Marshal(status)
	_, _ = conn.Write(append(resp, '\n'))
}

func (s *AgyHookServer) currentStatus() adapters.LeaseStatus {
	for _, g := range s.gates {
		if g == nil {
			continue
		}
		if tripped, reason := g.IsTripped(); tripped {
			return adapters.LeaseStatus{Active: false, Reason: reason}
		}
	}
	rec, ok := s.quota.GetLease(s.leaseID)
	if !ok {
		return adapters.LeaseStatus{Active: false, Reason: "lease not found"}
	}
	if rec.State != protocol.LeaseActive {
		return adapters.LeaseStatus{Active: false, Reason: fmt.Sprintf("lease is %s", rec.State)}
	}
	return adapters.LeaseStatus{Active: true}
}

// HandleAgyHookCommand implements `agent-lend _agy-hook`. It delegates payload parsing and
// policy decisions to adapters.HandleAgyHook, querying the daemon over the authenticated
// local IPC endpoint in AGENT_LEND_AGY_HOOK_ADDR. Any IPC error fails closed.
func HandleAgyHookCommand(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	addr := os.Getenv(EnvAgyHookAddr)
	secret := os.Getenv(EnvIPCSecret)

	statusFn := func(ctx context.Context, ev adapters.AgyHookEvent) (adapters.LeaseStatus, error) {
		if addr == "" || secret == "" {
			return adapters.LeaseStatus{}, errors.New("missing agy-hook IPC environment configuration")
		}
		dialCtx, cancel := context.WithTimeout(ctx, agyHookIPCIOTimeout)
		defer cancel()
		conn, err := dialLocalIPC(dialCtx, addr)
		if err != nil {
			return adapters.LeaseStatus{}, fmt.Errorf("dial agy-hook IPC: %w", err)
		}
		defer func() { _ = conn.Close() }()

		if err := writeIPCAuth(conn, secret); err != nil {
			return adapters.LeaseStatus{}, fmt.Errorf("authenticate agy-hook IPC: %w", err)
		}
		_ = conn.SetDeadline(time.Now().Add(agyHookIPCIOTimeout))
		payload, err := json.Marshal(ev)
		if err != nil {
			return adapters.LeaseStatus{}, err
		}
		if _, err := conn.Write(append(payload, '\n')); err != nil {
			return adapters.LeaseStatus{}, fmt.Errorf("write agy-hook event: %w", err)
		}
		raw, err := io.ReadAll(io.LimitReader(conn, 8192))
		if err != nil {
			return adapters.LeaseStatus{}, fmt.Errorf("read agy-hook status: %w", err)
		}
		var st adapters.LeaseStatus
		if err := json.Unmarshal(raw, &st); err != nil {
			return adapters.LeaseStatus{}, fmt.Errorf("decode agy-hook status: %w", err)
		}
		return st, nil
	}
	return adapters.HandleAgyHook(ctx, stdin, stdout, statusFn)
}
