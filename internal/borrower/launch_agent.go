package borrower

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// EnvProxyToken carries the per-run proxy key to Codex (its env_key).
const EnvProxyToken = "AGENT_LEND_PROXY_TOKEN"

// LaunchParams describes one proxy-mode run of a real agent CLI.
type LaunchParams struct {
	Agent    string
	Provider string
	// ProxyURL and Secret come from the running LocalProxy.
	ProxyURL   string
	Secret     string
	StatusAddr string
	StatusKey  string
	SelfExe    string
	LenderName string
	// AgentArgs are passed through after agent-lend's own arguments.
	AgentArgs     []string
	AllowedModels []string
	// Model is the borrower's --model for the lease, if any.
	Model string
	// LeaseModel is the approved default on resume, below explicit CLI choices.
	LeaseModel string
	Cwd        string
	BaseEnv    []string
	// StateDir is the borrower's agent-lend data directory for isolated OpenCode state.
	StateDir string
	// StatusLine is the Claude status-line decision (Claude only).
	StatusLine StatusLineDecision
	// Driver builds the configuration for an external driver (such as an
	// IDE that runs `codex app-server` itself): the agent CLI need not be
	// installed here, and no status line or status-channel env is added.
	Driver bool
}

// LaunchSpec is the command to run.
type LaunchSpec struct {
	Path string
	Args []string
	Env  []string
	Wire proxypolicy.Wire
	// Notes are one-time notices for the borrower.
	Notes []string
	// NativeStatus reports whether the agent shows the badge itself, so the
	// fallback bar is not needed by default.
	NativeStatus bool
}

// ErrAgentNotInstalled reports a missing agent CLI.
var ErrAgentNotInstalled = errors.New("agent CLI is not installed")

// InstallHint is the install command for an agent CLI.
func InstallHint(agent string) string {
	switch agent {
	case "agy":
		return "https://antigravity.google/docs/install/?tab=cli"
	case "claude":
		return "npm install -g @anthropic-ai/claude-code   (or: curl -fsSL https://claude.ai/install.sh | bash)"
	case "codex":
		return "npm install -g @openai/codex"
	case "opencode", proxypolicy.OpenCodeGoProvider:
		return "curl -fsSL https://opencode.ai/install | bash   (or: npm install -g opencode-ai)"
	}
	return ""
}

// lookPath is replaced in tests.
var lookPath = exec.LookPath

// claudeDroppedEnv would override or bypass the proxy.
var claudeDroppedEnv = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_OAUTH_TOKEN",
	"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
	"ANTHROPIC_BEDROCK_BASE_URL", "ANTHROPIC_VERTEX_BASE_URL", "ANTHROPIC_FOUNDRY_BASE_URL",
	"ANTHROPIC_CUSTOM_HEADERS", "CLAUDE_CODE_DISABLE_TERMINAL_TITLE",
	EnvStatusAddr, EnvStatusKey, EnvChainStatusLine, EnvProxyToken,
}

// OpenCodeWire is the wire of a built-in OpenCode provider (openai when
// unknown).
func OpenCodeWire(provider string) proxypolicy.Wire {
	if ep, ok := proxypolicy.DefaultOpenCodeEndpoints[strings.ToLower(provider)]; ok {
		return ep.Wire
	}
	return proxypolicy.WireOpenAI
}

// LaunchWire selects the loopback error dialect for the effective CLI and
// lease provider. The caller must verify the lease's billing source first.
func LaunchWire(agent, provider string) (proxypolicy.Wire, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch agent {
	case "claude":
		if provider == "openai" {
			return "", errors.New("metered Claude requires the anthropic provider")
		}
		return proxypolicy.WireAnthropic, nil
	case "codex":
		switch provider {
		case "openai":
			return proxypolicy.WireOpenAI, nil
		case "anthropic":
			return "", errors.New("metered Codex requires the openai provider")
		}
		return proxypolicy.WireCodex, nil
	case "opencode":
		if provider == "" || provider == proxypolicy.OpenCodeGoProvider {
			return "", errors.New("OpenCode API borrowing requires an API provider")
		}
		return OpenCodeWire(provider), nil
	case proxypolicy.OpenCodeGoProvider:
		if provider != proxypolicy.OpenCodeGoProvider {
			return "", errors.New("OpenCode Go borrowing requires the opencode-go provider")
		}
		return proxypolicy.WireOpenAI, nil
	case "agy":
		return proxypolicy.WireGemini, nil
	default:
		return "", fmt.Errorf("%s can't run in proxy mode; use --chat", agent)
	}
}

// FindAgentCLI returns the path of an installed agent CLI.
func FindAgentCLI(agent string) (string, error) {
	if agent == proxypolicy.OpenCodeGoProvider {
		agent = "opencode"
	}
	path, err := lookPath(agent)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrAgentNotInstalled, agent)
	}
	return path, nil
}

