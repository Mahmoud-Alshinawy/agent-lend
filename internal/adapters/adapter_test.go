package adapters

import (
	"errors"
	"os"
	"testing"
)

func TestRegistryResolve(t *testing.T) {
	r := NewRegistry(NewCodex(), NewOpenCode())
	for in, want := range map[string]string{
		"codex": "codex", "CODEX": "codex", " opencode ": "opencode",
		"agy": "", "claude": "", "": "",
	} {
		a, err := r.Resolve(in)
		if want == "" {
			if !errors.Is(err, ErrUnknownAgent) {
				t.Errorf("Resolve(%q) = %v, want ErrUnknownAgent", in, err)
			}
			continue
		}
		if err != nil || a.Name() != want {
			t.Errorf("Resolve(%q) = %v, %v, want %s", in, a, err, want)
		}
	}
}

func TestLimits(t *testing.T) {
	if got := NewCodex().Limits(); got != (QuotaCapabilities{FiveHourPct: true, WeeklyPct: true}) || !got.HasPercentWindows() {
		t.Errorf("codex limits = %+v", got)
	}
	if got := NewOpenCode().Limits(); got != (QuotaCapabilities{}) || got.HasPercentWindows() {
		t.Errorf("opencode limits = %+v", got)
	}
}

// testBinary returns an executable path that exists on every OS, for
// adapters whose Binary must resolve but is never really run.
func testBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}
