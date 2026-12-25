package lender

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/apiproxy"
	"github.com/agent-lend/agent-lend/internal/client"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/crypto"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/hashicorp/yamux"
)

const maxConcurrentApprovals = 4

type peerConn struct {
	daemon      *Daemon
	rawConn     net.Conn
	mux         *yamux.Session
	codec       *protocol.ControlCodec
	peer        config.Peer
	closeCh     chan struct{}
	approvalSem chan struct{}

	mu        sync.Mutex
	sessions  map[string]*chatSession
	closed    bool
	closeOnce sync.Once
}

func (pc *peerConn) isClosed() bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.closed
}

// Close drops the connection. Its sessions stop their running turns but
// keep their conversations, so `agent-lend open` can re-attach.
func (pc *peerConn) Close() {
	pc.closeOnce.Do(func() {
		close(pc.closeCh)
		pc.mu.Lock()
		pc.closed = true
		active := make([]*chatSession, 0, len(pc.sessions))
		for _, s := range pc.sessions {
			active = append(active, s)
		}
		pc.mu.Unlock()

		if pc.mux != nil {
			_ = pc.mux.Close()
		}
		if pc.rawConn != nil {
			_ = pc.rawConn.Close()
		}
		var wg sync.WaitGroup
		for _, s := range active {
			wg.Add(1)
			go func(s *chatSession) {
				defer wg.Done()
				s.closeSession("borrower disconnected", false, false)
			}(s)
		}
		wg.Wait()
	})
}

func (d *Daemon) acceptLoop() {
	defer d.wg.Done()
	for {
		conn, err := d.listener.Accept()
		if err != nil {
			select {
			case <-d.stopCh:
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
		}

		// Enforce maximum concurrent unauthenticated connections.
		select {
		case d.unauthSem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}

		d.wg.Add(1)
		go func(c net.Conn) {
			defer d.wg.Done()
			d.handleConn(c)
		}(conn)
	}
}

func (d *Daemon) handleConn(conn net.Conn) {
	unauthReleased := false
	releaseUnauth := func() {
		if !unauthReleased {
			unauthReleased = true
			<-d.unauthSem
		}
	}
	defer releaseUnauth()
	defer func() { _ = conn.Close() }()

	// Enforce TLS 1.3 handshake deadline.
	_ = conn.SetDeadline(time.Now().Add(d.handshakeTimeout))
	if tlsConn, ok := conn.(*tls.Conn); ok {
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		if tlsConn.ConnectionState().Version != tls.VersionTLS13 {
			return
		}
	}

	mux, err := protocol.NewServerSession(conn, nil)
	if err != nil {
		return
	}
	defer func() { _ = mux.Close() }()

	// Accept the initial control stream within the handshake deadline.
	ctrlStream, hdr, err := protocol.AcceptTypedStream(mux)
	if err != nil || hdr.Type != protocol.StreamControl {
		return
	}
	defer func() { _ = ctrlStream.Close() }()

	codec := protocol.NewControlCodec(ctrlStream)
	env, err := codec.ReadEnvelope()
	if err != nil {
		return
	}

	switch env.Type {
	case protocol.MsgPairRequest:
		d.handlePairRequest(conn.RemoteAddr().String(), codec, env)
		return
	case protocol.MsgAuthRequest:
		peer, ok := d.handleAuthRequest(codec, env)
		if !ok {
			return
		}
		// Clear handshake deadline and release unauthenticated slot.
		_ = conn.SetDeadline(time.Time{})
		releaseUnauth()

		pc := &peerConn{
			daemon:      d,
			rawConn:     conn,
			mux:         mux,
			codec:       codec,
			peer:        peer,
			closeCh:     make(chan struct{}),
			approvalSem: make(chan struct{}, maxConcurrentApprovals),
			sessions:    make(map[string]*chatSession),
		}
		d.registerPeerConn(peer.ID, pc)
		defer d.unregisterPeerConn(peer.ID, pc)
		defer pc.Close()

		// Accept data streams (StreamChat / StreamMCP) concurrently with the control loop.
		streamDone := make(chan struct{})
		go func() {
			defer close(streamDone)
			pc.acceptDataStreams()
		}()

		pc.controlLoop()
		_ = mux.Close()
		<-streamDone
	default:
		_ = codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
			Code:    "unauthenticated",
			Message: "first message must be pair.request or auth.request",
			RefID:   env.ID,
		})
	}
}

