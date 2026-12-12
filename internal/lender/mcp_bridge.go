package lender

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const maxMCPMessageBytes = 16 << 20 // 16 MiB

// CutoffGate coordinates immediate mid-turn MCP rejection before PTY teardown.
type CutoffGate struct {
	mu     sync.RWMutex
	closed bool
	reason string
	ch     chan struct{}
}

// NewCutoffGate creates an open CutoffGate.
func NewCutoffGate() *CutoffGate {
	return &CutoffGate{ch: make(chan struct{})}
}

// Trip permanently closes the gate with reason (idempotent).
func (g *CutoffGate) Trip(reason string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if !g.closed {
		g.closed = true
		if reason == "" {
			reason = "lease paused or ended"
		}
		g.reason = reason
		close(g.ch)
	}
	g.mu.Unlock()
}

// IsTripped reports whether the gate has been tripped and returns the cutoff reason.
func (g *CutoffGate) IsTripped() (bool, string) {
	if g == nil {
		return false, ""
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.closed, g.reason
}

// Done returns a channel closed when the gate trips.
func (g *CutoffGate) Done() <-chan struct{} {
	return g.ch
}

type rpcProbe struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
}

func hasRPCID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func rpcIDKey(raw json.RawMessage) string {
	return string(bytes.TrimSpace(raw))
}

// MCPBridgeServer bridges an authenticated local IPC connection from `agent-lend _mcp-bridge`
// to a borrower's Yamux MCP stream while enforcing mid-turn cutoff and cancellation forwarding.
type MCPBridgeServer struct {
	ln     *ipcListener
	secret string
	remote io.ReadWriteCloser
	gates  []*CutoffGate

	remoteWriteMu sync.Mutex
	localWriteMu  sync.Mutex

	activeMu   sync.Mutex
	activeConn net.Conn

	inFlightMu sync.Mutex
	inFlight   map[string]json.RawMessage

	wg        sync.WaitGroup
	closeOnce sync.Once
	closedCh  chan struct{}
}

// StartMCPBridgeServer starts a per-session authenticated local IPC listener that bridges
// Claude's stdio MCP traffic to remote (the borrower's Yamux StreamMCP).
// Tripping any provided CutoffGate immediately rejects tools/call requests and cancels in-flight calls.
func StartMCPBridgeServer(dir, sessionID, secret string, remote io.ReadWriteCloser, gates ...*CutoffGate) (*MCPBridgeServer, error) {
	if secret == "" {
		return nil, errors.New("MCP bridge IPC secret must not be empty")
	}
	if remote == nil {
		return nil, errors.New("remote MCP stream must not be nil")
	}
	var activeGates []*CutoffGate
	for _, g := range gates {
		if g != nil {
			activeGates = append(activeGates, g)
		}
	}
	if len(activeGates) == 0 {
		activeGates = []*CutoffGate{NewCutoffGate()}
	}
	ln, err := listenLocalIPC(dir, "mcp-"+sessionID)
	if err != nil {
		return nil, err
	}
	s := &MCPBridgeServer{
		ln:       ln,
		secret:   secret,
		remote:   remote,
		gates:    activeGates,
		inFlight: make(map[string]json.RawMessage),
		closedCh: make(chan struct{}),
	}
	s.wg.Add(len(activeGates) + 1)
	for _, g := range activeGates {
		go s.watchCutoff(g)
	}
	go s.acceptLoop()
	return s, nil
}

func (s *MCPBridgeServer) isTripped() (bool, string) {
	for _, g := range s.gates {
		if tripped, reason := g.IsTripped(); tripped {
			return true, reason
		}
	}
	return false, ""
}

// Addr returns the local IPC address for AGENT_LEND_MCP_ADDR.
func (s *MCPBridgeServer) Addr() string {
	return s.ln.AddrString()
}

// Close shuts down the local IPC listener and waits for active bridge goroutines to finish.
func (s *MCPBridgeServer) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.closedCh)
		err = s.ln.Close()
		if dl, ok := s.remote.(interface{ SetReadDeadline(time.Time) error }); ok {
			_ = dl.SetReadDeadline(time.Now())
		}
		_ = s.remote.Close()
		s.activeMu.Lock()
		if s.activeConn != nil {
			_ = s.activeConn.Close()
		}
		s.activeMu.Unlock()
		s.wg.Wait()
	})
	return err
}

func (s *MCPBridgeServer) watchCutoff(g *CutoffGate) {
	defer s.wg.Done()
	select {
	case <-s.closedCh:
		return
	case <-g.Done():
		_, reason := g.IsTripped()
		s.cancelInFlight(reason)
	}
}

func (s *MCPBridgeServer) cancelInFlight(reason string) {
	s.inFlightMu.Lock()
	ids := make([]json.RawMessage, 0, len(s.inFlight))
	for k, id := range s.inFlight {
		ids = append(ids, id)
		delete(s.inFlight, k)
	}
	s.inFlightMu.Unlock()

	for _, id := range ids {
		notif := map[string]any{
			"jsonrpc": "2.0",
			"method":  "notifications/cancelled",
			"params": map[string]any{
				"requestId": id,
				"reason":    reason,
			},
		}
		data, err := json.Marshal(notif)
		if err != nil {
			continue
		}
		_ = s.writeRemoteLine(data)
	}
}

