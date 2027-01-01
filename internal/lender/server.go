package lender

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/trust"
)

const (
	// defaultHandshakeTimeout is for logging in, TLS included; TLS alone gets
	// half of it.
	defaultHandshakeTimeout = 10 * time.Second
	defaultTimerInterval    = 5 * time.Second
)

// ServerOptions configures a lender Server.
type ServerOptions struct {
	Config           config.LenderConfig
	Paths            config.Paths
	Platform         platform.Platform
	Pairing          *trust.PairingManager
	Peers            *config.PeerStore
	TLSConfig        *tls.Config
	QuotaOpts        []QuotaOption
	Adapters         *adapters.Registry
	HandshakeTimeout time.Duration
	MaxUnauthConns   int
	TimerInterval    time.Duration
	// CredentialsDir is the lender's Claude config directory, where
	// .credentials.json lives. Empty means ~/.claude.
	CredentialsDir string
	// ProxyTransport replaces the proxy-mode upstream transport. Tests only:
	// the upstream host is fixed in code, so a test transport is the only
	// way to reach a fake upstream.
	ProxyTransport http.RoundTripper
	// Logger receives operational notices (outdated clients,
	// login failures). Nil discards them.
	Logger *log.Logger
	// ConfigPath, when set, is the lender.json the daemon was started from.
	// The lending policy (see policyConfig) is re-read from it on every lease and
	// agents.list request, so `agent-lend config set` needs no restart.
	ConfigPath string
}

// Server is the lender-side TLS 1.3 + Yamux server: it pairs with borrowers,
// grants leases and proxies their API requests. It never runs an agent for them.
type Server struct {
	cfg              config.LenderConfig
	paths            config.Paths
	plat             platform.Platform
	pairing          *trust.PairingManager
	tlsConfig        *tls.Config
	spkiPin          string
	quota            *QuotaEngine
	credentialsDir   string
	adapters         *adapters.Registry
	handshakeTimeout time.Duration
	timerInterval    time.Duration
	logins           *loginSlots
	peerConns        *peerSlots
	leaseRequests    *peerSlots
	approvals        *approvalQueue
	replyTimeout     time.Duration

	peersMu sync.RWMutex
	peers   *config.PeerStore

	mu          sync.Mutex
	listener    net.Listener
	starting    bool
	started     bool
	stopped     bool
	stopCh      chan struct{}
	stopDone    chan struct{} // closed once the first Stop finishes
	stopErr     error
	peerClients map[string][]*peerConn
	wg          sync.WaitGroup

	logger *log.Logger
	proxy  *apiProxy

	configPath    string
	agentCatalog  *agentCatalog
	catalogCancel context.CancelFunc

	// Peer sync (peersync.go).
	onPeersChanged func()
	syncPeers      chan struct{}
	pairBackMu     sync.Mutex

	autoNotices *grantNotices
}

