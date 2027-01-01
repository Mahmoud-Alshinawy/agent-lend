package daemon

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// The control channel lets CLI commands (pair, revoke, status) reach the
// running daemon. It listens on an owner-only Unix socket or named pipe; its
// address and a 256-bit secret are kept in control.json (0600) in the data
// directory, never in argv or service files.

const (
	controlFile      = "control.json"
	controlIOTimeout = 10 * time.Second
	// maxControlRequest bounds what the daemon reads from a caller.
	maxControlRequest = 64 << 10
	// maxControlReply bounds what the CLI reads from the daemon: thousands of
	// running leases, which status always lists in full.
	maxControlReply = 16 << 20
	// oldControlReply is what versions up to 0.3.5 read. Lists that can be cut
	// short, such as ended leases, must keep a reply below it.
	oldControlReply = 64 << 10
)

// ErrDaemonNotRunning means no daemon answered on the control channel.
var ErrDaemonNotRunning = errors.New("lender daemon is not running (start it with `agent-lend daemon` or `agent-lend service install`)")

// Control operations.
const (
	OpPair = "pair"
	// OpPairReverse returns a short-lived invite that a lender this machine
	// joins redeems to pair back; it leaves the OpPair invite valid.
	OpPairReverse = "pair_reverse"
	OpRevoke      = "revoke"
	OpRevokePeer  = "revoke_peer"
	OpStatus      = "status"
	// OpAgents re-detects the lendable agents and returns them (doctor).
	OpAgents = "agents"
	// OpWatchApprovals holds the connection open and streams NDJSON
	// PendingApprovalEvent lines; while connected, lease approvals are
	// answered in-app instead of by a native dialog.
	OpWatchApprovals = "watch_approvals"
	// OpDecideApproval answers a pending in-app approval.
	OpDecideApproval = "decide_approval"
	// OpShutdown asks the daemon process to exit cleanly (exit status 0, so
	// service managers do not restart it).
	OpShutdown = "shutdown"
)