func (s *MCPBridgeServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		br, err := verifyIPCAuth(conn, s.secret)
		if err != nil {
			_ = conn.Close()
			continue
		}
		// Bridge this authenticated local MCP client until either side closes.
		s.bridgeConn(conn, br)
		_ = conn.Close()
	}
}

func (s *MCPBridgeServer) bridgeConn(local net.Conn, localReader *bufio.Reader) {
	s.activeMu.Lock()
	select {
	case <-s.closedCh:
		s.activeMu.Unlock()
		_ = local.Close()
		return
	default:
		s.activeConn = local
	}
	s.activeMu.Unlock()
	defer func() {
		s.activeMu.Lock()
		if s.activeConn == local {
			s.activeConn = nil
		}
		s.activeMu.Unlock()
	}()

	var pumpWG sync.WaitGroup
	pumpWG.Add(2)

	// Remote (borrower MCP server) -> Local (Claude)
	go func() {
		defer pumpWG.Done()
		defer func() { _ = local.Close() }()
		scanner := newLineScanner(s.remote)
		for scanner.Scan() {
			line := scanner.Bytes()
			var probe rpcProbe
			if json.Unmarshal(line, &probe) == nil && probe.Method == "" && hasRPCID(probe.ID) {
				s.inFlightMu.Lock()
				delete(s.inFlight, rpcIDKey(probe.ID))
				s.inFlightMu.Unlock()
			}
			if err := s.writeLocalLine(local, line); err != nil {
				return
			}
		}
	}()

	// Local (Claude) -> Remote (borrower MCP server)
	go func() {
		defer pumpWG.Done()
		scanner := newLineScanner(localReader)
		for scanner.Scan() {
			line := scanner.Bytes()
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && trimmed[0] == '[' {
				if tripped, _ := s.isTripped(); tripped {
					continue
				}
			}
			var probe rpcProbe
			if err := json.Unmarshal(trimmed, &probe); err == nil && probe.Method == "tools/call" {
				if hasRPCID(probe.ID) {
					idCopy := append(json.RawMessage(nil), bytes.TrimSpace(probe.ID)...)
					key := rpcIDKey(idCopy)
					s.inFlightMu.Lock()
					if tripped, reason := s.isTripped(); tripped {
						s.inFlightMu.Unlock()
						if errResp, mErr := marshalCutoffError(probe.ID, reason); mErr == nil {
							_ = s.writeLocalLine(local, errResp)
						}
						continue
					}
					s.inFlight[key] = idCopy
					s.inFlightMu.Unlock()
				} else if tripped, _ := s.isTripped(); tripped {
					continue
				}
			}
			if err := s.writeRemoteLine(line); err != nil {
				return
			}
		}
	}()

	pumpWG.Wait()
}

func (s *MCPBridgeServer) writeRemoteLine(line []byte) error {
	s.remoteWriteMu.Lock()
	defer s.remoteWriteMu.Unlock()
	if _, err := s.remote.Write(line); err != nil {
		return err
	}
	_, err := s.remote.Write([]byte{'\n'})
	return err
}

func (s *MCPBridgeServer) writeLocalLine(local net.Conn, line []byte) error {
	s.localWriteMu.Lock()
	defer s.localWriteMu.Unlock()
	if _, err := local.Write(line); err != nil {
		return err
	}
	_, err := local.Write([]byte{'\n'})
	return err
}

func marshalCutoffError(id json.RawMessage, reason string) ([]byte, error) {
	resp := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{
		JSONRPC: "2.0",
		ID:      id,
	}
	resp.Error.Code = -32000
	resp.Error.Message = fmt.Sprintf("agent-lend lease cutoff: %s", reason)
	return json.Marshal(resp)
}

func newLineScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), maxMCPMessageBytes)
	return sc
}

// RunMCPBridge implements the `agent-lend _mcp-bridge` stdio shim invoked by Claude Code.
// It connects to the daemon's authenticated local IPC endpoint and relays stdin/stdout.
func RunMCPBridge(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	addr := os.Getenv(EnvMCPBridgeAddr)
	secret := os.Getenv(EnvIPCSecret)
	if addr == "" || secret == "" {
		return errors.New("missing MCP bridge IPC environment configuration")
	}

	conn, err := dialLocalIPC(ctx, addr)
	if err != nil {
		return fmt.Errorf("dial MCP bridge IPC: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if err := writeIPCAuth(conn, secret); err != nil {
		return fmt.Errorf("authenticate MCP bridge IPC: %w", err)
	}

	ctxDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-ctxDone:
		}
	}()
	defer close(ctxDone)

	errCh := make(chan error, 2)
	go func() {
		_, err := io.Copy(conn, stdin)
		errCh <- err
	}()
	go func() {
		_, err := io.Copy(stdout, conn)
		errCh <- err
	}()

	err = <-errCh
	_ = conn.Close()
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || ctx.Err() != nil {
		return nil
	}
	return err
}