// NewServer initializes a lender Server from opts.
func NewServer(opts ServerOptions) (*Server, error) {
	cfg := opts.Config
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = config.DefaultListenAddr
	}
	if cfg.ReservePct == 0 {
		cfg.ReservePct = config.DefaultReservePct
	}
	if cfg.DefaultLeaseDuration.Duration == 0 {
		cfg.DefaultLeaseDuration = config.DurationOf(2 * time.Hour)
	}
	if cfg.MaxLeaseDuration.Duration == 0 {
		cfg.MaxLeaseDuration = config.DurationOf(24 * time.Hour)
	}
	if cfg.ApprovalTimeout.Duration == 0 {
		cfg.ApprovalTimeout = config.DurationOf(60 * time.Second)
	}
	if cfg.ClaudeBinary == "" {
		cfg.ClaudeBinary = config.DefaultClaudeBinary
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate lender config: %w", err)
	}
	if err := ValidateReservePct(cfg.ReservePct); err != nil {
		return nil, err
	}

	paths := opts.Paths
	if paths.ConfigDir == "" || paths.DataDir == "" {
		resolved, err := config.ResolvePaths()
		if err != nil {
			return nil, fmt.Errorf("resolve paths: %w", err)
		}
		if paths.ConfigDir == "" {
			paths.ConfigDir = resolved.ConfigDir
		}
		if paths.DataDir == "" {
			paths.DataDir = resolved.DataDir
		}
	}
	if err := paths.EnsureDirs(); err != nil {
		return nil, err
	}

	plat := opts.Platform
	if plat == nil {
		plat = platform.New()
	}

	pairing := opts.Pairing
	if pairing == nil {
		pairing = trust.NewPairingManager()
	}

	peers := opts.Peers
	if peers == nil {
		loaded, err := config.LoadPeers(paths.PeersPath())
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				loaded = config.NewPeerStore()
			} else {
				return nil, fmt.Errorf("load peers: %w", err)
			}
		}
		peers = loaded
	}

	tlsCfg := opts.TLSConfig
	var spkiPin string
	if tlsCfg == nil {
		cert, pin, err := borrower.Identity(paths, cfg.DisplayName)
		if err != nil {
			return nil, fmt.Errorf("load or generate TLS cert: %w", err)
		}
		tlsCfg = trust.NewServerTLSConfig(cert)
		spkiPin = pin
	} else if len(tlsCfg.Certificates) > 0 {
		spkiPin, _ = trust.SPKIFingerprintFromTLSCert(tlsCfg.Certificates[0])
	}

	hsTimeout := opts.HandshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = defaultHandshakeTimeout
	}
	maxUnauth := opts.MaxUnauthConns
	if maxUnauth <= 0 {
		maxUnauth = defaultMaxUnauthConns
	}
	timerInt := opts.TimerInterval
	if timerInt <= 0 {
		timerInt = defaultTimerInterval
	}

	reg := opts.Adapters
	if reg == nil {
		reg = buildAdapterRegistry(cfg)
	}
	if opts.CredentialsDir == "" {
		opts.CredentialsDir = defaultCredentialsDir()
	}
	d := &Server{
		cfg:              cfg,
		paths:            paths,
		plat:             plat,
		pairing:          pairing,
		tlsConfig:        tlsCfg,
		spkiPin:          spkiPin,
		credentialsDir:   opts.CredentialsDir,
		adapters:         reg,
		handshakeTimeout: hsTimeout,
		timerInterval:    timerInt,
		logins:           newLoginSlots(maxUnauth),
		peerConns:        newPeerSlots(maxPeerConns),
		leaseRequests:    newPeerSlots(maxPeerLeaseRequests),
		approvals:        newApprovalQueue(),
		replyTimeout:     controlWriteTimeout,
		peers:            peers,
		stopCh:           make(chan struct{}),
		stopDone:         make(chan struct{}),
		peerClients:      make(map[string][]*peerConn),
		logger:           opts.Logger,
		configPath:       opts.ConfigPath,
	}
	d.autoNotices = newGrantNotices(d.notify)
	leaseStore := NewLeaseStore(paths.LeasesPath())
	qOpts := append([]QuotaOption{
		WithQuotaTransitionHandler(d.handleQuotaTransition),
		WithRateLimitSnapshot(filepath.Join(paths.DataDir, rateSnapshotFile)),
	}, opts.QuotaOpts...)
	quota, err := NewQuotaEngine(leaseStore, cfg.ReservePct, qOpts...)
	if err != nil {
		return nil, fmt.Errorf("init quota engine: %w", err)
	}
	d.quota = quota
	d.proxy = newAPIProxy(d, opts.ProxyTransport)
	d.syncCreditsPolicy()
	catalogCtx, catalogCancel := context.WithCancel(context.Background())
	d.catalogCancel = catalogCancel
	d.syncPeers = make(chan struct{}, 1)
	d.agentCatalog = newAgentCatalog(catalogCtx, d.detectAgents)

	return d, nil
}

