package adapters

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
)

const (
	// codexMinVersion is the release the lockdown was verified against.
	codexMinVersion   = "0.175.0"
	codexProbeTimeout = 60 * time.Second
)

// codexDisabledFeatures turns off every [features] entry that gives the model
// a tool on the lender's machine or loads lender-side extensions.
var codexDisabledFeatures = []string{
	"shell_tool",
	"unified_exec",
	"code_mode_host",
	"view_image",
	"image_generation",
	"sleep_tool",
	"goals",
	"apps",
	"plugins",
	"browser_use",
	"browser_use_external",
	"in_app_browser",
	"computer_use",
	"tool_suggest",
	"hooks",
	"memories",
	"skill_mcp_dependency_install",
	"workspace_dependencies",
}

// codexResourceTools are Codex's built-in MCP resource readers. They only
// reach configured MCP servers, and `remote` is the only one.
var codexResourceTools = map[string]bool{
	"list_mcp_resources":          true,
	"list_mcp_resource_templates": true,
	"read_mcp_resource":           true,
}

// Codex adapts the OpenAI Codex CLI.
type Codex struct {
	// Binary is the codex executable name or path.
	Binary string
	// LenderHome is the lender's CODEX_HOME; empty means $CODEX_HOME or ~/.codex.
	LenderHome string
	// PollInterval sets how often rollout files are read for telemetry.
	PollInterval time.Duration

	goos         string
	run          runner
	skipSelfTest bool
}

// NewCodex returns the Codex adapter with production defaults.
func NewCodex() *Codex {
	return &Codex{Binary: "codex", PollInterval: time.Second, goos: runtime.GOOS, run: execRun}
}

func (c *Codex) Name() string       { return "codex" }
func (c *Codex) Aliases() []string  { return nil }
func (c *Codex) Experimental() bool { return false }

// Limits: Codex reports 5h and weekly windows only for ChatGPT-plan logins;
// with an API key both are nil. Codex reports no cost.
func (c *Codex) Limits() QuotaCapabilities {
	return QuotaCapabilities{FiveHourPct: true, WeeklyPct: true, Tokens: true, Turns: true}
}

func (c *Codex) lenderHome() (string, error) {
	if c.LenderHome != "" {
		return c.LenderHome, nil
	}
	if v := os.Getenv("CODEX_HOME"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	return filepath.Join(home, ".codex"), nil
}

// Detect checks the codex binary, its version and the file-based login.
func (c *Codex) Detect(ctx context.Context) DetectResult {
	res := DetectResult{Agent: c.Name()}
	bin, err := resolveBinary(c.Binary)
	if err != nil {
		res.Problem = "codex is not installed or not on PATH"
		return res
	}
	res.Binary = bin
	out, err := c.run(ctx, runRequest{Name: bin, Args: []string{"--version"}, Timeout: 15 * time.Second})
	if err != nil {
		res.CheckFailed = true
		res.Problem = fmt.Sprintf("codex --version failed: %v", err)
		return res
	}
	res.Version = parseVersion(out)
	if !versionAtLeast(res.Version, codexMinVersion) {
		res.ChatProblem = fmt.Sprintf("codex %s is older than %s, the version agent-lend's lockdown was verified against; run `codex update`", res.Version, codexMinVersion)
	}
	home, err := c.lenderHome()
	if err != nil {
		res.Problem = err.Error()
		return res
	}
	data, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		res.Problem = "Codex is not signed in with file storage; run `codex login` (credentials kept only in the OS keyring can't be lent)"
		return res
	}
	defer clear(data)
	if codexAccount(data) == "" {
		res.Problem = "Codex auth.json has no account or API key; run `codex login` again"
		return res
	}
	res.AuthOK = true
	var login struct {
		Tokens struct {
			AccessToken string `json:"access_token"`
		} `json:"tokens"`
	}
	if json.Unmarshal(data, &login) != nil || login.Tokens.AccessToken == "" {
		res.ProxyProblem = "native Codex borrowing requires a ChatGPT login"
	}
	if _, err := os.Stat(filepath.Join(home, "models_cache.json")); err != nil && res.ChatProblem == "" {
		res.ChatProblem = "Codex has no cached model catalog yet; run `codex` once, then try again"
	}
	return res
}

