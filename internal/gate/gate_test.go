package gate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// fakeApprover records approval requests and answers with a fixed outcome.
type fakeApprover struct {
	mu       sync.Mutex
	outcome  platform.ApprovalOutcome
	requests []platform.ApprovalRequest
}

func (f *fakeApprover) RequestApproval(_ context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	return platform.ApprovalResult{Outcome: f.outcome, Backend: "fake"}, nil
}

func (f *fakeApprover) calls() []platform.ApprovalRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]platform.ApprovalRequest(nil), f.requests...)
}

type testEnv struct {
	home    string
	project string
	outside string
	audit   string
}

// newTestEnv builds a fake home directory containing a project, secrets that must
// stay blocked, and a sibling directory outside every root.
func newTestEnv(t *testing.T) testEnv {
	t.Helper()
	base := t.TempDir()
	base, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	env := testEnv{
		home:    filepath.Join(base, "home"),
		project: filepath.Join(base, "home", "proj"),
		outside: filepath.Join(base, "outside"),
		audit:   filepath.Join(base, "audit", "audit.log"),
	}
	for _, d := range []string{
		env.project,
		env.outside,
		filepath.Join(env.home, ".ssh"),
		filepath.Join(env.home, ".claude"),
		filepath.Join(env.home, ".config", "agent-lend"),
	} {
		mustMkdir(t, d)
	}
	mustWrite(t, filepath.Join(env.home, ".ssh", "id_ed25519"), "PRIVATE KEY")
	mustWrite(t, filepath.Join(env.home, ".bashrc"), "export X=1")
	mustWrite(t, filepath.Join(env.outside, "secret.txt"), "outside")
	mustWrite(t, filepath.Join(env.project, "main.go"), "package main\n")
	return env
}

func (e testEnv) config(mode Mode, approver platform.Approver, allow ...string) Config {
	return Config{
		ProjectDir:   e.project,
		AllowDirs:    allow,
		Mode:         mode,
		Approver:     approver,
		AuditLogPath: e.audit,
		HomeDir:      e.home,
		AppPaths: &config.Paths{
			ConfigDir: filepath.Join(e.home, ".config", "agent-lend"),
			DataDir:   filepath.Join(e.home, ".local", "share", "agent-lend"),
		},
	}
}

func newTestGate(t *testing.T, cfg Config) *Gate {
	t.Helper()
	g, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestParseMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in      string
		want    Mode
		wantErr bool
	}{
		{"", ModeAsk, false},
		{"ASK", ModeAsk, false},
		{" allowlist ", ModeAllowlist, false},
		{"auto", ModeAuto, false},
		{"yolo", "", true},
	}
	for _, tt := range tests {
		got, err := ParseMode(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q, err=%v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestNewRequiresProject(t *testing.T) {
	t.Parallel()
	if _, err := New(Config{}); err == nil {
		t.Fatal("expected error for empty project dir")
	}
}

func TestAuditLogAppendOnlyAndPrivate(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	g := newTestGate(t, env.config(ModeAuto, &fakeApprover{}))

	if _, err := g.CheckWrite(context.Background(), "write_file", "notes.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ResolvePath("../.ssh/id_ed25519"); err == nil {
		t.Fatal("expected sensitive path error")
	}
	if _, err := g.CheckWrite(context.Background(), "write_file", "../.ssh/id_ed25519"); err == nil {
		t.Fatal("expected blocked write")
	}

	info, err := os.Stat(env.audit)
	if err != nil {
		t.Fatal(err)
	}
	if isUnixLike() && info.Mode().Perm() != 0o600 {
		t.Errorf("audit log perms = %v, want 0600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(env.audit))
	if err != nil {
		t.Fatal(err)
	}
	if isUnixLike() && dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("audit dir perms = %v, want 0700", dirInfo.Mode().Perm())
	}

	data, err := os.ReadFile(env.audit)
	if err != nil {
		t.Fatal(err)
	}
	lines := splitLines(string(data))
	if len(lines) != 2 {
		t.Fatalf("audit lines = %d, want 2:\n%s", len(lines), data)
	}

	// Reopening must append rather than truncate.
	a, err := NewAuditLogger(env.audit)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Log(AuditEntry{Tool: "x", Decision: "y"}); err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
	data, _ = os.ReadFile(env.audit)
	if got := len(splitLines(string(data))); got != 3 {
		t.Fatalf("after reopen audit lines = %d, want 3", got)
	}
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := range len(s) {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return out
}

func isUnixLike() bool {
	return filepath.Separator == '/'
}

func TestErrorsAreWrapped(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	g := newTestGate(t, env.config(ModeAuto, &fakeApprover{}))
	_, err := g.ResolvePath(filepath.Join(env.outside, "secret.txt"))
	if !errors.Is(err, ErrPathOutsideRoots) {
		t.Fatalf("err = %v, want ErrPathOutsideRoots", err)
	}
	_, err = g.ResolvePath(filepath.Join(env.home, ".ssh"))
	if !errors.Is(err, ErrSensitivePath) {
		t.Fatalf("err = %v, want ErrSensitivePath", err)
	}
}
