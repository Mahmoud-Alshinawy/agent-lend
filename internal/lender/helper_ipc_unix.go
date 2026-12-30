//go:build !windows

package lender

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// maxUnixSocketPathLen stays safely below macOS (104B) and Linux (108B) sun_path limits.
const maxUnixSocketPathLen = 96

// listenLocalIPC creates a Unix domain socket inside a 0700 directory with 0600 socket permissions.
func listenLocalIPC(dir, name string) (*ipcListener, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create IPC dir %q: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod IPC dir %q: %w", dir, err)
	}

	safeName := sanitizeFilename(name)
	sockPath := filepath.Join(dir, safeName+".sock")
	var cleanupDir string
	if len(sockPath) > maxUnixSocketPathLen {
		shortDir, err := os.MkdirTemp("", "al-*")
		if err != nil {
			return nil, fmt.Errorf("create short IPC dir: %w", err)
		}
		if err := os.Chmod(shortDir, 0o700); err != nil {
			_ = os.RemoveAll(shortDir)
			return nil, fmt.Errorf("chmod short IPC dir %q: %w", shortDir, err)
		}
		cleanupDir = shortDir
		sockPath = filepath.Join(shortDir, safeName+".sock")
	}
	_ = os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		if cleanupDir != "" {
			_ = os.RemoveAll(cleanupDir)
		}
		return nil, fmt.Errorf("listen unix socket %q: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		if cleanupDir != "" {
			_ = os.RemoveAll(cleanupDir)
		}
		return nil, fmt.Errorf("chmod unix socket %q: %w", sockPath, err)
	}
	return &ipcListener{
		Listener: ln,
		addr:     sockPath,
		cleanup: func() {
			_ = os.Remove(sockPath)
			if cleanupDir != "" {
				_ = os.RemoveAll(cleanupDir)
			}
		},
	}, nil
}

func dialPlatformIPC(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}