// Prepare builds a private CODEX_HOME with a link to the lender's auth.json,
// a locked model catalog and a config.toml whose only tools come from the
// `remote` MCP server. It then checks the lockdown with Codex itself.
func (c *Codex) Prepare(ctx context.Context, opts PrepareOpts) (*LaunchSpec, error) {
	if opts.SelfExe == "" {
		return nil, errors.New("PrepareOpts.SelfExe must be set")
	}
	bin, err := resolveBinary(c.Binary)
	if err != nil {
		return nil, fmt.Errorf("codex is not installed: %w", err)
	}
	lenderHome, err := c.lenderHome()
	if err != nil {
		return nil, err
	}
	authSrc := filepath.Join(lenderHome, "auth.json")
	authOrig, err := os.ReadFile(authSrc)
	if err != nil {
		return nil, fmt.Errorf("read Codex credentials: %w", err)
	}
	catalogRaw, err := os.ReadFile(filepath.Join(lenderHome, "models_cache.json"))
	if err != nil {
		return nil, fmt.Errorf("read Codex model catalog (run `codex` once to create it): %w", err)
	}
	catalog, err := lockCodexCatalog(catalogRaw)
	if err != nil {
		return nil, err
	}

	dir, err := newSessionDir(opts.Dirs, c.Name(), opts.SessionID)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = dir.Cleanup()
		}
	}()

	codexHome := filepath.Join(dir.Path, "home")
	cwd := filepath.Join(dir.Path, "cwd")
	if err := mkdirsPrivate(codexHome, cwd); err != nil {
		return nil, err
	}
	authDst := filepath.Join(codexHome, "auth.json")
	if err := linkOrCopy(authSrc, authDst, c.goos); err != nil {
		return nil, fmt.Errorf("link Codex credentials: %w", err)
	}
	catalogPath := filepath.Join(codexHome, "catalog.json")
	if err := writePrivate(catalogPath, catalog); err != nil {
		return nil, err
	}

	env := buildEnv(opts.BaseEnv, func(name string) bool {
		return name == "CODEX_HOME" || isAgentLendVar(name)
	}, append([]string{"CODEX_HOME=" + codexHome}, opts.IPCEnv...)...)

	base := renderCodexConfig(catalogPath, agentInstructions(opts))
	configPath := filepath.Join(codexHome, "config.toml")
	if err := writePrivate(configPath, []byte(base)); err != nil {
		return nil, err
	}
	if !c.skipSelfTest {
		if err := c.selfTest(ctx, bin, env, cwd); err != nil {
			return nil, err
		}
	}
	if err := writePrivate(configPath, []byte(base+renderCodexMCP(opts.SelfExe))); err != nil {
		return nil, err
	}

	wb := codexAuthWriteBack{src: authSrc, eph: authDst, orig: authOrig, origHash: sha256.Sum256(authOrig)}
	var once sync.Once
	var cleanupErr error
	model := opts.Model
	spec := &LaunchSpec{
		Command:      bin,
		Env:          env,
		Dir:          cwd,
		EphemeralDir: dir.Path,
		telemetryDir: codexHome,
		Cleanup: func() error {
			once.Do(func() {
				cleanupErr = errors.Join(wb.run(), dir.Cleanup())
			})
			return cleanupErr
		},
		turnArgs: func(prompt, resumeID string) ([]string, error) {
			return codexTurnArgs(prompt, resumeID, model), nil
		},
		newParser: func() ExecStreamParser { return &codexParser{} },
	}
	ok = true
	return spec, nil
}

func codexTurnArgs(prompt, resumeID, model string) []string {
	args := []string{"exec"}
	if resumeID != "" {
		args = append(args, "resume")
	}
	args = append(args, "--json", "--strict-config", "--skip-git-repo-check")
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, "--")
	if resumeID != "" {
		args = append(args, resumeID)
	}
	return append(args, prompt)
}

