package lender

import (
	"context"
	"crypto/tls"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/crypto"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/hashicorp/yamux"
)

func dialTestClient(t *testing.T, addr, spkiPin string) (*yamux.Session, *protocol.ControlCodec) {
	t.Helper()
	tlsCfg, err := crypto.NewClientTLSConfig(spkiPin)
	if err != nil {
		t.Fatalf("NewClientTLSConfig: %v", err)
	}
	conn, err := tls.Dial("tcp", addr, tlsCfg)
	if err != nil {
		t.Fatalf("tls.Dial: %v", err)
	}
	mux, err := protocol.NewClientSession(conn, nil)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("NewClientSession: %v", err)
	}
	ctrl, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamControl})
	if err != nil {
		_ = mux.Close()
		t.Fatalf("OpenTypedStream control: %v", err)
	}
	t.Cleanup(func() {
		_ = ctrl.Close()
		_ = mux.Close()
	})
	return mux, protocol.NewControlCodec(ctrl)
}

func TestDaemon_PairAuthLeaseOpenAndRevoke(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(tmp, "cfg"),
		DataDir:   filepath.Join(tmp, "data"),
	}
	plat := &fakePlatform{baseDir: filepath.Join(tmp, "eph"), outcome: platform.ApprovedOnce}
	runner := &mockPTYRunner{
		onNew: func(_ ProcessSpec, p *mockPTYProcess) {
			go func() {
				_, _ = io.WriteString(p.outWriter, "claude-ready\n")
			}()
		},
	}

	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-box"

	d, err := NewDaemon(DaemonOptions{
		Config:        cfg,
		Paths:         paths,
		Platform:      plat,
		LauncherOpts:  []LauncherOption{WithPTYRunner(runner), WithLaunchStagger(0)},
		TimerInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Stop() }()

	// 1. Pair using single-use code.
	code, _, err := d.GeneratePairingCode()
	if err != nil {
		t.Fatalf("GeneratePairingCode: %v", err)
	}
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	if err := pairCodec.WriteMessage(protocol.MsgPairRequest, "1", protocol.PairRequest{
		Code:     code,
		PeerName: "borrower-laptop",
	}); err != nil {
		t.Fatalf("write pair.request: %v", err)
	}
	pairEnv, err := pairCodec.ReadEnvelope()
	if err != nil {
		t.Fatalf("read pair.response: %v", err)
	}
	pairResp, err := protocol.DecodePayload[protocol.PairResponse](pairEnv)
	if err != nil || !pairResp.Accepted || pairResp.Token == "" || pairResp.PeerID == "" {
		t.Fatalf("unexpected pair.response: %+v (err=%v)", pairResp, err)
	}

	// 2. Verify mismatched PeerID is rejected even with valid token (identity derived strictly from token).
	_, badAuthCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = badAuthCodec.WriteMessage(protocol.MsgAuthRequest, "2", protocol.AuthRequest{
		PeerID: "spoofed-peer-id",
		Token:  pairResp.Token,
	})
	badEnv, err := badAuthCodec.ReadEnvelope()
	if err != nil {
		t.Fatalf("read bad auth.response: %v", err)
	}
	badResp, _ := protocol.DecodePayload[protocol.AuthResponse](badEnv)
	if badResp.Authenticated {
		t.Fatalf("expected spoofed PeerID to be rejected")
	}

	// 3. Authenticate legitimately.
	mux, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	if err := ctrl.WriteMessage(protocol.MsgAuthRequest, "3", protocol.AuthRequest{
		PeerID: pairResp.PeerID,
		Token:  pairResp.Token,
	}); err != nil {
		t.Fatalf("write auth.request: %v", err)
	}
	authEnv, err := ctrl.ReadEnvelope()
	if err != nil {
		t.Fatalf("read auth.response: %v", err)
	}
	authResp, _ := protocol.DecodePayload[protocol.AuthResponse](authEnv)
	if !authResp.Authenticated || authResp.LenderName != "lender-box" {
		t.Fatalf("unexpected auth.response: %+v", authResp)
	}

	// 4. Request lease -> triggers approval popup with verified peer name, caps, and reserve.
	if err := ctrl.WriteMessage(protocol.MsgLeaseRequest, "4", protocol.LeaseRequest{
		RequestID:   "req-1",
		WeeklyPct:   15,
		FiveHourPct: 10,
		MaxHours:    2,
	}); err != nil {
		t.Fatalf("write lease.request: %v", err)
	}
	leaseEnv, err := ctrl.ReadEnvelope()
	if err != nil {
		t.Fatalf("read lease.approval: %v", err)
	}
	leaseResp, err := protocol.DecodePayload[protocol.LeaseApproval](leaseEnv)
	if err != nil || !leaseResp.Approved || leaseResp.LeaseID == "" {
		t.Fatalf("unexpected lease.approval: %+v (err=%v)", leaseResp, err)
	}
	plat.mu.Lock()
	popupBody := plat.lastReq.Body
	plat.mu.Unlock()
	for _, want := range []string{"borrower-laptop", "15.0%", "10.0%", "Lender Reserve: 25%"} {
		if !strings.Contains(popupBody, want) {
			t.Errorf("approval popup body missing %q:\n%s", want, popupBody)
		}
	}

	// Record ephemeral dir path to assert complete wipe on revoke.
	d.mu.Lock()
	wsPath := d.workspaces[leaseResp.LeaseID].Dir.Path
	d.mu.Unlock()

	// 5. Open a terminal session on the active lease (control + StreamPTY + StreamMCP).
	if err := ctrl.WriteMessage(protocol.MsgSessionOpen, "5", protocol.SessionOpen{
		LeaseID:   leaseResp.LeaseID,
		SessionID: "term-1",
		Workdir:   "/home/borrower/proj",
		Cols:      100,
		Rows:      30,
	}); err != nil {
		t.Fatalf("write session.open: %v", err)
	}
	ackEnv, err := ctrl.ReadEnvelope()
	if err != nil {
		t.Fatalf("read session.open.ack: %v", err)
	}
	ack, _ := protocol.DecodePayload[protocol.SessionOpenAck](ackEnv)
	if !ack.Accepted {
		t.Fatalf("session.open rejected: %+v", ack)
	}

	ptyStream, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamPTY, SessionID: "term-1"})
	if err != nil {
		t.Fatalf("OpenTypedStream PTY: %v", err)
	}
	defer func() { _ = ptyStream.Close() }()
	mcpStream, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamMCP, SessionID: "term-1"})
	if err != nil {
		t.Fatalf("OpenTypedStream MCP: %v", err)
	}
	defer func() { _ = mcpStream.Close() }()

	// Read mock Claude PTY banner.
	buf := make([]byte, 64)
	_ = ptyStream.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := ptyStream.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "claude-ready") {
		t.Fatalf("PTY read = (%q, %v), want claude-ready", string(buf[:n]), err)
	}

	// 6. Revoke lease -> terminates session, notifies borrower, and wipes ephemeral dir.
	if _, err := d.RevokeLease(leaseResp.LeaseID, "done sharing"); err != nil {
		t.Fatalf("RevokeLease: %v", err)
	}

	// Wait for MsgLeaseRevoke on control stream (may also see MsgSessionClose first).
	gotRevoke := false
	for range 3 {
		env, err := ctrl.ReadEnvelope()
		if err != nil {
			t.Fatalf("read post-revoke envelope: %v", err)
		}
		if env.Type == protocol.MsgLeaseRevoke {
			gotRevoke = true
			break
		}
	}
	if !gotRevoke {
		t.Fatalf("did not receive MsgLeaseRevoke after RevokeLease")
	}

	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Fatalf("ephemeral lease directory %q was not wiped on revoke (err=%v)", wsPath, err)
	}
}

