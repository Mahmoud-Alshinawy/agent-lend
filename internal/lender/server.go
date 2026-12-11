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

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/hashicorp/yamux"
)

const (
	maxPendingSessions     = 16
	maxConcurrentApprovals = 4
)

type pendingSession struct {
	openReq   protocol.SessionOpen
	lease     LeaseRecord
	ptyStream *yamux.Stream
	mcpStream *yamux.Stream
	createdAt time.Time
}

type peerConn struct {
	daemon      *Daemon
	rawConn     net.Conn
	mux         *yamux.Session
	codec       *protocol.ControlCodec
	peer        config.Peer
	closeCh     chan struct{}
	approvalSem chan struct{}

	mu        sync.Mutex
	pending   map[string]*pendingSession
	sessions  map[string]*activeSession
	closed    bool
	closeOnce sync.Once
}

func (pc *peerConn) isClosed() bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.closed
}

func (pc *peerConn) Close() {
	pc.closeOnce.Do(func() {
		close(pc.closeCh)
		pc.mu.Lock()
		pc.closed = true
		for id, ps := range pc.pending {
			if ps.ptyStream != nil {
				_ = ps.ptyStream.Close()
			}
			if ps.mcpStream != nil {
				_ = ps.mcpStream.Close()
			}
			delete(pc.pending, id)
		}
		active := make([]*activeSession, 0, len(pc.sessions))
		for _, s := range pc.sessions {
			active = append(active, s)
		}
		pc.mu.Unlock()

		for _, s := range active {
			s.Stop("borrower disconnected")
		}
		if pc.mux != nil {
			_ = pc.mux.Close()
		}
		if pc.rawConn != nil {
			_ = pc.rawConn.Close()
		}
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
			pending:     make(map[string]*pendingSession),
			sessions:    make(map[string]*activeSession),
		}
		d.registerPeerConn(peer.ID, pc)
		defer d.unregisterPeerConn(peer.ID, pc)
		defer pc.Close()

		// Accept data streams (StreamPTY / StreamMCP) concurrently with the control loop.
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

	_ = codec.WriteMessage(protocol.MsgPairResponse, env.ID, protocol.PairResponse{
		Accepted: true,
		PeerID:   peer.ID,
		PeerName: d.cfg.DisplayName,
		Token:    plaintext,
	})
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

func (pc *peerConn) controlLoop() {
	for {
		env, err := pc.codec.ReadEnvelope()
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				return
			}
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
		case protocol.MsgSessionResize:
			pc.handleSessionResize(env)
		case protocol.MsgSessionClose:
			pc.handleSessionClose(env)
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

	// Determine requested duration bounded by lender config.
	dur := pc.daemon.cfg.DefaultLeaseDuration.Duration
	if req.MaxHours > 0 {
		requested := time.Duration(req.MaxHours * float64(time.Hour))
		if requested < dur || dur == 0 {
			dur = requested
		} else if requested <= pc.daemon.cfg.MaxLeaseDuration.Duration {
			dur = requested
		} else {
			dur = pc.daemon.cfg.MaxLeaseDuration.Duration
		}
	}
	if dur > pc.daemon.cfg.MaxLeaseDuration.Duration {
		dur = pc.daemon.cfg.MaxLeaseDuration.Duration
	}

	approved := pc.daemon.cfg.AutoApproveTrusted
	denyReason := ""

	if !approved {
		popupReq := buildApprovalPopup(pc.peer.Name, req, snap, dur, pc.daemon.cfg.ApprovalTimeout.Duration)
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
	rec, err := pc.daemon.quota.CreateLease(LeaseCreateParams{
		ID:             leaseID,
		PeerID:         pc.peer.ID,
		WeeklyCapPct:   req.WeeklyPct,
		FiveHourCapPct: req.FiveHourPct,
		MaxUSD:         req.MaxUSD,
		AllowRollover:  req.AllowRollover,
		Private:        req.Private,
		ExpiresAt:      &expiresAt,
	})
	if err != nil {
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    fmt.Sprintf("create lease failed: %v", err),
		})
		return
	}

	if _, err := pc.daemon.getOrCreateLeaseWorkspace(rec); err != nil {
		_, _ = pc.daemon.quota.RevokeLease(rec.ID, "failed to prepare lease workspace")
		_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
			RequestID: req.RequestID,
			Approved:  false,
			Reason:    fmt.Sprintf("prepare workspace failed: %v", err),
		})
		return
	}

	var resetsAt *time.Time
	if !snap.SevenDayResetsAt.IsZero() {
		t := snap.SevenDayResetsAt
		resetsAt = &t
	}

	_ = pc.codec.WriteMessage(protocol.MsgLeaseApproval, env.ID, protocol.LeaseApproval{
		RequestID:              req.RequestID,
		LeaseID:                rec.ID,
		Approved:               true,
		GrantedDurationSeconds: int64(dur.Seconds()),
		ExpiresAt:              rec.ExpiresAt,
		ResetsAt:               resetsAt,
		AllowedModels:          pc.daemon.cfg.AllowedModels,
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

func (pc *peerConn) handleSessionOpen(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.SessionOpen](env)
	if err != nil {
		_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
			Accepted: false,
			Reason:   "invalid session.open payload",
		})
		return
	}
	if req.SessionID == "" || req.LeaseID == "" {
		_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
			SessionID: req.SessionID,
			Accepted:  false,
			Reason:    "lease_id and session_id are required",
		})
		return
	}

	pc.daemon.quota.CheckTimers()
	rec, ok := pc.daemon.quota.GetLease(req.LeaseID)
	if !ok || rec.PeerID != pc.peer.ID {
		_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
			SessionID: req.SessionID,
			Accepted:  false,
			Reason:    "lease not found",
		})
		return
	}
	if rec.State != protocol.LeaseActive {
		_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
			SessionID: req.SessionID,
			Accepted:  false,
			Reason:    fmt.Sprintf("lease is %s", rec.State),
		})
		return
	}

	pc.daemon.mu.Lock()
	_, alreadyActive := pc.daemon.sessions[req.SessionID]
	pc.daemon.mu.Unlock()
	if alreadyActive {
		_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
			SessionID: req.SessionID,
			Accepted:  false,
			Reason:    "session_id already active",
		})
		return
	}

	pc.mu.Lock()
	if pc.closed {
		pc.mu.Unlock()
		return
	}
	ps, exists := pc.pending[req.SessionID]
	if exists && ps.openReq.SessionID != "" {
		pc.mu.Unlock()
		_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
			SessionID: req.SessionID,
			Accepted:  false,
			Reason:    "session_id already pending",
		})
		return
	}
	if !exists {
		if len(pc.pending) >= maxPendingSessions {
			pc.mu.Unlock()
			_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
				SessionID: req.SessionID,
				Accepted:  false,
				Reason:    "too many pending sessions",
			})
			return
		}
		ps = &pendingSession{createdAt: time.Now()}
		pc.pending[req.SessionID] = ps
	}
	ps.openReq = req
	ps.lease = rec
	ready := ps.ptyStream != nil && ps.mcpStream != nil
	if ready {
		delete(pc.pending, req.SessionID)
	}
	pc.mu.Unlock()

	_ = pc.codec.WriteMessage(protocol.MsgSessionOpenAck, env.ID, protocol.SessionOpenAck{
		SessionID: req.SessionID,
		Accepted:  true,
	})

	if ready {
		pc.startLaunch(ps)
	}
}

