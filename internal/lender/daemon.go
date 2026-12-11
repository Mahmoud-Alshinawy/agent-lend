package lender

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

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
	HandshakeTimeout time.Duration
	MaxUnauthConns   int
	TimerInterval    time.Duration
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
	handshakeTimeout time.Duration
	timerInterval    time.Duration
	unauthSem        chan struct{}

	peersMu sync.RWMutex
	peers   *config.PeerStore

	mu          sync.Mutex
	listener    net.Listener
	started     bool
	stopped     bool
	stopCh      chan struct{}
	stopDone    chan struct{} // closed once the first Stop finishes
	stopErr     error
	workspaces  map[string]*LeaseWorkspace
	leaseGates  map[string]*CutoffGate
	sessions    map[string]*activeSession
	peerClients map[string][]*peerConn
	wg          sync.WaitGroup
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

	d := &Daemon{
		cfg:              cfg,
		paths:            paths,
		plat:             plat,
		pairing:          pairing,
		tlsConfig:        tlsCfg,
		spkiPin:          spkiPin,
		launcher:         NewLauncher(cfg, plat, opts.LauncherOpts...),
		handshakeTimeout: hsTimeout,
		timerInterval:    timerInt,
		unauthSem:        make(chan struct{}, maxUnauth),
		peers:            peers,
		stopCh:           make(chan struct{}),
		stopDone:         make(chan struct{}),
		workspaces:       make(map[string]*LeaseWorkspace),
		leaseGates:       make(map[string]*CutoffGate),
		sessions:         make(map[string]*activeSession),
		peerClients:      make(map[string][]*peerConn),
	}

	leaseStore := NewLeaseStore(paths.LeasesPath())
	qOpts := append([]QuotaOption{WithQuotaTransitionHandler(d.handleQuotaTransition)}, opts.QuotaOpts...)
	quota, err := NewQuotaEngine(leaseStore, cfg.ReservePct, qOpts...)
	if err != nil {
		return nil, fmt.Errorf("init quota engine: %w", err)
	}
	d.quota = quota

	return d, nil
}

// Start binds the TLS 1.3 listener and begins accepting borrower connections.
func (d *Daemon) Start(ctx context.Context) error {
	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		return errors.New("daemon already started")
	}
	// Wipe workspaces (and their credential links) left by a daemon that was
	// killed. Ones whose owning daemon is still running are left alone.
	sweepStaleWorkspaces(ephemeralBaseDirs(d.plat), time.Now())
	rawLn, err := net.Listen("tcp", d.cfg.ListenAddr)
	if err != nil {
		d.mu.Unlock()
		return fmt.Errorf("listen %s: %w", d.cfg.ListenAddr, err)
	}
	d.listener = tls.NewListener(rawLn, d.tlsConfig)
	d.started = true
	d.mu.Unlock()

	d.wg.Add(2)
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

// RevokeLease permanently revokes leaseID, immediately cutting off MCP tools, tearing down
// active sessions, notifying connected borrowers, and wiping the ephemeral lease directory.
func (d *Daemon) RevokeLease(leaseID, reason string) (LeaseRecord, error) {
	if reason == "" {
		reason = "revoked by lender"
	}
	return d.quota.RevokeLease(leaseID, reason)
}

// Stop gracefully shuts down the daemon, closes all active sessions, and wipes all ephemeral dirs.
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
	ln := d.listener

	sessions := make([]*activeSession, 0, len(d.sessions))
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
	for _, s := range sessions {
		s.Stop("lender daemon shutting down")
	}
	for _, c := range clients {
		c.Close()
	}
	d.wg.Wait()

	// Leases outlive the daemon in leases.json, but their workspaces must not.
	d.mu.Lock()
	leaseIDs := make([]string, 0, len(d.workspaces))
	for id := range d.workspaces {
		leaseIDs = append(leaseIDs, id)
	}
	d.mu.Unlock()
	for _, id := range leaseIDs {
		d.cleanupLeaseWorkspace(id)
	}

	d.stopErr = lnErr
	close(d.stopDone)
	return lnErr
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
		d.tripLeaseGate(tr.LeaseID, tr.Reason)
		d.goTeardown(func() {
			d.stopLeaseSessions(tr.LeaseID, tr.Reason)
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
		// Resumed after 5h reset: install a fresh open CutoffGate for subsequent sessions.
		d.resetLeaseGate(tr.LeaseID)
		d.notifyPeer(tr.PeerID, protocol.MsgLeasePause, protocol.LeasePause{
			LeaseID:             tr.LeaseID,
			Paused:              false,
			ResetsAt:            tr.ResetsAt,
			Reason:              tr.Reason,
			UsedWeeklyPct:       tr.UsedWeeklyPct,
			FiveHourUtilization: tr.FiveHourUtilization,
			ReservePct:          tr.ReservePct,
		})
	case protocol.LeaseRevoked, protocol.LeaseExpired, protocol.LeaseReleased:
		d.tripLeaseGate(tr.LeaseID, tr.Reason)
		end := func() {
			d.stopLeaseSessions(tr.LeaseID, tr.Reason)
			d.cleanupLeaseWorkspace(tr.LeaseID)
			d.notifyPeer(tr.PeerID, protocol.MsgLeaseRevoke, protocol.LeaseRevoke{
				LeaseID:             tr.LeaseID,
				ResetsAt:            tr.ResetsAt,
				Reason:              tr.Reason,
				UsedWeeklyPct:       tr.UsedWeeklyPct,
				FiveHourUtilization: tr.FiveHourUtilization,
				ReservePct:          tr.ReservePct,
			})
		}
		if tr.NewState == protocol.LeaseExpired {
			// Caps expire leases from inside telemetry ingestion, like pauses.
			d.goTeardown(end)
		} else {
			end()
		}
	}
}

// goTeardown runs fn on its own goroutine. Quota pauses and expiries fire
// inside a session's telemetry goroutines (the statusLine handler and the exec
// stdout pump), and session.run waits for those goroutines, so stopping the
// session on the calling goroutine would wait on itself. The cutoff gate is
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
	d.mu.Lock()
	if ws, ok := d.workspaces[lease.ID]; ok {
		d.mu.Unlock()
		return ws, nil
	}
	d.mu.Unlock()

	ws, err := d.launcher.PrepareLeaseWorkspace(lease.ID, lease.Private)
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

func (d *Daemon) stopLeaseSessions(leaseID, reason string) {
	d.mu.Lock()
	var toStop []*activeSession
	for _, s := range d.sessions {
		if s.leaseID == leaseID {
			toStop = append(toStop, s)
		}
	}
	d.mu.Unlock()
	for _, s := range toStop {
		s.Stop(reason)
	}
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
// in PeerStore (never trusting client-claimed names).
func (d *Daemon) verifyPeerToken(req protocol.AuthRequest) (config.Peer, bool) {
	if req.Token == "" {
		return config.Peer{}, false
	}
	d.peersMu.RLock()
	defer d.peersMu.RUnlock()

	for _, p := range d.peers.Peers {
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
		if !ok {
			p, ok = d.peers.GetByID(peerID)
		}
		p.LastSeenAt = time.Now().UTC()
		return p, ok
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
