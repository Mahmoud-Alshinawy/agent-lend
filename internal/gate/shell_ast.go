package gate

import (
	"fmt"
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// CommandRequest describes a command to be evaluated by the security gate.
// Either Command (shell string) or Argv (direct non-shell exec) must be set, not both.
type CommandRequest struct {
	Command string
	Argv    []string
	Cwd     string
}

// Display returns a human-readable representation of the command for popups and audit logs.
func (r CommandRequest) Display() string {
	if len(r.Argv) > 0 {
		return strings.Join(r.Argv, " ")
	}
	return strings.TrimSpace(r.Command)
}

// CommandAnalysis is the result of AST / argv allowlist evaluation.
type CommandAnalysis struct {
	AutoApprove     bool
	SuggestedPrefix string
	Reason          string
}

// blockedTrampolines are shell/indirection binaries that can execute arbitrary subcommands
// and therefore must never be auto-approved via allowlist matching.
var blockedTrampolines = map[string]struct{}{
	"eval":           {},
	"source":         {},
	".":              {},
	"exec":           {},
	"command":        {},
	"builtin":        {},
	"sh":             {},
	"bash":           {},
	"zsh":            {},
	"dash":           {},
	"ksh":            {},
	"fish":           {},
	"env":            {},
	"xargs":          {},
	"cmd":            {},
	"cmd.exe":        {},
	"powershell":     {},
	"powershell.exe": {},
	"pwsh":           {},
	"pwsh.exe":       {},
	// Wrappers that run another program named in their arguments.
	"nohup":   {},
	"timeout": {},
	"nice":    {},
	"ionice":  {},
	"sudo":    {},
	"doas":    {},
	"su":      {},
	"setsid":  {},
	"stdbuf":  {},
	"time":    {},
	"watch":   {},
	"chroot":  {},
	"runuser": {},
	"busybox": {},
	// Working-directory changes make later relative arguments impossible to validate.
	"cd":    {},
	"pushd": {},
	"popd":  {},
	// Interpreters run arbitrary code passed as arguments.
	"awk":       {},
	"gawk":      {},
	"mawk":      {},
	"nawk":      {},
	"sed":       {},
	"perl":      {},
	"python":    {},
	"python3":   {},
	"node":      {},
	"ruby":      {},
	"php":       {},
	"lua":       {},
	"osascript": {},
}

// execCapableFlags lists arguments that make an otherwise harmless command run another
// program (or a pager/filter) chosen by the caller. Any hit falls back to a prompt.
var execCapableFlags = map[string][]string{
	"find": {"-exec", "-execdir", "-ok", "-okdir"},
	"rg":   {"--pre"},
	"git":  {"-c", "--config-env", "--exec-path", "--upload-pack", "--receive-pack", "--ext-diff"},
	"tar":  {"--to-command", "--checkpoint-action", "--use-compress-program", "-I", "--info-script", "-F"},
}

// execCapableArg reports the first argument that lets cmd execute another program.
func execCapableArg(cmd string, args []string) (string, bool) {
	name := commandBase(cmd)
	flags := execCapableFlags[name]
	for i, arg := range args {
		for _, flag := range flags {
			if arg == flag || strings.HasPrefix(flag, "--") && strings.HasPrefix(arg, flag+"=") {
				return arg, true
			}
		}
		if name != "tar" {
			continue
		}
		// tar bundles short options ("-xIf", or old-style "xIf" as the first argument).
		bundle, isShort := strings.CutPrefix(arg, "-")
		if (isShort && !strings.HasPrefix(bundle, "-")) || (i == 0 && !strings.HasPrefix(arg, "-")) {
			if strings.ContainsAny(bundle, "IF") {
				return arg, true
			}
		}
	}
	return "", false
}

func commandBase(cmd string) string {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(cmd, "\\", "/")))
	return strings.TrimSuffix(base, ".exe")
}