func (pc *peerConn) acceptDataStreams() {
	for {
		stream, hdr, err := protocol.AcceptTypedStream(pc.mux)
		if err != nil {
			return
		}
		if hdr.SessionID == "" || (hdr.Type != protocol.StreamPTY && hdr.Type != protocol.StreamMCP) {
			_ = stream.Close()
			continue
		}

		pc.daemon.mu.Lock()
		_, alreadyActive := pc.daemon.sessions[hdr.SessionID]
		pc.daemon.mu.Unlock()
		if alreadyActive {
			_ = stream.Close()
			continue
		}

		pc.mu.Lock()
		if pc.closed {
			pc.mu.Unlock()
			_ = stream.Close()
			return
		}
		ps, exists := pc.pending[hdr.SessionID]
		if !exists {
			if len(pc.pending) >= maxPendingSessions {
				pc.mu.Unlock()
				_ = stream.Close()
				continue
			}
			ps = &pendingSession{createdAt: time.Now()}
			pc.pending[hdr.SessionID] = ps
		}
		switch hdr.Type {
		case protocol.StreamPTY:
			if ps.ptyStream != nil {
				_ = ps.ptyStream.Close()
			}
			ps.ptyStream = stream
		case protocol.StreamMCP:
			if ps.mcpStream != nil {
				_ = ps.mcpStream.Close()
			}
			ps.mcpStream = stream
		}
		ready := ps.openReq.SessionID != "" && ps.ptyStream != nil && ps.mcpStream != nil
		if ready {
			delete(pc.pending, hdr.SessionID)
		}
		pc.mu.Unlock()

		if ready {
			pc.startLaunch(ps)
		}
	}
}