func (d *Daemon) handlePairRequest(remoteAddr string, codec *protocol.ControlCodec, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.PairRequest](env)
	if err != nil {
		_ = codec.WriteMessage(protocol.MsgPairResponse, env.ID, protocol.PairResponse{
			Accepted: false,
			Reason:   "invalid pair request payload",
		})
		return
	}
	if err := d.pairing.Verify(remoteAddr, req.Code); err != nil {
		_ = codec.WriteMessage(protocol.MsgPairResponse, env.ID, protocol.PairResponse{
			Accepted: false,
			Reason:   err.Error(),
		})
		return
	}

	peer, plaintext, err := d.addPairedPeer(req.PeerName, req.PeerSPKI, req.Endpoints)
	if err != nil {
		_ = codec.WriteMessage(protocol.MsgPairResponse, env.ID, protocol.PairResponse{
			Accepted: false,
			Reason:   "failed to persist paired peer",
		})
		return
	}

	defer d.peersChanged()
	reversePaired, reverseError := false, ""
	if req.Reverse != nil {
		if err := d.pairBack(*req.Reverse); err != nil {
			reverseError = err.Error()
		} else {
			reversePaired = true
		}
	}

	_ = codec.WriteMessage(protocol.MsgPairResponse, env.ID, protocol.PairResponse{
		Accepted:      true,
		PeerID:        peer.ID,
		PeerName:      d.cfg.DisplayName,
		Token:         plaintext,
		ReversePaired: reversePaired,
		ReverseError:  reverseError,
	})
}

// reversePairBudget bounds pairBack; the joiner waits a little longer.
const reversePairBudget = 15 * time.Second

// pairBack redeems a joiner's invite to its own daemon, so this machine can
// borrow from the friend that just paired with it. A nil error means this
// machine now has that friend as a working lender. The error is shown on the
// friend's machine; failing only costs the reverse direction.
func (d *Daemon) pairBack(inv protocol.ReverseInvite) error {
	pin, err := crypto.NormalizeSPKIFingerprint(inv.SPKIPin)
	if err != nil || strings.TrimSpace(inv.Code) == "" || (inv.LAN == "" && inv.Tailscale == "") {
		return errors.New("the invite back was incomplete")
	}
	ctx, cancel := context.WithTimeout(context.Background(), reversePairBudget)
	defer cancel()
	// A fresh pairing always replaces an existing record: the friend may
	// have removed this machine since, which would leave a dead token.
	ep := client.Endpoints{LAN: inv.LAN, Tailscale: inv.Tailscale, SPKIPin: pin}
	lenderPeer, err := client.Join(ctx, ep, inv.Code, d.cfg.DisplayName, inv.Name, client.DialOptions{})
	if err != nil {
		d.logf("pairing back with %q failed: %v", inv.Name, err)
		if errors.Is(err, client.ErrLenderUnreachable) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s could not connect back to this device; check that its firewall allows agent-lend", d.cfg.DisplayName)
		}
		return fmt.Errorf("%s could not pair back: %v", d.cfg.DisplayName, err)
	}
	d.peersMu.Lock()
	err = client.SaveLender(d.paths.PeersPath(), lenderPeer)
	if fresh, lerr := config.LoadPeers(d.paths.PeersPath()); lerr == nil {
		d.peers = fresh
	}
	d.peersMu.Unlock()
	if err != nil {
		d.logf("saving %q as a lender failed: %v", inv.Name, err)
		return fmt.Errorf("%s could not save this device", d.cfg.DisplayName)
	}
	d.peersChanged()
	return nil
}

func (d *Daemon) handleAuthRequest(codec *protocol.ControlCodec, env protocol.Envelope) (config.Peer, bool) {
	req, err := protocol.DecodePayload[protocol.AuthRequest](env)
	if err != nil {
		_ = codec.WriteMessage(protocol.MsgAuthResponse, env.ID, protocol.AuthResponse{
			Authenticated: false,
			Reason:        "invalid auth request payload",
		})
		return config.Peer{}, false
	}

	peer, ok := d.verifyPeerToken(req)
	if !ok {
		_ = codec.WriteMessage(protocol.MsgAuthResponse, env.ID, protocol.AuthResponse{
			Authenticated: false,
			Reason:        "invalid or revoked bearer token",
			Code:          d.authFailureCode(req.PeerID),
		})
		return config.Peer{}, false
	}

	d.touchPeerLastSeen(peer.ID)
	if err := codec.WriteMessage(protocol.MsgAuthResponse, env.ID, protocol.AuthResponse{
		Authenticated: true,
		LenderName:    d.cfg.DisplayName,
	}); err != nil {
		return config.Peer{}, false
	}
	return peer, true
}

// authFailureCode tells a rejected borrower that its pairing is over, but
// only when peers.json was read and has no active record of it.
func (d *Daemon) authFailureCode(peerID string) string {
	if peerID == "" {
		return ""
	}
	d.peersMu.RLock()
	defer d.peersMu.RUnlock()
	store, err := config.LoadPeers(d.paths.PeersPath())
	if err != nil {
		return ""
	}
	if p, ok := store.GetByID(peerID); ok && !p.Revoked {
		return ""
	}
	return protocol.AuthCodeUnpaired
}

