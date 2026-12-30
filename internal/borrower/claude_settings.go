package borrower

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// StatusLineDecision says whether agent-lend may inject its Claude Code
// status line, and which of the borrower's own commands to chain after it.
type StatusLineDecision struct {
	Inject bool
	// Chain is the borrower's own statusLine command ("" if none).
	Chain string
	// Why explains a skipped injection, for a one-time notice.
	Why string
}

type claudeStatusLine struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

// managedSettingsPaths are Claude Code's managed (policy) settings files.
func managedSettingsPaths(goos string) []string {
	switch goos {
	case "darwin":
		return []string{"/Library/Application Support/ClaudeCode/managed-settings.json"}
	case "windows":
		return []string{`C:\Program Files\ClaudeCode\managed-settings.json`, `C:\ProgramData\ClaudeCode\managed-settings.json`}
	default:
		return []string{"/etc/claude-code/managed-settings.json"}
	}
}

// readStatusLine reads statusLine from one settings file. found reports
// whether the file sets statusLine at all.
func readStatusLine(path string) (sl claudeStatusLine, found bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return sl, false
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return sl, false
	}
	v, ok := doc["statusLine"]
	if !ok || string(v) == "null" {
		return sl, false
	}
	_ = json.Unmarshal(v, &sl)
	return sl, true
}

// projectSettingsDirs lists cwd and its parents up to the git root (or the
// home directory), nearest first.
func projectSettingsDirs(cwd, home string) []string {
	var out []string
	dir := filepath.Clean(cwd)
	for {
		out = append(out, dir)
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir || dir == home {
			break
		}
		dir = parent
	}
	return out
}

// DecideClaudeStatusLine reads, without modifying anything, the settings
// Claude Code would use, in its precedence order: managed, then project
// local, project, then user. agentArgs are the borrower's extra arguments.
func DecideClaudeStatusLine(cwd string, agentArgs []string, getenv func(string) string) StatusLineDecision {
	for _, a := range agentArgs {
		if a == "--settings" || strings.HasPrefix(a, "--settings=") {
			return StatusLineDecision{Why: "you passed your own --settings, so the ◈ BORROWED status line is off (the window title still shows it)"}
		}
	}
	for _, p := range managedSettingsPaths(runtime.GOOS) {
		if _, found := readStatusLine(p); found {
			return StatusLineDecision{Why: "your organisation's managed settings set the status line, so the ◈ BORROWED status line is off (the window title still shows it)"}
		}
	}
	home, _ := os.UserHomeDir()
	var files []string
	for _, d := range projectSettingsDirs(cwd, home) {
		files = append(files, filepath.Join(d, ".claude", "settings.local.json"), filepath.Join(d, ".claude", "settings.json"))
	}
	userDir := getenv("CLAUDE_CONFIG_DIR")
	if userDir == "" && home != "" {
		userDir = filepath.Join(home, ".claude")
	}
	if userDir != "" {
		files = append(files, filepath.Join(userDir, "settings.json"))
	}
	for _, f := range files {
		if sl, found := readStatusLine(f); found {
			if sl.Type == "command" && strings.TrimSpace(sl.Command) != "" && !strings.Contains(sl.Command, "_statusline") {
				return StatusLineDecision{Inject: true, Chain: sl.Command}
			}
			return StatusLineDecision{Inject: true}
		}
	}
	return StatusLineDecision{Inject: true}
}

// ClaudeStatusLineSettings is the inline --settings JSON that installs
// `agent-lend _statusline` for this run only.
func ClaudeStatusLineSettings(selfExe string) string {
	b, _ := json.Marshal(map[string]any{
		"statusLine": map[string]any{"type": "command", "command": shellQuote(selfExe) + " _statusline", "padding": 0},
	})
	return string(b)
}

// shellQuote quotes a path for the shell Claude Code runs commands in.
func shellQuote(s string) string {
	if runtime.GOOS == "windows" {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
