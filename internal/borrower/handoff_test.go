package borrower

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestSaveHandoff_WritesFileAndUpdatesGitignore(t *testing.T) {
	t.Parallel()

	proj := t.TempDir()
	gitignore := filepath.Join(proj, ".gitignore")
	if err := os.WriteFile(gitignore, []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	g, err := gate.New(gate.Config{ProjectDir: proj, Mode: gate.ModeAuto})
	if err != nil {
		t.Fatalf("gate.New: %v", err)
	}
	defer func() { _ = g.Close() }()

	now := time.Date(2026, 6, 1, 14, 30, 0, 0, time.UTC)
	h := protocol.SessionHandoff{
		LeaseID:    "lease-1",
		SessionID:  "sess-1",
		Reason:     "lease duration expired",
		Summary:    "## Goal\nShip it",
		Transcript: "## Transcript\n\n### You\n\nhi\n",
	}

	out, err := saveHandoff(g, h, now)
	if err != nil {
		t.Fatalf("saveHandoff: %v", err)
	}
	if !strings.HasPrefix(out.RelPath, ".agent-lend/handoff-") || !strings.HasSuffix(out.RelPath, ".md") {
		t.Fatalf("unexpected RelPath = %q", out.RelPath)
	}
	if len(out.Notes) != 1 || !strings.Contains(out.Notes[0], ".gitignore") {
		t.Fatalf("expected .gitignore note, got %v", out.Notes)
	}

	saved, err := os.ReadFile(filepath.Join(proj, filepath.FromSlash(out.RelPath)))
	if err != nil {
		t.Fatalf("read saved handoff: %v", err)
	}
	for _, want := range []string{"# agent-lend session handoff", "## Summary", "Ship it", "## Transcript"} {
		if !strings.Contains(string(saved), want) {
			t.Errorf("saved handoff missing %q:\n%s", want, string(saved))
		}
	}

	giData, err := os.ReadFile(gitignore)
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	if !strings.Contains(string(giData), ".agent-lend/") {
		t.Errorf(".gitignore missing .agent-lend/:\n%s", string(giData))
	}

	// Second handoff in the same minute gets a -2 suffix and does not duplicate .gitignore entry.
	out2, err := saveHandoff(g, h, now)
	if err != nil {
		t.Fatalf("second saveHandoff: %v", err)
	}
	if !strings.HasSuffix(out2.RelPath, "-2.md") {
		t.Errorf("second RelPath = %q, want -2.md suffix", out2.RelPath)
	}
	if len(out2.Notes) != 0 {
		t.Errorf("expected no .gitignore note on second save, got %v", out2.Notes)
	}
}

func TestSaveHandoff_DoesNotCreateMissingGitignore(t *testing.T) {
	t.Parallel()

	proj := t.TempDir()
	g, err := gate.New(gate.Config{ProjectDir: proj, Mode: gate.ModeAuto})
	if err != nil {
		t.Fatalf("gate.New: %v", err)
	}
	defer func() { _ = g.Close() }()

	out, err := saveHandoff(g, protocol.SessionHandoff{
		Reason:     "revoked",
		Transcript: "## Transcript\n\nhi\n",
	}, time.Now())
	if err != nil {
		t.Fatalf("saveHandoff: %v", err)
	}
	if len(out.Notes) != 0 {
		t.Errorf("unexpected notes when no .gitignore exists: %v", out.Notes)
	}
	if _, err := os.Stat(filepath.Join(proj, ".gitignore")); !os.IsNotExist(err) {
		t.Errorf("saveHandoff created .gitignore when none existed")
	}
}
