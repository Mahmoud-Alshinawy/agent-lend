//go:build windows

package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"time"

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
	return pipeListener{ln}, pipe, func() {}, nil
}

// pipeListener works around a hang in go-winio 0.6.2: when Close interrupts a
// pending connect that fails with an unexpected error, the listener misses that
// it was closed, and Close waits forever. Closing again wakes it.
type pipeListener struct{ net.Listener }

func (l pipeListener) Close() error {
	done := make(chan error, 1)
	for {
		go func() {
			select {
			case done <- l.Listener.Close():
			default:
			}
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func dialControl(ctx context.Context, addr string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, addr)
}
