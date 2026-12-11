package protocol

import (
	"slices"
	"testing"
)

func TestCanonicalRemoteTools(t *testing.T) {
	t.Parallel()

	want := []string{
		"read_file",
		"edit_file",
		"write_file",
		"list_directory",
		"glob",
		"grep",
		"run_command",
		"start_command",
		"read_command_output",
		"stop_command",
		"web_fetch",
	}

	got := CanonicalRemoteTools()
	if !slices.Equal(got, want) {
		t.Fatalf("CanonicalRemoteTools() = %v, want %v", got, want)
	}

	// Mutating returned slice must not affect subsequent calls.
	got[0] = "mutated"
	if CanonicalRemoteTools()[0] != ToolReadFile {
		t.Error("CanonicalRemoteTools() did not return a defensive copy")
	}

	for _, name := range want {
		if !IsCanonicalRemoteTool(name) {
			t.Errorf("IsCanonicalRemoteTool(%q) = false, want true", name)
		}
	}
	if IsCanonicalRemoteTool("bash") {
		t.Error("IsCanonicalRemoteTool(bash) = true, want false")
	}
}

func TestPrefixedRemoteTools(t *testing.T) {
	t.Parallel()

	if got := PrefixedRemoteTool(ToolReadFile); got != "mcp__remote__read_file" {
		t.Errorf("PrefixedRemoteTool() = %q, want mcp__remote__read_file", got)
	}
	if got := PrefixedRemoteTool("mcp__remote__read_file"); got != "mcp__remote__read_file" {
		t.Errorf("PrefixedRemoteTool(already prefixed) = %q", got)
	}

	stripped, ok := StripRemoteToolPrefix("mcp__remote__web_fetch")
	if !ok || stripped != ToolWebFetch {
		t.Errorf("StripRemoteToolPrefix() = (%q, %v), want (%q, true)", stripped, ok, ToolWebFetch)
	}
	if _, ok := StripRemoteToolPrefix("read_file"); ok {
		t.Error("StripRemoteToolPrefix(unprefixed) = true, want false")
	}

	prefixed := PrefixedRemoteTools()
	if len(prefixed) != 11 {
		t.Fatalf("len(PrefixedRemoteTools()) = %d, want 11", len(prefixed))
	}
}