func (pc *peerConn) startLaunch(ps *pendingSession) {
	pc.daemon.wg.Add(1)
	go func() {
		defer pc.daemon.wg.Done()
		pc.launchPendingSession(ps)
	}()
}

func (pc *peerConn) launchPendingSession(ps *pendingSession) {
	fail := func(reason string) {
		_ = ps.ptyStream.Close()
		_ = ps.mcpStream.Close()
		_ = pc.codec.WriteMessage(protocol.MsgSessionClose, "", protocol.SessionClose{
			SessionID: ps.openReq.SessionID,
			ExitCode:  -1,
			Reason:    reason,
		})
	}

	if pc.daemon.isStopped() || pc.isClosed() {
		fail("daemon or connection closed")
		return
	}
	rec, ok := pc.daemon.quota.GetLease(ps.lease.ID)
	if !ok || rec.State != protocol.LeaseActive {
		fail("lease is no longer active")
		return
	}

	ws, err := pc.daemon.getOrCreateLeaseWorkspace(rec)
	if err != nil {
		fail(fmt.Sprintf("prepare workspace: %v", err))
		return
	}

	secret, err := generateIPCSecret()
	if err != nil {
		fail(fmt.Sprintf("generate IPC secret: %v", err))
		return
	}

	leaseGate := pc.daemon.getOrCreateLeaseGate(rec.ID)
	sessionGate := NewCutoffGate()
	slSrv, err := StartStatusLineServer(ws.Dir.Path, rec.ID, ps.openReq.SessionID, secret, pc.daemon.quota)
	if err != nil {
		fail(fmt.Sprintf("start statusline IPC: %v", err))
		return
	}
	mcpSrv, err := StartMCPBridgeServer(ws.Dir.Path, ps.openReq.SessionID, secret, ps.mcpStream, leaseGate, sessionGate)
	if err != nil {
		_ = slSrv.Close()
		fail(fmt.Sprintf("start MCP bridge IPC: %v", err))
		return
	}

	proc, releaseSlot, err := pc.daemon.launcher.StartSession(context.Background(), LaunchRequest{
		Workspace:           ws,
		SessionID:           ps.openReq.SessionID,
		Workdir:             ps.openReq.Workdir,
		Term:                ps.openReq.Term,
		ColorTerm:           ps.openReq.ColorTerm,
		Cols:                ps.openReq.Cols,
		Rows:                ps.openReq.Rows,
		SystemPromptContext: ps.openReq.SystemPromptContext,
		ExecPrompt:          ps.openReq.ExecPrompt,
		Model:               ps.openReq.Model,
		MCPBridgeAddr:       mcpSrv.Addr(),
		StatusLineAddr:      slSrv.Addr(),
		IPCSecret:           secret,
	})
	if err != nil {
		_ = mcpSrv.Close()
		_ = slSrv.Close()
		fail(err.Error())
		return
	}

	sess := &activeSession{
		id:          ps.openReq.SessionID,
		leaseID:     rec.ID,
		peerID:      pc.peer.ID,
		sessionGate: sessionGate,
		proc:        proc,
		ptyStream:   ps.ptyStream,
		mcpBridge:   mcpSrv,
		statusLine:  slSrv,
		control:     pc.codec,
		releaseSlot: releaseSlot,
		exec:        ps.openReq.ExecPrompt != "",
		telemetry: func(p StatusLinePayload) {
			_, _ = pc.daemon.quota.IngestStatusLine(rec.ID, ps.openReq.SessionID, p)
		},
		doneCh: make(chan struct{}),
		onExit: func(sid string) {
			pc.daemon.mu.Lock()
			delete(pc.daemon.sessions, sid)
			pc.daemon.mu.Unlock()
			pc.mu.Lock()
			delete(pc.sessions, sid)
			pc.mu.Unlock()
		},
	}

	// Re-check daemon/connection/lease state right before registering to close Stop() races.
	abortSession := func(reason string) {
		sessionGate.Trip(reason)
		_ = proc.Kill()
		_, _ = proc.Wait()
		_ = proc.Close()
		_ = mcpSrv.Close()
		_ = slSrv.Close()
		releaseSlot()
		fail(reason)
	}

	curRec, curOK := pc.daemon.quota.GetLease(rec.ID)
	if !curOK || curRec.State != protocol.LeaseActive {
		abortSession("lease is no longer active")
		return
	}

	pc.daemon.mu.Lock()
	if pc.daemon.stopped {
		pc.daemon.mu.Unlock()
		abortSession("lender daemon shutting down")
		return
	}
	if _, dup := pc.daemon.sessions[sess.id]; dup {
		pc.daemon.mu.Unlock()
		abortSession("session_id already active")
		return
	}
	pc.daemon.sessions[sess.id] = sess
	pc.daemon.mu.Unlock()

	pc.mu.Lock()
	if pc.closed {
		pc.mu.Unlock()
		pc.daemon.mu.Lock()
		delete(pc.daemon.sessions, sess.id)
		pc.daemon.mu.Unlock()
		abortSession("borrower disconnected")
		return
	}
	pc.sessions[sess.id] = sess
	pc.mu.Unlock()

	sess.start()
}