// ControlRequest is one CLI request to the daemon.
type ControlRequest struct {
	Secret  string `json:"secret"`
	Op      string `json:"op"`
	LeaseID string `json:"lease_id,omitempty"`
	PeerID  string `json:"peer_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// PeerSPKI is OpPairReverse's optional argument: the pinned key of the
	// lender that will get the invite.
	PeerSPKI string `json:"peer_spki,omitempty"`
	// ApprovalID and Approved are OpDecideApproval's arguments.
	ApprovalID string `json:"approval_id,omitempty"`
	Approved   bool   `json:"approved,omitempty"`
}

// ControlResponse is the daemon's reply.
type ControlResponse struct {
	Error  string                     `json:"error,omitempty"`
	Pair   *PairInfo                  `json:"pair,omitempty"`
	Status *DaemonStatus              `json:"status,omitempty"`
	Lease  *LeaseSummary              `json:"lease,omitempty"`
	Agents []lender.AgentAvailability `json:"agents,omitempty"`
}

// PairInfo is everything a borrower needs to join: the single-use code,
// where to dial and which SPKI to pin.
type PairInfo struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
	Name      string    `json:"name"`
	LAN       string    `json:"lan,omitempty"`
	Tailscale string    `json:"tailscale,omitempty"`
	SPKIPin   string    `json:"spki_pin"`
}

// DaemonStatus summarizes the lender daemon.
type DaemonStatus struct {
	// Foreground identifies the CLI process for Windows firewall guidance.
	Foreground       bool           `json:"foreground,omitempty"`
	Name             string         `json:"name"`
	Addr             string         `json:"addr"`
	SPKIPin          string         `json:"spki_pin"`
	ReservePct       int            `json:"reserve_pct"`
	FiveHourKnown    bool           `json:"five_hour_known,omitempty"`
	WeeklyKnown      bool           `json:"weekly_known,omitempty"`
	FiveHourPct      float64        `json:"five_hour_pct"`
	FiveHourResetsAt *time.Time     `json:"five_hour_resets_at,omitempty"`
	WeeklyPct        float64        `json:"weekly_pct"`
	WeeklyResetsAt   *time.Time     `json:"weekly_resets_at,omitempty"`
	Leases           []LeaseSummary `json:"leases"`
	// CreditNotes say what borrowers can spend on accounts with paid credits on.
	CreditNotes []string `json:"credit_notes,omitempty"`
}

// LeaseSummary is one lease as the lender sees it.
type LeaseSummary struct {
	TokenUsage      protocol.TokenUsage `json:"token_usage,omitzero"`
	MaxTokens       int64               `json:"max_tokens,omitempty"`
	Balance         protocol.Balance    `json:"balance,omitzero"`
	Provider        string              `json:"provider,omitempty"`
	ID              string              `json:"id"`
	Peer            string              `json:"peer"`
	Agent           string              `json:"agent,omitempty"`
	State           string              `json:"state"`
	PauseCause      string              `json:"pause_cause,omitempty"`
	Proxy           bool                `json:"proxy,omitempty"`
	FiveHourKnown   bool                `json:"five_hour_known,omitempty"`
	WeeklyKnown     bool                `json:"weekly_known,omitempty"`
	UsedFiveHourPct float64             `json:"used_five_hour_pct,omitempty"`
	FiveHourCapPct  float64             `json:"five_hour_cap_pct,omitempty"`
	UsedWeeklyPct   float64             `json:"used_weekly_pct"`
	WeeklyCapPct    float64             `json:"weekly_cap_pct,omitempty"`
	UsedUSD         float64             `json:"used_usd"`
	MaxUSD          float64             `json:"max_usd,omitempty"`
	ExpiresAt       *time.Time          `json:"expires_at,omitempty"`
}

// Ended reports whether the lease is over.
func (l LeaseSummary) Ended() bool {
	return lender.LeaseRecord{State: protocol.LeaseState(l.State)}.IsTerminal()
}

type controlInfo struct {
	Addr   string `json:"addr"`
	Secret string `json:"secret"`
	PID    int    `json:"pid"`
}

func controlInfoPath(p config.Paths) string { return filepath.Join(p.DataDir, controlFile) }

// controlHandler answers one request.
type controlHandler func(ctx context.Context, req ControlRequest) ControlResponse

// controlStreamer serves a long-lived authenticated connection for ops it
// claims (it returns false for every other op).
type controlStreamer func(req ControlRequest, conn net.Conn) bool

type controlServer struct {
	ln      net.Listener
	cleanup func()
	secret  string
	handle  controlHandler
	stream  controlStreamer
	info    string
	wg      sync.WaitGroup
	once    sync.Once
}

func startControlServer(paths config.Paths, handle controlHandler, stream ...controlStreamer) (*controlServer, error) {
	if daemonAnswers(paths) {
		return nil, errors.New("another agent-lend daemon is already running")
	}
	ln, addr, cleanup, err := listenControl(paths)
	if err != nil {
		return nil, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		_ = ln.Close()
		cleanup()
		return nil, err
	}
	s := &controlServer{
		ln:      ln,
		cleanup: cleanup,
		secret:  hex.EncodeToString(raw[:]),
		handle:  handle,
		info:    controlInfoPath(paths),
	}
	if len(stream) > 0 {
		s.stream = stream[0]
	}
	data, err := json.Marshal(controlInfo{Addr: addr, Secret: s.secret, PID: os.Getpid()})
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := config.WriteSecretFileAtomic(s.info, data); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("write %s: %w", controlFile, err)
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// Close stops answering and waits for requests in progress. It leaves
// control.json and control.sock behind: as soon as the listener closes, a new
// daemon may have replaced them. Leftovers are harmless, as after a crash.
func (s *controlServer) Close() error {
	var err error
	s.once.Do(func() {
		err = s.ln.Close()
		platform.WaitForStartingPrograms()
		s.wg.Wait()
		s.cleanup()
	})
	return err
}

func (s *controlServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serve(conn)
		}()
	}
}

// Agent discovery can spend up to 20 seconds probing installed CLIs.
func controlTimeout(op string) time.Duration {
	if op == OpAgents {
		return 30 * time.Second
	}
	return controlIOTimeout
}

func (s *controlServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(controlIOTimeout))
	var req ControlRequest
	if err := json.NewDecoder(io.LimitReader(conn, maxControlRequest)).Decode(&req); err != nil {
		return
	}
	if len(req.Secret) != len(s.secret) || subtle.ConstantTimeCompare([]byte(req.Secret), []byte(s.secret)) != 1 {
		_ = json.NewEncoder(conn).Encode(ControlResponse{Error: "unauthorized"})
		return
	}
	if s.stream != nil && s.stream(req, conn) {
		return
	}
	timeout := controlTimeout(req.Op)
	_ = conn.SetDeadline(time.Now().Add(timeout))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = json.NewEncoder(conn).Encode(s.handle(ctx, req))
}

func daemonAnswers(paths config.Paths) bool {
	var info controlInfo
	if err := config.ReadJSON(controlInfoPath(paths), &info); err != nil || info.Addr == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := dialControl(ctx, info.Addr)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// Call sends one request to the running daemon.
func Call(ctx context.Context, paths config.Paths, req ControlRequest) (ControlResponse, error) {
	var info controlInfo
	if err := config.ReadJSON(controlInfoPath(paths), &info); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ControlResponse{}, ErrDaemonNotRunning
		}
		return ControlResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, controlTimeout(req.Op))
	defer cancel()
	conn, err := dialControl(ctx, info.Addr)
	if err != nil {
		return ControlResponse{}, ErrDaemonNotRunning
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	req.Secret = info.Secret
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return ControlResponse{}, err
	}
	var resp ControlResponse
	if err := json.NewDecoder(io.LimitReader(conn, maxControlReply)).Decode(&resp); err != nil {
		return ControlResponse{}, fmt.Errorf("read daemon reply: %w", err)
	}
	if resp.Error != "" {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}