func TestDaemon_MultiTerminalClosePreservesSiblingMCPAndDisconnectCleansUp(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(tmp, "cfg"),
		DataDir:   filepath.Join(tmp, "data"),
	}
	plat := &fakePlatform{baseDir: filepath.Join(tmp, "eph"), outcome: platform.ApprovedOnce}

	type launchedInfo struct {
		spec ProcessSpec
		proc *mockPTYProcess
	}
	launched := make(chan launchedInfo, 4)
	runner := &mockPTYRunner{
		onNew: func(spec ProcessSpec, p *mockPTYProcess) {
			launched <- launchedInfo{spec: spec, proc: p}
		},
	}

	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-multi"
	cfg.MaxConcurrentSessions = 2

	d, err := NewDaemon(DaemonOptions{
		Config:        cfg,
		Paths:         paths,
		Platform:      plat,
		LauncherOpts:  []LauncherOption{WithPTYRunner(runner), WithLaunchStagger(0)},
		TimerInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Stop() }()

	// Pair + Auth + Lease.
	code, _, _ := d.GeneratePairingCode()
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "1", protocol.PairRequest{Code: code, PeerName: "multi-peer"})
	pairEnv, _ := pairCodec.ReadEnvelope()
	pairResp, _ := protocol.DecodePayload[protocol.PairResponse](pairEnv)

	mux, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "2", protocol.AuthRequest{PeerID: pairResp.PeerID, Token: pairResp.Token})
	_, _ = ctrl.ReadEnvelope()

	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "3", protocol.LeaseRequest{RequestID: "r1", WeeklyPct: 20})
	leaseEnv, _ := ctrl.ReadEnvelope()
	leaseResp, _ := protocol.DecodePayload[protocol.LeaseApproval](leaseEnv)
	if !leaseResp.Approved {
		t.Fatalf("lease not approved: %+v", leaseResp)
	}

	openTerm := func(sid string) (*yamux.Stream, *yamux.Stream, launchedInfo) {
		t.Helper()
		_ = ctrl.WriteMessage(protocol.MsgSessionOpen, sid, protocol.SessionOpen{
			LeaseID:   leaseResp.LeaseID,
			SessionID: sid,
			Cols:      80,
			Rows:      24,
		})
		ackEnv, err := ctrl.ReadEnvelope()
		if err != nil {
			t.Fatalf("read ack %s: %v", sid, err)
		}
		ack, _ := protocol.DecodePayload[protocol.SessionOpenAck](ackEnv)
		if !ack.Accepted {
			t.Fatalf("session %s rejected: %+v", sid, ack)
		}
		ptyS, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamPTY, SessionID: sid})
		if err != nil {
			t.Fatalf("open pty %s: %v", sid, err)
		}
		mcpS, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamMCP, SessionID: sid})
		if err != nil {
			t.Fatalf("open mcp %s: %v", sid, err)
		}
		select {
		case info := <-launched:
			return ptyS, mcpS, info
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s launch", sid)
			return nil, nil, launchedInfo{}
		}
	}

	pty1, mcp1, info1 := openTerm("term-1")
	defer func() { _ = pty1.Close(); _ = mcp1.Close() }()
	pty2, mcp2, info2 := openTerm("term-2")
	defer func() { _ = pty2.Close(); _ = mcp2.Close() }()

	// Duplicate active SessionID must be rejected.
	_ = ctrl.WriteMessage(protocol.MsgSessionOpen, "dup", protocol.SessionOpen{
		LeaseID:   leaseResp.LeaseID,
		SessionID: "term-1",
	})
	dupEnv, _ := ctrl.ReadEnvelope()
	dupAck, _ := protocol.DecodePayload[protocol.SessionOpenAck](dupEnv)
	if dupAck.Accepted {
		t.Fatalf("expected duplicate active session_id to be rejected")
	}

	// Close Terminal 1 via MsgSessionClose.
	_ = ctrl.WriteMessage(protocol.MsgSessionClose, "close-1", protocol.SessionClose{SessionID: "term-1", Reason: "user closed"})
	select {
	case <-info1.proc.waitCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("term-1 process did not terminate on SessionClose")
	}

	// Verify Terminal 2's MCP bridge is STILL OPEN and forwards tools/call to mcp2!
	env2 := envSliceToMap(info2.spec.Env)
	ipcConn, err := dialLocalIPC(context.Background(), env2[EnvMCPBridgeAddr])
	if err != nil {
		t.Fatalf("dial term-2 MCP bridge: %v", err)
	}
	defer func() { _ = ipcConn.Close() }()
	if err := writeIPCAuth(ipcConn, env2[EnvIPCSecret]); err != nil {
		t.Fatalf("auth term-2 MCP bridge: %v", err)
	}
	reqLine := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"read_file"}}` + "\n"
	if _, err := io.WriteString(ipcConn, reqLine); err != nil {
		t.Fatalf("write tools/call to term-2 MCP bridge: %v", err)
	}

	_ = mcp2.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 256)
	n, err := mcp2.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), `"id":7`) {
		t.Fatalf("term-2 borrower MCP stream did not receive forwarded tools/call after term-1 closed: got (%q, %v)", string(buf[:n]), err)
	}

	// Abruptly disconnect borrower -> term-2 process MUST be terminated (no orphan!).
	_ = mux.Close()
	select {
	case <-info2.proc.waitCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("term-2 process remained orphaned after borrower disconnect")
	}
}

type blockingApproverPlatform struct {
	*fakePlatform
	started chan struct{}
}

func (b *blockingApproverPlatform) RequestApproval(ctx context.Context, _ platform.ApprovalRequest) (platform.ApprovalResult, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return platform.ApprovalResult{Outcome: platform.TimedOut, Backend: "blocking"}, ctx.Err()
}

func TestDaemon_AsyncApprovalDoesNotBlockHeartbeatAndCancelsOnStop(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(tmp, "cfg"),
		DataDir:   filepath.Join(tmp, "data"),
	}
	plat := &blockingApproverPlatform{
		fakePlatform: &fakePlatform{baseDir: filepath.Join(tmp, "eph")},
		started:      make(chan struct{}, 1),
	}

	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.ApprovalTimeout = config.DurationOf(30 * time.Second)

	d, err := NewDaemon(DaemonOptions{
		Config:   cfg,
		Paths:    paths,
		Platform: plat,
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	code, _, _ := d.GeneratePairingCode()
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "1", protocol.PairRequest{Code: code, PeerName: "hb-peer"})
	pairEnv, _ := pairCodec.ReadEnvelope()
	pairResp, _ := protocol.DecodePayload[protocol.PairResponse](pairEnv)

	_, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "2", protocol.AuthRequest{PeerID: pairResp.PeerID, Token: pairResp.Token})
	_, _ = ctrl.ReadEnvelope()

	// Send lease request that blocks in RequestApproval.
	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "3", protocol.LeaseRequest{RequestID: "slow-req", WeeklyPct: 10})
	select {
	case <-plat.started:
	case <-time.After(3 * time.Second):
		t.Fatalf("approval dialog was not invoked")
	}

	// Heartbeat MUST still be answered immediately while approval dialog is open.
	_ = ctrl.WriteMessage(protocol.MsgHeartbeat, "hb-1", protocol.Heartbeat{Seq: 1, SentAt: time.Now().UTC()})
	hbEnv, err := ctrl.ReadEnvelope()
	if err != nil || hbEnv.Type != protocol.MsgHeartbeatAck {
		t.Fatalf("expected immediate heartbeat.ack while approval pending, got (%+v, %v)", hbEnv, err)
	}

	// Daemon.Stop() MUST cancel the pending approval dialog and return promptly (not wait 30s).
	stopDone := make(chan error, 1)
	go func() { stopDone <- d.Stop() }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Daemon.Stop() hung waiting for approval dialog")
	}
}
