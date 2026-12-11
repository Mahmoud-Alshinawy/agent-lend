package lender

import (
	"encoding/json"
	"strings"
)

// commandGuard goes in front of a prompt that starts with a character Claude
// Code treats as a command prefix. A leading zero-width space makes Claude
// read `/logout`, `!cmd` or `# note` as plain text even without
// --disable-slash-commands (verified on 2.1.339). JavaScript's trim() keeps
// U+200B, so a future trim before parsing does not undo it.
const commandGuard = "​"

// neutralizePrompt is the second layer of the slash-command defence; the
// first is --disable-slash-commands.
func neutralizePrompt(p string) string {
	trimmed := strings.TrimLeft(p, " \t\r\n")
	if trimmed == "" {
		return p
	}
	switch trimmed[0] {
	case '/', '!', '#':
		return commandGuard + p
	}
	return p
}

func unneutralize(p string) string { return strings.TrimPrefix(p, commandGuard) }

// toolSummary renders a tool call as one line, such as `read_file notes.txt`.
// It never includes file contents.
func toolSummary(name string, input json.RawMessage) string {
	name = strings.TrimPrefix(name, "mcp__remote__")
	var args map[string]any
	_ = json.Unmarshal(input, &args)
	detail := ""
	for _, key := range []string{"path", "file_path", "command", "argv", "url", "pattern", "query", "description", "job_id"} {
		v, ok := args[key]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case string:
			detail = t
		case []any:
			parts := make([]string, 0, len(t))
			for _, p := range t {
				if s, ok := p.(string); ok {
					parts = append(parts, s)
				}
			}
			detail = strings.Join(parts, " ")
		}
		if detail != "" {
			break
		}
	}
	detail = firstLine(detail, 80)
	if detail == "" {
		return name
	}
	return name + " " + detail
}
