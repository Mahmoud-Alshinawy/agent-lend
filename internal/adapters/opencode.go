package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// opencodeMinVersion is the release the lockdown was verified against.
	// OpenCode 1.x uses a different config format.
	opencodeMinVersion = "2.5.0"
	opencodeCmdTimeout = 60 * time.Second
)

// OpenCode adapts the OpenCode CLI (v2).
type OpenCode struct {
	// Binary is the opencode executable name or path.
	Binary string
	// PollInterval sets how often `opencode stats` is read for telemetry.
	PollInterval time.Duration

	goos string
	run  runner
	// lenderEnv is the environment for commands that read the lender's own
	// credentials; nil means os.Environ().
	lenderEnv []string
}

// NewOpenCode returns the OpenCode adapter with production defaults.
func NewOpenCode() *OpenCode {
	return &OpenCode{Binary: "opencode", PollInterval: 15 * time.Second, goos: runtime.GOOS, run: execRun}
}

func (o *OpenCode) Name() string       { return "opencode" }
func (o *OpenCode) Aliases() []string  { return nil }
func (o *OpenCode) Experimental() bool { return false }

// Limits: OpenCode has no 5h or weekly windows. Cost comes from OpenCode's
// price list and is missing for models it has no price for.
func (o *OpenCode) Limits() QuotaCapabilities {
	return QuotaCapabilities{USD: true, Tokens: true, Turns: true}
}

// opencodeCredential is one entry of `opencode auth export`.
type opencodeCredential struct {
	ID            string `json:"id"`
	IntegrationID string `json:"integrationID"`
	Label         string `json:"label"`
	Active        bool   `json:"active"`
	Value         struct {
		Type string `json:"type"`
	} `json:"value"`
}

// Detect checks the opencode binary, its version and that at least one
// API-key integration is signed in. OAuth integrations are not lent yet:
// a token refresh inside the session could invalidate the lender's login.
func (o *OpenCode) Detect(ctx context.Context) DetectResult {
	res := DetectResult{Agent: o.Name()}
	bin, err := resolveBinary(o.Binary)
	if err != nil {
		res.Problem = "opencode is not installed or not on PATH"
		return res
	}
	res.Binary = bin
	out, err := o.run(ctx, runRequest{Name: bin, Args: []string{"--version"}, Timeout: 15 * time.Second})
	if err != nil {
		res.Problem = fmt.Sprintf("opencode --version failed: %v", err)
		return res
	}
	res.Version = parseVersion(out)
	if !versionAtLeast(res.Version, opencodeMinVersion) {
		res.Problem = fmt.Sprintf("opencode %s is older than %s, the version agent-lend's lockdown was verified against; run `opencode upgrade`", res.Version, opencodeMinVersion)
		return res
	}
	raw, err := o.run(ctx, runRequest{Name: bin, Args: []string{"auth", "export", "--standalone"}, Env: o.lenderEnv, Timeout: opencodeCmdTimeout})
	if err != nil {
		res.Problem = fmt.Sprintf("read OpenCode credentials: %v", err)
		return res
	}
	var creds []opencodeCredential
	if err := json.Unmarshal(raw, &creds); err != nil {
		res.Problem = "OpenCode printed credentials agent-lend can't read; check `opencode auth list`"
		return res
	}
	var keys, oauth []string
	for _, c := range creds {
		if c.Value.Type == "key" {
			keys = append(keys, c.IntegrationID)
			if c.IntegrationID != "" && !slices.Contains(res.KeyProviders, c.IntegrationID) {
				res.KeyProviders = append(res.KeyProviders, c.IntegrationID)
			}
		} else {
			oauth = append(oauth, c.IntegrationID)
		}
	}
	switch {
	case len(keys) > 0:
		res.AuthOK = true
	case len(oauth) > 0:
		res.Problem = fmt.Sprintf("OpenCode is signed in only through OAuth (%s); only API-key integrations can be lent for now. Add one with `opencode auth login`", strings.Join(oauth, ", "))
	default:
		res.Problem = "OpenCode has no signed-in integration; add an API key with `opencode auth login`"
	}
	return res
}