// WarmAgentCatalog starts agent detection in the background so a borrower's
// first agents.list (often right after pairing) is answered from cache
// instead of waiting on a cold detection pass. Call it once the daemon is
// configured and started.
func (d *Server) WarmAgentCatalog() {
	d.agentCatalog.warm()
}

// Start binds the TLS 1.3 listener and begins accepting borrower connections.
func (d *Server) Start(ctx context.Context) error {
	d.mu.Lock()
	if d.started || d.starting {
		d.mu.Unlock()
		return errors.New("daemon already started")
	}
	if d.stopped {
		d.mu.Unlock()
		return errors.New("daemon already stopped")
	}
	d.starting = true
	d.mu.Unlock()

	// Expire leases that ended while the daemon was down. Run outside d.mu
	// because CheckTimers (via handleQuotaTransition) acquires it.
	d.quota.CheckTimers()
	sweepStaleWorkspaces(d.plat.EphemeralDirs(), time.Now())
	if err := removeConversations(d.paths); err != nil {
		d.logf("could not remove %s, left by an older version: %v", conversationsFile, err)
	}

	rawLn, err := net.Listen("tcp", d.cfg.ListenAddr)
	if err != nil {
		d.mu.Lock()
		d.starting = false
		d.mu.Unlock()
		return fmt.Errorf("listen %s: %w", d.cfg.ListenAddr, err)
	}

	d.mu.Lock()
	if d.stopped {
		d.starting = false
		d.mu.Unlock()
		_ = rawLn.Close()
		return errors.New("daemon stopped during startup")
	}
	d.listener = rawLn
	d.starting = false
	d.started = true
	d.wg.Add(2)
	d.mu.Unlock()

	go d.acceptLoop()
	go d.timerLoop()

	go func() {
		select {
		case <-ctx.Done():
			_ = d.Stop()
		case <-d.stopCh:
		}
	}()
	return nil
}

// Addr returns the bound listener address, or empty string if not started.
func (d *Server) Addr() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listener == nil {
		return ""
	}
	return d.listener.Addr().String()
}

// SPKIPin returns the server TLS certificate's canonical SPKI fingerprint.
func (d *Server) SPKIPin() string {
	return d.spkiPin
}

// Quota returns the daemon's QuotaEngine.
func (d *Server) Quota() *QuotaEngine {
	return d.quota
}

// GeneratePairingCode generates a fresh single-use pairing code for a borrower to redeem.
func (d *Server) GeneratePairingCode() (string, time.Time, error) {
	return d.pairing.Generate()
}

// GenerateReversePairingCode generates a short-lived code for a lender this
// machine is joining to pair back with, without replacing the active invite.
// lenderSPKI is that lender's pinned key.
func (d *Server) GenerateReversePairingCode(lenderSPKI string) (string, time.Time, error) {
	return d.pairing.GenerateReverseFor(lenderSPKI)
}

// RevokeLease permanently revokes leaseID, cutting its running requests and
// notifying the connected borrower.
func (d *Server) RevokeLease(leaseID, reason string) (LeaseRecord, error) {
	if reason == "" {
		reason = "revoked by lender"
	}
	return d.quota.RevokeLease(leaseID, reason)
}

// RevokePeer marks peerID as revoked in peers.json, revokes all of its active
// or paused leases, and closes the peer's connections.
func (d *Server) RevokePeer(peerID, reason string) error {
	return d.revokePeer(peerID, reason, nil)
}

