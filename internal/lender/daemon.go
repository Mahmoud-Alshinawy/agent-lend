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
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/crypto"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	defaultHandshakeTimeout = 15 * time.Second
	defaultMaxUnauthConns   = 32
	defaultTimerInterval    = 5 * time.Second
)

// DaemonOptions configures a lender Daemon.
type DaemonOptions struct {
	Config           config.LenderConfig
	Paths            config.Paths
	Platform         platform.Platform
	Pairing          *crypto.PairingManager
	Peers            *config.PeerStore
	TLSConfig        *tls.Config
	LauncherOpts     []LauncherOption
	QuotaOpts        []QuotaOption
	Adapters         *adapters.Registry
	HandshakeTimeout time.Duration
	MaxUnauthConns   int
	TimerInterval    time.Duration
	// ProxyTransport replaces the proxy-mode upstream transport. Tests only:
	// the upstream host is fixed in code, so a test transport is the only
	// way to reach a fake upstream.
	ProxyTransport http.RoundTripper
	// Logger receives operational notices (adopted workspaces, outdated
	// clients, login failures). Nil discards them.
	Logger *log.Logger
	// ConfigPath, when set, is the lender.json the daemon was started from.
	// The lending policy (allow_experimental_agents and
	// allowed_opencode_providers) is re-read from it on every lease and
	// agents.list request, so `agent-lend config set` needs no restart.
	ConfigPath string
}

// Daemon is the lender-side TLS 1.3 + Yamux server and Claude Code lease execution engine.
type Daemon struct {
	cfg              config.LenderConfig
	paths            config.Paths
	plat             platform.Platform
	pairing          *crypto.PairingManager
	tlsConfig        *tls.Config
	spkiPin          string
	quota            *QuotaEngine
	launcher         *Launcher
	adapters         *adapters.Registry
	handshakeTimeout time.Duration
	timerInterval    time.Duration
	unauthSem        chan struct{}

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
	workspaces  map[string]*LeaseWorkspace
	leaseGates  map[string]*CutoffGate
	sessions    map[string]*chatSession
	peerClients map[string][]*peerConn
	// releaseSummary records which releases asked for a model summary.
	releaseSummary map[string]bool
	wg             sync.WaitGroup

	logger        *log.Logger
	proxy         *apiProxy
	conversations *conversationStore
	probeMu       sync.Mutex

	configPath    string
	agentCatalog  *agentCatalog
	catalogCancel context.CancelFunc

	// Peer sync (peersync.go).
	onPeersChanged func()
	syncPeers      chan struct{}
	pairBackMu     sync.Mutex
}

