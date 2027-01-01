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

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/trust"
	"github.com/hashicorp/yamux"
)

type peerConn struct {
	daemon        *Server
	rawConn       net.Conn
	mux           *yamux.Session
	codec         *protocol.ControlCodec
	peer          config.Peer
	closeCh       chan struct{}
	ctx           context.Context // ends with the connection
	leaseRequests chan struct{}
	tasks         chan struct{} // agents.list and pair.reverse

	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once
}

func (pc *peerConn) isClosed() bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.closed
}

// Close drops the connection. Its leases carry on, so the borrower can
// reconnect to them.
func (pc *peerConn) Close() {
	pc.closeOnce.Do(func() {
		close(pc.closeCh)
		pc.mu.Lock()
		pc.closed = true
		pc.mu.Unlock()

		if pc.mux != nil {
			_ = pc.mux.Close()
		}
		if pc.rawConn != nil {
			_ = pc.rawConn.Close()
		}
	})
}

func (d *Server) acceptLoop() {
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

		lc := newLoginConn(conn)
		if dropped := d.logins.add(lc); dropped != nil {
			_ = dropped.Close()
		}

		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.handleConn(lc)
		}()
	}
}

func (d *Server) handleConn(login *loginConn) {
	defer d.logins.remove(login)
	conn := tls.Server(login, d.tlsConfig)
	defer func() { _ = conn.Close() }()

	start := time.Now()
	_ = conn.SetDeadline(start.Add(d.handshakeTimeout / 2))
	if err := conn.Handshake(); err != nil {
		return
	}
	if conn.ConnectionState().Version != tls.VersionTLS13 {
		return
	}
	login.stage.Store(loginEncrypted)
	_ = conn.SetDeadline(start.Add(d.handshakeTimeout))

	clientSPKI := trust.ClientSPKI(conn.ConnectionState())

	cfg := protocol.DefaultYamuxConfig()
	// Yamux's timer for half-closed streams keeps their unread data for 30s, even
	// after the connection is gone. maxPeerOpenStreams covers streams that a
	// friend never closes.
	cfg.StreamCloseTimeout = 0
	mux, err := protocol.NewServerSession(conn, cfg)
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
		d.handlePairRequest(conn.RemoteAddr().String(), clientSPKI, codec, env, func() {
			// The code was right. Pairing back takes longer than a login may.
			d.logins.remove(login)
			_ = conn.SetDeadline(time.Now().Add(reversePairBudget + d.handshakeTimeout))
		})
		return
	case protocol.MsgAuthRequest:
		peer, ok := d.handleAuthRequest(clientSPKI, codec, env)
		if !ok {
			return
		}
		defer d.peerConns.release(peer.ID)
		// From here on the limits per friend apply instead.
		_ = conn.SetDeadline(time.Time{})
		d.logins.remove(login)
		login.done.Store(true)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pc := &peerConn{
			ctx:           ctx,
			daemon:        d,
			rawConn:       conn,
			mux:           mux,
			codec:         codec,
			peer:          peer,
			closeCh:       make(chan struct{}),
			leaseRequests: make(chan struct{}, maxConnLeaseRequests),
			tasks:         make(chan struct{}, maxConnTasks),
		}
		codec.LimitWrites(d.replyTimeout, pc.Close)
		d.registerPeerConn(peer.ID, pc)
		defer d.unregisterPeerConn(peer.ID, pc)
		defer pc.Close()

		// Accept data streams concurrently with the control loop.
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

func (d *Server) handlePairRequest(remoteAddr, clientSPKI string, codec *protocol.ControlCodec, env protocol.Envelope, codeAccepted func()) {
	req, err := protocol.DecodePayload[protocol.PairRequest](env)
	if err != nil {
		_ = codec.WriteMessage(protocol.MsgPairResponse, env.ID, protocol.PairResponse{
			Accepted: false,
			Reason:   "invalid pair request payload",
		})
		return
	}
	invitedSPKI, err := d.pairing.VerifyPeer(remoteAddr, req.Code)
	if err != nil {
		_ = codec.WriteMessage(protocol.MsgPairResponse, env.ID, protocol.PairResponse{
			Accepted: false,
			Reason:   err.Error(),
		})
		return
	}

	codeAccepted()

	// req.PeerSPKI is only a claim, so it is not used.
	if clientSPKI == "" {
		clientSPKI = invitedSPKI
	}
	peer, plaintext, err := d.addPairedPeer(req.PeerName, clientSPKI, req.Endpoints)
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
		if err := d.pairBack(*req.Reverse, peer.ID); err != nil {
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
// friend's machine; failing only costs the reverse direction. friendID is the
// friend's borrower record.
func (d *Server) pairBack(inv protocol.ReverseInvite, friendID string) error {
	pin, err := trust.NormalizeSPKIFingerprint(inv.SPKIPin)
	if err != nil || strings.TrimSpace(inv.Code) == "" || (inv.LAN == "" && inv.Tailscale == "") {
		return errors.New("the invite back was incomplete")
	}
	ctx, cancel := context.WithTimeout(context.Background(), reversePairBudget)
	defer cancel()
	// A fresh pairing always replaces that machine's record: the friend may
	// have removed this machine since, which would leave a dead token.
	ep := borrower.Endpoints{LAN: inv.LAN, Tailscale: inv.Tailscale, SPKIPin: pin}
	opts := borrower.DialOptions{Identity: d.identity()}
	borrower.ShowKey(ctx, d.paths.PeersPath(), ep, opts)
	lenderPeer, err := borrower.Join(ctx, ep, inv.Code, d.cfg.DisplayName, inv.Name, opts)
	if err != nil {
		d.logf("pairing back with %q failed: %v", inv.Name, err)
		if errors.Is(err, borrower.ErrLenderUnreachable) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s could not connect back to this device; check that its firewall allows agent-lend", d.cfg.DisplayName)
		}
		return fmt.Errorf("%s could not pair back: %v", d.cfg.DisplayName, err)
	}
	d.peersMu.Lock()
	err = borrower.AddLenderFromFriend(d.paths.PeersPath(), lenderPeer, friendID)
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

// handleAuthRequest logs a friend in. On success the caller holds one of the
// friend's peerConns.
func (d *Server) handleAuthRequest(clientSPKI string, codec *protocol.ControlCodec, env protocol.Envelope) (config.Peer, bool) {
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

	if !d.peerConns.take(peer.ID) {
		_ = codec.WriteMessage(protocol.MsgAuthResponse, env.ID, protocol.AuthResponse{
			Reason: fmt.Sprintf("too many connections from this device (at most %d); close some agents and try again", maxPeerConns),
		})
		return config.Peer{}, false
	}
	d.touchPeerLastSeen(peer, clientSPKI)
	if err := codec.WriteMessage(protocol.MsgAuthResponse, env.ID, protocol.AuthResponse{
		Authenticated: true,
		LenderName:    d.cfg.DisplayName,
	}); err != nil {
		d.peerConns.release(peer.ID)
		return config.Peer{}, false
	}
	return peer, true
}

// authFailureCode tells a rejected borrower that its pairing is over, but
// only when peers.json was read and has no active record of it.
func (d *Server) authFailureCode(peerID string) string {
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
		if len(env.ID) > maxControlID {
			pc.Close()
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
		if len(env.Payload) > maxControlPayload && !isChatMessage(env.Type) {
			_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
				Code: "bad_request", Message: "message too large", RefID: env.ID,
			})
			continue
		}
		switch env.Type {
		case protocol.MsgHeartbeat:
			pc.handleHeartbeat(env)
		case protocol.MsgLeaseRequest:
			if !pc.startLeaseRequest(env) {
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
		case protocol.MsgSessionClose, protocol.MsgTurnRequest, protocol.MsgTurnInterrupt:
			_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, chatRemovedError(env.ID))
		case protocol.MsgPeerUnpair:
			pc.handleUnpair(env)
		case protocol.MsgPairReverse:
			// Dials the friend back; don't block heartbeats behind it.
			pc.startTask(env, pc.handlePairReverse)
		case protocol.MsgAgentsList:
			// Detection can take seconds on the first request; don't block
			// heartbeats behind it.
			env.Payload = nil
			pc.startTask(env, pc.handleAgentsList)
		default:
			_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
				Code:    "unsupported_message",
				Message: fmt.Sprintf("unsupported control message type %q", env.Type),
				RefID:   env.ID,
			})
		}
	}
}

