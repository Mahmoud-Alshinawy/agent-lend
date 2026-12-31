package lender

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
)

// Releases with chat mode ran agents on this machine, in a private directory
// per lease that held a link to the lender's credentials, and noted each
// conversation in conversationsFile. An upgraded lender cleans up both.
const (
	conversationsFile = "conversations.json"
	// leaseWorkspacePrefix starts every lease workspace name: "agent-lend-" plus
	// a lease ID ("lease-<hex>") plus the random suffix MkdirTemp adds.
	leaseWorkspacePrefix = "agent-lend-lease-"
	// workspaceOwnerFile holds the PID of the daemon that created a workspace,
	// so a starting daemon never wipes one that a live older daemon still uses.
	workspaceOwnerFile = ".agent-lend-owner"
	// unmarkedWorkspaceGrace protects a workspace created moments ago whose
	// owner file is not written yet. Workspaces from builds before owner files
	// existed are older than this and get swept.
	unmarkedWorkspaceGrace = time.Minute
)

func removeConversations(paths config.Paths) error {
	err := os.Remove(filepath.Join(paths.DataDir, conversationsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// sweepStaleWorkspaces removes lease workspaces left by a daemon that died or
// stopped without cleaning up. Each still holds a .credentials.json link.
func sweepStaleWorkspaces(bases []string, now time.Time) {
	for _, base := range bases {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), leaseWorkspacePrefix) {
				continue
			}
			path := filepath.Join(base, e.Name())
			if isStaleWorkspace(path, now) {
				_ = os.RemoveAll(path)
			}
		}
	}
}

// isStaleWorkspace refuses anything that is not a plain directory private to
// the current user, and anything whose owning daemon is still running.
func isStaleWorkspace(path string, now time.Time) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsDir() || !ownedPrivateDir(path, info) {
		return false
	}
	pid, ok := readWorkspaceOwner(path)
	if !ok {
		return now.Sub(info.ModTime()) >= unmarkedWorkspaceGrace
	}
	// Our own PID counts as alive: several daemons can share one process (tests do).
	return pid != os.Getpid() && !processAlive(pid)
}

func readWorkspaceOwner(dir string) (int, bool) {
	path := filepath.Join(dir, workspaceOwnerFile)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, 32))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(string(bytes.TrimSpace(raw)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}
