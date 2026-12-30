package gate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/platform"
)

var (
	// ErrDenied is returned when the local borrower denies an action.
	ErrDenied = errors.New("action denied by borrower")
	// ErrApprovalTimedOut is returned when the native approval dialog times out.
	ErrApprovalTimedOut = errors.New("approval dialog timed out")
)

const alwaysAllowPrefixLabel = "Always Allow Prefix"

// CheckCommand enforces the approval policy (ask, allowlist, auto) for a command execution.
// It also validates that req.Cwd resolves inside an allowed root and not a sensitive path.
func (g *Gate) CheckCommand(ctx context.Context, toolName string, req CommandRequest) (ResolvedPath, error) {
	cwdPath, err := g.ResolvePath(req.Cwd)
	if err != nil {
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "command",
			Decision: "blocked",
			Command:  req.Display(),
			Cwd:      req.Cwd,
			Error:    err.Error(),
		})
		return ResolvedPath{}, err
	}
	req.Cwd = cwdPath.AbsPath

	mode := g.Mode()
	if mode == ModeAuto {
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "command",
			Decision: "auto_approved",
			Command:  req.Display(),
			Cwd:      req.Cwd,
		})
		return cwdPath, nil
	}

	var suggestedPrefix string
	activePrefixes := g.AllowedPrefixes()
	if mode == ModeAllowlist || len(activePrefixes) > 0 {
		analysis := AnalyzeCommand(g.goos, req, activePrefixes, func(target, cwd string) error {
			_, err := g.ResolvePathFrom(target, cwd)
			return err
		})
		suggestedPrefix = analysis.SuggestedPrefix
		if analysis.AutoApprove {
			g.Audit(AuditEntry{
				Tool:     toolName,
				Action:   "command",
				Decision: "allowlist_approved",
				Command:  req.Display(),
				Cwd:      req.Cwd,
			})
			return cwdPath, nil
		}
	} else {
		if len(req.Argv) > 0 {
			suggestedPrefix = suggestPrefixFromWords(req.Argv)
		} else {
			suggestedPrefix = suggestPrefixFromWords(strings.Fields(req.Command))
		}
	}

	// Never offer "Always Allow Prefix" for trampoline commands.
	// Windows shell strings always prompt, so a remembered prefix would do nothing.
	allowAlwaysLabel := ""
	windowsShell := g.goos == "windows" && len(req.Argv) == 0
	if !windowsShell && suggestedPrefix != "" && !isBlockedTrampoline(strings.Fields(suggestedPrefix)[0]) {
		allowAlwaysLabel = alwaysAllowPrefixLabel
	}

	body := fmt.Sprintf("Command:\n%s\n\nWorking directory:\n%s", dialogCommand(req), escapeForDialog(req.Cwd))
	if allowAlwaysLabel != "" {
		body += fmt.Sprintf("\n\nPrefix for \"%s\": %s", allowAlwaysLabel, escapeForDialog(suggestedPrefix))
	}

	res, err := g.approver.RequestApproval(ctx, platform.ApprovalRequest{
		Title:            "agent-lend: Approve Command",
		Body:             body,
		ApproveLabel:     platform.DefaultApproveLabel,
		AllowAlwaysLabel: allowAlwaysLabel,
		DenyLabel:        platform.DefaultDenyLabel,
	})
	if err != nil {
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "command",
			Decision: "error",
			Command:  req.Display(),
			Cwd:      req.Cwd,
			Error:    err.Error(),
		})
		return ResolvedPath{}, fmt.Errorf("approval dialog failed: %w", err)
	}

	switch res.Outcome {
	case platform.ApprovedOnce:
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "command",
			Decision: "approved_once",
			Command:  req.Display(),
			Cwd:      req.Cwd,
		})
		return cwdPath, nil
	case platform.ApprovedAlways:
		if allowAlwaysLabel != "" && suggestedPrefix != "" {
			g.addSessionPrefix(suggestedPrefix)
		}
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "command",
			Decision: "approved_always",
			Command:  req.Display(),
			Cwd:      req.Cwd,
		})
		return cwdPath, nil
	case platform.TimedOut:
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "command",
			Decision: "timed_out",
			Command:  req.Display(),
			Cwd:      req.Cwd,
		})
		return ResolvedPath{}, ErrApprovalTimedOut
	default:
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "command",
			Decision: "denied",
			Command:  req.Display(),
			Cwd:      req.Cwd,
		})
		return ResolvedPath{}, ErrDenied
	}
}

