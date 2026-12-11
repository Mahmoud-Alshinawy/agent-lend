//go:build windows

package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"

	"github.com/Microsoft/go-winio"

	"github.com/agent-lend/agent-lend/internal/config"
)

// ownerOnlySDDL grants access to the pipe's owner and nobody else.
const ownerOnlySDDL = "D:P(A;;GA;;;OW)"

func listenControl(paths config.Paths) (net.Listener, string, func(), error) {
	if err := paths.EnsureDirs(); err != nil {
		return nil, "", nil, err
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, "", nil, err
	}
	pipe := `\\.\pipe\agent-lend-control-` + hex.EncodeToString(rnd[:])
	ln, err := winio.ListenPipe(pipe, &winio.PipeConfig{SecurityDescriptor: ownerOnlySDDL})
	if err != nil {
		return nil, "", nil, fmt.Errorf("listen %s: %w", pipe, err)
	}
	return ln, pipe, func() {}, nil
}

func dialControl(ctx context.Context, addr string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, addr)
}
