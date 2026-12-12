//go:build windows

package lender

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"

	"github.com/Microsoft/go-winio"
)

// ownerOnlyPipeSDDL grants Generic All exclusively to the Owner (OW).
const ownerOnlyPipeSDDL = "D:P(A;;GA;;;OW)"

// listenLocalIPC creates an owner-only Windows named pipe using go-winio.
func listenLocalIPC(_, name string) (*ipcListener, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("generate pipe suffix: %w", err)
	}
	safeName := sanitizeFilename(name)
	if safeName == "" {
		safeName = "ipc"
	}
	pipePath := fmt.Sprintf(`\\.\pipe\agent-lend-%s-%s`, safeName, hex.EncodeToString(rnd[:]))
	cfg := &winio.PipeConfig{
		SecurityDescriptor: ownerOnlyPipeSDDL,
		InputBufferSize:    64 * 1024,
		OutputBufferSize:   64 * 1024,
	}
	ln, err := winio.ListenPipe(pipePath, cfg)
	if err != nil {
		return nil, fmt.Errorf("listen named pipe %q: %w", pipePath, err)
	}
	return &ipcListener{
		Listener: ln,
		addr:     pipePath,
	}, nil
}

func dialPlatformIPC(ctx context.Context, addr string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, addr)
}