func (pc *peerConn) handleSessionResize(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.SessionResize](env)
	if err != nil {
		return
	}
	pc.daemon.mu.Lock()
	sess := pc.daemon.sessions[req.SessionID]
	pc.daemon.mu.Unlock()
	if sess != nil && sess.peerID == pc.peer.ID {
		_ = sess.Resize(req.Cols, req.Rows)
	}
}

func (pc *peerConn) handleSessionClose(env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.SessionClose](env)
	if err != nil {
		return
	}
	pc.daemon.mu.Lock()
	sess := pc.daemon.sessions[req.SessionID]
	pc.daemon.mu.Unlock()
	if sess != nil && sess.peerID == pc.peer.ID {
		go sess.Stop(req.Reason)
	}
}

func buildApprovalPopup(peerName string, req protocol.LeaseRequest, snap QuotaSnapshot, dur, timeout time.Duration) platform.ApprovalRequest {
	var b strings.Builder
	fmt.Fprintf(&b, "Borrower: %s\n", peerName)
	if req.WeeklyPct > 0 {
		fmt.Fprintf(&b, "Requested Weekly Cap: %.1f%%\n", req.WeeklyPct)
	}
	if req.FiveHourPct > 0 {
		fmt.Fprintf(&b, "Requested 5h Burst Cap: %.1f%%\n", req.FiveHourPct)
	}
	if req.MaxUSD > 0 {
		fmt.Fprintf(&b, "Requested USD Cap: $%.2f\n", req.MaxUSD)
	}
	fmt.Fprintf(&b, "Duration: %s\n", dur.Round(time.Minute))
	fmt.Fprintf(&b, "Current 5h Usage: %.1f%% (Lender Reserve: %d%%)\n", snap.FiveHourUtilization, snap.ReservePct)
	if !snap.SevenDayResetsAt.IsZero() {
		fmt.Fprintf(&b, "Weekly Reset In: %s\n", formatCountdown(time.Until(snap.SevenDayResetsAt)))
	} else {
		b.WriteString("Weekly Reset In: unknown\n")
	}
	if req.AllowRollover {
		b.WriteString("Rollover: ALLOWED across weekly reset\n")
	} else {
		b.WriteString("Rollover: stops at weekly reset\n")
	}
	if req.Private {
		b.WriteString("Privacy Mode: ON (prompt history skipped)\n")
	}
	return platform.ApprovalRequest{
		Title:        fmt.Sprintf("agent-lend: Lease request from %s", peerName),
		Body:         strings.TrimSpace(b.String()),
		ApproveLabel: "Approve Lease",
		DenyLabel:    "Deny",
		Timeout:      timeout,
	}
}
