package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentPathFreshProfile(t *testing.T) {
	// A stale task only knows the first (old) copy. Use a standard OS
	// binary as a stand-in so no profile or registry edits are necessary.
	dir := t.TempDir()
	old := filepath.Join(dir, "cmd.exe")
	if err := os.WriteFile(old, []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	got, err := AgentPath("cmd.exe")
	if err != nil || !filepath.IsAbs(got) || strings.EqualFold(got, old) {
		t.Fatalf("did not refresh PATH from the Windows profile: %q, %v", got, err)
	}
	paths := AgentInstallations("cmd.exe")
	if len(paths) < 2 || paths[0] != got || paths[len(paths)-1] != old {
		t.Fatalf("diagnostics missed conflicting installations: %q", paths)
	}
	if explicit, err := AgentPath(old); err != nil || explicit != old {
		t.Fatalf("explicit path lost: %q, %v", explicit, err)
	}
}
