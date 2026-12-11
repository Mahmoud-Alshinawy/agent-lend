package lender

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"
)

func TestMCPBridgeServer_RelayAndCutoffProtocol(t *testing.T) {
	// Uses t.Setenv for RunMCPBridge, so do not call t.Parallel().
	dir := t.TempDir()
	secret, err := generateIPCSecret()
	if err != nil {
		t.Fatalf("generateIPCSecret: %v", err)
	}

	// Pipe simulating the borrower's Yamux StreamMCP.
	daemonRemote, borrowerRemote := net.Pipe()
	defer func() { _ = borrowerRemote.Close() }()

	gate := NewCutoffGate()
	srv, err := StartMCPBridgeServer(dir, "sess-1", secret, daemonRemote, gate)
	if err != nil {
		t.Fatalf("StartMCPBridgeServer: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// 1. Verify wrong secret is rejected immediately.
	badConn, err := dialLocalIPC(context.Background(), srv.Addr())
	if err != nil {
		t.Fatalf("dialLocalIPC: %v", err)
	}
	_ = writeIPCAuth(badConn, "wrong-secret")
	_ = badConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 16)
	if _, err := badConn.Read(buf); err == nil {
		t.Fatalf("expected unauthenticated IPC connection to be closed")
	}
	_ = badConn.Close()

	// 2. Run authenticated RunMCPBridge in background wired to stdin/stdout pipes.
	t.Setenv(EnvMCPBridgeAddr, srv.Addr())
	t.Setenv(EnvIPCSecret, secret)

	claudeInR, claudeInW := io.Pipe()
	claudeOutR, claudeOutW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- RunMCPBridge(ctx, claudeInR, claudeOutW)
	}()

	borrowerScan := bufio.NewScanner(borrowerRemote)
	claudeScan := bufio.NewScanner(claudeOutR)

	// 3. Send an in-flight tools/call (id=42) -> arrives at borrower.
	_, _ = io.WriteString(claudeInW, `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"read_file"}}`+"\n")
	if !borrowerScan.Scan() {
		t.Fatalf("borrower did not receive tools/call: %v", borrowerScan.Err())
	}

	// 4. Trip CutoffGate while id=42 is in flight -> borrower MUST receive notifications/cancelled for id=42!
	gate.Trip("lender reserve reached")
	if !borrowerScan.Scan() {
		t.Fatalf("borrower did not receive notifications/cancelled: %v", borrowerScan.Err())
	}
	var cancelNotif struct {
		Method string `json:"method"`
		Params struct {
			RequestID int    `json:"requestId"`
			Reason    string `json:"reason"`
		} `json:"params"`
	}
	if err := json.Unmarshal(borrowerScan.Bytes(), &cancelNotif); err != nil {
		t.Fatalf("unmarshal cancel notif: %v", err)
	}
	if cancelNotif.Method != "notifications/cancelled" || cancelNotif.Params.RequestID != 42 {
		t.Fatalf("unexpected cancel notification: %+v", cancelNotif)
	}

	// 5. After cutoff: tools/call WITHOUT id (notification) must NOT get a reply.
	_, _ = io.WriteString(claudeInW, `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"run_command"}}`+"\n")

	// 6. After cutoff: tools/call WITH id=99 MUST immediately receive JSON-RPC error response.
	_, _ = io.WriteString(claudeInW, `{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"run_command"}}`+"\n")
	if !claudeScan.Scan() {
		t.Fatalf("claude did not receive cutoff error response: %v", claudeScan.Err())
	}
	var errResp struct {
		ID    int `json:"id"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(claudeScan.Bytes(), &errResp); err != nil {
		t.Fatalf("unmarshal cutoff error: %v", err)
	}
	if errResp.ID != 99 || errResp.Error == nil || errResp.Error.Code != -32000 {
		t.Fatalf("unexpected cutoff error response: %+v", errResp)
	}

	_ = claudeInW.Close()
	cancel()
	select {
	case <-bridgeDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("RunMCPBridge did not exit after cancel")
	}
}