// NewDaemon initializes a lender Daemon from opts.
func NewDaemon(opts DaemonOptions) (*Daemon, error) {
	cfg := opts.Config
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = config.DefaultListenAddr
	}
	if cfg.ReservePct == 0 {
		cfg.ReservePct = config.DefaultReservePct
	}
	if cfg.MaxConcurrentSessions == 0 {
		cfg.MaxConcurrentSessions = config.DefaultMaxConcurrentSessions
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
		pairing = crypto.NewPairingManager()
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
		cert, pin, err := crypto.LoadOrGenerateCert(paths.CertPath(), paths.KeyPath(), cfg.DisplayName)
		if err != nil {
			return nil, fmt.Errorf("load or generate TLS cert: %w", err)
		}
		tlsCfg = crypto.NewServerTLSConfig(cert)
		spkiPin = pin
	} else if len(tlsCfg.Certificates) > 0 {
		spkiPin, _ = crypto.SPKIFingerprintFromTLSCert(tlsCfg.Certificates[0])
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
	d := &Daemon{
		cfg:              cfg,
		paths:            paths,
		plat:             plat,
		pairing:          pairing,
		tlsConfig:        tlsCfg,
		spkiPin:          spkiPin,
		launcher:         NewLauncher(cfg, plat, opts.LauncherOpts...),
		adapters:         reg,
		handshakeTimeout: hsTimeout,
		timerInterval:    timerInt,
		unauthSem:        make(chan struct{}, maxUnauth),
		peers:            peers,
		stopCh:           make(chan struct{}),
		stopDone:         make(chan struct{}),
		workspaces:       make(map[string]*LeaseWorkspace),
		leaseGates:       make(map[string]*CutoffGate),
		sessions:         make(map[string]*chatSession),
		peerClients:      make(map[string][]*peerConn),
		releaseSummary:   make(map[string]bool),
		logger:           opts.Logger,
		configPath:       opts.ConfigPath,
	}
	convs, err := loadConversationStore(paths.DataDir)
	if err != nil {
		return nil, fmt.Errorf("load conversations: %w", err)
	}
	d.conversations = convs
	if a, ok := reg.Lookup("agy"); ok {
		if agy, ok := a.(*adapters.Antigravity); ok && agy.Logf == nil {
			agy.Logf = d.logf
		}
	}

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
func (d *Daemon) WarmAgentCatalog() {
	d.agentCatalog.warm()
}

// Start binds the TLS 1.3 listener and begins accepting borrower connections.
func (d *Daemon) Start(ctx context.Context) error {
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

	// Expire leases that ended while the daemon was down, take back the
	// workspaces of leases still running, then wipe every other workspace
	// (and its credentials link) a stopped or killed daemon left behind.
	// Run outside d.mu because CheckTimers (via handleQuotaTransition) and
	// adoptWorkspaces acquire d.mu.
	d.quota.CheckTimers()
	bases := ephemeralBaseDirs(d.plat)
	d.adoptWorkspaces(bases, time.Now())
	sweepStaleWorkspaces(bases, time.Now())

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
	d.listener = tls.NewListener(rawLn, d.tlsConfig)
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
func (d *Daemon) Addr() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listener == nil {
		return ""
	}
	return d.listener.Addr().String()
}

// SPKIPin returns the server TLS certificate's canonical SPKI fingerprint.
func (d *Daemon) SPKIPin() string {
	return d.spkiPin
}

// Quota returns the daemon's QuotaEngine.
func (d *Daemon) Quota() *QuotaEngine {
	return d.quota
}

// GeneratePairingCode generates a fresh single-use pairing code for a borrower to redeem.
func (d *Daemon) GeneratePairingCode() (string, time.Time, error) {
	return d.pairing.Generate()
}

// GenerateReversePairingCode generates a short-lived code for a lender this
// machine is joining to pair back with, without replacing the active invite.
func (d *Daemon) GenerateReversePairingCode() (string, time.Time, error) {
	return d.pairing.GenerateReverse()
}

// RevokeLease permanently revokes leaseID, immediately cutting off MCP tools, tearing down
// active sessions, notifying connected borrowers, and wiping the ephemeral lease directory.
func (d *Daemon) RevokeLease(leaseID, reason string) (LeaseRecord, error) {
	if reason == "" {
		reason = "revoked by lender"
	}
	return d.quota.RevokeLease(leaseID, reason)
}

// RevokePeer marks peerID as revoked in peers.json, revokes all of its active
// or paused leases, and disconnects any live sessions from that peer.
func (d *Daemon) RevokePeer(peerID, reason string) error {
	return d.revokePeer(peerID, reason, nil)
}

// revokePeer is RevokePeer, leaving the connection keep open so the borrower
// that asked for it can still read the reply.
func (d *Daemon) revokePeer(peerID, reason string, keep *peerConn) error {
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
func (d *Daemon) lookupLivePeer(peerID string) (config.Peer, bool) {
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

func (d *Daemon) isPeerActive(peerID string) bool {
	p, ok := d.lookupLivePeer(peerID)
	return ok && !p.Revoked
}

// Stop shuts the daemon down. Sessions stop their running turns without a
// handoff: their conversations are kept. Workspaces of leases that are
// still running stay (without their credentials link) so a restarted daemon
// can resume them; every other workspace is wiped.
func (d *Daemon) Stop() error {
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		// Start's context watcher and the caller can both call Stop; wait for
		// the first so the process does not exit before workspaces are wiped.
		<-d.stopDone
		return d.stopErr
	}
	d.stopped = true
	close(d.stopCh)
	d.catalogCancel()
	ln := d.listener

	sessions := make([]*chatSession, 0, len(d.sessions))
	for _, s := range d.sessions {
		sessions = append(sessions, s)
	}
	var clients []*peerConn
	for _, list := range d.peerClients {
		clients = append(clients, list...)
	}
	d.mu.Unlock()

	var lnErr error
	if ln != nil {
		lnErr = ln.Close()
	}
	var swg sync.WaitGroup
	for _, s := range sessions {
		swg.Add(1)
		go func(s *chatSession) {
			defer swg.Done()
			s.closeSession("lender daemon shutting down", false, false)
		}(s)
	}
	swg.Wait()
	for _, c := range clients {
		c.Close()
	}
	d.wg.Wait()

	d.mu.Lock()
	leaseIDs := make([]string, 0, len(d.workspaces))
	for id := range d.workspaces {
		leaseIDs = append(leaseIDs, id)
	}
	d.mu.Unlock()
	for _, id := range leaseIDs {
		if d.leaseResumable(id, time.Now()) {
			d.mu.Lock()
			ws := d.workspaces[id]
			delete(d.workspaces, id)
			d.mu.Unlock()
			if ws != nil && ws.Dir != nil {
				_ = unlinkCredentials(ws.Dir.Path)
			}
			continue
		}
		d.cleanupLeaseWorkspace(id)
		_ = d.conversations.DropLease(id)
	}

	d.stopErr = lnErr
	close(d.stopDone)
	return lnErr
}

// leaseResumable reports whether a lease is still running and not past its
// end time, so its workspace is worth keeping across a restart.
func (d *Daemon) leaseResumable(leaseID string, now time.Time) bool {
	rec, ok := d.quota.GetLease(leaseID)
	if !ok || rec.IsTerminal() {
		return false
	}
	return rec.ExpiresAt == nil || now.Before(*rec.ExpiresAt)
}

// adoptWorkspaces takes back the workspaces of leases that are still
// running: it marks them as this daemon's and links the credentials again.
// The sweep that follows wipes the rest. Conversations of leases that ended
// while the daemon was down are forgotten.
func (d *Daemon) adoptWorkspaces(bases []string, now time.Time) {
	for _, rec := range d.quota.ListLeases() {
		if !d.leaseResumable(rec.ID, now) {
			_ = d.conversations.DropLease(rec.ID)
			continue
		}
		path, ok := findLeaseWorkspace(bases, rec.ID)
		if !ok {
			continue
		}
		if err := writeWorkspaceOwner(path); err != nil {
			continue
		}
		if isClaudeLease(&rec) {
			if err := d.launcher.linkCredentials(path); err != nil {
				d.logf("lease %s: could not link credentials into its workspace: %v", rec.ID, err)
				continue
			}
		}
		d.mu.Lock()
		if _, exists := d.workspaces[rec.ID]; !exists {
			d.workspaces[rec.ID] = &LeaseWorkspace{LeaseID: rec.ID, Dir: &platform.EphemeralDir{Path: path}, Private: rec.Private}
		}
		d.mu.Unlock()
		d.logf("adopted workspace for lease %s", rec.ID)
	}
}

// findLeaseWorkspace finds a lease's workspace that no running daemon owns.
func findLeaseWorkspace(bases []string, leaseID string) (string, bool) {
	for _, base := range bases {
		matches, _ := filepath.Glob(filepath.Join(base, "agent-lend-"+sanitizeFilename(leaseID)+"-*"))
		for _, path := range matches {
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsDir() || !ownedPrivateDir(path, info) {
				continue
			}
			if pid, ok := readWorkspaceOwner(path); ok && pid != os.Getpid() && processAlive(pid) {
				continue
			}
			return path, true
		}
	}
	return "", false
}

func (d *Daemon) logf(format string, args ...any) {
	if d.logger != nil {
		d.logger.Printf(format, args...)
	}
}

func (d *Daemon) timerLoop() {
	defer d.wg.Done()
	ticker := time.NewTicker(d.timerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.quota.CheckTimers()
		}
	}
}

func (d *Daemon) handleQuotaTransition(tr QuotaTransition) {
	switch tr.NewState {
	case protocol.LeasePaused:
		// A pause keeps sessions and conversations: tool calls fail at once,
		// the running turn stops and new turns wait for the window reset.
		d.tripLeaseGate(tr.LeaseID, pauseGateReason(tr.PauseCause, tr.ResetsAt))
		d.goTeardown(func() {
			for _, s := range d.leaseSessions(tr.LeaseID) {
				s.pause(pauseEvent(s.id, tr.PauseCause, tr.ResetsAt))
			}
			d.notifyPeer(tr.PeerID, protocol.MsgLeasePause, protocol.LeasePause{
				LeaseID:             tr.LeaseID,
				Paused:              true,
				ResetsAt:            tr.ResetsAt,
				Reason:              tr.Reason,
				UsedWeeklyPct:       tr.UsedWeeklyPct,
				FiveHourUtilization: tr.FiveHourUtilization,
				ReservePct:          tr.ReservePct,
			})
		})
	case protocol.LeaseActive:
		// Resumed after the 5h window reset: later turns get an open gate.
		d.resetLeaseGate(tr.LeaseID)
		d.goTeardown(func() {
			for _, s := range d.leaseSessions(tr.LeaseID) {
				s.resume(tr.Reason)
			}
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
		d.tripLeaseGate(tr.LeaseID, tr.Reason)
		if d.proxy != nil {
			// Revoke and expiry cut in-flight proxied streams; a pause doesn't.
			d.proxy.closeLease(tr.LeaseID)
		}
		withSummary := d.cfg.SummaryOnCutoff
		if tr.NewState == protocol.LeaseReleased {
			withSummary = withSummary && d.takeReleaseSummary(tr.LeaseID)
		}
		d.goTeardown(func() {
			if r, ok := d.quota.GetLease(tr.LeaseID); ok && r.Balance.Version != 0 {
				d.notifyPeer(r.PeerID, protocol.MsgLeaseUsage, d.leaseStatus(r))
			}
			// Handoffs read the workspace, so they go before it is wiped.
			var wg sync.WaitGroup
			for _, s := range d.leaseSessions(tr.LeaseID) {
				wg.Add(1)
				go func(s *chatSession) {
					defer wg.Done()
					s.closeSession(tr.Reason, true, withSummary)
				}(s)
			}
			wg.Wait()
			d.cleanupLeaseWorkspace(tr.LeaseID)
			_ = d.conversations.DropLease(tr.LeaseID)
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

// goTeardown runs fn on its own goroutine. Quota pauses and expiries fire
// inside a turn's telemetry callback, and closing a session waits for its
// turn, so doing that on the calling goroutine would wait on itself. The cutoff gate is
// tripped before this, so tool calls are already refused. Once the daemon is
// stopping, Stop tears every session down itself.
func (d *Daemon) goTeardown(fn func()) {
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

func (d *Daemon) isStopped() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopped
}

func (d *Daemon) getOrCreateLeaseGate(leaseID string) *CutoffGate {
	d.mu.Lock()
	defer d.mu.Unlock()
	if g, ok := d.leaseGates[leaseID]; ok {
		return g
	}
	g := NewCutoffGate()
	d.leaseGates[leaseID] = g
	return g
}

func (d *Daemon) tripLeaseGate(leaseID, reason string) {
	d.mu.Lock()
	g := d.leaseGates[leaseID]
	d.mu.Unlock()
	if g != nil {
		g.Trip(reason)
	}
}

func (d *Daemon) resetLeaseGate(leaseID string) {
	d.mu.Lock()
	d.leaseGates[leaseID] = NewCutoffGate()
	d.mu.Unlock()
}

func (d *Daemon) getOrCreateLeaseWorkspace(lease LeaseRecord) (*LeaseWorkspace, error) {
	if cur, ok := d.quota.GetLease(lease.ID); !ok || cur.IsTerminal() {
		return nil, errors.New("lease has ended")
	}
	d.mu.Lock()
	if ws, ok := d.workspaces[lease.ID]; ok {
		d.mu.Unlock()
		return ws, nil
	}
	d.mu.Unlock()

	ws, err := d.launcher.prepareLeaseWorkspaceForAgent(lease.ID, lease.Private, isClaudeLease(&lease))
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	if d.stopped {
		// Stop may already have swept d.workspaces; do not leave this one behind.
		d.mu.Unlock()
		_ = ws.Cleanup()
		return nil, errors.New("lender daemon is shutting down")
	}
	if cur, ok := d.quota.GetLease(lease.ID); !ok || cur.IsTerminal() {
		d.mu.Unlock()
		_ = ws.Cleanup()
		return nil, errors.New("lease has ended")
	}
	if existing, ok := d.workspaces[lease.ID]; ok {
		d.mu.Unlock()
		_ = ws.Cleanup()
		return existing, nil
	}
	d.workspaces[lease.ID] = ws
	d.mu.Unlock()
	return ws, nil
}

func (d *Daemon) cleanupLeaseWorkspace(leaseID string) {
	d.mu.Lock()
	ws := d.workspaces[leaseID]
	delete(d.workspaces, leaseID)
	delete(d.leaseGates, leaseID)
	d.mu.Unlock()
	if ws != nil {
		_ = ws.Cleanup()
	}
}

func (d *Daemon) leaseSessions(leaseID string) []*chatSession {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*chatSession
	for _, s := range d.sessions {
		if s.leaseID == leaseID {
			out = append(out, s)
		}
	}
	return out
}

func (d *Daemon) lookupSession(id string) *chatSession {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessions[id]
}

func (d *Daemon) unregisterSession(s *chatSession) {
	d.mu.Lock()
	if d.sessions[s.id] == s {
		delete(d.sessions, s.id)
	}
	d.mu.Unlock()
	if s.pc != nil {
		s.pc.mu.Lock()
		if s.pc.sessions[s.id] == s {
			delete(s.pc.sessions, s.id)
		}
		s.pc.mu.Unlock()
	}
}

func (d *Daemon) setReleaseSummary(leaseID string, want bool) {
	d.mu.Lock()
	d.releaseSummary[leaseID] = want
	d.mu.Unlock()
}

func (d *Daemon) takeReleaseSummary(leaseID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	want := d.releaseSummary[leaseID]
	delete(d.releaseSummary, leaseID)
	return want
}

// currentUsage returns the latest usage reading, probing the account when
// none is fresh. A failed probe leaves usage unknown.
func (d *Daemon) currentUsage(cancel <-chan struct{}) UsageReading {
	if r := d.quota.Reading(freshReadingAge); r.FiveHour != nil {
		return r
	}
	d.probeMu.Lock()
	defer d.probeMu.Unlock()
	if r := d.quota.Reading(freshReadingAge); r.FiveHour != nil {
		return r
	}
	ctx, stop := context.WithTimeout(context.Background(), probeTimeout)
	defer stop()
	go func() {
		select {
		case <-cancel:
		case <-d.stopCh:
		case <-ctx.Done():
		}
		stop()
	}()
	out, err := d.launcher.RunOneShot(ctx, "ok")
	if out.RateLimit != nil {
		_, _ = d.quota.IngestStatusLine("", "", *out.RateLimit)
	} else if err != nil {
		d.logf("quota probe failed: %v", err)
	}
	return d.quota.Reading(freshReadingAge)
}

// leaseStatus describes a lease for the borrower's /status.
func (d *Daemon) leaseStatus(rec LeaseRecord) protocol.LeaseStatus {
	snap := d.quota.Snapshot()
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
		UsedTurns:           rec.UsedTurns,
		MaxTurns:            rec.MaxTurns,
		UsedTokens:          rec.UsedInputTokens + rec.UsedOutputTokens,
		MaxTokens:           rec.MaxTokens,
		FiveHourUtilization: d.quota.leaseFiveHourUtilization(&rec),
		ReservePct:          snap.ReservePct,
	}
	if rec.ExpiresAt != nil {
		if left := time.Until(*rec.ExpiresAt); left > 0 {
			st.RemainingSeconds = int64(left.Seconds())
		}
	}
	if rec.State == protocol.LeasePaused {
		st.ResetsAt = timeOrNil(rec.FiveHourResetsAt)
		st.Reason = pauseText(rec.PauseCause)
	} else if !rec.FiveHourResetsAt.IsZero() {
		st.ResetsAt = timeOrNil(rec.FiveHourResetsAt)
	}
	if rec.Balance.Version != 0 {
		st.ReservePct = 0
		st.FiveHourUtilization = 0
		st.ResetsAt = nil
		if rec.Balance.Exhausted() {
			st.Reason = exhaustedMessage(rec.Balance)
		}
	}
	st.ActiveSessions = len(d.leaseSessions(rec.ID))
	return st
}

func (d *Daemon) notifyPeer(peerID string, msgType protocol.MessageType, payload any) {
	d.mu.Lock()
	list := append([]*peerConn(nil), d.peerClients[peerID]...)
	d.mu.Unlock()
	for _, c := range list {
		_ = c.codec.WriteMessage(msgType, "", payload)
	}
}

func (d *Daemon) registerPeerConn(peerID string, pc *peerConn) {
	d.mu.Lock()
	d.peerClients[peerID] = append(d.peerClients[peerID], pc)
	d.mu.Unlock()
}

func (d *Daemon) unregisterPeerConn(peerID string, pc *peerConn) {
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
func (d *Daemon) verifyPeerToken(req protocol.AuthRequest) (config.Peer, bool) {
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
		if crypto.VerifyToken(req.Token, p.TokenHash) {
			if req.PeerID != "" && req.PeerID != p.ID {
				return config.Peer{}, false
			}
			return p, true
		}
	}
	return config.Peer{}, false
}

func (d *Daemon) addPairedPeer(name, spki string, endpoints protocol.EndpointInfo) (peer config.Peer, plaintextToken string, err error) {
	token, hash, err := crypto.GenerateToken()
	if err != nil {
		return config.Peer{}, "", err
	}
	id, err := randomID("peer")
	if err != nil {
		return config.Peer{}, "", err
	}
	cleanName := strings.TrimSpace(name)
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

	if err := d.upsertPeer(func(*config.PeerStore) (config.Peer, bool) { return p, true }); err != nil {
		return config.Peer{}, "", err
	}
	return p, token, nil
}

func (d *Daemon) touchPeerLastSeen(peerID string) {
	_ = d.upsertPeer(func(fresh *config.PeerStore) (config.Peer, bool) {
		p, ok := fresh.GetByID(peerID)
		if !ok || p.Revoked {
			return config.Peer{}, false
		}
		p.LastSeenAt = time.Now().UTC()
		return p, true
	})
}

// upsertPeer reloads peers.json, upserts the peer chosen by pick into that
// fresh copy, saves it and adopts it as d.peers. Reloading first keeps
// entries other processes wrote meanwhile, such as lenders added by
// `agent-lend join` on a machine that both lends and borrows.
func (d *Daemon) upsertPeer(pick func(fresh *config.PeerStore) (config.Peer, bool)) error {
	d.peersMu.Lock()
	defer d.peersMu.Unlock()
	fresh, err := config.LoadPeers(d.paths.PeersPath())
	if errors.Is(err, os.ErrNotExist) {
		fresh = config.NewPeerStore()
	} else if err != nil {
		return fmt.Errorf("reload peers: %w", err)
	}
	p, ok := pick(fresh)
	if !ok {
		return nil
	}
	if err := fresh.Upsert(p); err != nil {
		return err
	}
	if err := config.SavePeers(d.paths.PeersPath(), fresh); err != nil {
		return err
	}
	d.peers = fresh
	return nil
}

func randomID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate id: %w", err)
	}
	return prefix + "-" + hex.EncodeToString(b[:]), nil
}