// renderCodexConfig renders config.toml without the MCP server, which is
// the form the self-test checks.
func renderCodexConfig(catalogPath, instructions string) string {
	var b strings.Builder
	b.WriteString("# Written by agent-lend for one lease session.\n")
	fmt.Fprintf(&b, "model_catalog_json = %s\n", tomlString(catalogPath))
	b.WriteString("sandbox_mode = \"read-only\"\n")
	b.WriteString("approval_policy = \"never\"\n")
	b.WriteString("web_search = \"disabled\"\n")
	b.WriteString("cli_auth_credentials_store = \"file\"\n")
	b.WriteString("project_doc_max_bytes = 0\n")
	fmt.Fprintf(&b, "developer_instructions = %s\n", tomlString(instructions))
	b.WriteString("\n[history]\npersistence = \"none\"\n")
	b.WriteString("\n[agents]\nenabled = false\n")
	b.WriteString("\n[skills]\ninclude_instructions = false\n")
	b.WriteString("\n[skills.bundled]\nenabled = false\n")
	b.WriteString("\n[tools.experimental_request_user_input]\nenabled = false\n")
	b.WriteString("\n[features]\n")
	for _, f := range codexDisabledFeatures {
		fmt.Fprintf(&b, "%s = false\n", f)
	}
	return b.String()
}

// renderCodexMCP renders the `remote` MCP server. Only the IPC variables are
// forwarded to it; Codex drops the rest of the environment.
func renderCodexMCP(selfExe string) string {
	var b strings.Builder
	b.WriteString("\n[mcp_servers.remote]\n")
	fmt.Fprintf(&b, "command = %s\n", tomlString(selfExe))
	b.WriteString("args = [\"_mcp-bridge\"]\n")
	fmt.Fprintf(&b, "env_vars = %s\n", tomlStringArray([]string{"AGENT_LEND_IPC_SECRET", "AGENT_LEND_MCP_ADDR"}))
	b.WriteString("required = true\n")
	b.WriteString("startup_timeout_sec = 30\n")
	b.WriteString("tool_timeout_sec = 3600\n")
	// approval_policy "never" would otherwise reject every MCP call.
	b.WriteString("default_tools_approval_mode = \"approve\"\n")
	return b.String()
}

// lockCodexCatalog rewrites the lender's cached model catalog so no model
// advertises apply_patch, sub-agents, web search, the node REPL or code mode.
// Unknown fields are kept as they are.
func lockCodexCatalog(raw []byte) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse Codex model catalog: %w", err)
	}
	var models []map[string]any
	if err := json.Unmarshal(doc["models"], &models); err != nil {
		return nil, fmt.Errorf("parse Codex model catalog models: %w", err)
	}
	if len(models) == 0 {
		return nil, errors.New("codex model catalog lists no models")
	}
	for _, m := range models {
		m["apply_patch_tool_type"] = nil
		m["multi_agent_version"] = nil
		m["experimental_supported_tools"] = []string{}
		m["supports_search_tool"] = false
		m["node_repl_disabled"] = true
		delete(m, "tool_mode")
	}
	return json.Marshal(map[string]any{"models": models})
}

// selfTest renders the model's tool list with `codex debug prompt-input`
// (no model call) and fails unless the lockdown holds. A control render with
// request_user_input re-enabled must list it, which proves the renderer still
// reports tools and an empty list is not a false pass.
func (c *Codex) selfTest(ctx context.Context, bin string, env []string, cwd string) error {
	render := func(enabled string) ([]string, error) {
		out, err := c.run(ctx, runRequest{
			Name:    bin,
			Args:    []string{"debug", "prompt-input", "-c", "tools.experimental_request_user_input.enabled=" + enabled, "--", "agent-lend lockdown check"},
			Env:     env,
			Dir:     cwd,
			Timeout: codexProbeTimeout,
		})
		if err != nil {
			return nil, err
		}
		return codexPromptTools(out)
	}
	control, err := render("true")
	if err != nil {
		return fmt.Errorf("codex lockdown self-test: %w", err)
	}
	if !containsString(control, "functions.request_user_input") {
		return fmt.Errorf("codex lockdown self-test: control render listed %v, not request_user_input; this Codex version reports tools differently, so the lockdown can't be checked", control)
	}
	locked, err := render("false")
	if err != nil {
		return fmt.Errorf("codex lockdown self-test: %w", err)
	}
	if bad := codexDisallowedTools(locked); len(bad) > 0 {
		return fmt.Errorf("codex lockdown self-test: Codex still offers built-in tools %v; refusing to launch", bad)
	}
	return nil
}

