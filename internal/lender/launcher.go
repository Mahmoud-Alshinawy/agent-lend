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
	credentialsFile        = ".credentials.json"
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

// TurnLaunch configures one headless Claude turn.
type TurnLaunch struct {
	Workspace           *LeaseWorkspace
	SessionID           string
	Workdir             string
	SystemPromptContext string
	Model               string
	// ClaudeSessionID names the conversation; Resume continues it, otherwise
	// it is created with that ID.
	ClaudeSessionID string
	Resume          bool
	MCPBridgeAddr   string
	IPCSecret       string
}

// Launcher builds and starts isolated headless Claude runs, limits
// concurrent sessions and staggers process starts.
type Launcher struct {
	cfg            config.LenderConfig
	plat           platform.Platform
	runner         ProcessRunner
	selfExe        string
	credentialsDir string
	stagger        time.Duration

	sem       chan struct{}
	staggerMu sync.Mutex
	lastStart time.Time
}

// LauncherOption configures a Launcher.
type LauncherOption func(*Launcher)

// WithProcessRunner overrides how processes start (intended for tests).
func WithProcessRunner(r ProcessRunner) LauncherOption {
	return func(l *Launcher) {
		if r != nil {
			l.runner = r
		}
	}
}

// WithSelfExecutable overrides the executable path written into mcp.json.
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
		runner:         ExecRunner{},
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
	return l.prepareLeaseWorkspaceForAgent(leaseID, private, true)
}

func (l *Launcher) prepareLeaseWorkspaceForAgent(leaseID string, private, linkClaudeCreds bool) (*LeaseWorkspace, error) {
	dir, err := l.plat.CreateEphemeralDir("agent-lend-" + sanitizeFilename(leaseID))
	if err != nil {
		return nil, fmt.Errorf("create ephemeral lease dir: %w", err)
	}
	if err := writeWorkspaceOwner(dir.Path); err != nil {
		_ = dir.Cleanup()
		return nil, fmt.Errorf("mark lease dir owner: %w", err)
	}
	if linkClaudeCreds {
		if err := l.linkCredentials(dir.Path); err != nil {
			_ = dir.Cleanup()
			return nil, err
		}
	}
	return &LeaseWorkspace{
		LeaseID: leaseID,
		Dir:     dir,
		Private: private,
	}, nil
}

// linkCredentials links (or copies) the lender's `.credentials.json` into
// dir, replacing any stale link. A missing source is not an error.
func (l *Launcher) linkCredentials(dir string) error {
	if l.credentialsDir == "" {
		return nil
	}
	src := filepath.Join(l.credentialsDir, credentialsFile)
	if info, err := os.Stat(src); err != nil || info.IsDir() {
		return nil
	}
	dst := filepath.Join(dir, credentialsFile)
	_ = os.Remove(dst)
	if err := linkOrCopyCredentials(src, dst, runtime.GOOS); err != nil {
		return fmt.Errorf("prepare credentials fallback: %w", err)
	}
	return nil
}

