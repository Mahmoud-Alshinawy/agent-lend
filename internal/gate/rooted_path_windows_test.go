package gate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-lend/agent-lend/internal/platform"
)

// Windows opens /Users/x from the root of the drive, not from the project.
func TestRootedPathsStayOutsideProject(t *testing.T) {
	env := newTestEnv(t)
	secret := filepath.Join(env.outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	back := secret[len(filepath.VolumeName(secret)):]
	slash := filepath.ToSlash(back)
	cfg := env.config(ModeAllowlist, &fakeApprover{outcome: platform.Denied})
	cfg.AllowedPrefixes = []string{"cat", "git diff", "go test"}
	g := newTestGate(t, cfg)

	for _, argv := range [][]string{
		{"cat", secret},
		{"cat", slash},
		{"cat", back},
		{"cat", "-f" + slash},
		{"cat", "--file=" + slash},
		{"git", "diff", "--no-index", "NUL", slash},
		{"go", "test", slash + "/..."},
		{"go", "test", "../..."},
	} {
		if _, err := g.CheckCommand(context.Background(), "run_command", CommandRequest{Argv: argv}); !errors.Is(err, ErrDenied) {
			t.Errorf("%q approved without asking (%v)", argv, err)
		}
	}
	if rp, err := g.ResolvePath(slash); err == nil {
		t.Errorf("ResolvePath(%q) = %q, want blocked", slash, rp.AbsPath)
	}
	for _, argv := range [][]string{{"cat", "main.go"}, {"go", "test", "./..."}} {
		if _, err := g.CheckCommand(context.Background(), "run_command", CommandRequest{Argv: argv}); err != nil {
			t.Errorf("%q: %v", argv, err)
		}
	}
}