func (pc *peerConn) controlLoop() {
	for {
		env, err := pc.codec.ReadEnvelope()
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				return
			}
			return
		}
		if env.Type != protocol.MsgHeartbeat && !pc.daemon.isPeerActive(pc.peer.ID) {
			_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
				Code:    "peer_revoked",
				Message: "peer access has been revoked",
				RefID:   env.ID,
			})
			pc.Close()
			return
		}
		switch env.Type {
		case protocol.MsgHeartbeat:
			pc.handleHeartbeat(env)
		case protocol.MsgLeaseRequest:
			select {
			case pc.approvalSem <- struct{}{}:
				pc.daemon.wg.Add(1)
				go func(e protocol.Envelope) {
					defer pc.daemon.wg.Done()
					defer func() { <-pc.approvalSem }()
					pc.handleLeaseRequest(e)
				}(env)
			default:
				req, _ := protocol.DecodePayload[protocol.LeaseRequest](env)
				_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
					RequestID: req.RequestID,
					Approved:  false,
					Reason:    "too many concurrent lease approval requests",
				})
			}
		case protocol.MsgLeaseRelease:
			pc.handleLeaseRelease(env)
		case protocol.MsgSessionOpen:
			pc.handleSessionOpen(env)
		case protocol.MsgLeaseStatus:
			pc.handleLeaseStatus(env)
		case protocol.MsgSessionClose:
			pc.handleSessionClose(env)
		case protocol.MsgPeerUnpair:
			pc.handleUnpair(env)
		case protocol.MsgPairReverse:
			// Dials the friend back; don't block heartbeats behind it.
			pc.daemon.wg.Add(1)
			go func(e protocol.Envelope) {
				defer pc.daemon.wg.Done()
				pc.handlePairReverse(e)
			}(env)
		case protocol.MsgAgentsList:
			// Detection can take seconds on the first request; don't block
			// heartbeats behind it.
			pc.daemon.wg.Add(1)
			go func(e protocol.Envelope) {
				defer pc.daemon.wg.Done()
				pc.handleAgentsList(e)
			}(env)
		default:
			_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
				Code:    "unsupported_message",
				Message: fmt.Sprintf("unsupported control message type %q", env.Type),
				RefID:   env.ID,
			})
		}
	}
}

func (pc *peerConn) handleHeartbeat(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.Heartbeat](env)
	if err != nil {
		return
	}
	_ = pc.codec.WriteMessage(protocol.MsgHeartbeatAck, env.ID, protocol.HeartbeatAck{
		Seq:        req.Seq,
		SentAt:     req.SentAt,
		ReceivedAt: time.Now().UTC(),
	})
}