// AnalyzeCommand evaluates whether req can be auto-approved under ModeAllowlist.
// On Windows, only direct non-shell Argv is eligible for auto-approval; shell strings
// always fall back to ModeAsk.
func AnalyzeCommand(
	goos string,
	req CommandRequest,
	allowedPrefixes [][]string,
	validateRedirectPath func(target, cwd string) error,
) CommandAnalysis {
	if len(req.Argv) > 0 && strings.TrimSpace(req.Command) != "" {
		return CommandAnalysis{Reason: "command and argv are mutually exclusive"}
	}
	if len(req.Argv) > 0 {
		return analyzeDirectArgv(req.Argv, req.Cwd, allowedPrefixes, validateRedirectPath)
	}
	cmdStr := strings.TrimSpace(req.Command)
	if cmdStr == "" {
		return CommandAnalysis{Reason: "empty command"}
	}
	if goos == "windows" {
		return CommandAnalysis{
			SuggestedPrefix: suggestPrefixFromWords(strings.Fields(cmdStr)),
			Reason:          "Windows shell strings require interactive approval (use argv for allowlist auto-approval)",
		}
	}
	return analyzeUnixShell(cmdStr, req.Cwd, allowedPrefixes, validateRedirectPath)
}

func analyzeDirectArgv(argv []string, cwd string, allowedPrefixes [][]string, validatePath func(target, cwd string) error) CommandAnalysis {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return CommandAnalysis{Reason: "empty argv"}
	}
	suggested := suggestPrefixFromWords(argv)
	if isBlockedTrampoline(argv[0]) {
		return CommandAnalysis{
			SuggestedPrefix: suggested,
			Reason:          fmt.Sprintf("trampoline or shell executable %q cannot be auto-approved", argv[0]),
		}
	}
	if !matchesAnyTokenPrefix(argv, allowedPrefixes) {
		return CommandAnalysis{
			SuggestedPrefix: suggested,
			Reason:          fmt.Sprintf("command %q does not match any allowed prefix", strings.Join(argv, " ")),
		}
	}
	if arg, hit := execCapableArg(argv[0], argv[1:]); hit {
		return CommandAnalysis{
			SuggestedPrefix: suggested,
			Reason:          fmt.Sprintf("argument %q lets %s run another program", arg, argv[0]),
		}
	}
	for _, arg := range argv[1:] {
		if err := validateArgPath(arg, cwd, validatePath); err != nil {
			return CommandAnalysis{SuggestedPrefix: suggested, Reason: err.Error()}
		}
	}
	return CommandAnalysis{
		AutoApprove:     true,
		SuggestedPrefix: suggested,
	}
}

func analyzeUnixShell(
	cmdStr string,
	cwd string,
	allowedPrefixes [][]string,
	validateRedirectPath func(target, cwd string) error,
) CommandAnalysis {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(cmdStr), "")
	if err != nil {
		return CommandAnalysis{
			Reason: fmt.Sprintf("shell parse failed: %v", err),
		}
	}

	var (
		rejectReason string
		firstArgv    []string
		callCount    int
	)
	reject := func(reason string) {
		if rejectReason == "" {
			rejectReason = reason
		}
	}

	syntax.Walk(file, func(node syntax.Node) bool {
		if rejectReason != "" {
			return false
		}
		if node == nil {
			return true
		}

		switch n := node.(type) {
		case *syntax.FuncDecl:
			reject("shell function declarations require interactive approval")
			return false

		case *syntax.ProcSubst:
			reject("process substitution requires interactive approval")
			return false

		case *syntax.Assign:
			// Reject standalone assignments (e.g. PATH=/tmp/evil; git status) and
			// prefix assignments (also caught on CallExpr.Assigns).
			reject("environment/variable assignments require interactive approval")
			return false

		case *syntax.Redirect:
			if err := validateRedirect(n, cwd, validateRedirectPath); err != nil {
				reject(err.Error())
				return false
			}

		case *syntax.CallExpr:
			if len(n.Assigns) > 0 {
				reject("command with prefix environment assignments requires interactive approval")
				return false
			}
			if len(n.Args) == 0 {
				return true
			}
			callCount++

			cmdWord, ok := staticWordValue(n.Args[0])
			if !ok || cmdWord == "" {
				reject("dynamic command name requires interactive approval")
				return false
			}
			if isBlockedTrampoline(cmdWord) {
				reject(fmt.Sprintf("shell/trampoline command %q cannot be auto-approved", cmdWord))
				return false
			}

			// Extract leading static argv tokens for exact token-boundary prefix matching.
			// Static leading tokens are sufficient for prefix matching, while syntax.Walk
			// continues descending into every argument (catching nested CmdSubst/ProcSubst).
			argv := make([]string, 0, len(n.Args))
			argv = append(argv, cmdWord)
			for _, arg := range n.Args[1:] {
				val, err := checkArgWord(arg, cwd, validateRedirectPath)
				if err != nil {
					reject(err.Error())
					return false
				}
				argv = append(argv, val)
			}
			if len(firstArgv) == 0 {
				firstArgv = argv
			}

			if arg, hit := execCapableArg(cmdWord, argv[1:]); hit {
				reject(fmt.Sprintf("argument %q lets %s run another program", arg, cmdWord))
				return false
			}
			if !matchesAnyTokenPrefix(argv, allowedPrefixes) {
				reject(fmt.Sprintf("command %q is not in allowlist", cmdWord))
				return false
			}
		}

		return true
	})

	suggested := suggestPrefixFromWords(firstArgv)
	if rejectReason != "" {
		return CommandAnalysis{
			SuggestedPrefix: suggested,
			Reason:          rejectReason,
		}
	}
	if callCount == 0 {
		return CommandAnalysis{
			SuggestedPrefix: suggested,
			Reason:          "no executable command found in shell input",
		}
	}

	return CommandAnalysis{
		AutoApprove:     true,
		SuggestedPrefix: suggested,
	}
}

