package lender

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	DefaultLaunchStagger   = 500 * time.Millisecond
	MaxSystemPromptBytes   = 4 * 1024 // 4 KiB cap on borrower-supplied system prompt context
	ClaudeBuiltinToolsFlag = "Agent,TodoWrite,WebSearch"
)

var (
	ErrMaxSessionsReached = errors.New("maximum concurrent sessions reached")
	ErrModelNotAllowed    = errors.New("requested model is not allowed by lender policy")
)

// LeaseWorkspace holds the ephemeral RAM-backed directory shared by all terminals of a single lease
// so `/resume` works during the lease and is wiped completely when the lease ends.
type LeaseWorkspace struct {
	LeaseID string
	Dir     *platform.EphemeralDir
	Private bool
}

// Cleanup removes the ephemeral directory and all generated configs/credentials links.
func (w *LeaseWorkspace) Cleanup() error {
	if w == nil || w.Dir == nil {
		return nil
	}
	return w.Dir.Cleanup()
}

// LaunchRequest configures a single isolated Claude Code process launch.
type LaunchRequest struct {
	Workspace           *LeaseWorkspace
	SessionID           string
	Workdir             string
	Term                string
	ColorTerm           string
	Cols                uint16
	Rows                uint16
	SystemPromptContext string
	ExecPrompt          string
	Model               string
	MCPBridgeAddr       string
	StatusLineAddr      string
	IPCSecret           string
}

// Launcher manages isolated Claude Code launches with concurrency limiting and stagger.
type Launcher struct {
	cfg            config.LenderConfig
	plat           platform.Platform
	runner         PTYRunner
	selfExe        string
	credentialsDir string
	stagger        time.Duration

	sem       chan struct{}
	staggerMu sync.Mutex
	lastStart time.Time
}

// LauncherOption configures a Launcher.
type LauncherOption func(*Launcher)

// WithPTYRunner overrides the PTY runner (intended for tests).
func WithPTYRunner(r PTYRunner) LauncherOption {
	return func(l *Launcher) {
		if r != nil {
			l.runner = r
		}
	}
}

// WithSelfExecutable overrides the executable path written into mcp.json and settings.json.
func WithSelfExecutable(exe string) LauncherOption {
	return func(l *Launcher) {
		if exe != "" {
			l.selfExe = exe
		}
	}
}

// WithCredentialsDir overrides the lender's Claude config directory where `.credentials.json` lives.
func WithCredentialsDir(dir string) LauncherOption {
	return func(l *Launcher) {
		l.credentialsDir = dir
	}
}

// WithLaunchStagger overrides the 500ms launch stagger interval (intended for tests).
func WithLaunchStagger(d time.Duration) LauncherOption {
	return func(l *Launcher) {
		l.stagger = d
	}
}

// NewLauncher creates a Launcher configured from cfg.
func NewLauncher(cfg config.LenderConfig, plat platform.Platform, opts ...LauncherOption) *Launcher {
	maxSess := cfg.MaxConcurrentSessions
	if maxSess < 1 {
		maxSess = config.DefaultMaxConcurrentSessions
	}
	exe, _ := os.Executable()
	if exe == "" {
		exe = "agent-lend"
	}
	home, _ := os.UserHomeDir()
	defaultCredDir := ""
	if home != "" {
		defaultCredDir = filepath.Join(home, ".claude")
	}

	l := &Launcher{
		cfg:            cfg,
		plat:           plat,
		runner:         DefaultPTYRunner{},
		selfExe:        exe,
		credentialsDir: defaultCredDir,
		stagger:        DefaultLaunchStagger,
		sem:            make(chan struct{}, maxSess),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(l)
		}
	}
	return l
}

// PrepareLeaseWorkspace creates the ephemeral RAM-backed CLAUDE_CONFIG_DIR for a lease
// and links/copies `.credentials.json` if present.
func (l *Launcher) PrepareLeaseWorkspace(leaseID string, private bool) (*LeaseWorkspace, error) {
	dir, err := l.plat.CreateEphemeralDir("agent-lend-" + sanitizeFilename(leaseID))
	if err != nil {
		return nil, fmt.Errorf("create ephemeral lease dir: %w", err)
	}
	if err := writeWorkspaceOwner(dir.Path); err != nil {
		_ = dir.Cleanup()
		return nil, fmt.Errorf("mark lease dir owner: %w", err)
	}
	if l.credentialsDir != "" {
		src := filepath.Join(l.credentialsDir, ".credentials.json")
		if info, err := os.Stat(src); err == nil && !info.IsDir() {
			dst := filepath.Join(dir.Path, ".credentials.json")
			if err := linkOrCopyCredentials(src, dst, runtime.GOOS); err != nil {
				_ = dir.Cleanup()
				return nil, fmt.Errorf("prepare credentials fallback: %w", err)
			}
		}
	}
	return &LeaseWorkspace{
		LeaseID: leaseID,
		Dir:     dir,
		Private: private,
	}, nil
}