// BuildLaunch builds argv and env for a proxy-mode run. It only sets
// environment variables and arguments for the child; it never writes the
// borrower's agent configuration.
func BuildLaunch(p LaunchParams) (LaunchSpec, error) {
	path, err := FindAgentCLI(p.Agent)
	if err != nil {
		if !p.Driver {
			return LaunchSpec{}, err
		}
		path = ""
	}
	if p.Driver {
		p.StatusLine = StatusLineDecision{}
	}
	p.Provider = strings.ToLower(strings.TrimSpace(p.Provider))
	wire, err := LaunchWire(p.Agent, p.Provider)
	if err != nil {
		return LaunchSpec{}, err
	}
	spec := LaunchSpec{Path: path, Wire: wire}
	if pinnedOpenCodeProvider(p) || p.Agent == "claude" && p.Provider == "anthropic" || p.Agent == "codex" && p.Provider == "openai" {
		return buildProviderLaunch(spec, p)
	}
	drop := map[string]bool{}
	for _, k := range claudeDroppedEnv {
		drop[k] = true
	}
	var add []string
	addStatus := func() {
		if p.Driver {
			return
		}
		add = append(add, EnvStatusAddr+"="+p.StatusAddr, EnvStatusKey+"="+p.StatusKey)
	}
	model := strings.TrimSpace(p.Model)
	if model == "" && len(p.AllowedModels) > 0 {
		model = p.AllowedModels[0]
	}

	switch p.Agent {
	case "agy":
		return agyLaunch(path, p)
	case "claude":
		add = append(add,
			"ANTHROPIC_BASE_URL="+p.ProxyURL,
			"ANTHROPIC_AUTH_TOKEN="+p.Secret,
			// agent-lend owns the window title while the agent runs.
			"CLAUDE_CODE_DISABLE_TERMINAL_TITLE=1",
		)
		addStatus()
		if len(p.AllowedModels) > 0 {
			small := pickSmallModel(p.AllowedModels)
			add = append(add, "ANTHROPIC_DEFAULT_HAIKU_MODEL="+small, "ANTHROPIC_SMALL_FAST_MODEL="+small)
			if !hasFlag(p.AgentArgs, "--model") {
				add = append(add, "ANTHROPIC_MODEL="+model)
			}
		} else if model != "" && !hasFlag(p.AgentArgs, "--model") {
			add = append(add, "ANTHROPIC_MODEL="+model)
		}
		if p.StatusLine.Inject {
			spec.Args = append(spec.Args, "--settings", ClaudeStatusLineSettings(p.SelfExe))
			spec.NativeStatus = true
			if p.StatusLine.Chain != "" {
				add = append(add, EnvChainStatusLine+"="+p.StatusLine.Chain)
			}
		} else if p.StatusLine.Why != "" {
			spec.Notes = append(spec.Notes, p.StatusLine.Why)
		}
		spec.Args = append(spec.Args, p.AgentArgs...)

	case "codex":
		add = append(add, EnvProxyToken+"="+p.Secret)
		addStatus()
		name := "agent-lend"
		if p.LenderName != "" {
			name += " (" + CleanText(p.LenderName, 30) + ")"
		}
		spec.Args = append(spec.Args,
			"-c", "model_provider=agentlend",
			"-c", "model_providers.agentlend.name="+tomlString(name),
			"-c", "model_providers.agentlend.base_url="+tomlString(p.ProxyURL),
			"-c", `model_providers.agentlend.wire_api="responses"`,
			"-c", "model_providers.agentlend.env_key="+tomlString(EnvProxyToken),
			// The proxy holds the lender's login and speaks HTTP/SSE only, so
			// Codex (including `codex app-server`) needs no local ChatGPT
			// login and must not try the websocket transport.
			"-c", "model_providers.agentlend.requires_openai_auth=false",
			"-c", "model_providers.agentlend.supports_websockets=false",
		)
		if !p.Driver {
			// Codex reads the lender's windows from the passed-through
			// x-codex-* headers and shows them natively.
			spec.Args = append(spec.Args, "-c", `tui.status_line=["model-with-reasoning","five-hour-limit","weekly-limit","context-remaining"]`)
		}
		if model != "" && !hasFlag(p.AgentArgs, "-m") && !hasFlag(p.AgentArgs, "--model") {
			spec.Args = append(spec.Args, "-c", "model="+tomlString(model))
		}
		spec.Args = append(spec.Args, p.AgentArgs...)

	case "opencode":
		provider := p.Provider
		if err := ValidateOpenCodeArgs(p.AgentArgs); err != nil {
			return LaunchSpec{}, err
		}
		isolatedEnv, err := isolatedOpenCodeEnv(p.StateDir, provider)
		if err != nil {
			return LaunchSpec{}, err
		}
		base := p.ProxyURL
		if spec.Wire == proxypolicy.WireAnthropic {
			base += "/v1"
		}
		integration := map[string]any{"options": map[string]any{"baseURL": base, "apiKey": p.Secret}}
		cfg := map[string]any{
			"enabled_providers":  []string{provider},
			"disabled_providers": []string{},
			"provider":           map[string]any{provider: integration},
		}
		if model != "" {
			full := model
			if !strings.HasPrefix(full, provider+"/") {
				full = provider + "/" + model
			}
			if provider == "openai" {
				// A missing catalog entry otherwise makes OpenCode resolve a different
				// integration before it applies the local base URL.
				id := strings.TrimPrefix(full, provider+"/")
				integration["models"] = map[string]any{id: map[string]string{"name": id}}
			}
			cfg["model"] = full
			// Title generation must use an allowed model too.
			cfg["small_model"] = full
		}
		content, err := mergeOpenCodeConfig(envValue(p.BaseEnv, "OPENCODE_CONFIG_CONTENT"), cfg)
		if err != nil {
			return LaunchSpec{}, err
		}
		add = append(add, isolatedEnv...)
		add = append(add,
			"NO_PROXY=127.0.0.1,localhost",
			"no_proxy=127.0.0.1,localhost",
			"OPENCODE_CONFIG_CONTENT="+content,
		)
		addStatus()
		spec.Args = openCodeArgs(p.AgentArgs)

	}

	for _, kv := range p.BaseEnv {
		k, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(k)
		if drop[k] || (p.Agent == "claude" && strings.HasPrefix(k, "ANTHROPIC_DEFAULT_")) {
			continue
		}
		if p.Agent == "opencode" && openCodeLaunchDropsEnv(upper) {
			continue
		}
		spec.Env = append(spec.Env, kv)
	}
	spec.Env = append(spec.Env, add...)
	return spec, nil
}

