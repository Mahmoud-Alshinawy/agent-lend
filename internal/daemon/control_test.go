package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
)

func testPaths(t *testing.T) config.Paths {
	t.Helper()
	// Keep socket paths short: t.TempDir can exceed the sun_path limit.
	dir, err := os.MkdirTemp("", "al-ctl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return config.Paths{ConfigDir: filepath.Join(dir, "c"), DataDir: filepath.Join(dir, "d")}
}

func TestControl_RoundTrip(t *testing.T) {
	t.Parallel()
	paths := testPaths(t)
	srv, err := startControlServer(paths, func(_ context.Context, req ControlRequest) ControlResponse {
		if req.Op != OpRevoke {
			return ControlResponse{Error: "unexpected op"}
		}
		return ControlResponse{Lease: &LeaseSummary{ID: req.LeaseID, State: "revoked"}}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	info, err := os.Stat(controlInfoPath(paths))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 {
		t.Errorf("control.json mode = %v, want 0600", perm)
	}

	resp, err := Call(context.Background(), paths, ControlRequest{Op: OpRevoke, LeaseID: "lease-1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Lease == nil || resp.Lease.ID != "lease-1" {
		t.Errorf("resp = %+v", resp)
	}
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpStatus}); err == nil || err.Error() != "unexpected op" {
		t.Errorf("handler error not surfaced: %v", err)
	}
}

func TestControl_RejectsWrongSecret(t *testing.T) {
	t.Parallel()
	paths := testPaths(t)
	called := false
	srv, err := startControlServer(paths, func(context.Context, ControlRequest) ControlResponse {
		called = true
		return ControlResponse{}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	var info controlInfo
	if err := config.ReadJSON(controlInfoPath(paths), &info); err != nil {
		t.Fatal(err)
	}
	info.Secret = "00" + info.Secret[2:]
	data, _ := json.Marshal(info)
	if err := config.WriteSecretFileAtomic(controlInfoPath(paths), data); err != nil {
		t.Fatal(err)
	}
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpStatus}); err == nil || err.Error() != "unauthorized" {
		t.Fatalf("Call with wrong secret = %v", err)
	}
	if called {
		t.Error("handler ran for an unauthenticated request")
	}
}

func TestControl_NotRunning(t *testing.T) {
	t.Parallel()
	paths := testPaths(t)
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpStatus}); !errors.Is(err, ErrDaemonNotRunning) {
		t.Fatalf("Call without daemon = %v", err)
	}
	// A stale control.json from a crashed daemon is also "not running".
	srv, err := startControlServer(paths, func(context.Context, ControlRequest) ControlResponse { return ControlResponse{} })
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(controlInfoPath(paths))
	_ = srv.Close()
	if err := config.WriteSecretFileAtomic(controlInfoPath(paths), data); err != nil {
		t.Fatal(err)
	}
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpStatus}); !errors.Is(err, ErrDaemonNotRunning) {
		t.Fatalf("Call with stale control.json = %v", err)
	}
}

func TestControl_SingleInstance(t *testing.T) {
	t.Parallel()
	paths := testPaths(t)
	h := func(context.Context, ControlRequest) ControlResponse { return ControlResponse{} }
	srv, err := startControlServer(paths, h)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	if second, err := startControlServer(paths, h); err == nil {
		_ = second.Close()
		t.Fatal("second control server started while the first is running")
	}
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpStatus}); err != nil {
		t.Errorf("first server broken by second attempt: %v", err)
	}
}

func TestControlAgentDeadline(t *testing.T) {
	t.Parallel()
	paths := testPaths(t)
	srv, err := startControlServer(paths, func(ctx context.Context, req ControlRequest) ControlResponse {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 20*time.Second {
			return ControlResponse{Error: "deadline too short for agent detection"}
		}
		return ControlResponse{}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if _, err := Call(t.Context(), paths, ControlRequest{Op: OpAgents}); err != nil {
		t.Fatal(err)
	}
}