// linkOrCopyCredentials symlinks src -> dst on Unix; on Windows tries symlink,
// falls back to hardlink (os.Link), and finally a 0600 file copy (wiped on lease end).
func linkOrCopyCredentials(src, dst, goos string) error {
	if err := os.Symlink(src, dst); err == nil {
		return nil
	} else if goos != "windows" {
		return err
	}
	// Windows fallback 1: hardlink.
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	// Windows fallback 2: 0600 file copy (wiped when ephemeral dir is removed).
	return copyFile0600(src, dst)
}

func copyFile0600(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// StartSession acquires a concurrency slot, enforces the 500ms launch stagger,
// writes session config files, and starts an isolated Claude Code PTY process.
// The returned releaseSlot function MUST be called once the process exits.
func (l *Launcher) StartSession(ctx context.Context, req LaunchRequest) (PTYProcess, func(), error) {
	if req.Workspace == nil || req.Workspace.Dir == nil {
		return nil, nil, errors.New("lease workspace must not be nil")
	}
	if req.Model != "" && !l.isModelAllowed(req.Model) {
		return nil, nil, fmt.Errorf("%w: %q", ErrModelNotAllowed, req.Model)
	}

	// Non-blocking concurrency check so borrower gets an immediate, clear error.
	select {
	case l.sem <- struct{}{}:
	default:
		return nil, nil, ErrMaxSessionsReached
	}
	var releaseOnce sync.Once
	releaseSlot := func() {
		releaseOnce.Do(func() {
			<-l.sem
		})
	}

	spec, err := l.BuildProcessSpec(req)
	if err != nil {
		releaseSlot()
		return nil, nil, err
	}

	// Stagger concurrent launches by 500ms to mitigate Claude Code's .credentials.json OAuth refresh race.
	if err := l.waitStagger(ctx); err != nil {
		releaseSlot()
		return nil, nil, err
	}

	proc, err := l.runner.Start(ctx, spec)
	if err != nil {
		releaseSlot()
		return nil, nil, err
	}
	return proc, releaseSlot, nil
}

// BuildProcessSpec writes mcp.json and settings.json into the lease workspace and
// constructs the isolated ProcessSpec (env + flags) for Claude Code.
func (l *Launcher) BuildProcessSpec(req LaunchRequest) (ProcessSpec, error) {
	wsDir := req.Workspace.Dir.Path
	mcpPath := filepath.Join(wsDir, "mcp-"+sanitizeFilename(req.SessionID)+".json")
	settingsPath := filepath.Join(wsDir, "settings-"+sanitizeFilename(req.SessionID)+".json")

	if err := writeMCPConfig(mcpPath, l.selfExe); err != nil {
		return ProcessSpec{}, err
	}
	if err := writeClaudeSettings(settingsPath, l.selfExe); err != nil {
		return ProcessSpec{}, err
	}

	env := buildIsolatedEnv(os.Environ(), wsDir, req)
	args := buildClaudeArgs(mcpPath, settingsPath, req)

	binary := l.cfg.ClaudeBinary
	if binary == "" {
		binary = config.DefaultClaudeBinary
	}

	return ProcessSpec{
		Path: binary,
		Args: args,
		Env:  env,
		Dir:  wsDir,
		Cols: req.Cols,
		Rows: req.Rows,
	}, nil
}

func (l *Launcher) waitStagger(ctx context.Context) error {
	if l.stagger <= 0 {
		return nil
	}
	l.staggerMu.Lock()
	defer l.staggerMu.Unlock()

	if !l.lastStart.IsZero() {
		wait := l.stagger - time.Since(l.lastStart)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	l.lastStart = time.Now()
	return nil
}

func (l *Launcher) isModelAllowed(model string) bool {
	if len(l.cfg.AllowedModels) == 0 {
		return true
	}
	for _, allowed := range l.cfg.AllowedModels {
		if strings.EqualFold(strings.TrimSpace(allowed), strings.TrimSpace(model)) {
			return true
		}
	}
	return false
}

func writeMCPConfig(path, selfExe string) error {
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"remote": map[string]any{
				"command": selfExe,
				"args":    []string{"_mcp-bridge"},
			},
		},
	}
	return config.WriteJSONAtomic(path, cfg)
}

func writeClaudeSettings(path, selfExe string) error {
	statusCmd := formatStatusLineCommand(selfExe, runtime.GOOS)
	settings := map[string]any{
		"permissions": map[string]any{
			"allow": protocol.PrefixedRemoteTools(),
		},
		"statusLine": map[string]any{
			"type":            "command",
			"command":         statusCmd,
			"refreshInterval": 5,
			"padding":         0,
		},
	}
	return config.WriteJSONAtomic(path, settings)
}