func (pc *peerConn) handleLeaseRequest(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.LeaseRequest](env)
	if err != nil {
		_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
			Code:    "bad_request",
			Message: "invalid lease.request payload",
			RefID:   env.ID,
		})
		return
	}

	pc.daemon.quota.CheckTimers()
	snap := pc.daemon.quota.Snapshot()

	// Determine requested duration bounded by lender config. Clamp in float64
	// before converting to time.Duration so huge values cannot overflow int64.
	dur := pc.daemon.cfg.DefaultLeaseDuration.Duration
	maxDur := pc.daemon.cfg.MaxLeaseDuration.Duration
	if req.MaxHours > 0 && !math.IsNaN(req.MaxHours) && !math.IsInf(req.MaxHours, 0) {
		maxHours := maxDur.Hours()
		hours := req.MaxHours
		if maxHours > 0 && hours > maxHours {
			hours = maxHours
		}
		requested := time.Duration(hours * float64(time.Hour))
		if requested > 0 {
			dur = requested
		}
	}
	if maxDur > 0 && dur > maxDur {
		dur = maxDur
	}

	agent := strings.ToLower(strings.TrimSpace(req.Agent))
	if agent == "" {
		agent = "claude"
	}

	policy := pc.daemon.policyConfig()
	proxyMode := req.Mode == protocol.ModeProxy
	if proxyMode {
		if reason := proxyLeaseProblem(agent, req); reason != "" {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    reason,
			})
			return
		}
	}
	var ad adapters.Adapter
	var reading UsageReading
	var leaseModel string // agy: the model sessions run when they name none
	var goKeyFingerprint string
	if agent == openCodeGo {
		ctx, cancel := context.WithTimeout(context.Background(), agentDetectTimeout)
		err := pc.daemon.validateOpenCodeGoLease(ctx, policy, req)
		if err == nil {
			reading, goKeyFingerprint, err = pc.daemon.proxy.openCodeGoLeaseReading(ctx)
		}
		cancel()
		if err != nil {
			var reset *time.Time
			var blocked refusal
			if errors.As(err, &blocked) {
				reset = timePtr(blocked.resetsAt)
			}
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: err.Error(), ResetsAt: reset})
			return
		}
		leaseModel = strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), apiproxy.OpenCodeGoProvider+"/")
	} else if agent == "claude" {
		if req.MaxTokens > 0 {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    "claude does not support --tokens caps (use --5h, --weekly, --usd, --turns, or --hours)",
			})
			return
		}
		checkCtx, cancel := context.WithTimeout(context.Background(), proxyCredsTimeout)
		res := pc.daemon.launcher.detectClaude(checkCtx, pc.daemon.proxy.creds)
		cancel()
		if res.Binary == "" || !res.AuthOK {
			reason := reasonNotInstalled
			if res.Binary != "" {
				reason = "lender's Claude subscription login is missing or expired. Sign in on the lender and retry"
			}
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    "claude: " + reason,
			})
			return
		}
		// Refuse, without a popup, a lease that would start inside the reserve.
		if proxyMode {
			// Proxy mode runs nothing on the lender, not even a probe: the
			// first proxied response carries the windows.
			reading = pc.daemon.quota.Reading(freshReadingAge)
		} else {
			reading = pc.daemon.currentUsage(pc.closeCh)
		}
		if reason, resetsAt := pc.daemon.quota.noQuotaReason(reading); reason != "" {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    reason,
				ResetsAt:  resetsAt,
			})
			return
		}
	} else if agent == "agy" && proxyMode {
		if err := pc.daemon.geminiLease(req); err != nil {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: err.Error()})
			return
		}
		leaseModel = req.RequestedModel
	} else {
		var err error
		ad, err = validateAdapterLeaseRequest(context.Background(), pc.daemon.adapters, policy, req)
		if err != nil {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    err.Error(),
			})
			return
		}
		agent = ad.Name()
		var reason string
		var resetsAt *time.Time
		if protocol.UsesUSD(agent, req.Mode) {
			if agent == "opencode" {
				req.Provider = strings.ToLower(canonicalOpenCodeProvider(policy.AllowedOpenCodeProviders, req.Provider))
				leaseModel, reason = selectUSDModel(policy, req)
			}
		} else if lister, ok := ad.(adapters.ModelLister); ok {
			leaseModel, reason, resetsAt = chooseLeaseModel(context.Background(), pc.daemon.quota, ad, lister, pc.daemon.cfg.AllowedModels, req.RequestedModel)
		} else {
			reason, resetsAt = adapterNoQuotaReason(context.Background(), pc.daemon.quota, ad, req.RequestedModel)
		}
		if reason != "" {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Approved:  false,
				Reason:    reason,
				ResetsAt:  resetsAt,
			})
			return
		}
	}

	if agent == "codex" {
		reading = pc.daemon.quota.AgentReading(agent, freshReadingAge)
		if reason, reset := pc.daemon.quota.noQuotaReason(reading); reason != "" {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: reason, ResetsAt: reset})
			return
		}
		// Older borrowers and explicit --5h can bypass the picker. Refuse
		// rather than silently changing the requested cap. On a cold start
		// neither window is known until the first upstream response.
		if proxyMode && req.FiveHourPct > 0 && reading.FiveHour == nil && reading.SevenDay != nil {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: codexWeeklyOnlyHint})
			return
		}
	}
	// Never show Claude's account reset time on another agent's approval.
	snap.SevenDayResetsAt = time.Time{}
	if reading.SevenDay != nil {
		snap.SevenDayResetsAt = reading.SevenDay.ResetsAt
	}

	if reason := financialProblem(agent, req, policy); reason != "" {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: reason})
		return
	}
	if agent == "opencode" && protocol.UsesUSD(agent, req.Mode) {
		if minBudget, err := apiproxy.MinUSDBudget(req.Provider, leaseModel); err == nil && req.Budget < minBudget {
			_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
				RequestID: req.RequestID,
				Agent:     agent,
				Reason:    fmt.Sprintf("budget %s is below the minimum %s required for %s", req.Budget, minBudget, leaseModel),
			})
			return
		}
	}
	livePeer, peerOK := pc.daemon.lookupLivePeer(pc.peer.ID)
	if !peerOK || livePeer.Revoked {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    "peer access has been revoked",
		})
		return
	}

	manual := agent == openCodeGo || manualUSD(agent, req)
	approved := !manual && pc.daemon.cfg.AutoApproveTrusted
	autoApprovedByPolicy := false
	if !manual && !approved && livePeer.AutoApprove.Allows(agent, ad != nil && ad.Experimental(), req.AllowRollover, dur, req.FiveHourPct, req.WeeklyPct, req.MaxUSD, req.MaxTurns) {
		approved = true
		autoApprovedByPolicy = true
	}
	denyReason := ""

	if !approved {
		if (agent == "claude" || agent == "codex") && (reading.FiveHour == nil || reading.SevenDay == nil) {
			pctx, pcancel := context.WithTimeout(context.Background(), usageProbeTimeout)
			reading = pc.daemon.refreshAccountUsage(pctx, agent)
			pcancel()
		}
		popupReq := buildApprovalPopup(pc.peer.Name, agent, ad != nil && ad.Experimental(), req, snap, reading, dur, pc.daemon.cfg.ApprovalTimeout.Duration)
		maxUSD := req.MaxUSD
		if req.Budget > 0 {
			maxUSD = req.Budget.Float64()
		}
		popupReq.Details = &platform.ApprovalDetails{
			PeerID:          pc.peer.ID,
			PeerName:        pc.peer.Name,
			Agent:           agent,
			Provider:        req.Provider,
			Mode:            req.Mode,
			Model:           leaseModel,
			WeeklyPct:       req.WeeklyPct,
			FiveHourPct:     req.FiveHourPct,
			MaxUSD:          maxUSD,
			MaxTokens:       req.MaxTokens,
			DurationSeconds: int64(dur / time.Second),
		}
		ctx, cancel := context.WithTimeout(context.Background(), pc.daemon.cfg.ApprovalTimeout.Duration)
		watchDone := make(chan struct{})
		go func() {
			select {
			case <-pc.daemon.stopCh:
				cancel()
			case <-pc.closeCh:
				cancel()
			case <-watchDone:
			}
		}()
		res, err := pc.daemon.plat.RequestApproval(ctx, popupReq)
		close(watchDone)
		cancel()
		if err != nil {
			denyReason = fmt.Sprintf("approval dialog error: %v", err)
		} else if !res.Approved() {
			if res.Outcome == platform.TimedOut {
				denyReason = "approval request timed out"
			} else {
				denyReason = "denied by lender"
			}
		} else {
			approved = true
		}
	}

	if !approved {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    denyReason,
		})
		return
	}
	if agent == openCodeGo && !pc.daemon.policyConfig().OpenCodeGoEnabled {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: reasonOpenCodeGoOff})
		return
	}
	if agent == openCodeGo && pc.daemon.proxy.goBillingBlocked.Load() {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{RequestID: req.RequestID, Agent: agent, Reason: reasonOpenCodeGoBillingBlocked})
		return
	}

	// Re-check peer revocation and connection liveness after any blocking popup
	// so a concurrent RevokePeer cannot miss a newly created lease.
	if livePeer, ok := pc.daemon.lookupLivePeer(pc.peer.ID); !ok || livePeer.Revoked || pc.isClosed() {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    "peer access has been revoked",
		})
		return
	}

	leaseID, err := randomID("lease")
	if err != nil {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    "internal error generating lease id",
		})
		return
	}

	expiresAt := time.Now().UTC().Add(dur)
	params := LeaseCreateParams{
		ID:               leaseID,
		PeerID:           pc.peer.ID,
		Agent:            agent,
		Provider:         req.Provider,
		Model:            leaseModel,
		GoKeyFingerprint: goKeyFingerprint,
		WeeklyCapPct:     req.WeeklyPct,
		FiveHourCapPct:   req.FiveHourPct,
		MaxUSD:           req.MaxUSD,
		Budget:           req.Budget,
		MaxTurns:         req.MaxTurns,
		MaxTokens:        req.MaxTokens,
		AllowRollover:    req.AllowRollover,
		Private:          req.Private,
		Mode:             leaseMode(proxyMode),
		ExpiresAt:        &expiresAt,
	}
	create := pc.daemon.quota.CreateLease
	if agent == openCodeGo {
		create = pc.daemon.proxy.createOpenCodeGoLease
	}
	rec, err := create(params)
	if err != nil {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    fmt.Sprintf("create lease failed: %v", err),
		})
		return
	}

	if proxyMode {
		// No workspace: nothing of the borrower's runs here.
	} else if _, err := pc.daemon.getOrCreateLeaseWorkspace(rec); err != nil {
		_, _ = pc.daemon.quota.RevokeLease(rec.ID, "failed to prepare lease workspace")
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    fmt.Sprintf("prepare workspace failed: %v", err),
		})
		return
	}

	var resetsAt *time.Time
	if !protocol.UsesUSD(agent, req.Mode) && !snap.SevenDayResetsAt.IsZero() {
		t := snap.SevenDayResetsAt
		resetsAt = &t
	}

	allowedModels := pc.daemon.cfg.AllowedModels
	if agent == openCodeGo && leaseModel != "" {
		allowedModels = []string{leaseModel}
	}
	_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
		RequestID:              req.RequestID,
		LeaseID:                rec.ID,
		Agent:                  rec.Agent,
		Approved:               true,
		USDVersion:             req.USDVersion,
		Budget:                 req.Budget,
		GrantedDurationSeconds: int64(dur.Seconds()),
		ExpiresAt:              rec.ExpiresAt,
		ResetsAt:               resetsAt,
		AllowedModels:          allowedModels,
		Model:                  rec.Model,
		Mode:                   leaseMode(proxyMode),
	})
	if autoApprovedByPolicy && pc.daemon.plat != nil {
		peerName, leaseAgent, leaseDur := pc.peer.Name, rec.Agent, dur
		go func() {
			nctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = pc.daemon.plat.Notify(nctx, platform.Notification{
				Title: "Agent-Lend Auto-Approved",
				Body:  fmt.Sprintf("Approved %s lease for %s (%s)", leaseAgent, peerName, leaseDur.Round(time.Minute)),
			})
		}()
	}
}

