package borrower

import (
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func pinnedOpenCodeProvider(p LaunchParams) bool {
	return p.Agent == proxypolicy.OpenCodeGoProvider || p.Agent == "opencode" && p.Provider == proxypolicy.OpenCodeConsoleProvider
}

func buildProviderLaunch(spec LaunchSpec, p LaunchParams) (LaunchSpec, error) {
	u, err := url.Parse(p.ProxyURL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return LaunchSpec{}, errors.New("provider borrowing requires an authenticated local API proxy")
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 || strings.TrimSpace(p.Secret) == "" {
		return LaunchSpec{}, errors.New("provider borrowing requires an authenticated local API proxy")
	}
	if pinnedOpenCodeProvider(p) {
		if err := ValidateOpenCodeArgs(p.AgentArgs); err != nil {
			return LaunchSpec{}, err
		}
	}
	base := "http://" + u.Host
	model, args, err := providerLaunchArgs(p)
	if err != nil {
		return LaunchSpec{}, err
	}
	for _, kv := range p.BaseEnv {
		key, _, _ := strings.Cut(kv, "=")
		if !providerLaunchDropsEnv(p.Agent, strings.ToUpper(key)) {
			spec.Env = append(spec.Env, kv)
		}
	}
	// Keep system proxy settings away from the loopback API request, even
	// when an SDK opts into platform proxy discovery.
	spec.Env = append(spec.Env, "NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost")
	switch p.Agent {
	case "claude":
		spec.Env = append(spec.Env,
			"ANTHROPIC_BASE_URL="+base,
			"ANTHROPIC_AUTH_TOKEN="+p.Secret,
			"ANTHROPIC_MODEL="+model,
			"ANTHROPIC_DEFAULT_OPUS_MODEL="+model,
			"ANTHROPIC_DEFAULT_SONNET_MODEL="+model,
			"ANTHROPIC_DEFAULT_HAIKU_MODEL="+model,
			"ANTHROPIC_SMALL_FAST_MODEL="+model,
			"CLAUDE_CODE_SUBAGENT_MODEL="+model,
			"CLAUDE_CODE_SUBAGENT_MODEL_FORCE=1",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
			"CLAUDE_CODE_SUBPROCESS_ENV_SCRUB=1",
			"CLAUDE_CODE_DISABLE_TERMINAL_TITLE=1",
			"ENABLE_TOOL_SEARCH=false",
			"MAX_THINKING_TOKENS=0",
		)
		// Use the wrapper's USD status bar. A chained status line is an
		// arbitrary local command and does not need the run's proxy key.
		spec.Args = append([]string{"--setting-sources", "", "--strict-mcp-config", "--model", model}, args...)
	case "codex":
		spec.Env = append(spec.Env, EnvProxyToken+"="+p.Secret)
		spec.Args = append([]string{
			"-c", `model_provider="agentlend_api"`,
			"-c", `model_providers.agentlend_api={name="agent-lend",base_url=` + tomlString(base) +
				`,wire_api="responses",env_key="` + EnvProxyToken + `",requires_openai_auth=false,supports_websockets=false}`,
			"-c", `cli_auth_credentials_store="ephemeral"`,
			"-c", `chatgpt_base_url=` + tomlString(base),
			"-c", `model=` + tomlString(model),
			"-c", `review_model=` + tomlString(model),
			"-c", `service_tier="default"`,
			"-c", `web_search="disabled"`,
			"-c", `check_for_update_on_startup=false`,
			"-c", `analytics.enabled=false`,
			"-c", `feedback.enabled=false`,
			"-c", `shell_environment_policy.filters={"AGENT_LEND_PROXY_TOKEN"="exclude"}`,
		}, args...)
	case "opencode", proxypolicy.OpenCodeGoProvider:
		isolatedEnv, err := isolatedOpenCodeEnv(p.StateDir, p.Provider)
		if err != nil {
			return LaunchSpec{}, err
		}
		providerCfg := map[string]any{
			"npm":     "@ai-sdk/openai-compatible",
			"options": map[string]any{"baseURL": base, "apiKey": p.Secret},
		}
		cfg := map[string]any{
			"enabled_providers":  []string{p.Provider},
			"disabled_providers": []string{},
			"share":              "disabled",
			"provider":           map[string]any{p.Provider: providerCfg},
		}
		if model != "" {
			full := p.Provider + "/" + model
			cfg["model"] = full
			cfg["small_model"] = full
			providerCfg["whitelist"] = []string{model}
			providerCfg["models"] = map[string]any{
				model: map[string]string{"id": model, "name": model, "npm": "@ai-sdk/openai-compatible"},
			}
		}
		config, err := json.Marshal(cfg)
		if err != nil {
			return LaunchSpec{}, err
		}
		spec.Env = append(spec.Env, isolatedEnv...)
		spec.Env = append(spec.Env, "OPENCODE_CONFIG_CONTENT="+string(config))
		spec.Args = openCodeArgs(args)
	}
	return spec, nil
}

// isolatedOpenCodeEnv isolates borrowed OpenCode state, auth, and config from
// the borrower's personal OpenCode profile while keeping per-provider borrowed
// session history intact for continuation.
func isolatedOpenCodeEnv(stateDir, provider string) ([]string, error) {
	if stateDir == "" {
		paths, err := config.ResolvePaths()
		if err != nil {
			return nil, err
		}
		stateDir = paths.DataDir
	}
	stateDir, err := filepath.Abs(filepath.Join(stateDir, "borrowed-opencode", provider))
	if err != nil {
		return nil, err
	}
	return []string{
		"XDG_CONFIG_HOME=" + filepath.Join(stateDir, "config"),
		"XDG_DATA_HOME=" + filepath.Join(stateDir, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(stateDir, "cache"),
		"XDG_STATE_HOME=" + filepath.Join(stateDir, "state"),
		"OPENCODE_AUTH_CONTENT={}",
		"OPENCODE_DISABLE_PROJECT_CONFIG=true",
		"OPENCODE_DISABLE_AUTOUPDATE=true",
		"OPENCODE_PURE=true",
	}, nil
}

func providerLaunchDropsEnv(agent, key string) bool {
	if agent == "codex" && key == "CODEX_HOME" {
		return false
	}
	for _, prefix := range []string{"ANTHROPIC_", "CLAUDE_CODE_", "OPENAI_", "CHATGPT_", "CODEX_", "OPENCODE_", "OTEL_"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	switch key {
	case EnvProxyToken, EnvStatusAddr, EnvStatusKey, EnvChainStatusLine,
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "GLOBAL_AGENT_HTTP_PROXY", "GLOBAL_AGENT_HTTPS_PROXY", "GLOBAL_AGENT_NO_PROXY":
		return true
	}
	switch agent {
	case "claude":
		return key == "ENABLE_TOOL_SEARCH" || key == "MAX_THINKING_TOKENS"
	case "opencode", proxypolicy.OpenCodeGoProvider:
		switch key {
		case "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME":
			return true
		}
	}
	return false
}

func providerLaunchArgs(p LaunchParams) (string, []string, error) {
	normalizeModel := func(model string) string {
		return strings.TrimPrefix(strings.TrimSpace(model), p.Provider+"/")
	}
	approved := normalizeModel(p.LeaseModel)
	if p.Agent == "opencode" && p.Provider == proxypolicy.OpenCodeConsoleProvider {
		pinned := proxypolicy.OpenCodeConsoleModel
		if approved != "" && approved != pinned {
			return "", nil, errors.New("the lease model does not match the pinned OpenCode provider model")
		}
		approved = pinned
	}
	model := normalizeModel(p.Model)
	args := make([]string, 0, len(p.AgentArgs))
	modelFlag := false
	for i := 0; i < len(p.AgentArgs); i++ {
		arg := p.AgentArgs[i]
		if arg == "--" {
			args = append(args, p.AgentArgs[i:]...)
			break
		}
		flag, value, hasValue := strings.Cut(arg, "=")
		if p.Agent != "claude" && strings.HasPrefix(flag, "-m") && flag != "-m" {
			// Both Codex and OpenCode accept an attached short-option value.
			flag, value, hasValue = "-m", strings.TrimPrefix(arg[2:], "="), true
		}
		if flag == "--model" || flag == "-m" && p.Agent != "claude" {
			if !hasValue && i+1 < len(p.AgentArgs) {
				i++
				value = p.AgentArgs[i]
			}
			selected := normalizeModel(value)
			if modelFlag || selected == "" || strings.HasPrefix(selected, "-") || model != "" && model != selected {
				return "", nil, errors.New("choose one model for the provider lease")
			}
			model, modelFlag = selected, true
			continue
		}
		if providerLaunchBlockedArg(p.Agent, flag) {
			return "", nil, errors.New("provider borrowing manages model routing, settings, and authentication")
		}
		args = append(args, arg)
	}
	if approved == "" {
		if p.Agent == proxypolicy.OpenCodeGoProvider {
			if model != "" && (strings.HasPrefix(model, "-") || strings.ContainsAny(model, "/ \\\t\r\n\x00")) {
				return "", nil, errors.New("invalid lender-approved provider model")
			}
			return model, args, nil
		}
		return "", nil, errors.New("provider borrowing requires a lender-approved model")
	}
	if model != "" && model != approved {
		return "", nil, errors.New("the requested model does not match the lender-approved model")
	}
	if strings.HasPrefix(approved, "-") || strings.ContainsAny(approved, "/ \\\t\r\n\x00") {
		return "", nil, errors.New("invalid lender-approved provider model")
	}
	return approved, args, nil
}

func providerLaunchBlockedArg(agent, arg string) bool {
	switch agent {
	case "claude":
		switch arg {
		case "--settings", "--setting-sources", "--mcp-config", "--fallback-model", "--remote", "--remote-control", "--teleport", "--cloud", "--environment", "--bg", "--background", "--ide", "attach", "remote-control", "auth", "setup-token":
			return true
		}
	case "codex":
		switch arg {
		case "--config", "--profile", "--enable", "--disable", "--oss", "--local-provider", "--remote", "--remote-auth-token-env", "login", "logout", "app", "app-server", "mcp-server", "cloud", "exec-server":
			return true
		}
		return strings.HasPrefix(arg, "-c") && !strings.HasPrefix(arg, "--") ||
			strings.HasPrefix(arg, "-p") && !strings.HasPrefix(arg, "--")
	case "opencode", proxypolicy.OpenCodeGoProvider:
		switch arg {
		case "--share", "--hostname", "--port", "--mdns", "--variant", "auth", "connect", "web", "agent", "mcp", "generate", "export", "import":
			return true
		}
	}
	return false
}