// revokePeer is RevokePeer, leaving the connection keep open so the borrower
// that asked for it can still read the reply.
func (d *Server) revokePeer(peerID, reason string, keep *peerConn) error {
	if strings.TrimSpace(peerID) == "" {
		return errors.New("peer id must not be empty")
	}
	if reason == "" {
		reason = "peer unpaired by lender"
	}
	found := false
	if err := d.upsertPeer(func(fresh *config.PeerStore) (config.Peer, bool) {
		p, ok := fresh.GetByID(peerID)
		if !ok {
			p, ok = d.peers.GetByID(peerID)
		}
		if !ok {
			return config.Peer{}, false
		}
		found = true
		p.Revoked = true
		p.AutoApprove = nil
		return p, true
	}); err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("peer %q not found", peerID)
	}
	for _, rec := range d.quota.ListLeases() {
		if rec.PeerID == peerID && !rec.IsTerminal() {
			_, _ = d.quota.RevokeLease(rec.ID, reason)
		}
	}
	d.mu.Lock()
	conns := append([]*peerConn(nil), d.peerClients[peerID]...)
	d.mu.Unlock()
	for _, pc := range conns {
		if pc != keep {
			pc.Close()
		}
	}
	return nil
}

// lookupLivePeer returns the latest stored peer record (reloading peers.json
// when available so CLI changes like `peers trust` or `peers remove` take effect
// immediately). When peers.json exists and fails to load (e.g. corrupt JSON),
// this fails closed rather than falling back to stale in-memory state.
func (d *Server) lookupLivePeer(peerID string) (config.Peer, bool) {
	d.peersMu.RLock()
	defer d.peersMu.RUnlock()
	if d.paths.PeersPath() != "" {
		fresh, err := config.LoadPeers(d.paths.PeersPath())
		if err == nil {
			return fresh.GetByID(peerID)
		}
		if !errors.Is(err, os.ErrNotExist) {
			d.logf("failed to reload peers.json (failing closed): %v", err)
			return config.Peer{}, false
		}
	}
	return d.peers.GetByID(peerID)
}

func (d *Server) isPeerActive(peerID string) bool {
	p, ok := d.lookupLivePeer(peerID)
	return ok && !p.Revoked
}

// Stop shuts the daemon down. Leases still running stay in leases.json, so a
// restarted daemon carries on with them.
func (d *Server) Stop() error {
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		// Start's context watcher and the caller can both call Stop; wait for
		// the first so the process does not exit in the middle of it.
		<-d.stopDone
		return d.stopErr
	}
	d.stopped = true
	close(d.stopCh)
	d.catalogCancel()
	ln := d.listener
	var clients []*peerConn
	for _, list := range d.peerClients {
		clients = append(clients, list...)
	}
	d.mu.Unlock()

	d.autoNotices.stop()
	if ln != nil {
		d.stopErr = ln.Close()
		platform.WaitForStartingPrograms()
	}
	for _, c := range clients {
		c.Close()
	}
	d.logins.closeAll()
	d.wg.Wait()
	close(d.stopDone)
	return d.stopErr
}

// logf writes one log line. Text from other machines ends up in many of them,
// so nothing in it may start a new line or hide part of this one.
func (d *Server) logf(format string, args ...any) {
	if d.logger != nil {
		d.logger.Print(oneLine(fmt.Sprintf(format, args...)))
	}
}

func (d *Server) timerLoop() {
	defer d.wg.Done()
	ticker := time.NewTicker(d.timerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.quota.CheckTimers()
			d.checkCredits()
		}
	}
}

// checkCredits applies a changed allow_usage_credits setting and, while a
// Claude or Codex lease exists, reads again whether paid credits are on or, if
// they stopped lending, whether it can resume.
// Provider responses usually answer that, so this mostly covers idle and
// paused leases.
func (d *Server) checkCredits() {
	d.syncCreditsPolicy()
	checked := map[string]bool{}
	for _, rec := range d.quota.ListLeases() {
		agent := leaseAgent(&rec)
		if rec.IsTerminal() || rec.Balance.Version != 0 || checked[agent] {
			continue
		}
		checked[agent] = true
		if hasUsageCredits(agent) && (d.quota.CreditsBlock(agent) || d.quota.creditsStale(agent, freshReadingAge)) {
			d.goTeardown(func() { d.proxy.refreshCredits(d.agentCatalog.base, agent, freshReadingAge) })
		}
	}
}

