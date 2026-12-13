package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

const (
	// agyMinVersion added `agy usage`, which Prepare uses to check the login.
	agyMinVersion   = "1.5.22"
	agyProbeTimeout = 30 * time.Second
	agyHookTimeout  = 10 // seconds
)

// agyDeniedPermissions blocks each built-in permission category. Deny beats
// allow in Antigravity, so `mcp(remote/*)` stays usable.
var agyDeniedPermissions = []string{
	"read_file(*)",
	"write_file(*)",
	"command(*)",
	"read_url(*)",
	"execute_url(*)",
	"unsandboxed(*)",
}

// Antigravity adapts the Google Antigravity CLI (`agy`).
//
// It is experimental: many built-in tools fall outside Antigravity's
// permission categories, and only the PreToolUse hook blocks them. Workspace
// hooks fail open if the hook crashes or times out, so the lockdown can't be
// proven. Registry.Resolve refuses it unless the lender opts in.
type Antigravity struct {
	// Binary is the agy executable name or path.
	Binary string
	// TurnPollInterval is how often `agy usage` is read while a turn runs;
	// IdlePollInterval between turns, so a paused lease sees its reset.
	TurnPollInterval time.Duration
	IdlePollInterval time.Duration
	// Logf reports quota polls that failed; nil discards them.
	Logf func(format string, args ...any)

	goos string
	run  runner
	// followUpDelay overrides the package default in tests.
	followUpDelay time.Duration
}

// NewAntigravity returns the Antigravity adapter with production defaults.
func NewAntigravity() *Antigravity {
	return &Antigravity{
		Binary:           "agy",
		TurnPollInterval: 30 * time.Second,
		IdlePollInterval: 5 * time.Minute,
		goos:             runtime.GOOS,
		run:              execRun,
	}
}

func (a *Antigravity) Name() string       { return "agy" }
func (a *Antigravity) Aliases() []string  { return []string{"antigravity"} }
func (a *Antigravity) Experimental() bool { return true }

// Limits: `agy usage` reports a 5-hour and a weekly window per model group,
// so the lender reserve and % caps apply as for Claude. Antigravity reports
// no cost. Turns, counted by the hook, are a backstop only.
func (a *Antigravity) Limits() QuotaCapabilities {
	return QuotaCapabilities{FiveHourPct: true, WeeklyPct: true, Turns: true}
}

// Detect checks the agy binary and that its keyring login still works when
// HOME points at an empty directory, as it does during a lease.
func (a *Antigravity) Detect(ctx context.Context) DetectResult {
	res := DetectResult{Agent: a.Name(), Experimental: true}
	bin, err := resolveBinary(a.Binary)
	if err != nil {
		res.Problem = "agy is not installed or not on PATH"
		return res
	}
	res.Binary = bin
	out, err := a.run(ctx, runRequest{Name: bin, Args: []string{"--version"}, Timeout: 15 * time.Second})
	if err != nil {
		res.CheckFailed = true
		res.Problem = fmt.Sprintf("agy --version failed: %v", err)
		return res
	}
	res.Version = parseVersion(out)
	if !versionAtLeast(res.Version, agyMinVersion) {
		res.CheckFailed = true
		res.Problem = fmt.Sprintf("agy %s is older than %s; run `agy update`", res.Version, agyMinVersion)
		return res
	}
	home, err := os.MkdirTemp("", leaseDirPrefix+"agy-detect-*")
	if err != nil {
		res.Problem = err.Error()
		return res
	}
	defer func() { _ = os.RemoveAll(home) }()
	if err := a.checkLogin(ctx, bin, a.isolatedEnv(nil, home, nil), home); err != nil {
		res.Problem = err.Error()
		return res
	}
	res.AuthOK = true
	return res
}

// isolatedEnv points HOME (and USERPROFILE on Windows) at home, so the
// lender's global MCP servers, plugins, hooks and settings never load.
func (a *Antigravity) isolatedEnv(base []string, home string, ipc []string) []string {
	add := []string{"HOME=" + home}
	if a.goos == "windows" {
		add = append(add, "USERPROFILE="+home)
	}
	return buildEnv(base, func(name string) bool {
		return name == "HOME" || name == "USERPROFILE" || isAgentLendVar(name)
	}, append(add, ipc...)...)
}

