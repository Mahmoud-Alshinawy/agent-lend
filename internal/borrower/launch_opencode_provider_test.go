package borrower

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func stubProviderLaunchCLI(t *testing.T) {
	t.Helper()
	previous := lookPath
	lookPath = func(name string) (string, error) { return filepath.Join("fake-bin", name), nil }
	t.Cleanup(func() { lookPath = previous })
}

func TestProviderLaunchPinsRoutingAndModels(t *testing.T) {
	stubProviderLaunchCLI(t)
	stateDir := t.TempDir()
	baseEnv := []string{
		"HOME=" + stateDir, "PATH=fake-bin", "OPENAI_API_KEY=borrower-original", "OPENAI_BASE_URL=https://borrower.invalid",
		"anthropic_api_key=borrower-original", "ANTHROPIC_MODEL=borrower-original", "CLAUDE_CODE_USE_VERTEX=1",
		"https_proxy=https://borrower.invalid", "CODEX_API_KEY=borrower-original", "CHATGPT_TOKEN=borrower-original",
		"OPENCODE_AUTH_CONTENT=borrower-original", "OPENCODE_CONFIG_CONTENT=borrower-original", "XDG_DATA_HOME=borrower-original",
	}
	for _, tt := range []struct {
		agent, provider, binary, model string
		wire                           proxypolicy.Wire
	}{
		{"claude", "anthropic", "claude", "claude-sonnet-4-5", proxypolicy.WireAnthropic},
		{"codex", "openai", "codex", "gpt-4.1-mini", proxypolicy.WireOpenAI},
		{proxypolicy.OpenCodeGoProvider, proxypolicy.OpenCodeGoProvider, "opencode", proxypolicy.OpenCodeGoModel, proxypolicy.WireOpenAI},
		{"opencode", proxypolicy.OpenCodeConsoleProvider, "opencode", proxypolicy.OpenCodeConsoleModel, proxypolicy.WireOpenAI},
	} {
		t.Run(tt.provider, func(t *testing.T) {
			baseURL := "http://127.0.0.1:12345"
			params := LaunchParams{Agent: tt.agent, Provider: tt.provider, ProxyURL: baseURL, Secret: "stub-key", StateDir: stateDir,
				LeaseModel: tt.model, AllowedModels: []string{"unrelated-model", tt.model}, BaseEnv: baseEnv,
				AgentArgs: []string{"--model=" + tt.provider + "/" + tt.model, "--", "--literal"}}
			spec, err := BuildLaunch(params)
			if err != nil {
				t.Fatal(err)
			}
			if spec.Wire != tt.wire || filepath.Base(spec.Path) != tt.binary {
				t.Fatalf("unexpected launch target %s on %s", spec.Path, spec.Wire)
			}
			args := strings.Join(spec.Args, " ")
			if !strings.HasSuffix(args, "-- --literal") || strings.Contains(args, params.Secret) {
				t.Fatalf("unexpected argv %q", spec.Args)
			}
			for _, v := range spec.Env {
				if strings.Contains(v, "borrower.invalid") || strings.Contains(v, "borrower-original") && !strings.HasPrefix(v, "XDG_DATA_HOME=") {
					t.Error("original provider configuration leaked to child")
				}
			}
			switch tt.agent {
			case "claude":
				if !strings.Contains(args, "--model "+tt.model) || envValue(spec.Env, "ANTHROPIC_BASE_URL") != baseURL ||
					envValue(spec.Env, "ANTHROPIC_AUTH_TOKEN") != params.Secret || envValue(spec.Env, "ANTHROPIC_DEFAULT_HAIKU_MODEL") != tt.model {
					t.Fatal("Claude model or loopback integration missing")
				}
			case "codex":
				for _, want := range []string{`model_provider="agentlend_api"`, `base_url="` + baseURL + `"`, `wire_api="responses"`, `supports_websockets=false`, `model="` + tt.model + `"`} {
					if !strings.Contains(args, want) {
						t.Errorf("Codex argv missing %q", want)
					}
				}
				if envValue(spec.Env, EnvProxyToken) != params.Secret {
					t.Fatal("Codex proxy token not available")
				}
			default:
				var cfg struct {
					Enabled    []string `json:"enabled_providers"`
					Model      string   `json:"model"`
					SmallModel string   `json:"small_model"`
					Provider   map[string]struct {
						NPM       string            `json:"npm"`
						Options   map[string]string `json:"options"`
						Whitelist []string          `json:"whitelist"`
					} `json:"provider"`
				}
				if err := json.Unmarshal([]byte(envValue(spec.Env, "OPENCODE_CONFIG_CONTENT")), &cfg); err != nil {
					t.Fatal(err)
				}
				full := tt.provider + "/" + tt.model
				prov := cfg.Provider[tt.provider]
				if len(cfg.Enabled) != 1 || cfg.Enabled[0] != tt.provider || cfg.Model != full || cfg.SmallModel != full || len(cfg.Provider) != 1 ||
					prov.Options["baseURL"] != baseURL || prov.Options["apiKey"] != params.Secret || prov.NPM != "@ai-sdk/openai-compatible" ||
					len(prov.Whitelist) != 1 || prov.Whitelist[0] != tt.model || !strings.HasPrefix(args, "--standalone ") ||
					envValue(spec.Env, "XDG_DATA_HOME") != filepath.Join(stateDir, "borrowed-opencode", tt.provider, "data") ||
					envValue(spec.Env, "OPENCODE_AUTH_CONTENT") != "{}" {
					t.Fatal("OpenCode was not configured to use the pinned model and isolated loopback provider")
				}
			}
		})
	}
	for _, tt := range []struct {
		agent string
		wire  proxypolicy.Wire
	}{{"claude", proxypolicy.WireAnthropic}, {"codex", proxypolicy.WireCodex}} {
		spec, err := BuildLaunch(LaunchParams{Agent: tt.agent, ProxyURL: "http://127.0.0.1:12345", Secret: "stub-key"})
		if err != nil || spec.Wire != tt.wire || strings.Contains(strings.Join(spec.Args, " "), "agentlend_api") {
			t.Fatalf("subscription %s: wire %q, err %v", tt.agent, spec.Wire, err)
		}
	}
}