func validateRedirect(r *syntax.Redirect, cwd string, validatePath func(target, cwd string) error) error {
	if r == nil {
		return nil
	}
	switch r.Op {
	case syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		// Heredocs/herestrings do not open a filesystem path; syntax.Walk still inspects
		// r.Hdoc / r.Word for any nested CmdSubst or ProcSubst.
		return nil
	case syntax.DplIn, syntax.DplOut:
		// File descriptor duplications like 2>&1 or >&- are safe only if target is a pure
		// static fd number or "-".
		target, ok := staticWordValue(r.Word)
		if !ok {
			return fmt.Errorf("dynamic fd redirect requires interactive approval")
		}
		if target == "-" || isAllDigits(target) {
			return nil
		}
		return fmt.Errorf("non-fd redirect target %q requires interactive approval", target)
	}

	// All other redirects (<, >, >>, >|, <>, &>, &>>, etc.) open a file path.
	target, ok := staticWordValue(r.Word)
	if !ok || target == "" {
		return fmt.Errorf("dynamic redirect target requires interactive approval")
	}
	if target == "/dev/null" {
		return nil
	}
	if validatePath == nil {
		return fmt.Errorf("redirect to %q requires interactive approval", target)
	}
	if err := validatePath(target, cwd); err != nil {
		return fmt.Errorf("redirect target %q blocked: %w", target, err)
	}
	return nil
}

// staticWordValue returns the literal string value of w if and only if w contains no
// variable expansions, command substitutions, arithmetic expansions, process substitutions,
// brace expansions, tilde expansions, ANSI-C quoting, or unquoted globs.
func staticWordValue(w *syntax.Word) (string, bool) {
	val, glob, ok := wordValue(w)
	return val, ok && !glob
}

// wordValue returns the value the shell would produce for w after quote removal.
// glob reports whether an unquoted glob metacharacter remains; ok is false when the
// word contains any expansion other than pathname globbing.
func wordValue(w *syntax.Word) (val string, glob, ok bool) {
	if w == nil || len(w.Parts) == 0 {
		return "", false, false
	}
	var b strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			lit, hasGlob, litOK := unescapeUnquoted(p.Value)
			if !litOK {
				return "", false, false
			}
			glob = glob || hasGlob
			b.WriteString(lit)
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false, false
			}
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, qp := range p.Parts {
				lit, isLit := qp.(*syntax.Lit)
				if !isLit {
					return "", false, false
				}
				b.WriteString(unescapeDoubleQuoted(lit.Value))
			}
		default:
			return "", false, false
		}
	}
	return b.String(), glob, true
}