// openCodeLaunchDropsEnv drops personal OpenCode auth/state, provider API keys,
// and system proxy env vars so generic OpenCode USD runs cannot override the
// loopback proxy secret or bypass the local proxy.
func openCodeLaunchDropsEnv(upperKey string) bool {
	if providerLaunchDropsEnv("opencode", upperKey) {
		return true
	}
	switch upperKey {
	case "OPENROUTER_API_KEY", "DEEPSEEK_API_KEY", "GEMINI_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY",
		"GROQ_API_KEY", "MISTRAL_API_KEY", "XAI_API_KEY", "TOGETHER_API_KEY",
		"FIREWORKS_API_KEY", "PERPLEXITY_API_KEY", "COHERE_API_KEY":
		return true
	}
	return false
}

// pickSmallModel prefers an allowed Haiku model for Claude's background calls.
func pickSmallModel(allowed []string) string {
	for _, m := range allowed {
		if strings.Contains(strings.ToLower(m), "haiku") {
			return m
		}
	}
	return allowed[0]
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name || strings.HasPrefix(a, name+"=") {
			return true
		}
	}
	return false
}

func tomlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v
		}
	}
	return ""
}

// ValidateOpenCodeArgs keeps the borrowed badge tied to the child process
// configured by this run. Alternate services never receive our environment.
func ValidateOpenCodeArgs(args []string) error {
	for i, arg := range args {
		if arg == "--" {
			break
		}
		name, val, eq := strings.Cut(strings.ToLower(strings.TrimLeft(arg, "-")), "=")
		if !strings.HasPrefix(arg, "-") {
			if i == 0 && (name == "attach" || name == "serve" || name == "service" || name == "machine" || name == "api" || name == "pair") {
				return errors.New("OpenCode must run locally in standalone mode")
			}
			continue
		}
		if name == "server" || name == "attach" || name == "no-standalone" || name == "standalone" && (eq && val != "true" || !eq && i+1 < len(args) && (strings.EqualFold(args[i+1], "false") || args[i+1] == "0")) {
			return errors.New("borrowed OpenCode requires --standalone and cannot attach to another server")
		}
	}
	return nil
}

// openCodeArgs adds --standalone: without it OpenCode talks to the
// borrower's background service, which never sees our environment.
func openCodeArgs(args []string) []string {
	flags := args
	for i, arg := range args {
		if arg == "--" {
			flags = args[:i]
			break
		}
	}
	if hasFlag(flags, "--standalone") {
		return append([]string(nil), args...)
	}
	if len(args) > 0 {
		switch args[0] {
		case "run", "mini", "models", "acp":
			return append([]string{args[0], "--standalone"}, args[1:]...)
		}
	}
	return append([]string{"--standalone"}, args...)
}

// mergeOpenCodeConfig deep-merges ours over the borrower's own
// OPENCODE_CONFIG_CONTENT, if they set one.
func mergeOpenCodeConfig(existing string, ours map[string]any) (string, error) {
	base := map[string]any{}
	if strings.TrimSpace(existing) != "" {
		if err := json.Unmarshal([]byte(existing), &base); err != nil {
			return "", fmt.Errorf("your OPENCODE_CONFIG_CONTENT is not valid JSON: %w", err)
		}
	}
	if base == nil {
		base = map[string]any{}
	}
	deepMerge(base, ours)
	b, err := json.Marshal(base)
	return string(b), err
}

func deepMerge(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				deepMerge(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
}
