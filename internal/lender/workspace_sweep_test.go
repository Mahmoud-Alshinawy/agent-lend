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

func newWorkspaceTestDaemon(t *testing.T, base string) *Server {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	d, err := NewServer(ServerOptions{
		Config:        cfg,
		Paths:         config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")},
		Platform:      &fakePlatform{baseDir: base, outcome: platform.ApprovedOnce},
		TimerInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return d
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