func TestProviderLaunchRejectsAlternateRouting(t *testing.T) {
	stubProviderLaunchCLI(t)
	for _, tt := range []struct {
		agent, provider, model string
		args                   []string
	}{
		{"claude", "anthropic", "claude-sonnet-4-5", []string{"--settings=elsewhere.json"}},
		{"claude", "anthropic", "claude-sonnet-4-5", []string{"--fallback-model", "haiku"}},
		{"claude", "anthropic", "", nil},
		{"codex", "openai", "gpt-4.1-mini", []string{"exec", `-cmodel_provider="openai"`}},
		{"codex", "openai", "gpt-4.1-mini", []string{"-mgpt-6-sol"}},
		{"codex", "anthropic", "gpt-4.1-mini", nil},
		{proxypolicy.OpenCodeGoProvider, proxypolicy.OpenCodeGoProvider, proxypolicy.OpenCodeGoModel, []string{"run", "--server=https://borrower.invalid"}},
		{"opencode", proxypolicy.OpenCodeConsoleProvider, proxypolicy.OpenCodeConsoleModel, []string{"run", "-m", "another-model"}},
	} {
		if _, err := BuildLaunch(LaunchParams{Agent: tt.agent, Provider: tt.provider, LeaseModel: tt.model,
			ProxyURL: "http://127.0.0.1:12345", Secret: "stub-key", AgentArgs: tt.args}); err == nil {
			t.Errorf("launch for %s %s %v succeeded", tt.agent, tt.model, tt.args)
		}
	}
	for _, base := range []string{"https://api.openai.com/v1", "http://localhost:12345", "http://127.0.0.1:12345/v1", "http://127.0.0.1:12345/?key=value"} {
		if _, err := BuildLaunch(LaunchParams{Agent: "codex", Provider: "openai", LeaseModel: "gpt-4.1-mini", ProxyURL: base, Secret: "stub-key"}); err == nil {
			t.Errorf("accepted proxy address %s", base)
		}
	}
}