// unlinkCredentials removes the credentials link or copy from dir.
func unlinkCredentials(dir string) error {
	err := os.Remove(filepath.Join(dir, credentialsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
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

// AcquireSlot reserves one of max_concurrent_sessions for a session. The
// returned release is safe to call more than once.
func (l *Launcher) AcquireSlot() (func(), error) {
	select {
	case l.sem <- struct{}{}:
	default:
		return nil, ErrMaxSessionsReached
	}
	var once sync.Once
	return func() { once.Do(func() { <-l.sem }) }, nil
}

// StartTurn writes the session's config files and starts one headless turn,
// staggered to dodge Claude Code's .credentials.json refresh race.
func (l *Launcher) StartTurn(ctx context.Context, req TurnLaunch) (Process, error) {
	if req.Workspace == nil || req.Workspace.Dir == nil {
		return nil, errors.New("lease workspace must not be nil")
	}
	if req.Model != "" && !l.isModelAllowed(req.Model) {
		return nil, fmt.Errorf("%w: %q", ErrModelNotAllowed, req.Model)
	}
	spec, err := l.BuildTurnSpec(req)
	if err != nil {
		return nil, err
	}
	if err := l.waitStagger(ctx); err != nil {
		return nil, err
	}
	return l.runner.Start(ctx, spec)
}

// BuildTurnSpec writes mcp.json and settings.json into the lease workspace
// and builds the isolated headless ProcessSpec.
func (l *Launcher) BuildTurnSpec(req TurnLaunch) (ProcessSpec, error) {
	wsDir := req.Workspace.Dir.Path
	mcpPath := filepath.Join(wsDir, "mcp-"+sanitizeFilename(req.SessionID)+".json")
	settingsPath := filepath.Join(wsDir, "settings-"+sanitizeFilename(req.SessionID)+".json")

	if err := writeMCPConfig(mcpPath, l.selfExe); err != nil {
		return ProcessSpec{}, err
	}
	if err := writeClaudeSettings(settingsPath); err != nil {
		return ProcessSpec{}, err
	}
	// Private leases cannot skip prompt history here: with
	// CLAUDE_CODE_SKIP_PROMPT_HISTORY no session log is written and the next
	// turn's --resume finds no conversation. The log stays inside the lease
	// workspace, which is wiped when the lease ends.
	env := append(isolatedEnv(os.Environ(), wsDir, false),
		EnvIPCSecret+"="+req.IPCSecret,
		EnvMCPBridgeAddr+"="+req.MCPBridgeAddr,
	)
	return ProcessSpec{
		Path: l.claudeBinary(),
		Args: buildTurnArgs(mcpPath, settingsPath, req),
		Env:  env,
		Dir:  wsDir,
	}, nil
}

func (l *Launcher) claudeBinary() string {
	if l.cfg.ClaudeBinary != "" {
		return l.cfg.ClaudeBinary
	}
	return config.DefaultClaudeBinary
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

// isSafeModelName rejects leading dashes, whitespace, control characters, or
// unexpected punctuation so an untrusted borrower cannot inject CLI flags via
// `--model`.
func isSafeModelName(model string) bool {
	if model == "" || len(model) > 128 || strings.HasPrefix(model, "-") {
		return false
	}
	for _, r := range model {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-', r == ':', r == '/', r == '@':
		default:
			return false
		}
	}
	return true
}

func (l *Launcher) isModelAllowed(model string) bool {
	model = strings.TrimSpace(model)
	if !isSafeModelName(model) {
		return false
	}
	if len(l.cfg.AllowedModels) == 0 {
		return true
	}
	for _, allowed := range l.cfg.AllowedModels {
		if strings.EqualFold(strings.TrimSpace(allowed), model) {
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

func writeClaudeSettings(path string) error {
	settings := map[string]any{
		"permissions": map[string]any{
			"allow": protocol.PrefixedRemoteTools(),
		},
	}
	return config.WriteJSONAtomic(path, settings)
}

// isolatedEnv strips variables that could point Claude at the lender's own
// config or leak an earlier session's IPC endpoints, then adds isolation.
func isolatedEnv(baseEnv []string, configDir string, private bool) []string {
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
	}
	env := make([]string, 0, len(baseEnv)+10)
	for _, kv := range baseEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, drop := strip[strings.ToUpper(k)]; drop {
				continue
			}
		}
		env = append(env, kv)
	}
	env = append(env,
		"CLAUDE_CONFIG_DIR="+configDir,
		"CLAUDE_SECURESTORAGE_CONFIG_DIR=",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"CLAUDE_CODE_DISABLE_TERMINAL_TITLE=1",
		"MCP_TOOL_TIMEOUT=3600000",
		"CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT=0",
	)
	if private {
		env = append(env, "CLAUDE_CODE_SKIP_PROMPT_HISTORY=1")
	}
	return env
}

// headlessFlags are on every Claude run started for a borrower. Stream-json
// input carries no TUI, so `!` shell mode, `#` memory writes and Ctrl+G do
// not exist, and --disable-slash-commands refuses /logout, /login, /config
// and every other command (verified on Claude Code 2.1.339).
var headlessFlags = []string{
	"-p",
	"--input-format", "stream-json",
	"--output-format", "stream-json",
	"--verbose",
	"--disable-slash-commands",
	"--strict-mcp-config",
	"--setting-sources", "",
}

func buildTurnArgs(mcpPath, settingsPath string, req TurnLaunch) []string {
	args := append([]string(nil), headlessFlags...)
	args = append(args,
		"--include-partial-messages",
		"--tools", ClaudeBuiltinToolsFlag,
		"--mcp-config", mcpPath,
		"--settings", settingsPath,
		"--allowedTools", strings.Join(protocol.PrefixedRemoteTools(), ","),
	)
	if promptCtx := buildSystemPromptContext(req.Workdir, req.SystemPromptContext); promptCtx != "" {
		args = append(args, "--append-system-prompt", promptCtx)
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.Resume {
		args = append(args, "--resume", req.ClaudeSessionID)
	} else {
		args = append(args, "--session-id", req.ClaudeSessionID)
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