func formatStatusLineCommand(selfExe, goos string) string {
	if goos == "windows" {
		escaped := strings.ReplaceAll(selfExe, `"`, `\"`)
		return `"` + escaped + `" _statusline`
	}
	escaped := strings.ReplaceAll(selfExe, `'`, `'\''`)
	return `'` + escaped + `' _statusline`
}

func buildIsolatedEnv(baseEnv []string, wsDir string, req LaunchRequest) []string {
	strip := map[string]struct{}{
		"CLAUDE_CONFIG_DIR":                        {},
		"CLAUDE_SECURESTORAGE_CONFIG_DIR":          {},
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": {},
		"CLAUDE_CODE_DISABLE_TERMINAL_TITLE":       {},
		"MCP_TOOL_TIMEOUT":                         {},
		"CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT":        {},
		"CLAUDE_CODE_SKIP_PROMPT_HISTORY":          {},
		EnvIPCSecret:                               {},
		EnvMCPBridgeAddr:                           {},
		EnvStatusLineAddr:                          {},
	}
	if req.Term != "" {
		strip["TERM"] = struct{}{}
	}
	if req.ColorTerm != "" {
		strip["COLORTERM"] = struct{}{}
	}

	env := make([]string, 0, len(baseEnv)+12)
	for _, kv := range baseEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, drop := strip[strings.ToUpper(k)]; drop {
				continue
			}
			if _, drop := strip[k]; drop {
				continue
			}
		}
		env = append(env, kv)
	}

	env = append(env,
		"CLAUDE_CONFIG_DIR="+wsDir,
		"CLAUDE_SECURESTORAGE_CONFIG_DIR=",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"CLAUDE_CODE_DISABLE_TERMINAL_TITLE=1",
		"MCP_TOOL_TIMEOUT=3600000",
		"CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT=0",
		EnvIPCSecret+"="+req.IPCSecret,
		EnvMCPBridgeAddr+"="+req.MCPBridgeAddr,
		EnvStatusLineAddr+"="+req.StatusLineAddr,
	)
	// Privacy mode is OFF by default so /resume works during the lease;
	// only set CLAUDE_CODE_SKIP_PROMPT_HISTORY=1 when borrower requested --private.
	if req.Workspace.Private {
		env = append(env, "CLAUDE_CODE_SKIP_PROMPT_HISTORY=1")
	}
	if req.Term != "" {
		env = append(env, "TERM="+req.Term)
	}
	if req.ColorTerm != "" {
		env = append(env, "COLORTERM="+req.ColorTerm)
	}
	return env
}

func buildClaudeArgs(mcpPath, settingsPath string, req LaunchRequest) []string {
	allowedTools := strings.Join(protocol.PrefixedRemoteTools(), ",")
	args := []string{
		"--tools", ClaudeBuiltinToolsFlag,
		"--strict-mcp-config",
		"--mcp-config", mcpPath,
		"--setting-sources", "",
		"--settings", settingsPath,
		"--allowedTools", allowedTools,
	}

	promptCtx := buildSystemPromptContext(req.Workdir, req.SystemPromptContext)
	if promptCtx != "" {
		args = append(args, "--append-system-prompt", promptCtx)
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.ExecPrompt != "" {
		// `claude -p` never runs the statusLine command, so exec runs report
		// rate limits and cost through stream-json instead (see pumpExecStream).
		args = append(args, "-p", req.ExecPrompt, "--output-format", "stream-json", "--verbose")
	}
	return args
}

// buildSystemPromptContext formats and caps borrower-supplied system prompt context at MaxSystemPromptBytes (4 KiB).
func buildSystemPromptContext(workdir, extra string) string {
	var b strings.Builder
	if workdir != "" {
		fmt.Fprintf(&b, "Borrower workspace directory: %s. All file, shell, and web_fetch operations execute on the borrower's machine via mcp__remote__* tools.", workdir)
	}
	if trimmed := strings.TrimSpace(extra); trimmed != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(trimmed)
	}
	return truncateUTF8(b.String(), MaxSystemPromptBytes)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Back off to a valid UTF-8 rune boundary.
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	out := b.String()
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

// DetectAuth401 inspects Claude Code output for OAuth 401 / expired session errors
// (such as after a concurrent .credentials.json refresh race) and returns an actionable message.
func DetectAuth401(output []byte) (string, bool) {
	lower := bytes.ToLower(output)
	patterns := [][]byte{
		[]byte("401 unauthorized"),
		[]byte("api error: 401"),
		[]byte("http 401"),
		[]byte("authentication_error"),
		[]byte("oauth token has expired"),
		[]byte("invalid bearer token"),
	}
	for _, pat := range patterns {
		if bytes.Contains(lower, pat) {
			return "Claude Code authentication failed (HTTP 401 / OAuth token expired). Lender should re-authenticate Claude Code (`claude /login`) and retry.", true
		}
	}
	return "", false
}