// unescapeUnquoted performs backslash removal on an unquoted literal. It reports
// whether an unescaped glob metacharacter is present and rejects brace and tilde expansion.
func unescapeUnquoted(s string) (string, bool, bool) {
	var b strings.Builder
	glob := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			if i+1 < len(s) {
				i++
				if s[i] != '\n' {
					b.WriteByte(s[i])
				}
			}
			continue
		}
		switch c {
		case '{', '}', '~':
			// Braces expand; bash also expands ~ after '=' and ':' (e.g. if=~/x).
			return "", false, false
		case '*', '?', '[':
			glob = true
		}
		b.WriteByte(c)
	}
	return b.String(), glob, true
}

// unescapeDoubleQuoted removes the backslashes bash strips inside double quotes.
func unescapeDoubleQuoted(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("$`\"\\\n", s[i+1]) >= 0 {
			i++
			if s[i] == '\n' {
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// checkArgWord validates one argument word of an allowlisted command. Arguments that
// expand variables or substitutions are rejected, since their runtime value could name
// a sensitive file. Static values and glob expansions are checked as filesystem paths.
func checkArgWord(w *syntax.Word, cwd string, validatePath func(target, cwd string) error) (string, error) {
	val, glob, ok := wordValue(w)
	if !ok {
		return "", fmt.Errorf("argument with shell expansion requires interactive approval")
	}
	if !glob {
		return val, validateArgPath(val, cwd, validatePath)
	}
	pattern := val
	if !filepath.IsAbs(pattern) {
		pattern = filepath.Join(cwd, pattern)
	}
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) > maxGlobArgMatches {
		return "", fmt.Errorf("glob argument %q requires interactive approval", val)
	}
	if validatePath == nil && len(matches) > 0 {
		return "", fmt.Errorf("glob argument %q requires interactive approval", val)
	}
	for _, m := range matches {
		if err := validatePath(m, cwd); err != nil {
			return "", fmt.Errorf("glob argument %q matches blocked path: %w", val, err)
		}
	}
	return val, nil
}

const maxGlobArgMatches = 1000

// validateArgPath checks an argument (and the value of a --flag=value argument) as a
// path relative to cwd, so allowlisted commands cannot name files outside the allowed
// roots or on the sensitive deny list.
func validateArgPath(arg, cwd string, validatePath func(target, cwd string) error) error {
	if arg == "" {
		return nil
	}
	candidates := []string{arg}
	if _, v, ok := strings.Cut(arg, "="); ok && v != "" {
		candidates = append(candidates, v)
	}
	for _, c := range candidates {
		if validatePath == nil {
			if filepath.IsAbs(c) || strings.Contains(c, "..") {
				return fmt.Errorf("path argument %q requires interactive approval", c)
			}
			continue
		}
		if err := validatePath(c, cwd); err != nil {
			return fmt.Errorf("argument %q blocked: %w", c, err)
		}
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isBlockedTrampoline(cmdWord string) bool {
	base := commandBase(cmdWord)
	if _, blocked := blockedTrampolines[base]; blocked {
		return true
	}
	// Versioned interpreter names such as python3.12 or perl5.36.
	for _, interp := range []string{"python", "perl", "ruby", "node", "php", "lua"} {
		if rest, ok := strings.CutPrefix(base, interp); ok && rest != "" && strings.Trim(rest, "0123456789.") == "" {
			return true
		}
	}
	return false
}

func splitPrefixTokens(prefix string) []string {
	return strings.Fields(strings.TrimSpace(prefix))
}

// matchesAnyTokenPrefix matches argv against allowedPrefixes on exact argv token boundaries.
func matchesAnyTokenPrefix(argv []string, allowedPrefixes [][]string) bool {
	for _, prefix := range allowedPrefixes {
		if len(prefix) == 0 || len(argv) < len(prefix) {
			continue
		}
		matched := true
		for i, tok := range prefix {
			if argv[i] != tok {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// suggestPrefixFromWords proposes a safe default prefix for the "[Always Allow Prefix]" button.
func suggestPrefixFromWords(words []string) string {
	clean := make([]string, 0, 2)
	for _, w := range words {
		if w == "" || strings.HasPrefix(w, "\x00") {
			break
		}
		clean = append(clean, w)
		if len(clean) == 2 {
			break
		}
	}
	if len(clean) == 0 {
		return ""
	}
	if len(clean) == 2 && !strings.HasPrefix(clean[1], "-") && !strings.ContainsAny(clean[1], "/\\.") {
		return clean[0] + " " + clean[1]
	}
	return clean[0]
}