func (pc *peerConn) handleLeaseRelease(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.LeaseRelease](env)
	if err != nil {
		return
	}
	rec, ok := pc.daemon.quota.GetLease(req.LeaseID)
	if !ok || rec.PeerID != pc.peer.ID {
		_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
			Code:    "not_found",
			Message: "lease not found",
			RefID:   env.ID,
		})
		return
	}
	reason := req.Reason
	if reason == "" {
		reason = "released by borrower"
	}
	pc.daemon.setReleaseSummary(req.LeaseID, req.Summary)
	_, _ = pc.daemon.quota.ReleaseLease(req.LeaseID, reason)
}

// handleLeaseStatus answers a borrower's status query for one of its leases.
func (pc *peerConn) handleLeaseStatus(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.LeaseStatus](env)
	if err != nil {
		return
	}
	pc.daemon.quota.CheckTimers()
	rec, ok := pc.daemon.quota.GetLease(req.LeaseID)
	if !ok || rec.PeerID != pc.peer.ID {
		_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
			Code:    "not_found",
			Message: "lease not found",
			RefID:   env.ID,
		})
		return
	}
	st := pc.daemon.leaseStatus(rec)
	if rec.Mode == protocol.ModeProxy {
		st = pc.daemon.proxyLeaseStatus(rec)
	}
	_ = pc.codec.WriteMessage(protocol.MsgLeaseStatus, env.ID, st)
}