func (d *Server) handleQuotaTransition(tr QuotaTransition) {
	switch tr.NewState {
	case protocol.LeasePaused:
		d.goTeardown(func() {
			d.notifyPeer(tr.PeerID, protocol.MsgLeasePause, protocol.LeasePause{
				LeaseID:             tr.LeaseID,
				Paused:              true,
				ResetsAt:            tr.ResetsAt,
				Reason:              tr.Reason,
				UsedWeeklyPct:       tr.UsedWeeklyPct,
				FiveHourUtilization: tr.FiveHourUtilization,
				ReservePct:          tr.ReservePct,
			})
			if tr.PauseCause == PauseUsageCredits {
				// Older borrowers would keep showing the 5h reset as the time
				// this pause ends. The status has none.
				if rec, ok := d.quota.GetLease(tr.LeaseID); ok {
					d.notifyPeer(tr.PeerID, protocol.MsgLeaseUsage, d.proxyLeaseStatus(rec))
				}
			}
		})
	case protocol.LeaseActive:
		// Resumed after the 5h window reset, or once paid credits were no longer used.
		d.goTeardown(func() {
			d.notifyPeer(tr.PeerID, protocol.MsgLeasePause, protocol.LeasePause{
				LeaseID:             tr.LeaseID,
				Paused:              false,
				ResetsAt:            tr.ResetsAt,
				Reason:              tr.Reason,
				UsedWeeklyPct:       tr.UsedWeeklyPct,
				FiveHourUtilization: tr.FiveHourUtilization,
				ReservePct:          tr.ReservePct,
			})
		})
	case protocol.LeaseRevoked, protocol.LeaseExpired, protocol.LeaseReleased:
		if d.proxy != nil {
			// Revoke and expiry cut in-flight proxied streams; a pause doesn't.
			d.proxy.closeLease(tr.LeaseID)
		}
		d.goTeardown(func() {
			if r, ok := d.quota.GetLease(tr.LeaseID); ok && r.Balance.Version != 0 {
				d.notifyPeer(r.PeerID, protocol.MsgLeaseUsage, d.leaseStatus(r))
			}
			d.notifyPeer(tr.PeerID, protocol.MsgLeaseRevoke, protocol.LeaseRevoke{
				LeaseID:             tr.LeaseID,
				ResetsAt:            tr.ResetsAt,
				Reason:              tr.Reason,
				UsedWeeklyPct:       tr.UsedWeeklyPct,
				FiveHourUtilization: tr.FiveHourUtilization,
				ReservePct:          tr.ReservePct,
			})
		})
	}
}

// goTeardown runs fn on its own goroutine: quota transitions fire while a
// request is being settled, which must not wait for a slow borrower to take a
// notice. A stopping daemon closes its connections instead of notifying them.
func (d *Server) goTeardown(fn func()) {
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return
	}
	d.wg.Add(1)
	d.mu.Unlock()
	go func() {
		defer d.wg.Done()
		fn()
	}()
}

// pauseText says why a lease is paused, for the borrower.
func pauseText(agent string, cause PauseCause) string {
	switch cause {
	case PauseFiveHourBurst:
		return "this lease's 5-hour limit is used up"
	case PauseUsageCredits:
		return creditsInUseReason(agent)
	}
	return "the lender's 5-hour safety reserve was reached"
}