// startLeaseRequest handles a lease request in the background, unless too many
// are already being checked or waiting for the lender.
func (pc *peerConn) startLeaseRequest(env protocol.Envelope) bool {
	d := pc.daemon
	select {
	case pc.leaseRequests <- struct{}{}:
	default:
		return false
	}
	if !d.leaseRequests.take(pc.peer.ID) {
		<-pc.leaseRequests
		return false
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() {
			d.leaseRequests.release(pc.peer.ID)
			<-pc.leaseRequests
		}()
		pc.handleLeaseRequest(env)
	}()
	return true
}

// startTask runs handle in the background, or refuses env while too many run.
func (pc *peerConn) startTask(env protocol.Envelope, handle func(protocol.Envelope)) {
	select {
	case pc.tasks <- struct{}{}:
	default:
		_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
			Code: "busy", Message: "too many requests at once; try again in a moment", RefID: env.ID,
		})
		return
	}
	pc.daemon.wg.Add(1)
	go func() {
		defer pc.daemon.wg.Done()
		defer func() { <-pc.tasks }()
		handle(env)
	}()
}

func isChatMessage(t protocol.MessageType) bool {
	switch t {
	case protocol.MsgSessionOpen, protocol.MsgSessionClose, protocol.MsgTurnRequest, protocol.MsgTurnInterrupt:
		return true
	}
	return false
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

// handleSessionOpen refuses the chat sessions of older borrowers. Nothing in
// the request is used: the lender never runs an agent for someone else.
func (pc *peerConn) handleSessionOpen(env protocol.Envelope) {
	req, _ := protocol.DecodePayload[protocol.SessionOpen](env)
	pc.daemon.logf("peer %s (%s): refused a chat session; the borrower's agent-lend is outdated", pc.peer.Name, pc.peer.ID)
	_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
		SessionID: req.SessionID,
		Reason:    protocol.ChatRemovedReason,
		Chat:      true,
	})
}

