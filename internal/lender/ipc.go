package lender

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

const (
	EnvIPCSecret      = "AGENT_LEND_IPC_SECRET"
	EnvStatusLineAddr = "AGENT_LEND_STATUSLINE_ADDR"
	EnvMCPBridgeAddr  = "AGENT_LEND_MCP_ADDR"

	ipcSecretBytes = 32
	ipcAuthTimeout = 5 * time.Second
	ipcAuthPrefix  = "AUTH "
	maxIPCAuthLine = 256
)

var (
	ErrIPCAuthFailed = errors.New("local IPC authentication failed")
)

// generateIPCSecret returns a 256-bit cryptographically random hex string.
func generateIPCSecret() (string, error) {
	buf := make([]byte, ipcSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate IPC secret: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// writeIPCAuth writes the authentication handshake line to conn.
func writeIPCAuth(conn net.Conn, secret string) error {
	if secret == "" {
		return ErrIPCAuthFailed
	}
	_ = conn.SetWriteDeadline(time.Now().Add(ipcAuthTimeout))
	_, err := io.WriteString(conn, ipcAuthPrefix+secret+"\n")
	_ = conn.SetWriteDeadline(time.Time{})
	return err
}

// verifyIPCAuth reads the authentication line from conn and verifies it in constant time.
// Returns a buffered reader wrapping conn so any bytes read ahead after the auth line are preserved.
func verifyIPCAuth(conn net.Conn, expectedSecret string) (*bufio.Reader, error) {
	if expectedSecret == "" {
		return nil, ErrIPCAuthFailed
	}
	_ = conn.SetReadDeadline(time.Now().Add(ipcAuthTimeout))
	br := bufio.NewReader(conn)
	line, err := readBoundedLine(br, maxIPCAuthLine)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrIPCAuthFailed, err)
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, ipcAuthPrefix) {
		return nil, ErrIPCAuthFailed
	}
	got := strings.TrimPrefix(line, ipcAuthPrefix)
	if len(got) != len(expectedSecret) || subtle.ConstantTimeCompare([]byte(got), []byte(expectedSecret)) != 1 {
		return nil, ErrIPCAuthFailed
	}
	return br, nil
}

func readBoundedLine(r *bufio.Reader, maxBytes int) (string, error) {
	var buf []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			return "", err
		}
		if len(buf)+len(frag) > maxBytes {
			return "", errors.New("line exceeds maximum length")
		}
		buf = append(buf, frag...)
		if !isPrefix {
			return string(buf), nil
		}
	}
}

// ipcListener wraps a platform-specific local IPC net.Listener and its cleanup hook.
type ipcListener struct {
	net.Listener
	addr    string
	cleanup func()
}

func (l *ipcListener) AddrString() string {
	return l.addr
}

func (l *ipcListener) Close() error {
	err := l.Listener.Close()
	if l.cleanup != nil {
		l.cleanup()
	}
	return err
}

// dialLocalIPC connects to a local IPC address created by listenLocalIPC.
func dialLocalIPC(ctx context.Context, addr string) (net.Conn, error) {
	return dialPlatformIPC(ctx, addr)
}