func (pc *peerConn) rejectOpen(env protocol.Envelope, sessionID, reason string) {
	_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
		SessionID: sessionID,
		Accepted:  false,
		Reason:    reason,
		Chat:      true,
	})
}

// outdatedClientReason answers clients that still expect Claude's TUI.
const outdatedClientReason = "this agent-lend is too old for this lender: please update agent-lend"

func (pc *peerConn) handleSessionOpen(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.SessionOpen](env)
	if err != nil {
		pc.rejectOpen(env, "", "invalid session.open payload")
		return
	}
	if !pc.daemon.isPeerActive(pc.peer.ID) {
		pc.rejectOpen(env, req.SessionID, "peer access has been revoked")
		pc.Close()
		return
	}
	if !req.Chat {
		pc.daemon.logf("peer %s (%s): refused a session from an outdated agent-lend that expects a terminal session", pc.peer.Name, pc.peer.ID)
		pc.rejectOpen(env, req.SessionID, outdatedClientReason)
		return
	}
	if req.SessionID == "" || req.LeaseID == "" || len(req.SessionID) > 128 || strings.ContainsAny(req.SessionID, "/#") {
		pc.rejectOpen(env, req.SessionID, "a valid lease_id and session_id are required")
		return
	}

	pc.daemon.quota.CheckTimers()
	rec, ok := pc.daemon.quota.GetLease(req.LeaseID)
	if !ok || rec.PeerID != pc.peer.ID {
		pc.rejectOpen(env, req.SessionID, "lease not found")
		return
	}
	if rec.State != protocol.LeaseActive && rec.State != protocol.LeasePaused {
		pc.rejectOpen(env, req.SessionID, fmt.Sprintf("lease is %s", rec.State))
		return
	}
	if rec.Mode == protocol.ModeProxy {
		pc.rejectOpen(env, req.SessionID, "this is a proxy-mode lease; run `agent-lend use` (or request a new lease with --chat)")
		return
	}
	if req.Model != "" && !pc.daemon.launcher.isModelAllowed(req.Model) {
		pc.rejectOpen(env, req.SessionID, fmt.Sprintf("model %q is not allowed by the lender", req.Model))
		return
	}

	// Re-opening a session takes it over from a connection that is gone or
	// about to be: its running turn stops and the conversation carries on.
	if old := pc.daemon.lookupSession(req.SessionID); old != nil {
		if old.peerID != pc.peer.ID || old.leaseID != req.LeaseID {
			pc.rejectOpen(env, req.SessionID, "session_id is in use")
			return
		}
		old.closeSession("session re-opened", false, false)
	}

	releaseSlot, err := pc.daemon.launcher.AcquireSlot()
	if err != nil {
		pc.rejectOpen(env, req.SessionID, "the lender is already running its maximum number of sessions")
		return
	}
	ws, err := pc.daemon.getOrCreateLeaseWorkspace(rec)
	if err != nil {
		releaseSlot()
		pc.rejectOpen(env, req.SessionID, fmt.Sprintf("prepare workspace: %v", err))
		return
	}

	var ad adapters.Adapter
	if rec.Agent != "" && rec.Agent != "claude" {
		var err error
		ad, err = pc.daemon.adapters.Resolve(rec.Agent, pc.daemon.policyConfig().AllowExperimentalAgents)
		if err != nil {
			releaseSlot()
			pc.rejectOpen(env, req.SessionID, err.Error())
			return
		}
		// A session that names another model than the lease's must still
		// draw on a group with room.
		if lister, ok := ad.(adapters.ModelLister); ok && req.Model != "" && !strings.EqualFold(strings.TrimSpace(req.Model), rec.Model) {
			if _, reason, _ := chooseLeaseModel(context.Background(), pc.daemon.quota, ad, lister, pc.daemon.cfg.AllowedModels, req.Model); reason != "" {
				releaseSlot()
				pc.rejectOpen(env, req.SessionID, reason)
				return
			}
		}
	}

	s := newChatSession(pc.daemon, pc, req, rec, ws, releaseSlot)
	s.adapter = ad
	resumed, lost := s.restoreConversation()
	if err := pc.registerSession(s); err != nil {
		releaseSlot()
		pc.rejectOpen(env, req.SessionID, err.Error())
		return
	}

	ack := protocol.SessionOpenAck{
		SessionID:        req.SessionID,
		Agent:            rec.Agent,
		Accepted:         true,
		Chat:             true,
		Resumed:          resumed,
		ConversationLost: lost,
		ExpiresAt:        rec.ExpiresAt,
		AllowedModels:    pc.daemon.cfg.AllowedModels,
	}
	if rec.State == protocol.LeasePaused {
		ack.Paused = &protocol.LeasePause{
			LeaseID:  rec.ID,
			Paused:   true,
			ResetsAt: timeOrNil(rec.FiveHourResetsAt),
			Reason:   pauseText(rec.PauseCause),
		}
	}
	_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, ack)

	pc.daemon.wg.Add(1)
	go func() {
		defer pc.daemon.wg.Done()
		s.awaitAttach()
	}()
}

