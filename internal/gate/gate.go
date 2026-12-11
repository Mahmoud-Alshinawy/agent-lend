package gate

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// Mode controls how the borrower security gate approves commands and sensitive writes.
type Mode string

const (
	// ModeAsk prompts the borrower via a native OS dialog for every command and sensitive write.
	ModeAsk Mode = "ask"
	// ModeAllowlist auto-approves commands whose AST/argv match configured prefixes and prompts otherwise.
	ModeAllowlist Mode = "allowlist"
	// ModeAuto auto-approves commands and writes within allowed roots (still enforces root & sensitive-path boundaries).
	ModeAuto Mode = "auto"
)

// ParseMode validates and normalizes an approval mode string.
func ParseMode(s string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(s))) {
	case "", ModeAsk:
		return ModeAsk, nil
	case ModeAllowlist:
		return ModeAllowlist, nil
	case ModeAuto:
		return ModeAuto, nil
	default:
		return "", fmt.Errorf("invalid approval mode %q (want ask, allowlist, or auto)", s)
	}
}

// Config configures a borrower Gate instance.
type Config struct {
	// ProjectDir is the primary project directory (required).
	ProjectDir string
	// AllowDirs are additional directories the borrower explicitly permits.
	AllowDirs []string
	// Mode controls approval behavior (defaults to ModeAsk).
	Mode Mode
	// AllowedPrefixes are initial command prefixes allowed in ModeAllowlist.
	AllowedPrefixes []string
	// Approver displays native OS approval popups. Defaults to platform.New().
	Approver platform.Approver
	// AuditLogPath overrides the default audit log file path (config.Paths.AuditLogPath()).
	AuditLogPath string
	// AllowLocalhostFetch permits web_fetch to access localhost/private IPs without prompting.
	AllowLocalhostFetch bool

	// Optional overrides primarily used for deterministic cross-platform tests.
	HomeDir  string
	AppPaths *config.Paths
	GOOS     string
}

// Gate enforces the borrower's local filesystem, command, web_fetch, and audit security boundary.
type Gate struct {
	fs                  *fsPolicy
	mode                Mode
	goos                string
	approver            platform.Approver
	audit               *AuditLogger
	allowLocalhostFetch bool

	prefixMu        sync.RWMutex
	allowedPrefixes [][]string
	sessionPrefixes [][]string
}

// New constructs a Gate anchored on ProjectDir and AllowDirs with an open audit log.
func New(cfg Config) (*Gate, error) {
	if strings.TrimSpace(cfg.ProjectDir) == "" {
		return nil, errors.New("gate: project directory is required")
	}
	mode, err := ParseMode(string(cfg.Mode))
	if err != nil {
		return nil, fmt.Errorf("gate: %w", err)
	}

	goos := cfg.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}

	homeDir := cfg.HomeDir
	if homeDir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			homeDir = h
		}
	}

	var appPaths config.Paths
	if cfg.AppPaths != nil {
		appPaths = *cfg.AppPaths
	} else if resolved, err := config.ResolvePaths(); err == nil {
		appPaths = resolved
	}

	fsp, err := newFSPolicy(cfg.ProjectDir, cfg.AllowDirs, homeDir, appPaths, goos)
	if err != nil {
		return nil, fmt.Errorf("gate: %w", err)
	}

	auditPath := cfg.AuditLogPath
	if auditPath == "" && appPaths.DataDir != "" {
		auditPath = appPaths.AuditLogPath()
	}

	var auditLogger *AuditLogger
	if auditPath != "" {
		auditLogger, err = NewAuditLogger(auditPath)
		if err != nil {
			_ = fsp.Close()
			return nil, fmt.Errorf("gate: open audit log: %w", err)
		}
	}

	approver := cfg.Approver
	if approver == nil {
		approver = platform.New()
	}

	g := &Gate{
		fs:                  fsp,
		mode:                mode,
		goos:                goos,
		approver:            approver,
		audit:               auditLogger,
		allowLocalhostFetch: cfg.AllowLocalhostFetch,
	}
	for _, p := range cfg.AllowedPrefixes {
		g.AddAllowedPrefix(p)
	}
	return g, nil
}

// Close releases all open os.Root handles and closes the audit log.
func (g *Gate) Close() error {
	if g == nil {
		return nil
	}
	var errs []error
	if g.fs != nil {
		if err := g.fs.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if g.audit != nil {
		if err := g.audit.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ProjectDir returns the canonical absolute path of the primary project root.
func (g *Gate) ProjectDir() string {
	return g.fs.projectDir
}

// Mode returns the current approval mode.
func (g *Gate) Mode() Mode {
	g.prefixMu.RLock()
	defer g.prefixMu.RUnlock()
	return g.mode
}

// SetMode changes the borrower approval mode dynamically for this session.
func (g *Gate) SetMode(mode Mode) error {
	m, err := ParseMode(string(mode))
	if err != nil {
		return err
	}
	g.prefixMu.Lock()
	g.mode = m
	g.prefixMu.Unlock()
	return nil
}

// AllowLocalhostFetch reports whether localhost/private-network web_fetch is enabled without prompting.
func (g *Gate) AllowLocalhostFetch() bool {
	return g.allowLocalhostFetch
}

// AddAllowedPrefix adds a command prefix to the session-only in-memory allowlist.
func (g *Gate) AddAllowedPrefix(prefix string) {
	tokens := splitPrefixTokens(prefix)
	if len(tokens) == 0 {
		return
	}
	g.prefixMu.Lock()
	defer g.prefixMu.Unlock()
	g.allowedPrefixes = appendUniqueTokens(g.allowedPrefixes, tokens)
}

func (g *Gate) addSessionPrefix(prefix string) {
	tokens := splitPrefixTokens(prefix)
	if len(tokens) == 0 {
		return
	}
	g.prefixMu.Lock()
	defer g.prefixMu.Unlock()
	g.sessionPrefixes = appendUniqueTokens(g.sessionPrefixes, tokens)
	g.allowedPrefixes = appendUniqueTokens(g.allowedPrefixes, tokens)
}

func appendUniqueTokens(list [][]string, tokens []string) [][]string {
	for _, existing := range list {
		if slices.Equal(existing, tokens) {
			return list
		}
	}
	return append(list, tokens)
}

// AllowedPrefixes returns a snapshot of the active allowed command prefixes for the current mode.
func (g *Gate) AllowedPrefixes() [][]string {
	g.prefixMu.RLock()
	defer g.prefixMu.RUnlock()
	src := g.allowedPrefixes
	if g.mode == ModeAsk {
		src = g.sessionPrefixes
	}
	out := make([][]string, len(src))
	for i, p := range src {
		cp := make([]string, len(p))
		copy(cp, p)
		out[i] = cp
	}
	return out
}

// Audit records an entry to the append-only local audit log (safe no-op if logging is disabled).
func (g *Gate) Audit(entry AuditEntry) {
	if g == nil || g.audit == nil {
		return
	}
	if entry.Mode == "" {
		entry.Mode = string(g.Mode())
	}
	_ = g.audit.Log(entry)
}