// leaseStatus describes a lease for the borrower's status line.
func (d *Server) leaseStatus(rec LeaseRecord) protocol.LeaseStatus {
	st := protocol.LeaseStatus{
		TokenUsage:          rec.TokenUsage,
		Balance:             rec.Balance,
		Provider:            rec.Provider,
		Mode:                rec.Mode,
		LeaseID:             rec.ID,
		Agent:               rec.Agent,
		State:               rec.State,
		ExpiresAt:           rec.ExpiresAt,
		UsedWeeklyPct:       rec.UsedWeeklyPct,
		WeeklyCapPct:        rec.WeeklyCapPct,
		UsedFiveHourPct:     rec.UsedFiveHourPct,
		FiveHourCapPct:      rec.FiveHourCapPct,
		UsedUSD:             rec.UsedUSD,
		MaxUSD:              rec.MaxUSD,
		UsedTokens:          rec.UsedInputTokens + rec.UsedOutputTokens,
		MaxTokens:           rec.MaxTokens,
		FiveHourUtilization: d.quota.leaseFiveHourUtilization(&rec),
		ReservePct:          d.quota.Reserve(leaseAgent(&rec)),
	}
	if rec.ExpiresAt != nil {
		if left := time.Until(*rec.ExpiresAt); left > 0 {
			st.RemainingSeconds = int64(left.Seconds())
		}
	}
	if rec.State == protocol.LeasePaused {
		if rec.PauseCause != PauseUsageCredits {
			st.ResetsAt = timePtr(rec.FiveHourResetsAt)
		}
		st.Reason = pauseText(leaseAgent(&rec), rec.PauseCause)
	} else if !rec.FiveHourResetsAt.IsZero() {
		st.ResetsAt = timePtr(rec.FiveHourResetsAt)
	}
	if rec.Balance.Version != 0 {
		st.ReservePct = 0
		st.FiveHourUtilization = 0
		st.ResetsAt = nil
		if rec.Balance.Exhausted() {
			st.Reason = exhaustedMessage(rec.Balance)
		}
	}
	return st
}

func (d *Server) notifyPeer(peerID string, msgType protocol.MessageType, payload any) {
	d.mu.Lock()
	list := append([]*peerConn(nil), d.peerClients[peerID]...)
	d.mu.Unlock()
	for _, c := range list {
		_ = c.codec.WriteMessage(msgType, "", payload)
	}
}

func (d *Server) registerPeerConn(peerID string, pc *peerConn) {
	d.mu.Lock()
	d.peerClients[peerID] = append(d.peerClients[peerID], pc)
	stopped := d.stopped
	d.mu.Unlock()
	if stopped {
		pc.Close() // Stop has already closed the ones it knew
	}
}

