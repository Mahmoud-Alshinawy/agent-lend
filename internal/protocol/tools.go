package protocol

import "strings"

// RemoteMCPPrefix is the MCP server namespace prefix exposed to Claude on the lender.
const RemoteMCPPrefix = "mcp__remote__"

// Canonical remote MCP tool names implemented on the borrower and exposed to Claude on the lender.
const (
	ToolReadFile          = "read_file"
	ToolEditFile          = "edit_file"
	ToolWriteFile         = "write_file"
	ToolListDirectory     = "list_directory"
	ToolGlob              = "glob"
	ToolGrep              = "grep"
	ToolRunCommand        = "run_command"
	ToolStartCommand      = "start_command"
	ToolReadCommandOutput = "read_command_output"
	ToolStopCommand       = "stop_command"
	ToolWebFetch          = "web_fetch"
)

var canonicalRemoteTools = []string{
	ToolReadFile,
	ToolEditFile,
	ToolWriteFile,
	ToolListDirectory,
	ToolGlob,
	ToolGrep,
	ToolRunCommand,
	ToolStartCommand,
	ToolReadCommandOutput,
	ToolStopCommand,
	ToolWebFetch,
}

var canonicalRemoteToolSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(canonicalRemoteTools))
	for _, name := range canonicalRemoteTools {
		m[name] = struct{}{}
	}
	return m
}()

// CanonicalRemoteTools returns a fresh copy of the 11 canonical remote MCP tool names.
func CanonicalRemoteTools() []string {
	out := make([]string, len(canonicalRemoteTools))
	copy(out, canonicalRemoteTools)
	return out
}

// IsCanonicalRemoteTool reports whether name is one of the 11 canonical remote MCP tools.
func IsCanonicalRemoteTool(name string) bool {
	_, ok := canonicalRemoteToolSet[name]
	return ok
}

// PrefixedRemoteTool returns the tool name prefixed with RemoteMCPPrefix (idempotent if already prefixed).
func PrefixedRemoteTool(name string) string {
	if strings.HasPrefix(name, RemoteMCPPrefix) {
		return name
	}
	return RemoteMCPPrefix + name
}

// PrefixedRemoteTools returns all 11 canonical tool names prefixed with RemoteMCPPrefix.
func PrefixedRemoteTools() []string {
	out := make([]string, len(canonicalRemoteTools))
	for i, name := range canonicalRemoteTools {
		out[i] = RemoteMCPPrefix + name
	}
	return out
}

// StripRemoteToolPrefix strips RemoteMCPPrefix if present.
func StripRemoteToolPrefix(name string) (string, bool) {
	return strings.CutPrefix(name, RemoteMCPPrefix)
}