// registerSession records s with the daemon and this connection.
func (pc *peerConn) registerSession(s *chatSession) error {
	d := pc.daemon
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return errors.New("lender daemon is shutting down")
	}
	if _, dup := d.sessions[s.id]; dup {
		d.mu.Unlock()
		return errors.New("session_id is in use")
	}
	pc.mu.Lock()
	if pc.closed {
		pc.mu.Unlock()
		d.mu.Unlock()
		return errors.New("connection closed")
	}
	d.sessions[s.id] = s
	pc.sessions[s.id] = s
	pc.mu.Unlock()
	d.mu.Unlock()
	return nil
}

// acceptDataStreams routes the chat stream of each session and the MCP
// stream of each turn ("<session>/<turn>"). A bad stream is dropped; only a
// closed connection ends the loop.
func (pc *peerConn) acceptDataStreams() {
	for {
		stream, hdr, err := protocol.AcceptTypedStream(pc.mux)
		if err != nil {
			if pc.mux.IsClosed() || errors.Is(err, yamux.ErrSessionShutdown) {
				return
			}
			if errors.Is(err, protocol.ErrUnknownStreamType) {
				pc.daemon.logf("peer %s (%s): dropped a stream of an unknown type; the borrower's agent-lend is probably outdated", pc.peer.Name, pc.peer.ID)
			}
			continue
		}
		switch hdr.Type {
		case protocol.StreamChat:
			s := pc.session(hdr.SessionID)
			if s == nil || !s.attach(stream) {
				_ = stream.Close()
			}
		case protocol.StreamAPI:
			if pc.daemon.proxy == nil {
				_ = stream.Close()
				continue
			}
			pc.daemon.wg.Add(1)
			go func(st net.Conn, leaseID string) {
				defer pc.daemon.wg.Done()
				pc.daemon.proxy.handleStream(pc, st, leaseID)
			}(stream, hdr.SessionID)
		case protocol.StreamMCP:
			sid, turnID, ok := strings.Cut(hdr.SessionID, "/")
			s := pc.session(sid)
			if !ok || turnID == "" || s == nil || !s.deliverMCP(turnID, stream) {
				_ = stream.Close()
			}
		default:
			_ = stream.Close()
		}
	}
}

func (pc *peerConn) session(id string) *chatSession {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.sessions[id]
}

func (pc *peerConn) handleSessionClose(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.SessionClose](env)
	if err != nil {
		return
	}
	if s := pc.session(req.SessionID); s != nil {
		go s.closeSession("closed by borrower", false, false)
	}
}

