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
