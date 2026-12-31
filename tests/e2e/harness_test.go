// Package e2e drives a real lender daemon and borrower client over loopback
// TLS 1.3 + Yamux. The provider APIs and every approval dialog are fakes, so no
// test spends quota or shows a window.
package e2e

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// fakePlatform approves (or denies) lease requests without a dialog.
type fakePlatform struct {
	approve bool

	mu       sync.Mutex
	requests []platform.ApprovalRequest
}

func (p *fakePlatform) RequestApproval(_ context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.approve {
		return platform.ApprovalResult{Outcome: platform.ApprovedOnce, Backend: "fake"}, nil
	}
	return platform.ApprovalResult{Outcome: platform.Denied, Backend: "fake"}, nil
}

func (p *fakePlatform) Notify(context.Context, platform.Notification) error { return nil }

func (p *fakePlatform) EphemeralDirs() []string { return nil }

func (p *fakePlatform) lastRequest() platform.ApprovalRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		return platform.ApprovalRequest{}
	}
	return p.requests[len(p.requests)-1]
}

// checkNoGoroutineLeak waits for the goroutine count to fall back to base.
func checkNoGoroutineLeak(tb testing.TB, base int) {
	tb.Helper()
	if runtime.GOOS == "windows" {
		base++ // go-winio keeps one goroutine for pipes until the process exits.
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= base {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			buf = buf[:runtime.Stack(buf, true)]
			tb.Fatalf("goroutines: %d now, %d at start\n%s", n, base, buf)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// shortTempDir keeps Unix socket paths under the sun_path limit.
func shortTempDir(tb testing.TB) string {
	tb.Helper()
	dir, err := os.MkdirTemp("", "al-e2e-")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// sidePaths lays out paths the way XDG resolution would for root.
func sidePaths(root string) config.Paths {
	return config.Paths{
		ConfigDir: filepath.Join(root, "config", config.AppName),
		DataDir:   filepath.Join(root, "data", config.AppName),
	}
}
