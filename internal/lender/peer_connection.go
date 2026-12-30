package lender

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/crypto"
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
	ep := borrower.Endpoints{LAN: inv.LAN, Tailscale: inv.Tailscale, SPKIPin: pin}
	lenderPeer, err := borrower.Join(ctx, ep, inv.Code, d.cfg.DisplayName, inv.Name, borrower.DialOptions{})
	if err != nil {
		d.logf("pairing back with %q failed: %v", inv.Name, err)
		if errors.Is(err, borrower.ErrLenderUnreachable) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s could not connect back to this device; check that its firewall allows agent-lend", d.cfg.DisplayName)
		}
		return fmt.Errorf("%s could not pair back: %v", d.cfg.DisplayName, err)
	}
	d.peersMu.Lock()
	err = borrower.SaveLender(d.paths.PeersPath(), lenderPeer)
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