func chatRemovedError(refID string) protocol.ErrorMessage {
	return protocol.ErrorMessage{Code: "chat_removed", Message: protocol.ChatRemovedReason, RefID: refID}
}

// acceptDataStreams serves the API request streams. A bad stream is dropped;
// only a closed connection ends the loop. It never waits for the friend: streams
// that are not accepted keep their buffers.
func (pc *peerConn) acceptDataStreams() {
	defer pc.Close()
	unidentified := make(chan struct{}, maxUnidentifiedStreams)
	for {
		stream, err := pc.mux.AcceptStream()
		if err != nil {
			return
		}
		if pc.daemon.openStreams(pc.peer.ID) > maxPeerOpenStreams {
			pc.daemon.logf("peer %s (%s): closed a connection that had too many streams open", pc.peer.Name, pc.peer.ID)
			return
		}
		select {
		case unidentified <- struct{}{}:
		default:
			_ = stream.Close()
			continue
		}
		pc.daemon.wg.Add(1)
		go func() {
			defer pc.daemon.wg.Done()
			defer func() { <-unidentified }()
			pc.serveDataStream(stream)
		}()
	}
}

func (pc *peerConn) serveDataStream(stream *yamux.Stream) {
	hdr, err := protocol.ReadTypedStream(stream)
	if err != nil {
		if errors.Is(err, protocol.ErrUnknownStreamType) {
			pc.daemon.logf("peer %s (%s): dropped a stream of an unknown type; the borrower's agent-lend is probably outdated", pc.peer.Name, pc.peer.ID)
		}
		return
	}
	switch hdr.Type {
	case protocol.StreamAPI:
		if pc.daemon.proxy == nil {
			_ = stream.Close()
			return
		}
		pc.daemon.proxy.startStream(pc, stream, hdr.SessionID)
	case protocol.StreamChat:
		_ = stream.SetWriteDeadline(time.Now().Add(time.Second))
		_ = protocol.NewControlCodec(stream).WriteMessage(protocol.MsgError, "", chatRemovedError(""))
		_ = stream.Close()
	default:
		_ = stream.Close()
	}
}