// checkLogin runs `agy usage`, which fails fast when signed out. A signed-out
// `agy -p` would instead wait a minute for a pasted authorization code.
func (a *Antigravity) checkLogin(ctx context.Context, bin string, env []string, dir string) error {
	if _, err := a.run(ctx, runRequest{Name: bin, Args: []string{"usage", "--json"}, Env: env, Dir: dir, Timeout: agyProbeTimeout}); err != nil {
		return fmt.Errorf("agy can't reach its keyring login with HOME redirected for the lease (sign in with `agy`, then retry): %w", err)
	}
	return nil
}

// Prepare builds an empty workspace with the `remote` MCP server, the
// agent-lend hooks and a session-only settings file, under a redirected HOME.
func (a *Antigravity) Prepare(ctx context.Context, opts PrepareOpts) (*LaunchSpec, error) {
	if opts.SelfExe == "" {
		return nil, errors.New("PrepareOpts.SelfExe must be set")
	}
	bin, err := resolveBinary(a.Binary)
	if err != nil {
		return nil, fmt.Errorf("agy is not installed: %w", err)
	}
	dir, err := newSessionDir(opts.Dirs, a.Name(), opts.SessionID)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = dir.Cleanup()
		}
	}()

	home := filepath.Join(dir.Path, "home")
	ws := filepath.Join(dir.Path, "workspace")
	agentsDir := filepath.Join(ws, ".agents")
	if err := mkdirsPrivate(home, agentsDir); err != nil {
		return nil, err
	}
	if err := writeJSONPrivate(filepath.Join(agentsDir, "mcp_config.json"), agyMCPConfig(opts.SelfExe)); err != nil {
		return nil, err
	}
	if err := writeJSONPrivate(filepath.Join(agentsDir, "hooks.json"), agyHooksConfig(hookCommand(opts.SelfExe, "_agy-hook", a.goos))); err != nil {
		return nil, err
	}
	settingsPath := filepath.Join(dir.Path, "settings.json")
	if err := writeJSONPrivate(settingsPath, agySettings()); err != nil {
		return nil, err
	}

	env := a.isolatedEnv(opts.BaseEnv, home, opts.IPCEnv)
	if err := a.checkLogin(ctx, bin, env, ws); err != nil {
		return nil, err
	}

	instructions := agentInstructions(opts)
	model := opts.Model
	family := a.modelFamily(ctx, bin, env, ws, model)
	signal := newTurnSignal()
	var once sync.Once
	var cleanupErr error
	spec := &LaunchSpec{
		Command:      bin,
		Env:          env,
		Dir:          ws,
		EphemeralDir: dir.Path,
		Cleanup: func() error {
			once.Do(func() { cleanupErr = dir.Cleanup() })
			return cleanupErr
		},
		turnArgs: func(prompt, resumeID string) ([]string, error) {
			return agyTurnArgs(prompt, resumeID, model, settingsPath, instructions), nil
		},
		newParser:  func() ExecStreamParser { return &agyParser{turns: signal} },
		turns:      signal,
		quotaModel: family,
	}
	ok = true
	return spec, nil
}

