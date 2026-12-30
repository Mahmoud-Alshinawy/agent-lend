//go:build !windows

package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/agent-lend/agent-lend/internal/config"
)

// maxSocketPath stays below the macOS sun_path limit of 104 bytes.
const maxSocketPath = 100

func listenControl(paths config.Paths) (net.Listener, string, func(), error) {
	if err := paths.EnsureDirs(); err != nil {
		return nil, "", nil, err
	}
	dir := paths.DataDir
	cleanupDir := ""
	sock := filepath.Join(dir, "control.sock")
	if len(sock) > maxSocketPath {
		tmp, err := os.MkdirTemp("", "agent-lend-")
		if err != nil {
			return nil, "", nil, err
		}
		cleanupDir = tmp
		sock = filepath.Join(tmp, "control.sock")
	}

	_ = os.Remove(sock) // left by a daemon that stopped or crashed

	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, "", nil, fmt.Errorf("listen %s: %w", sock, err)
	}
	// By default Close deletes the path, which may be a newer daemon's socket.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		return nil, "", nil, err
	}
	// Only the temporary folder is this daemon's alone.
	cleanup := func() {
		if cleanupDir != "" {
			_ = os.RemoveAll(cleanupDir)
		}
	}
	return ln, sock, cleanup, nil
}

func dialControl(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}