// CheckWrite validates a write/edit target path and prompts the borrower when writing
// to executable or build scripts in ModeAsk or ModeAllowlist.
func (g *Gate) CheckWrite(ctx context.Context, toolName, target string) (ResolvedPath, error) {
	rp, err := g.ResolvePath(target)
	if err != nil {
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "write",
			Decision: "blocked",
			Path:     target,
			Error:    err.Error(),
		})
		return ResolvedPath{}, err
	}

	if g.Mode() == ModeAuto || !IsBuildOrExecutableFile(rp.AbsPath) {
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "write",
			Decision: "allowed",
			Path:     rp.AbsPath,
		})
		return rp, nil
	}

	res, err := g.approver.RequestApproval(ctx, platform.ApprovalRequest{
		Title:        "agent-lend: Approve Script/Build File Write",
		Body:         fmt.Sprintf("Tool %s wants to modify executable or build file:\n%s", toolName, escapeForDialog(rp.AbsPath)),
		ApproveLabel: platform.DefaultApproveLabel,
		DenyLabel:    platform.DefaultDenyLabel,
	})
	if err != nil {
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "write",
			Decision: "error",
			Path:     rp.AbsPath,
			Error:    err.Error(),
		})
		return ResolvedPath{}, fmt.Errorf("approval dialog failed: %w", err)
	}

	if res.Approved() {
		g.Audit(AuditEntry{
			Tool:     toolName,
			Action:   "write",
			Decision: string(res.Outcome),
			Path:     rp.AbsPath,
		})
		return rp, nil
	}

	decision := string(res.Outcome)
	retErr := ErrDenied
	if res.Outcome == platform.TimedOut {
		retErr = ErrApprovalTimedOut
	}
	g.Audit(AuditEntry{
		Tool:     toolName,
		Action:   "write",
		Decision: decision,
		Path:     rp.AbsPath,
	})
	return ResolvedPath{}, retErr
}

// CheckWebFetch enforces policy for web_fetch requests. privateTarget is empty for
// public destinations, which are allowed automatically. Otherwise it describes the
// local/private host and address actually being contacted (which may be a redirect
// hop rather than rawURL); that requires AllowLocalhostFetch, ModeAuto, or approval.
func (g *Gate) CheckWebFetch(ctx context.Context, rawURL, privateTarget string) error {
	entry := AuditEntry{Tool: "web_fetch", Action: "fetch", URL: rawURL, Target: privateTarget}
	if privateTarget == "" || g.allowLocalhostFetch || g.Mode() == ModeAuto {
		entry.Decision = "allowed"
		g.Audit(entry)
		return nil
	}

	res, err := g.approver.RequestApproval(ctx, platform.ApprovalRequest{
		Title: "agent-lend: Approve Local/Private Network Fetch",
		Body: fmt.Sprintf("Remote Claude wants to connect to a local or private network address:\n%s\n\nRequested URL (may have redirected there):\n%s",
			escapeForDialog(privateTarget), escapeForDialog(rawURL)),
		ApproveLabel: platform.DefaultApproveLabel,
		DenyLabel:    platform.DefaultDenyLabel,
	})
	if err != nil {
		entry.Decision = "error"
		entry.Error = err.Error()
		g.Audit(entry)
		return fmt.Errorf("approval dialog failed: %w", err)
	}
	entry.Decision = string(res.Outcome)
	g.Audit(entry)
	switch {
	case res.Approved():
		return nil
	case res.Outcome == platform.TimedOut:
		return ErrApprovalTimedOut
	default:
		return ErrDenied
	}
}

// dialogCommand renders a command for the approval dialog. Argv elements containing
// whitespace or invisible characters are quoted so word boundaries stay visible.
func dialogCommand(req CommandRequest) string {
	if len(req.Argv) == 0 {
		return escapeForDialog(strings.TrimSpace(req.Command))
	}
	parts := make([]string, len(req.Argv))
	for i, a := range req.Argv {
		if a == "" || strings.IndexFunc(a, func(r rune) bool { return unicode.IsSpace(r) || needsEscape(r) }) >= 0 {
			parts[i] = strconv.Quote(a)
		} else {
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
}

// escapeForDialog replaces control and invisible formatting characters (including
// Unicode bidi overrides that can visually reorder a command) with \u{XXXX} escapes.
func escapeForDialog(s string) string {
	if strings.IndexFunc(s, needsEscape) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if needsEscape(r) {
			fmt.Fprintf(&b, "\\u{%04X}", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func needsEscape(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' || r == utf8.RuneError
}

// IsBuildOrExecutableFile reports whether path is an executable script, build manifest,
// or git hook that warrants explicit borrower approval in ask/allowlist modes.
func IsBuildOrExecutableFile(absPath string) bool {
	slash := strings.ToLower(filepath.ToSlash(filepath.Clean(absPath)))
	for _, dir := range []string{".git/hooks/", ".github/workflows/", ".husky/"} {
		if strings.Contains(slash, "/"+dir) || strings.HasPrefix(slash, dir) {
			return true
		}
	}
	if strings.HasSuffix(slash, "/.git/config") || slash == ".git/config" {
		return true
	}

	base := strings.ToLower(filepath.Base(absPath))
	switch base {
	case "package.json", "makefile", "gnumakefile", "dockerfile", "justfile", "rakefile",
		"taskfile.yml", "taskfile.yaml", ".envrc", "setup.py":
		return true
	}

	ext := strings.ToLower(filepath.Ext(base))
	switch ext {
	case ".sh", ".bash", ".zsh", ".fish", ".ksh", ".ps1", ".bat", ".cmd":
		return true
	}
	return false
}