func (d *Server) unregisterPeerConn(peerID string, pc *peerConn) {
	d.mu.Lock()
	list := d.peerClients[peerID]
	for i, cur := range list {
		if cur == pc {
			d.peerClients[peerID] = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(d.peerClients[peerID]) == 0 {
		delete(d.peerClients, peerID)
	}
	d.mu.Unlock()
}

// verifyPeerToken derives the authenticated peer strictly from the bearer token hash
// in PeerStore (never trusting client-claimed names). Reloads peers.json when
// available so out-of-band CLI revocations take effect immediately.
func (d *Server) verifyPeerToken(req protocol.AuthRequest) (config.Peer, bool) {
	if req.Token == "" {
		return config.Peer{}, false
	}
	d.peersMu.RLock()
	defer d.peersMu.RUnlock()

	store := d.peers
	if d.paths.PeersPath() != "" {
		fresh, err := config.LoadPeers(d.paths.PeersPath())
		if err == nil {
			store = fresh
		} else if !errors.Is(err, os.ErrNotExist) {
			d.logf("failed to reload peers.json during auth (failing closed): %v", err)
			return config.Peer{}, false
		}
	}
	for _, p := range store.Peers {
		if p.Revoked || p.Role != config.RoleBorrower || p.TokenHash == "" {
			continue
		}
		if trust.VerifyToken(req.Token, p.TokenHash) {
			if req.PeerID != "" && req.PeerID != p.ID {
				return config.Peer{}, false
			}
			return p, true
		}
	}
	return config.Peer{}, false
}

// addPairedPeer saves a borrower that redeemed an invite. spki is a key it
// proved to hold, never one it only claims: a borrower record with the same key
// is updated in place, keeping its ID, name and auto-approve rule, and its old
// token stops working. A machine known only as a lender keeps that name. Any
// other machine gets its own record and a free name.
func (d *Server) addPairedPeer(name, spki string, endpoints protocol.EndpointInfo) (peer config.Peer, plaintextToken string, err error) {
	token, hash, err := trust.GenerateToken()
	if err != nil {
		return config.Peer{}, "", err
	}
	id, err := randomID("peer")
	if err != nil {
		return config.Peer{}, "", err
	}
	cleanName := config.CleanPeerName(name)
	if cleanName == "" {
		cleanName = id
	}
	p := config.Peer{
		ID:   id,
		Name: cleanName,
		Role: config.RoleBorrower,
		Endpoints: config.PeerEndpoints{
			LAN:       endpoints.LAN,
			Tailscale: endpoints.Tailscale,
		},
		SPKIPin:   spki,
		TokenHash: hash,
		AddedAt:   time.Now().UTC(),
	}

	if err := d.upsertPeer(func(fresh *config.PeerStore) (config.Peer, bool) {
		known := false
		for _, old := range fresh.Peers {
			if old.Revoked || !old.SameMachine(p) {
				continue
			}
			known, p.Name = true, old.Name
			if old.Role == config.RoleBorrower {
				p.ID, p.AddedAt, p.LastSeenAt, p.AutoApprove = old.ID, old.AddedAt, old.LastSeenAt, old.AutoApprove
				break
			}
		}
		if !known {
			p.Name = fresh.DistinctName(p.Name, p.SameMachine)
		}
		return p, true
	}); err != nil {
		return config.Peer{}, "", err
	}
	return p, token, nil
}

// lastSeenStep is how stale last_seen_at may get. It is shown to the minute, and
// writing it on every connection would rewrite peers.json as often as a friend
// cares to reconnect.
const lastSeenStep = time.Minute

// touchPeerLastSeen records that peer just logged in. spki is the key it showed,
// if any; it is saved for records made before borrowers showed one.
func (d *Server) touchPeerLastSeen(peer config.Peer, spki string) {
	if time.Since(peer.LastSeenAt).Abs() < lastSeenStep && (spki == "" || peer.SPKIPin != "") {
		return
	}
	peerID, newKey := peer.ID, false
	_ = d.upsertPeer(func(fresh *config.PeerStore) (config.Peer, bool) {
		p, ok := fresh.GetByID(peerID)
		if !ok || p.Revoked {
			return config.Peer{}, false
		}
		p.LastSeenAt = time.Now().UTC()
		if p.SPKIPin == "" {
			p.SPKIPin, newKey = spki, spki != ""
		}
		return p, true
	})
	if newKey {
		// That machine was just upgraded. If it lends to this one, show it this
		// machine's key too, now that it can save it.
		d.requestPeerSync()
	}
}

// upsertPeer saves the peer chosen by pick; see updatePeers.
func (d *Server) upsertPeer(pick func(fresh *config.PeerStore) (config.Peer, bool)) error {
	return d.updatePeers(func(fresh *config.PeerStore) (bool, error) {
		p, ok := pick(fresh)
		if !ok {
			return false, nil
		}
		return true, fresh.Upsert(p)
	})
}

// updatePeers changes peers.json with config.UpdatePeers and adopts the saved
// result as d.peers. The CLI writes the same file, for example when it joins a
// lender or changes an auto-approve rule.
func (d *Server) updatePeers(change func(fresh *config.PeerStore) (bool, error)) error {
	d.peersMu.Lock()
	defer d.peersMu.Unlock()
	var saved *config.PeerStore
	err := config.UpdatePeers(d.paths.PeersPath(), func(fresh *config.PeerStore) (bool, error) {
		changed, err := change(fresh)
		if changed {
			saved = fresh
		}
		return changed, err
	})
	if err == nil && saved != nil {
		d.peers = saved
	}
	return err
}

func randomID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate id: %w", err)
	}
	return prefix + "-" + hex.EncodeToString(b[:]), nil
}