func TestMeteredNativeProxyPreflight(t *testing.T) {
	t.Setenv("AGENT_LEND_USD_PRICING", "")
	clock := func() time.Time { return proxypolicy.BuiltInPricesExpire().AddDate(0, 0, -90) }
	for _, tc := range []struct {
		agent, provider, uri, model, body, stream string
		wire                                      proxypolicy.Wire
	}{
		{"claude", "anthropic", "/v1/messages?beta=true", "claude-haiku-4-5",
			`{"model":"claude-haiku-4-5","messages":[{"role":"user","content":[{"type":"text","text":"Test"}]}],"system":[{"type":"text","text":"Answer briefly"}],"tools":[{"name":"Test","input_schema":{"type":"object"}}],"metadata":{"user_id":"borrower-id"},"thinking":{"type":"disabled"},"temperature":1,"max_tokens":128,"stream":true}`,
			`{"type":"message_delta","usage":{"output_tokens":3}}`, proxypolicy.WireAnthropic},
		{"codex", "openai", "/responses", "gpt-4.1-mini",
			`{"model":"gpt-4.1-mini","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Test"}]}],"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object"}},{"type":"namespace","name":"message_user","tools":[]},{"type":"namespace","name":"multi_agent_v1","tools":[]},{"type":"namespace","name":"goals","tools":[]}],"tool_choice":"auto","parallel_tool_calls":true,"reasoning":{},"store":false,"include":["reasoning.encrypted_content"],"prompt_cache_key":"fixture-cache-key","client_metadata":{"x-codex-installation-id":"borrower-id"}}`,
			`{"type":"response.completed","response":{"usage":{"input_tokens":5,"output_tokens":3}}}`, proxypolicy.WireOpenAI},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			f := &fakeAPILender{resp: func(w io.Writer, req *http.Request) {
				body, _ := io.ReadAll(req.Body)
				model, body, err := proxypolicy.PrepareBody(tc.wire, body, proxypolicy.Identity{ClaudeDeviceID: "fake-lender-device"}, true)
				if err == nil && model != tc.model {
					err = fmt.Errorf("unexpected provider model %q", model)
				}
				if err == nil && (strings.Contains(string(body), "borrower-id") || req.Header.Get("Authorization") != "" || req.Header.Get("X-Api-Key") != "") {
					err = fmt.Errorf("proxy did not strip credentials or borrower identity")
				}
				if err == nil {
					biller := proxypolicy.ProviderBiller{Provider: tc.provider, Now: clock}
					_, err = biller.Preflight(t.Context(), proxypolicy.USDRequest{Method: req.Method, Path: req.URL.Path, Model: model, Body: body}, nil)
				}
				if err != nil {
					_, _ = fmt.Fprintf(w, "HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n%s", err)
					return
				}
				_, _ = fmt.Fprintf(w, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\ndata: %s\n\n", tc.stream)
			}}
			p, err := StartLocalProxy(LocalProxyOptions{Agent: tc.agent, LeaseID: "fixture", Wire: tc.wire, open: f.open})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Close() })
			post := func(body, auth string, status int) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.URL()+tc.uri, strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+auth)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				got, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != status || status == http.StatusOK && !strings.Contains(string(got), tc.stream) {
					t.Fatalf("proxy response = %d %s, want %d", resp.StatusCode, got, status)
				}
			}
			post(tc.body, "borrower-credential", http.StatusUnauthorized)
			post(tc.body, p.Secret(), http.StatusOK)
			if tc.agent == "codex" {
				for _, unsupported := range []string{`"type":"web_search"`, `"type":"namespace","name":"unknown","tools":[]`} {
					post(strings.Replace(tc.body, `"type":"namespace","name":"goals","tools":[]`, unsupported, 1), p.Secret(), http.StatusBadRequest)
				}
				post(strings.Replace(tc.body, `"model":`, `"model":"other","model":`, 1), p.Secret(), http.StatusBadRequest)
			}
		})
	}
}