// codexPromptTools lists the tools in `codex debug prompt-input` output as
// "namespace.name".
func codexPromptTools(out []byte) ([]string, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(out, &items); err != nil {
		return nil, fmt.Errorf("parse prompt-input output: %w", err)
	}
	type tool struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Tools []tool `json:"tools"`
	}
	var names []string
	var walk func(ns string, list []tool)
	walk = func(ns string, list []tool) {
		for _, t := range list {
			if t.Type == "namespace" {
				walk(t.Name, t.Tools)
				continue
			}
			names = append(names, ns+"."+t.Name)
		}
	}
	for _, raw := range items {
		var it struct {
			Type  string `json:"type"`
			Tools []tool `json:"tools"`
		}
		if json.Unmarshal(raw, &it) == nil && it.Type == "additional_tools" {
			walk("", it.Tools)
		}
	}
	return names, nil
}

// codexDisallowedTools returns every tool other than the `remote` server's
// tools and the three MCP resource readers.
func codexDisallowedTools(names []string) []string {
	var bad []string
	for _, n := range names {
		ns, name, _ := strings.Cut(n, ".")
		if ns == "mcp__"+remoteServer || codexResourceTools[name] {
			continue
		}
		bad = append(bad, n)
	}
	return bad
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// codexAuthWriteBack copies a refreshed auth.json back to the lender.
//
// Codex refreshes OAuth tokens by rewriting auth.json. If it replaced the
// session's symlink with a regular file (or on Windows, where it is a copy),
// a rotated refresh token would otherwise be lost and the lender logged out.
type codexAuthWriteBack struct {
	src      string
	eph      string
	orig     []byte
	origHash [sha256.Size]byte
}

// run writes back only when the session file is valid JSON for the same
// account and the lender's file is unchanged since Prepare, so a lender
// re-login during the lease is never overwritten. A skipped write-back is
// not an error.
func (w codexAuthWriteBack) run() error {
	info, err := os.Lstat(w.eph)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	data, err := os.ReadFile(w.eph)
	if err != nil || bytes.Equal(data, w.orig) {
		return nil
	}
	if !json.Valid(data) {
		return nil
	}
	acct := codexAccount(data)
	if acct == "" || acct != codexAccount(w.orig) {
		return nil
	}
	target, err := filepath.EvalSymlinks(w.src)
	if err != nil {
		return nil
	}
	current, err := os.ReadFile(target)
	if err != nil || sha256.Sum256(current) != w.origHash {
		return nil
	}
	if err := config.WriteSecretFileAtomic(target, data); err != nil {
		return fmt.Errorf("write refreshed Codex credentials back: %w", err)
	}
	return nil
}

// codexAccount identifies the login in an auth.json: the ChatGPT account id,
// or a hash of the API key in API-key mode. It returns "" when neither is set.
func codexAccount(data []byte) string {
	var a struct {
		APIKey string `json:"OPENAI_API_KEY"`
		Tokens *struct {
			AccountID string `json:"account_id"`
		} `json:"tokens"`
	}
	if json.Unmarshal(data, &a) != nil {
		return ""
	}
	if a.Tokens != nil && a.Tokens.AccountID != "" {
		return "account:" + a.Tokens.AccountID
	}
	if a.APIKey != "" {
		sum := sha256.Sum256([]byte(a.APIKey))
		return fmt.Sprintf("key:%x", sum[:8])
	}
	return ""
}