// Prepare builds a private HOME, private XDG dirs and a locked-down
// opencode.json. It checks that OpenCode really uses those dirs and that the
// lockdown holds (see selfTest), then copies only the lease's integration
// credential into the session's database.
func (o *OpenCode) Prepare(ctx context.Context, opts PrepareOpts) (*LaunchSpec, error) {
	if opts.SelfExe == "" {
		return nil, errors.New("PrepareOpts.SelfExe must be set")
	}
	provider := strings.TrimSpace(opts.Provider)
	if provider == "" {
		return nil, errors.New("an OpenCode lease must name the provider integration it may use")
	}
	bin, err := resolveBinary(o.Binary)
	if err != nil {
		return nil, fmt.Errorf("opencode is not installed: %w", err)
	}

	dir, err := newSessionDir(opts.Dirs, o.Name(), opts.SessionID)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = dir.Cleanup()
		}
	}()

	xdg := filepath.Join(dir.Path, "xdg")
	cwd := filepath.Join(dir.Path, "cwd")
	home := filepath.Join(dir.Path, "home")
	xdgDirs := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(xdg, "config"),
		"XDG_DATA_HOME":   filepath.Join(xdg, "data"),
		"XDG_STATE_HOME":  filepath.Join(xdg, "state"),
		"XDG_CACHE_HOME":  filepath.Join(xdg, "cache"),
	}
	if err := mkdirsPrivate(cwd, home, xdgDirs["XDG_CONFIG_HOME"], xdgDirs["XDG_DATA_HOME"], xdgDirs["XDG_STATE_HOME"], xdgDirs["XDG_CACHE_HOME"]); err != nil {
		return nil, err
	}
	instructionsPath := filepath.Join(dir.Path, "instructions.md")
	if err := writePrivate(instructionsPath, []byte(agentInstructions(opts)+"\n")); err != nil {
		return nil, err
	}
	// The MCP server is added only after the self-test, as for Codex, so
	// the test never starts the bridge. The files are not named
	// opencode.json, so OpenCode can't pick them up as project config of the
	// parent of the cwd.
	configPath := filepath.Join(dir.Path, "session-config.json")
	if err := writeJSONPrivate(configPath, opencodeConfig(provider, opts.SelfExe, instructionsPath, false)); err != nil {
		return nil, err
	}
	statsConfigPath := filepath.Join(dir.Path, "stats-config.json")
	if err := writeJSONPrivate(statsConfigPath, opencodeConfig(provider, opts.SelfExe, instructionsPath, false)); err != nil {
		return nil, err
	}

	drop := func(name string) bool {
		_, isXDG := xdgDirs[name]
		return isXDG || name == "HOME" || name == "USERPROFILE" || strings.HasPrefix(name, "OPENCODE_") || isAgentLendVar(name) || isThirdPartyAPIKeyVar(name)
	}
	// HOME is redirected because OpenCode reads ~/.claude/CLAUDE.md and other
	// home-dir files. The DISABLE variables stop the Claude Code
	// compatibility layer and the project config OpenCode otherwise merges
	// from every parent directory of the cwd.
	add := []string{
		"HOME=" + home,
		"OPENCODE_DISABLE_CLAUDE_CODE=1",
		"OPENCODE_DISABLE_PROJECT_CONFIG=1",
		"OPENCODE_DISABLE_AUTOUPDATE=1",
	}
	if o.goos == "windows" {
		add = append(add, "USERPROFILE="+home)
	}
	for k, v := range xdgDirs {
		add = append(add, k+"="+v)
	}
	env := buildEnv(opts.BaseEnv, drop, append(append(add, "OPENCODE_CONFIG="+configPath), opts.IPCEnv...)...)
	statsEnv := buildEnv(opts.BaseEnv, drop, append(add, "OPENCODE_CONFIG="+statsConfigPath)...)

	if err := o.checkIsolation(ctx, bin, env, cwd, dir.Path); err != nil {
		return nil, err
	}
	control := opencodeConfig(provider, opts.SelfExe, instructionsPath, false)
	control["permissions"] = append(control["permissions"].([]map[string]string), map[string]string{"action": "read", "resource": "*", "effect": "allow"})
	controlPath := filepath.Join(dir.Path, "control-config.json")
	if err := writeJSONPrivate(controlPath, control); err != nil {
		return nil, err
	}
	controlEnv := buildEnv(env, func(n string) bool { return n == "OPENCODE_CONFIG" }, "OPENCODE_CONFIG="+controlPath)
	if err := o.selfTest(ctx, bin, env, controlEnv, cwd, dir.Path); err != nil {
		return nil, err
	}
	if err := writeJSONPrivate(configPath, opencodeConfig(provider, opts.SelfExe, instructionsPath, true)); err != nil {
		return nil, err
	}
	if err := o.importCredential(ctx, bin, provider, env, cwd); err != nil {
		return nil, err
	}

	model := opts.Model
	if model != "" {
		if prefix, _, hasSlash := strings.Cut(model, "/"); hasSlash {
			if !strings.EqualFold(prefix, provider) {
				return nil, fmt.Errorf("opencode model %q does not match allowed provider %q", model, provider)
			}
		} else {
			model = provider + "/" + model
		}
	}
	var once sync.Once
	var cleanupErr error
	spec := &LaunchSpec{
		Command:      bin,
		Env:          env,
		Dir:          cwd,
		EphemeralDir: dir.Path,
		telemetryDir: cwd,
		telemetryEnv: statsEnv,
		Cleanup: func() error {
			once.Do(func() { cleanupErr = dir.Cleanup() })
			return cleanupErr
		},
		turnArgs: func(prompt, resumeID string) ([]string, error) {
			return opencodeTurnArgs(prompt, resumeID, model), nil
		},
		newParser: func() ExecStreamParser { return &opencodeParser{} },
	}
	ok = true
	return spec, nil
}

