package main

import (
	"strings"
	"testing"
)

func TestAgentPathNote(t *testing.T) {
	t.Parallel()
	if got := agentPathNote("codex", "only", []string{"only"}); got != "" {
		t.Fatalf("unexpected duplicate warning %q", got)
	}
	for _, agent := range []string{"codex", "claude", "opencode", "agy"} {
		key := agent
		if agent == "agy" {
			key = "antigravity"
		}
		note := agentPathNote(agent, "older", []string{"newer", "older"})
		for _, want := range []string{"older", "newer", "lender." + key + "_binary", "service restart"} {
			if !strings.Contains(note, want) {
				t.Errorf("missing %q in %q", want, note)
			}
		}
	}
	if got := agentPathNote("codex", "", []string{"newer"}); !strings.Contains(got, "newer") {
		t.Fatalf("missing stale PATH diagnostic %q", got)
	}
}