func buildApprovalPopup(peerName, agent string, experimental bool, req protocol.LeaseRequest, snap QuotaSnapshot, reading UsageReading, dur, timeout time.Duration) platform.ApprovalRequest {
	if protocol.UsesUSD(agent, req.Mode) {
		return financialPopup(peerName, agent, req, dur, timeout)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Borrower: %s\n", peerName)
	if agent == "" {
		agent = "claude"
	}
	if req.Provider != "" {
		fmt.Fprintf(&b, "Agent: %s (provider: %s)\n", agent, req.Provider)
	} else {
		fmt.Fprintf(&b, "Agent: %s\n", agent)
	}
	if req.Mode == protocol.ModeProxy {
		b.WriteString("Mode: proxy (the borrower runs the agent on their machine; only API calls use your login)\n")
	}
	approveLabel := "Approve Lease"
	if agent == openCodeGo {
		if m := strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), apiproxy.OpenCodeGoProvider+"/"); m != "" {
			fmt.Fprintf(&b, "OpenCode Go subscription model: %s\n", m)
		} else {
			b.WriteString("OpenCode Go subscription (all Go models)\n")
		}
		b.WriteString("Paid fallback risk: OpenCode can charge your Console balance when Use balance is on. Agent-lend cannot verify that setting. Approve only after confirming Use balance is OFF and your paid budget is zero.\n")
		approveLabel = "Confirm and approve Go"
	}
	if experimental {
		b.WriteString("WARNING: EXPERIMENTAL agent — tool lockdown is hook-enforced, not flag-verified.\n")
	}
	if req.WeeklyPct > 0 {
		fmt.Fprintf(&b, "Requested Weekly Cap: %.1f%%\n", req.WeeklyPct)
	}
	if req.FiveHourPct > 0 {
		fmt.Fprintf(&b, "Requested 5h Burst Cap: %.1f%%\n", req.FiveHourPct)
	}
	if req.MaxUSD > 0 {
		fmt.Fprintf(&b, "Requested USD Cap: $%.2f\n", req.MaxUSD)
	}
	if req.MaxTurns > 0 {
		fmt.Fprintf(&b, "Requested Turn Cap: %d\n", req.MaxTurns)
	}
	if req.MaxTokens > 0 {
		fmt.Fprintf(&b, "Requested Token Cap: %d\n", req.MaxTokens)
		if req.Mode == protocol.ModeProxy {
			b.WriteString("Requires output limit support. Input is estimated, so provider overhead can push usage over the cap.\n")
		} else {
			b.WriteString("Checked after each response. The last response may exceed the limit.\n")
		}
	}
	fmt.Fprintf(&b, "Duration: %s\n", dur.Round(time.Minute))
	if reading.FiveHour != nil {
		fmt.Fprintf(&b, "Current 5h Usage: %.1f%% (Lender Reserve: %d%%)\n", reading.FiveHour.UsedPct, snap.ReservePct)
	} else {
		fmt.Fprintf(&b, "Current 5h Usage: unknown (Lender Reserve: %d%%)\n", snap.ReservePct)
	}
	if reading.SevenDay != nil {
		fmt.Fprintf(&b, "Current Weekly Usage: %.1f%%\n", reading.SevenDay.UsedPct)
	} else {
		b.WriteString("Current Weekly Usage: unknown\n")
	}
	if req.AllowRollover {
		b.WriteString("Rollover: ALLOWED across weekly reset\n")
	}
	if req.Private {
		b.WriteString("Privacy Mode: ON (conversation kept only in the lease workspace)\n")
	}
	return platform.ApprovalRequest{
		Title:        fmt.Sprintf("agent-lend: Lease request from %s", peerName),
		Body:         strings.TrimSpace(b.String()),
		ApproveLabel: approveLabel,
		DenyLabel:    "Deny",
		Timeout:      timeout,
	}
}

func leaseMode(proxy bool) string {
	if proxy {
		return protocol.ModeProxy
	}
	return ""
}

// proxyLeaseProblem refuses proxy-mode requests the proxy can't honour.
func proxyLeaseProblem(agent string, req protocol.LeaseRequest) string {
	switch agent {
	case "claude", "codex", "opencode", "agy", openCodeGo:
	default:
		return agent + " can't be lent in proxy mode; use `agent-lend use " + agent + " --chat`"
	}
	if protocol.UsesUSD(agent, protocol.ModeProxy) || agent == openCodeGo {
		// OpenCode Go validates its own zero-paid-budget and percentage caps.
		return ""
	}
	if req.MaxUSD > 0 {
		return "--usd caps aren't supported in proxy mode (use --5h, --weekly or --tokens)"
	}
	if req.MaxTurns > 0 {
		return "--turns caps aren't supported in proxy mode: a turn is many API requests (use --5h, --weekly or --tokens)"
	}
	return ""
}
