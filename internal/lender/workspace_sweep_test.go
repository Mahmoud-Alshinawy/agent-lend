package lender

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
)

func newWorkspaceTestDaemon(t *testing.T, base string) *Daemon {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	d, err := NewDaemon(DaemonOptions{
		Config:        cfg,
		Paths:         config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")},
		Platform:      &fakePlatform{baseDir: base, outcome: platform.ApprovedOnce},
		LauncherOpts:  []LauncherOption{WithProcessRunner(newFakeClaude()), WithLaunchStagger(0)},
		TimerInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	return d
}

func TestDaemon_StopKeepsActiveWorkspaceWithoutCredentials(t *testing.T) {
	t.Parallel()

	credDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(credDir, credentialsFile), []byte(`{"token":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	base := filepath.Join(t.TempDir(), "eph")
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	d, err := NewDaemon(DaemonOptions{
		Config:        cfg,
		Paths:         config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")},
		Platform:      &fakePlatform{baseDir: base, outcome: platform.ApprovedOnce},
		LauncherOpts:  []LauncherOption{WithProcessRunner(newFakeClaude()), WithLaunchStagger(0), WithCredentialsDir(credDir)},
		TimerInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	exp := time.Now().UTC().Add(time.Hour)
	rec, err := d.quota.CreateLease(LeaseCreateParams{ID: "lease-stop", PeerID: "peer-1", WeeklyCapPct: 10, ExpiresAt: &exp})
	if err != nil {
		t.Fatalf("CreateLease: %v", err)
	}
	ws, err := d.getOrCreateLeaseWorkspace(rec)
	if err != nil {
		t.Fatalf("getOrCreateLeaseWorkspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws.Dir.Path, credentialsFile)); err != nil {
		t.Fatalf("credentials not linked: %v", err)
	}

	// The CLI cancels the context (so Start's watcher calls Stop) and then
	// calls Stop itself. The second call must not return before cleanup.
	cancel()
	if err := d.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// Active, unexpired lease workspace is preserved for adoption on restart,
	// but its credentials link/copy must be removed.
	if _, err := os.Lstat(ws.Dir.Path); err != nil {
		t.Fatalf("active workspace %s should be preserved across Stop (err=%v)", ws.Dir.Path, err)
	}
	if _, err := os.Lstat(filepath.Join(ws.Dir.Path, credentialsFile)); !os.IsNotExist(err) {
		t.Fatalf("credentials survived Stop (err=%v)", err)
	}
	if got, _ := d.quota.GetLease("lease-stop"); got.IsTerminal() {
		t.Errorf("Stop should keep the lease itself; state = %s", got.State)
	}
	if _, err := d.getOrCreateLeaseWorkspace(rec); err == nil {
		t.Errorf("getOrCreateLeaseWorkspace after Stop succeeded, want an error")
	}
}

func TestDaemon_StartSweepsStaleWorkspaces(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("plants Unix-mode directories and symlinks")
	}

	base := filepath.Join(t.TempDir(), "eph")
	old := time.Now().Add(-2 * time.Hour)
	plant := func(name string, perm os.FileMode, owner string, aged bool) string {
		t.Helper()
		p := filepath.Join(base, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, ".credentials.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if owner != "" {
			if err := os.WriteFile(filepath.Join(p, workspaceOwnerFile), []byte(owner), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(p, perm); err != nil {
			t.Fatal(err)
		}
		if aged {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}

	trueBin := "/usr/bin/true"
	if _, err := os.Stat(trueBin); err != nil {
		trueBin = "/bin/true"
	}
	exited := exec.Command(trueBin)
	if err := exited.Run(); err != nil {
		t.Skipf("cannot run %s: %v", trueBin, err)
	}

	legacy := plant("agent-lend-lease-legacy-1", 0o700, "", true)
	deadOwner := plant("agent-lend-lease-dead-1", 0o700, strconv.Itoa(exited.Process.Pid), false)
	liveOwner := plant("agent-lend-lease-live-1", 0o700, strconv.Itoa(os.Getppid()), true)
	fresh := plant("agent-lend-lease-fresh-1", 0o700, "", false)
	shared := plant("agent-lend-lease-shared-1", 0o755, "", true)
	unrelated := plant("agent-lend-other-1", 0o700, "", true)

	target := filepath.Join(t.TempDir(), "symlink-target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "agent-lend-lease-link-1")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	d := newWorkspaceTestDaemon(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Stop() }()

	for _, p := range []string{legacy, deadOwner} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("stale workspace %s was not removed (err=%v)", filepath.Base(p), err)
		}
	}
	for _, p := range []string{liveOwner, fresh, shared, unrelated, link, target} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s should be left alone: %v", filepath.Base(p), err)
		}
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink %s replaced or removed (info=%v, err=%v)", link, info, err)
	}
}

func TestPrepareLeaseWorkspace_RecordsOwnerPID(t *testing.T) {
	t.Parallel()
	launcher := NewLauncher(config.DefaultLenderConfig(), &fakePlatform{baseDir: t.TempDir()})
	ws, err := launcher.PrepareLeaseWorkspace("lease-owner", false)
	if err != nil {
		t.Fatalf("PrepareLeaseWorkspace: %v", err)
	}
	defer func() { _ = ws.Cleanup() }()
	if pid, ok := readWorkspaceOwner(ws.Dir.Path); !ok || pid != os.Getpid() {
		t.Errorf("owner = (%d, %v), want (%d, true)", pid, ok, os.Getpid())
	}
	if isStaleWorkspace(ws.Dir.Path, time.Now()) {
		t.Errorf("a workspace owned by this live process must not be stale")
	}
}