func TestProviderLaunchEnvironmentIsolation(t *testing.T) {
	stubProviderLaunchCLI(t)
	for _, tt := range []struct {
		agent, provider, model string
	}{
		{"claude", "anthropic", "claude-sonnet-4-5"},
		{"codex", "openai", "gpt-4.1-mini"},
		{proxypolicy.OpenCodeGoProvider, proxypolicy.OpenCodeGoProvider, proxypolicy.OpenCodeGoModel},
		{"opencode", proxypolicy.OpenCodeConsoleProvider, proxypolicy.OpenCodeConsoleModel},
	} {
		t.Run(tt.provider, func(t *testing.T) {
			stateDir := t.TempDir()
			baseEnv := []string{
				"HOME=/tmp/borrower-home",
				"PATH=/tmp/borrower-bin",
				"KEEP_ME=1",
				"ANTHROPIC_API_KEY=leak-anthropic-key",
				"anthropic_base_url=https://leak.invalid",
				"ANTHROPIC_DEFAULT_HAIKU_MODEL=leak-haiku",
				"CLAUDE_CODE_OAUTH_TOKEN=leak-claude-oauth",
				"CLAUDE_CODE_USE_VERTEX=1",
				"CLAUDE_CODE_DISABLE_TERMINAL_TITLE=leak-title",
				"ENABLE_TOOL_SEARCH=true",
				"MAX_THINKING_TOKENS=123",
				"OPENAI_API_KEY=leak-openai-key",
				"OPENAI_BASE_URL=https://leak.invalid",
				"openai_model=leak-openai-model",
				"CHATGPT_TOKEN=leak-chatgpt",
				"CODEX_API_KEY=leak-codex-key",
				"CODEX_EXTRA=leak-codex-extra",
				"CODEX_HOME=/tmp/borrower-codex-home",
				"OPENCODE_AUTH_CONTENT=leak-opencode-auth",
				"OPENCODE_CONFIG_CONTENT=leak-opencode-config",
				"OTEL_EXPORTER_OTLP_ENDPOINT=https://leak.invalid",
				"XDG_CONFIG_HOME=/tmp/borrower-xdg-config",
				"XDG_DATA_HOME=/tmp/borrower-xdg-data",
				"XDG_CACHE_HOME=/tmp/borrower-xdg-cache",
				"XDG_STATE_HOME=/tmp/borrower-xdg-state",
				"HTTP_PROXY=https://leak.invalid",
				"https_proxy=https://leak.invalid",
				"ALL_PROXY=socks5://leak.invalid",
				"GLOBAL_AGENT_HTTP_PROXY=https://leak.invalid",
				"GLOBAL_AGENT_NO_PROXY=*",
				"NO_PROXY=leak-no-proxy",
				"no_proxy=leak-no-proxy",
				EnvProxyToken + "=leak-proxy-token",
				EnvStatusAddr + "=leak-status-addr",
				EnvStatusKey + "=leak-status-key",
				EnvChainStatusLine + "=leak-chain-status",
			}
			spec, err := BuildLaunch(LaunchParams{
				Agent: tt.agent, Provider: tt.provider, ProxyURL: "http://127.0.0.1:12345", Secret: "stub-key",
				StateDir: stateDir, LeaseModel: tt.model, BaseEnv: baseEnv,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, kv := range spec.Env {
				if strings.Contains(kv, "leak") {
					t.Errorf("borrower configuration leaked: %s", kv)
				}
			}
			for key, want := range map[string]string{"HOME": "/tmp/borrower-home", "PATH": "/tmp/borrower-bin", "KEEP_ME": "1"} {
				if got := envValue(spec.Env, key); got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			wantCodexHome := ""
			if tt.agent == "codex" {
				wantCodexHome = "/tmp/borrower-codex-home"
			}
			if got := envValue(spec.Env, "CODEX_HOME"); got != wantCodexHome {
				t.Errorf("CODEX_HOME = %q, want %q", got, wantCodexHome)
			}
			if envValue(spec.Env, "NO_PROXY") != "127.0.0.1,localhost" || envValue(spec.Env, "no_proxy") != "127.0.0.1,localhost" {
				t.Errorf("NO_PROXY = %q / %q", envValue(spec.Env, "NO_PROXY"), envValue(spec.Env, "no_proxy"))
			}
			switch tt.agent {
			case "claude":
				if envValue(spec.Env, "ENABLE_TOOL_SEARCH") != "false" || envValue(spec.Env, "MAX_THINKING_TOKENS") != "0" {
					t.Errorf("Claude overrides missing: %v", spec.Env)
				}
			case "codex":
				if envValue(spec.Env, EnvProxyToken) != "stub-key" {
					t.Error("Codex proxy token missing")
				}
			case "opencode", proxypolicy.OpenCodeGoProvider:
				root := filepath.Join(stateDir, "borrowed-opencode", tt.provider)
				for key, sub := range map[string]string{
					"XDG_CONFIG_HOME": "config",
					"XDG_DATA_HOME":   "data",
					"XDG_CACHE_HOME":  "cache",
					"XDG_STATE_HOME":  "state",
				} {
					if got, want := envValue(spec.Env, key), filepath.Join(root, sub); got != want {
						t.Errorf("%s = %q, want %q", key, got, want)
					}
				}
				if envValue(spec.Env, "OPENCODE_AUTH_CONTENT") != "{}" || envValue(spec.Env, "OPENCODE_CONFIG_CONTENT") == "leak-opencode-config" {
					t.Error("OpenCode credentials/config were not isolated")
				}
			}
			if _, err := os.Stat(filepath.Join(stateDir, "borrowed-opencode")); !os.IsNotExist(err) {
				t.Errorf("BuildLaunch created OpenCode state directory: %v", err)
			}
		})
	}
}

func TestLaunchWireRouting(t *testing.T) {
	for _, tc := range []struct {
		agent, provider string
		want            proxypolicy.Wire
		wantErr         bool
	}{
		{"claude", "anthropic", proxypolicy.WireAnthropic, false},
		{"claude", " Anthropic ", proxypolicy.WireAnthropic, false},
		{"claude", "", proxypolicy.WireAnthropic, false},
		{"claude", "openai", "", true},
		{"codex", "openai", proxypolicy.WireOpenAI, false},
		{"codex", "", proxypolicy.WireCodex, false},
		{"codex", "anthropic", "", true},
		{"opencode", proxypolicy.OpenCodeConsoleProvider, proxypolicy.WireOpenAI, false},
		{"opencode", "anthropic", proxypolicy.WireAnthropic, false},
		{"opencode", "", "", true},
		{"opencode", proxypolicy.OpenCodeGoProvider, "", true},
		{proxypolicy.OpenCodeGoProvider, proxypolicy.OpenCodeGoProvider, proxypolicy.WireOpenAI, false},
		{proxypolicy.OpenCodeGoProvider, proxypolicy.OpenCodeConsoleProvider, "", true},
		{"agy", "gemini", proxypolicy.WireGemini, false},
		{"unknown", "", "", true},
	} {
		got, err := LaunchWire(tc.agent, tc.provider)
		if (err != nil) != tc.wantErr || !tc.wantErr && got != tc.want {
			t.Errorf("LaunchWire(%q, %q) = %q, %v; want %q, error=%v", tc.agent, tc.provider, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestPrepareMeteredCodexBodySanitizesOnlyLocalNamespaces(t *testing.T) {
	body := []byte(`{
		"model":"gpt-4.1-mini",
		"input":[{"role":"user","content":"hi"}],
		"client_metadata":{"x-codex-installation-id":"borrower"},
		"tools":[
			{"type":"function","name":"exec_command","parameters":{"type":"object"}},
			{"type":"namespace","name":"message_user","tools":[]},
			{"type":"namespace","name":"multi_agent_v1","tools":[]},
			{"type":"namespace","name":"goals","tools":[]},
			{"type":"namespace","name":"other","tools":[]},
			{"type":"web_search"}
		]
	}`)
	out, err := prepareMeteredCodexBody(body)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := proxypolicy.ParseBody(out)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["client_metadata"]; ok {
		t.Error("client_metadata was not stripped")
	}
	if string(fields["model"]) != `"gpt-4.1-mini"` {
		t.Errorf("model changed: %s", fields["model"])
	}
	var tools []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(fields["tools"], &tools); err != nil {
		t.Fatal(err)
	}
	want := []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}{
		{"function", "exec_command"},
		{"namespace", "other"},
		{"web_search", ""},
	}
	if len(tools) != len(want) {
		t.Fatalf("tools = %+v, want %+v", tools, want)
	}
	for i := range want {
		if tools[i] != want[i] {
			t.Errorf("tools[%d] = %+v, want %+v", i, tools[i], want[i])
		}
	}
	for _, bad := range []string{"not json", `{"tools":{}}`} {
		if _, err := prepareMeteredCodexBody([]byte(bad)); err == nil {
			t.Errorf("prepareMeteredCodexBody(%s) succeeded", bad)
		}
	}
}

func TestGenericOpenCodeLaunchIsolation(t *testing.T) {
	orig := lookPath
	lookPath = func(file string) (string, error) { return "/usr/bin/" + file, nil }
	t.Cleanup(func() { lookPath = orig })

	stateDir := t.TempDir()
	for _, provider := range []string{"openrouter", "deepseek"} {
		t.Run(provider, func(t *testing.T) {
			spec, err := BuildLaunch(LaunchParams{
				Agent:    "opencode",
				Provider: provider,
				ProxyURL: "http://127.0.0.1:43210",
				Secret:   "proxy-secret",
				Model:    "openai/gpt-4.1-mini",
				StateDir: stateDir,
				BaseEnv: []string{
					"PATH=/usr/bin",
					"HOME=/home/borrower",
					"XDG_DATA_HOME=/home/borrower/.local/share",
					"XDG_CONFIG_HOME=/home/borrower/.config",
					"OPENROUTER_API_KEY=sk-or-personal",
					"DEEPSEEK_API_KEY=sk-ds-personal",
					"OPENAI_API_KEY=sk-openai-personal",
					"HTTP_PROXY=http://corp.proxy:8080",
					"OPENCODE_AUTH_CONTENT={\"openrouter\":{\"key\":\"personal\"}}",
					`OPENCODE_CONFIG_CONTENT={"theme":"dark"}`,
				},
			})
			if err != nil {
				t.Fatalf("BuildLaunch() error = %v", err)
			}
			root := filepath.Join(stateDir, "borrowed-opencode", provider)
			for key, sub := range map[string]string{
				"XDG_CONFIG_HOME": "config",
				"XDG_DATA_HOME":   "data",
				"XDG_CACHE_HOME":  "cache",
				"XDG_STATE_HOME":  "state",
			} {
				if got, want := envValue(spec.Env, key), filepath.Join(root, sub); got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			for _, dropped := range []string{"OPENROUTER_API_KEY", "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "HTTP_PROXY"} {
				if v := envValue(spec.Env, dropped); v != "" {
					t.Errorf("%s leaked into generic opencode launch: %q", dropped, v)
				}
			}
			if envValue(spec.Env, "OPENCODE_AUTH_CONTENT") != "{}" {
				t.Errorf("OPENCODE_AUTH_CONTENT = %q, want {}", envValue(spec.Env, "OPENCODE_AUTH_CONTENT"))
			}
			if envValue(spec.Env, "OPENCODE_PURE") != "true" {
				t.Errorf("OPENCODE_PURE = %q, want true", envValue(spec.Env, "OPENCODE_PURE"))
			}
			if envValue(spec.Env, "NO_PROXY") != "127.0.0.1,localhost" {
				t.Errorf("NO_PROXY = %q", envValue(spec.Env, "NO_PROXY"))
			}
			var cfg map[string]any
			if err := json.Unmarshal([]byte(envValue(spec.Env, "OPENCODE_CONFIG_CONTENT")), &cfg); err != nil {
				t.Fatalf("OPENCODE_CONFIG_CONTENT invalid JSON: %v", err)
			}
			if cfg["theme"] != "dark" {
				t.Errorf("theme preference was not preserved in OPENCODE_CONFIG_CONTENT: %v", cfg)
			}
		})
	}
}