// agyTurnArgs builds a print-mode turn. The prompt is attached to --print
// with "=", so text starting with "-" can't be read as a flag. Antigravity
// has no instructions flag, so the first turn's prompt carries them.
func agyTurnArgs(prompt, resumeID, model, settingsPath, instructions string) []string {
	if resumeID == "" {
		prompt = instructions + "\n\n---\n\n" + prompt
	}
	args := []string{
		"--print=" + prompt,
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--settings", settingsPath,
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if resumeID != "" {
		args = append(args, "--conversation", resumeID)
	}
	return args
}

func agyMCPConfig(selfExe string) map[string]any {
	return map[string]any{
		"mcpServers": map[string]any{
			remoteServer: map[string]any{
				"command":        selfExe,
				"args":           []string{"_mcp-bridge"},
				"timeoutSeconds": 3600,
			},
		},
	}
}

// agyHooksConfig routes every tool call, model call and stop through
// `agent-lend _agy-hook`. PreInvocation counts turns and can end the run
// when the lease is paused or revoked.
func agyHooksConfig(command string) map[string]any {
	handler := []map[string]any{{"type": "command", "command": command, "timeout": agyHookTimeout}}
	grouped := []map[string]any{{"matcher": "*", "hooks": handler}}
	return map[string]any{
		"agent-lend": map[string]any{
			"PreToolUse":    grouped,
			"PostToolUse":   grouped,
			"PreInvocation": handler,
			"Stop":          handler,
		},
	}
}

func agySettings() map[string]any {
	return map[string]any{
		"toolPermission": "request-review",
		"permissions": map[string]any{
			"allow": []string{"mcp(" + remoteServer + "/*)"},
			"deny":  agyDeniedPermissions,
		},
	}
}

// agyParser turns `agy -p --output-format stream-json` output into ExecEvents.
type agyParser struct {
	turns          *turnSignal
	conversationID string
	announced      map[int]bool
	done           TelemetrySample // totals from finished turns
	turnIn         int64
	turnOut        int64
}

type agyUsage struct {
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
}

type agyStreamLine struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepUpdate     *struct {
		ConversationID string `json:"conversation_id"`
		StepIndex      int    `json:"step_index"`
		State          string `json:"state"`
		StepType       string `json:"step_type"`
		ToolName       string `json:"tool_name"`
		TextDelta      string `json:"text_delta"`
		ToolInfo       *struct {
			Name       string          `json:"name"`
			Parameters json.RawMessage `json:"parameters"`
			Output     json.RawMessage `json:"output"`
			Error      *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"tool_info"`
	} `json:"step_update"`
	Result *struct {
		ConversationID string          `json:"conversation_id"`
		Status         string          `json:"status"`
		Error          json.RawMessage `json:"error"`
		Usage          *agyUsage       `json:"usage"`
	} `json:"result"`
}

func (p *agyParser) Parse(line []byte) []ExecEvent {
	p.turns.start()
	var ev agyStreamLine
	if json.Unmarshal(bytes.TrimSpace(line), &ev) != nil {
		return nil
	}
	if ev.ConversationID != "" {
		p.conversationID = ev.ConversationID
	}
	switch ev.Event {
	case "step_update":
		return p.step(ev)
	case "result":
		return p.result(ev)
	}
	return nil
}

func (p *agyParser) step(ev agyStreamLine) []ExecEvent {
	su := ev.StepUpdate
	if su == nil {
		return nil
	}
	if su.ConversationID != "" {
		p.conversationID = su.ConversationID
	}
	if su.StepType != "tool" && su.ToolName == "" {
		if su.TextDelta != "" && (su.StepType == "agent_response" || su.StepType == "") {
			return []ExecEvent{{Kind: EventTextDelta, Text: su.TextDelta}}
		}
		return nil
	}
	name := su.ToolName
	if su.ToolInfo != nil && su.ToolInfo.Name != "" {
		name = su.ToolInfo.Name
	}
	if p.announced == nil {
		p.announced = make(map[int]bool)
	}
	var out []ExecEvent
	if !p.announced[su.StepIndex] {
		p.announced[su.StepIndex] = true
		var params json.RawMessage
		if su.ToolInfo != nil {
			params = su.ToolInfo.Parameters
		}
		out = append(out, ExecEvent{Kind: EventToolCall, ToolName: name, ToolBrief: briefArgs(params)})
	}
	if su.State == "DONE" && su.ToolInfo != nil {
		if su.ToolInfo.Error != nil {
			out = append(out, ExecEvent{Kind: EventToolResult, ToolName: name, IsError: true, ToolBrief: briefText(su.ToolInfo.Error.Message)})
		} else {
			out = append(out, ExecEvent{Kind: EventToolResult, ToolName: name, ToolBrief: briefResult(string(su.ToolInfo.Output))})
		}
	}
	return out
}

func (p *agyParser) result(ev agyStreamLine) []ExecEvent {
	r := ev.Result
	if r == nil {
		return nil
	}
	if r.ConversationID != "" {
		p.conversationID = r.ConversationID
	}
	var out []ExecEvent
	if r.Usage != nil {
		// usage is cumulative within one process; earlier turns ran in
		// earlier processes, so their totals are added from p.done.
		p.turnIn, p.turnOut = r.Usage.Input, r.Usage.Output
		s := TelemetrySample{
			InputTokens:  p.done.InputTokens + p.turnIn,
			OutputTokens: p.done.OutputTokens + p.turnOut,
			Turns:        p.done.Turns + 1,
		}
		out = append(out, ExecEvent{Kind: EventUsage, Sample: &s})
	}
	if r.Status != "" && r.Status != "SUCCESS" {
		out = append(out, ExecEvent{Kind: EventError, Text: agyErrorText(r.Status, r.Error)})
	}
	return out
}

func agyErrorText(status string, raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return s
	}
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Message != "" {
		return e.Message
	}
	return "agy run ended with status " + status
}

func (p *agyParser) Finish() []ExecEvent {
	p.turns.end()
	p.done.InputTokens += p.turnIn
	p.done.OutputTokens += p.turnOut
	p.done.Turns++
	p.turnIn, p.turnOut = 0, 0
	p.announced = nil
	return []ExecEvent{{Kind: EventTurnEnd, SessionID: p.conversationID}}
}