func opencodeTurnArgs(prompt, resumeID, model string) []string {
	// --standalone keeps OpenCode off the lender's shared background
	// service, which runs with the lender's own config and data.
	args := []string{"run", "--standalone", "--format", "json"}
	if resumeID != "" {
		args = append(args, "--session", resumeID)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	return append(args, "--", prompt)
}

// opencodeConfig builds the session's opencode.json.
//
// `permissions` deny rules remove built-in tools from the model's tool list;
// the last matching rule wins. `policies` are checked at call time after any
// agent-specific rules, so they still hold if an agent re-allows a tool.
// The built-in sub-agents are disabled because their own rules re-allow
// shell, read and web tools.
func opencodeConfig(provider, selfExe, instructionsPath string, withMCP bool) map[string]any {
	rule := func(action, resource, effect string) map[string]string {
		return map[string]string{"action": action, "resource": resource, "effect": effect}
	}
	cfg := map[string]any{
		"$schema":      "https://opencode.ai/config.json",
		"share":        "disabled",
		"autoupdate":   false,
		"snapshots":    false,
		"websearch":    false,
		"instructions": []string{instructionsPath},
		"permissions": []map[string]string{
			rule("*", "*", "deny"),
			rule(remoteServer+"_*", "*", "allow"),
		},
		"policies": []map[string]string{
			rule("tool.use", "*", "deny"),
			rule("tool.use", remoteServer+"_*:*", "allow"),
			rule("mcp.use", "*", "deny"),
			rule("mcp.use", remoteServer, "allow"),
			rule("skill.use", "*", "deny"),
			rule("plugin.use", "*", "deny"),
			rule("websearch.use", "*", "deny"),
			rule("provider.use", "*", "deny"),
			rule("provider.use", provider, "allow"),
		},
		"agents": map[string]any{
			"explore": map[string]bool{"disabled": true},
			"general": map[string]bool{"disabled": true},
			"plan":    map[string]bool{"disabled": true},
		},
	}
	servers := map[string]any{}
	if withMCP {
		servers[remoteServer] = map[string]any{
			"type":     "local",
			"command":  []string{selfExe, "_mcp-bridge"},
			"codemode": false,
		}
	}
	cfg["mcp"] = map[string]any{"servers": servers}
	return cfg
}

// checkIsolation asks OpenCode where its database is and fails unless it is
// inside the session dir. The XDG variables it relies on are not verified on
// Windows, so this check is what keeps the lender's real database untouched.
func (o *OpenCode) checkIsolation(ctx context.Context, bin string, env []string, cwd, root string) error {
	out, err := o.run(ctx, runRequest{Name: bin, Args: []string{"debug", "paths", "db"}, Env: env, Dir: cwd, Timeout: opencodeCmdTimeout})
	if err != nil {
		return fmt.Errorf("check OpenCode data dir: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	db := strings.TrimSpace(lines[len(lines)-1])
	if !pathInside(db, root) {
		return fmt.Errorf("OpenCode would use database %q outside the session dir; refusing to launch", db)
	}
	return nil
}

// selfTest asks OpenCode, without a model call, which config files it
// loaded and which permission rules each agent resolved to. A renamed or
// mistyped config key would otherwise turn the lockdown into "allow"
// silently. The control config adds an allow rule for `read`, which must
// show up, so a broken check can't pass by finding nothing.
func (o *OpenCode) selfTest(ctx context.Context, bin string, env, controlEnv []string, cwd, root string) error {
	out, err := o.run(ctx, runRequest{Name: bin, Args: []string{"debug", "config", "--standalone"}, Env: env, Dir: cwd, Timeout: opencodeCmdTimeout})
	if err != nil {
		return fmt.Errorf("OpenCode lockdown self-test: list config sources: %w", err)
	}
	var sources []struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &sources); err != nil || len(sources) == 0 {
		return errors.New("OpenCode lockdown self-test: can't read `opencode debug config` output; refusing to launch")
	}
	for _, src := range sources {
		if !pathInside(src.Path, root) {
			return fmt.Errorf("OpenCode lockdown self-test: OpenCode also loads config from %q, outside the session; refusing to launch", src.Path)
		}
	}

	locked, err := o.permissionSurvivors(ctx, bin, env, cwd)
	if err != nil {
		return err
	}
	if len(locked) > 0 {
		return fmt.Errorf("OpenCode lockdown self-test: built-in tools are still allowed (%s); refusing to launch", strings.Join(locked, ", "))
	}
	control, err := o.permissionSurvivors(ctx, bin, controlEnv, cwd)
	if err != nil {
		return err
	}
	if !containsString(control, "build:read") {
		return fmt.Errorf("OpenCode lockdown self-test: the control config's allow rule for read didn't show up (got %v), so the check can't be trusted; refusing to launch", control)
	}
	return nil
}

// permissionSurvivors runs `opencode debug agents` and returns, as
// "agent:action", every rule that can still allow something other than a
// remote_ tool.
func (o *OpenCode) permissionSurvivors(ctx context.Context, bin string, env []string, cwd string) ([]string, error) {
	out, err := o.run(ctx, runRequest{Name: bin, Args: []string{"debug", "agents", "--standalone"}, Env: env, Dir: cwd, Timeout: opencodeCmdTimeout})
	if err != nil {
		return nil, fmt.Errorf("OpenCode lockdown self-test: list agents: %w", err)
	}
	var agents []opencodeAgent
	if err := json.Unmarshal(bytes.TrimSpace(out), &agents); err != nil || len(agents) == 0 {
		return nil, errors.New("OpenCode lockdown self-test: can't read `opencode debug agents` output; refusing to launch")
	}
	var survivors []string
	for _, a := range agents {
		survivors = append(survivors, a.survivors()...)
	}
	return survivors, nil
}

type opencodeAgent struct {
	ID          string `json:"id"`
	Permissions []struct {
		Action   string `json:"action"`
		Resource string `json:"resource"`
		Effect   string `json:"effect"`
	} `json:"permissions"`
}

// survivors applies OpenCode's last-match-wins order: only rules after the
// last deny-all can allow anything. An agent with no deny-all rule allows
// everything by default.
func (a opencodeAgent) survivors() []string {
	last := -1
	for i, r := range a.Permissions {
		if r.Action == "*" && r.Resource == "*" && r.Effect == "deny" {
			last = i
		}
	}
	if last < 0 {
		return []string{a.ID + ":*"}
	}
	var out []string
	for _, r := range a.Permissions[last+1:] {
		if r.Effect != "deny" && !strings.HasPrefix(r.Action, remoteServer+"_") {
			out = append(out, a.ID+":"+r.Action)
		}
	}
	return out
}

func pathInside(path, root string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		path = filepath.Join(dir, filepath.Base(path))
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// importCredential pipes the lender's credential for provider, and only
// that one, from `opencode auth export` into the session database. The
// secret never touches disk.
func (o *OpenCode) importCredential(ctx context.Context, bin, provider string, env []string, cwd string) error {
	raw, err := o.run(ctx, runRequest{Name: bin, Args: []string{"auth", "export", provider, "--standalone"}, Env: o.lenderEnv, Timeout: opencodeCmdTimeout})
	defer wipe(raw)
	if err != nil {
		return fmt.Errorf("read the lender's %s credential: %w", provider, err)
	}
	selected, err := selectOpenCodeCredentials(raw, provider)
	defer wipe(selected)
	if err != nil {
		return err
	}
	if _, err := o.run(ctx, runRequest{Name: bin, Args: []string{"auth", "import", "--standalone"}, Env: env, Dir: cwd, Stdin: selected, Timeout: opencodeCmdTimeout}); err != nil {
		return fmt.Errorf("copy the %s credential into the session: %w", provider, err)
	}
	return nil
}

// selectOpenCodeCredentials keeps the API-key credentials of provider from an
// `opencode auth export` document, preserving every other field as exported.
func selectOpenCodeCredentials(raw []byte, provider string) ([]byte, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("parse OpenCode credential export: %w", err)
	}
	var keep []json.RawMessage
	var oauth bool
	for _, e := range entries {
		var c opencodeCredential
		if json.Unmarshal(e, &c) != nil || c.IntegrationID != provider {
			continue
		}
		if c.Value.Type != "key" {
			oauth = true
			continue
		}
		keep = append(keep, e)
	}
	if len(keep) == 0 {
		if oauth {
			return nil, fmt.Errorf("the lender's %s credential is OAuth; only API-key integrations can be lent for now", provider)
		}
		return nil, fmt.Errorf("the lender has no %s credential in OpenCode", provider)
	}
	return json.Marshal(keep)
}

func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// StartTelemetry polls `opencode stats --json --all` against the session's
// private database, which holds only this session's history.
func (o *OpenCode) StartTelemetry(ctx context.Context, spec *LaunchSpec, onSample func(TelemetrySample)) (func(), error) {
	if spec == nil || spec.telemetryEnv == nil {
		return nil, errors.New("launch spec was not prepared by the opencode adapter")
	}
	if onSample == nil {
		return nil, errors.New("onSample must not be nil")
	}
	interval := o.PollInterval
	if interval <= 0 {
		interval = 15 * time.Second
	}
	var mu sync.Mutex
	var last TelemetrySample
	poll := func(ctx context.Context) {
		out, err := o.run(ctx, runRequest{
			Name:    spec.Command,
			Args:    []string{"stats", "--json", "--all", "--standalone"},
			Env:     spec.telemetryEnv,
			Dir:     spec.telemetryDir,
			Timeout: opencodeCmdTimeout,
		})
		if err != nil {
			return
		}
		s, ok := parseOpenCodeStats(out)
		if !ok {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if sampleChanged(last, s) {
			last = s
			onSample(s)
		}
	}
	return pollLoop(ctx, interval, poll), nil
}

// parseOpenCodeStats reads `opencode stats --json` output. Prompts count as
// turns. A cost of 0 means OpenCode has no price for the model, so it is
// reported as missing.
func parseOpenCodeStats(out []byte) (TelemetrySample, bool) {
	var st struct {
		Prompts *int64 `json:"prompts"`
		Tokens  struct {
			Input  int64 `json:"input"`
			Output int64 `json:"output"`
		} `json:"tokens"`
		Cost float64 `json:"cost"`
	}
	if json.Unmarshal(bytes.TrimSpace(out), &st) != nil || st.Prompts == nil {
		return TelemetrySample{}, false
	}
	s := TelemetrySample{InputTokens: st.Tokens.Input, OutputTokens: st.Tokens.Output, Turns: *st.Prompts}
	if st.Cost > 0 {
		s.TotalCostUSD = f64(st.Cost)
	}
	return s, true
}

// opencodeParser turns `opencode run --format json` output into ExecEvents.
type opencodeParser struct {
	sessionID string
	inTurn    bool
	announced map[string]bool // tool parts already reported as tool_call
	usage     TelemetrySample
	cost      float64
}

type opencodeRunLine struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionID"`
	Part      struct {
		ID    string `json:"id"`
		Text  string `json:"text"`
		Tool  string `json:"tool"`
		State struct {
			Status string          `json:"status"`
			Input  json.RawMessage `json:"input"`
			Output string          `json:"output"`
			Error  string          `json:"error"`
		} `json:"state"`
		Cost   float64 `json:"cost"`
		Tokens struct {
			Input  int64 `json:"input"`
			Output int64 `json:"output"`
		} `json:"tokens"`
	} `json:"part"`
	Error json.RawMessage `json:"error"`
}

func (p *opencodeParser) Parse(line []byte) []ExecEvent {
	var ev opencodeRunLine
	if json.Unmarshal(bytes.TrimSpace(line), &ev) != nil {
		return nil
	}
	if ev.SessionID != "" {
		p.sessionID = ev.SessionID
	}
	if !p.inTurn {
		p.inTurn = true
		p.usage.Turns++
	}
	switch ev.Type {
	case "text":
		if ev.Part.Text != "" {
			return []ExecEvent{{Kind: EventTextDelta, Text: ev.Part.Text}}
		}
	case "tool_use":
		return p.tool(ev)
	case "step_finish":
		p.usage.InputTokens += ev.Part.Tokens.Input
		p.usage.OutputTokens += ev.Part.Tokens.Output
		p.cost += ev.Part.Cost
		s := p.usage
		if p.cost > 0 {
			s.TotalCostUSD = f64(p.cost)
		}
		return []ExecEvent{{Kind: EventUsage, Sample: &s}}
	case "error":
		return []ExecEvent{{Kind: EventError, Text: opencodeErrorText(ev.Error)}}
	}
	return nil
}

func (p *opencodeParser) tool(ev opencodeRunLine) []ExecEvent {
	if p.announced == nil {
		p.announced = make(map[string]bool)
	}
	var out []ExecEvent
	if !p.announced[ev.Part.ID] {
		p.announced[ev.Part.ID] = true
		out = append(out, ExecEvent{Kind: EventToolCall, ToolName: ev.Part.Tool, ToolBrief: briefArgs(ev.Part.State.Input)})
	}
	switch ev.Part.State.Status {
	case "completed":
		out = append(out, ExecEvent{Kind: EventToolResult, ToolName: ev.Part.Tool, ToolBrief: briefResult(ev.Part.State.Output)})
	case "error":
		out = append(out, ExecEvent{Kind: EventToolResult, ToolName: ev.Part.Tool, IsError: true, ToolBrief: briefText(ev.Part.State.Error)})
	}
	return out
}

func opencodeErrorText(raw json.RawMessage) string {
	var e struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		Data    struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &e) == nil {
		for _, s := range []string{e.Data.Message, e.Message, e.Name} {
			if s != "" {
				return s
			}
		}
	}
	if len(raw) > 0 {
		return briefText(string(raw))
	}
	return "opencode reported an error"
}

func (p *opencodeParser) Finish() []ExecEvent {
	p.inTurn = false
	p.announced = nil
	return []ExecEvent{{Kind: EventTurnEnd, SessionID: p.sessionID}}
}

// isThirdPartyAPIKeyVar reports whether an environment variable looks like an
// LLM or cloud provider credential inherited from the lender's shell that
// OpenCode could silently pick up outside the approved provider integration.
func isThirdPartyAPIKeyVar(name string) bool {
	u := strings.ToUpper(name)
	if strings.HasSuffix(u, "_API_KEY") || strings.HasSuffix(u, "_ACCESS_KEY") || strings.HasSuffix(u, "_SECRET_KEY") {
		return true
	}
	for _, prefix := range []string{
		"ANTHROPIC_",
		"OPENAI_",
		"GEMINI_",
		"GOOGLE_AI_",
		"GOOGLE_API_",
		"GOOGLE_GENERATIVE_",
		"GOOGLE_APPLICATION_CREDENTIALS",
		"OPENROUTER_",
		"AZURE_OPENAI_",
		"AWS_",
		"XAI_",
		"GROQ_",
		"DEEPSEEK_",
		"MISTRAL_",
		"COHERE_",
		"TOGETHER_",
		"FIREWORKS_",
		"PERPLEXITY_",
		"CEREBRAS_",
		"SAMBANOVA_",
		"BEDROCK_",
		"VERTEX_",
	} {
		if strings.HasPrefix(u, prefix) {
			return true
		}
	}
	return false
}
