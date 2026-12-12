package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testOpenCodeExport = `[
 {"id":"c1","integrationID":"openai","label":"work","active":true,"value":{"type":"key","key":"sk-openai"}},
 {"id":"c2","integrationID":"anthropic","label":"home","active":true,"value":{"type":"key","key":"sk-anthropic"}},
 {"id":"c3","integrationID":"openai","label":"oauth","active":false,"value":{"type":"oauth","refresh":"rt"}}
]`

// openCodeFixture wires an OpenCode adapter to a fake runner that answers
// like OpenCode 2.5 with a working lockdown.
type openCodeFixture struct {
	oc     *OpenCode
	dirs   *tempDirs
	runner *fakeRunner
	// agents returns the `debug agents` output for a config path.
	agents  func(t *testing.T, configPath string) []byte
	sources func(root string) []byte
	dbPath  func(env []string) string
}

func newOpenCodeFixture(t *testing.T) *openCodeFixture {
	t.Helper()
	locked := readTestdata(t, "opencode_debug_agents.json")
	f := &openCodeFixture{dirs: newTempDirs(t)}
	f.agents = func(t *testing.T, configPath string) []byte {
		if strings.HasSuffix(configPath, "control-config.json") {
			return withControlRule(t, locked)
		}
		return locked
	}
	f.sources = func(root string) []byte {
		out, _ := json.Marshal([]map[string]string{
			{"type": "directory", "path": filepath.Join(root, "xdg", "config", "opencode")},
			{"type": "document", "path": filepath.Join(root, "session-config.json")},
		})
		return out
	}
	f.dbPath = func(env []string) string {
		data, _ := envValue(env, "XDG_DATA_HOME")
		return filepath.Join(data, "opencode", "opencode.db")
	}
	f.runner = &fakeRunner{handle: func(req runRequest) ([]byte, error) {
		args := strings.Join(req.Args, " ")
		cfg, _ := envValue(req.Env, "OPENCODE_CONFIG")
		switch {
		case args == "--version":
			return []byte("2.5.0\n"), nil
		case strings.HasPrefix(args, "auth export"):
			return []byte(testOpenCodeExport), nil
		case args == "auth import --standalone":
			return []byte("imported 1 credential\n"), nil
		case args == "debug paths db":
			return []byte(f.dbPath(req.Env) + "\n"), nil
		case args == "debug config --standalone":
			return f.sources(filepath.Dir(cfg)), nil
		case args == "debug agents --standalone":
			return f.agents(t, cfg), nil
		}
		return nil, errors.New("unexpected command " + args)
	}}
	f.oc = &OpenCode{Binary: testBinary(t), goos: "linux", run: f.runner.run, lenderEnv: []string{"HOME=/home/lender"}}
	return f
}

// withControlRule appends an allow rule for read to every agent, the way
// OpenCode resolves the control config.
func withControlRule(t *testing.T, agents []byte) []byte {
	t.Helper()
	var list []map[string]any
	if err := json.Unmarshal(agents, &list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		perms := a["permissions"].([]any)
		a["permissions"] = append(perms, map[string]any{"action": "read", "resource": "*", "effect": "allow"})
	}
	out, _ := json.Marshal(list)
	return out
}

func (f *openCodeFixture) opts() PrepareOpts {
	return PrepareOpts{
		SessionID: "s1",
		SelfExe:   "/opt/agent-lend/bin/agent-lend",
		Provider:  "openai",
		Model:     "gpt-6.2-sol",
		IPCEnv:    []string{"AGENT_LEND_IPC_SECRET=s3cret", "AGENT_LEND_MCP_ADDR=/run/x.sock"},
		BaseEnv: []string{
			"PATH=/usr/bin", "HOME=/home/lender", "XDG_DATA_HOME=/home/lender/.local/share",
			"OPENCODE_CONFIG=/home/lender/.config/opencode/opencode.json", "OPENCODE_SERVER_PASSWORD=pw",
		},
		Dirs: f.dirs,
	}
}

func TestOpenCodePrepareIsolatesEverything(t *testing.T) {
	f := newOpenCodeFixture(t)
	spec, err := f.oc.Prepare(context.Background(), f.opts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = spec.Cleanup() }()
	root := spec.EphemeralDir

	want := map[string]string{
		"HOME":                            filepath.Join(root, "home"),
		"XDG_CONFIG_HOME":                 filepath.Join(root, "xdg", "config"),
		"XDG_DATA_HOME":                   filepath.Join(root, "xdg", "data"),
		"XDG_STATE_HOME":                  filepath.Join(root, "xdg", "state"),
		"XDG_CACHE_HOME":                  filepath.Join(root, "xdg", "cache"),
		"OPENCODE_CONFIG":                 filepath.Join(root, "session-config.json"),
		"OPENCODE_DISABLE_CLAUDE_CODE":    "1",
		"OPENCODE_DISABLE_PROJECT_CONFIG": "1",
		"AGENT_LEND_IPC_SECRET":           "s3cret",
	}
	for k, v := range want {
		if got, _ := envValue(spec.Env, k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if _, ok := envValue(spec.Env, "OPENCODE_SERVER_PASSWORD"); ok {
		t.Error("the lender's OPENCODE_* variables must not reach the session")
	}
	if _, ok := envValue(spec.Env, "USERPROFILE"); ok {
		t.Error("USERPROFILE is only set on Windows")
	}
	if spec.Dir != filepath.Join(root, "cwd") {
		t.Fatalf("Dir = %q", spec.Dir)
	}

	// The credential import got only the lease provider's API key.
	imports := f.runner.callsWith("auth", "import")
	if len(imports) != 1 {
		t.Fatalf("auth import ran %d times", len(imports))
	}
	stdin := string(imports[0].Stdin)
	if !strings.Contains(stdin, "sk-openai") || strings.Contains(stdin, "sk-anthropic") || strings.Contains(stdin, "oauth") {
		t.Fatalf("import stdin = %s", stdin)
	}
	for _, c := range f.runner.calls {
		for _, a := range c.Args {
			if strings.Contains(a, "sk-") {
				t.Fatalf("a secret was passed in argv: %v", c.Args)
			}
		}
	}
	if exports := f.runner.callsWith("auth", "export", "openai"); len(exports) != 1 || exports[0].Env[0] != "HOME=/home/lender" {
		t.Fatal("the export must read the lender's own store")
	}

	// The self-test ran against the session config and the control.
	agentCalls := f.runner.callsWith("debug", "agents")
	if len(agentCalls) != 2 {
		t.Fatalf("debug agents ran %d times, want control + locked", len(agentCalls))
	}

	// The final config has the MCP server; the self-tested and stats ones don't.
	var cfg map[string]any
	data, err := os.ReadFile(filepath.Join(root, "session-config.json"))
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		t.Fatalf("read session config: %v", err)
	}
	servers := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	if len(servers) != 1 || servers["remote"] == nil {
		t.Fatalf("mcp servers = %v", servers)
	}
	if strings.Contains(string(data), "s3cret") {
		t.Fatal("the config must not contain the IPC secret")
	}

	args, err := spec.TurnArgs("hi", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(args, " "); got != "run --standalone --format json --model openai/gpt-6.2-sol -- hi" {
		t.Fatalf("TurnArgs = %q", got)
	}
}

func TestOpenCodeUserProfileOnWindows(t *testing.T) {
	f := newOpenCodeFixture(t)
	f.oc.goos = "windows"
	spec, err := f.oc.Prepare(context.Background(), f.opts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = spec.Cleanup() }()
	if got, _ := envValue(spec.Env, "USERPROFILE"); got != filepath.Join(spec.EphemeralDir, "home") {
		t.Fatalf("USERPROFILE = %q", got)
	}
}

func TestOpenCodePrepareFailuresLeaveNothing(t *testing.T) {
	tests := []struct {
		name  string
		setup func(f *openCodeFixture)
		want  string
	}{
		{"database outside the session", func(f *openCodeFixture) {
			f.dbPath = func([]string) string { return "/home/lender/.local/share/opencode/opencode.db" }
		}, "outside the session"},
		{"extra config source", func(f *openCodeFixture) {
			f.sources = func(root string) []byte {
				return []byte(`[{"type":"document","path":"/dev/shm/opencode.json"}]`)
			}
		}, "/dev/shm/opencode.json"},
		{"unreadable config sources", func(f *openCodeFixture) {
			f.sources = func(string) []byte { return []byte("nope") }
		}, "debug config"},
		{"mistyped permissions key", func(f *openCodeFixture) {
			typo := readTestdata(t, "opencode_debug_agents_typo.json")
			f.agents = func(t *testing.T, cfg string) []byte {
				if strings.HasSuffix(cfg, "control-config.json") {
					return withControlRule(t, typo)
				}
				return typo
			}
		}, "still allowed"},
		{"control rule missing", func(f *openCodeFixture) {
			locked := readTestdata(t, "opencode_debug_agents.json")
			f.agents = func(*testing.T, string) []byte { return locked }
		}, "control"},
		{"no agents listed", func(f *openCodeFixture) {
			f.agents = func(*testing.T, string) []byte { return []byte("[]") }
		}, "debug agents"},
		{"provider has only OAuth", func(f *openCodeFixture) {
			f.runner.handle = wrapHandle(f.runner.handle, "auth export", []byte(`[{"integrationID":"openai","value":{"type":"oauth"}}]`))
		}, "OAuth"},
		{"provider missing", func(f *openCodeFixture) {
			f.runner.handle = wrapHandle(f.runner.handle, "auth export", []byte(`[]`))
		}, "no openai credential"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newOpenCodeFixture(t)
			tt.setup(f)
			_, err := f.oc.Prepare(context.Background(), f.opts())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Prepare err = %v, want mention of %q", err, tt.want)
			}
			if left := f.dirs.entries(t); len(left) != 0 {
				t.Fatalf("failed Prepare left %v", left)
			}
			if n := len(f.runner.callsWith("auth", "import")); n != 0 {
				t.Fatalf("credential imported despite the failure (%d imports)", n)
			}
		})
	}
}

func wrapHandle(next func(runRequest) ([]byte, error), prefix string, out []byte) func(runRequest) ([]byte, error) {
	return func(req runRequest) ([]byte, error) {
		if strings.HasPrefix(strings.Join(req.Args, " "), prefix) {
			return out, nil
		}
		return next(req)
	}
}

func TestOpenCodePrepareNeedsProvider(t *testing.T) {
	f := newOpenCodeFixture(t)
	opts := f.opts()
	opts.Provider = " "
	if _, err := f.oc.Prepare(context.Background(), opts); err == nil {
		t.Fatal("Prepare without a provider must fail")
	}
}

func TestOpenCodeAgentSurvivors(t *testing.T) {
	agent := func(rules ...[3]string) opencodeAgent {
		a := opencodeAgent{ID: "build"}
		for _, r := range rules {
			a.Permissions = append(a.Permissions, struct {
				Action   string `json:"action"`
				Resource string `json:"resource"`
				Effect   string `json:"effect"`
			}{r[0], r[1], r[2]})
		}
		return a
	}
	tests := []struct {
		name string
		a    opencodeAgent
		want []string
	}{
		{"locked", agent([3]string{"*", "*", "allow"}, [3]string{"*", "*", "deny"}, [3]string{"remote_*", "*", "allow"}, [3]string{"browser", "*", "deny"}), nil},
		{"no deny-all", agent([3]string{"*", "*", "allow"}), []string{"build:*"}},
		{"allow after deny", agent([3]string{"*", "*", "deny"}, [3]string{"bash", "*", "allow"}), []string{"build:bash"}},
		{"ask after deny", agent([3]string{"*", "*", "deny"}, [3]string{"read", "*.env", "ask"}), []string{"build:read"}},
		{"wildcard allow after deny", agent([3]string{"*", "*", "deny"}, [3]string{"r*", "*", "allow"}), []string{"build:r*"}},
		{"later deny-all wins", agent([3]string{"*", "*", "deny"}, [3]string{"bash", "*", "allow"}, [3]string{"*", "*", "deny"}), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.a.survivors()
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("survivors = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOpenCodeConfigLockdown(t *testing.T) {
	cfg := opencodeConfig("openai", "/bin/al", "/s/instructions.md", true)
	perms := cfg["permissions"].([]map[string]string)
	if perms[0]["action"] != "*" || perms[0]["effect"] != "deny" || perms[len(perms)-1]["action"] != "remote_*" {
		t.Fatalf("permissions = %v", perms)
	}
	policies := cfg["policies"].([]map[string]string)
	var providerAllow string
	for _, p := range policies {
		if p["action"] == "provider.use" && p["effect"] == "allow" {
			providerAllow = p["resource"]
		}
	}
	if providerAllow != "openai" {
		t.Fatalf("provider allow = %q", providerAllow)
	}
	agents := cfg["agents"].(map[string]any)
	for _, name := range []string{"explore", "general", "plan"} {
		if agents[name].(map[string]bool)["disabled"] != true {
			t.Errorf("sub-agent %s must be disabled", name)
		}
	}
	server := cfg["mcp"].(map[string]any)["servers"].(map[string]any)["remote"].(map[string]any)
	if cmd := server["command"].([]string); len(cmd) != 2 || cmd[0] != "/bin/al" || cmd[1] != "_mcp-bridge" {
		t.Fatalf("mcp command = %v", cmd)
	}
	noMCP := opencodeConfig("openai", "/bin/al", "/s/i.md", false)
	if n := len(noMCP["mcp"].(map[string]any)["servers"].(map[string]any)); n != 0 {
		t.Fatal("stats config must not start the bridge")
	}
}

func TestSelectOpenCodeCredentials(t *testing.T) {
	out, err := selectOpenCodeCredentials([]byte(testOpenCodeExport), "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(out, &got); err != nil || len(got) != 1 || got[0]["id"] != "c2" {
		t.Fatalf("selected = %s", out)
	}
	if _, err := selectOpenCodeCredentials([]byte("{"), "openai"); err == nil {
		t.Fatal("invalid export must fail")
	}
}

func TestOpenCodeDetect(t *testing.T) {
	tests := []struct {
		name, export, version string
		wantAuth              bool
		wantProblem           string
	}{
		{"key", testOpenCodeExport, "2.5.0", true, ""},
		{"oauth only", `[{"integrationID":"github-copilot","value":{"type":"oauth"}}]`, "2.5.0", false, "OAuth"},
		{"nothing", `[]`, "2.5.0", false, "no signed-in"},
		{"garbage", `nope`, "2.5.0", false, "can't read"},
		{"old", testOpenCodeExport, "1.14.2", false, "older than"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeRunner{handle: func(req runRequest) ([]byte, error) {
				if req.Args[0] == "--version" {
					return []byte(tt.version), nil
				}
				return []byte(tt.export), nil
			}}
			oc := &OpenCode{Binary: testBinary(t), run: r.run}
			res := oc.Detect(context.Background())
			if res.AuthOK != tt.wantAuth || !strings.Contains(res.Problem, tt.wantProblem) {
				t.Fatalf("Detect = %+v", res)
			}
			if tt.name == "key" && strings.Join(res.KeyProviders, ",") != "openai,anthropic" {
				t.Errorf("KeyProviders = %q, want the API-key integrations only, deduplicated", res.KeyProviders)
			}
			for _, p := range res.KeyProviders {
				if strings.Contains(p, "sk-") {
					t.Errorf("KeyProviders leaks a credential: %q", p)
				}
			}
		})
	}
}

func TestOpenCodeTurnArgs(t *testing.T) {
	got := strings.Join(opencodeTurnArgs("--help", "ses_abc", "openai/m"), " ")
	if got != "run --standalone --format json --session ses_abc --model openai/m -- --help" {
		t.Fatalf("args = %q", got)
	}
}

func TestParseOpenCodeStats(t *testing.T) {
	s, ok := parseOpenCodeStats(readTestdata(t, "opencode_stats.json"))
	if !ok || s.Turns == 0 || s.InputTokens == 0 {
		t.Fatalf("real stats = %+v, %v", s, ok)
	}
	tests := []struct {
		in      string
		ok      bool
		wantUSD *float64
	}{
		{`{"prompts":2,"tokens":{"input":10,"output":3},"cost":0.25}`, true, f64(0.25)},
		{`{"prompts":2,"tokens":{"input":10,"output":3},"cost":0}`, true, nil},
		{`{"tokens":{"input":10}}`, false, nil},
		{`garbage`, false, nil},
	}
	for _, tt := range tests {
		s, ok := parseOpenCodeStats([]byte(tt.in))
		if ok != tt.ok || !eqF(s.TotalCostUSD, tt.wantUSD) {
			t.Errorf("parse(%s) = %+v, %v", tt.in, s, ok)
		}
	}
}

func TestOpenCodeParserFixture(t *testing.T) {
	p := &opencodeParser{}
	events := parseAll(p, readTestdata(t, "opencode_run_tool.jsonl"))
	events = append(events, p.Finish()...)
	kinds := map[ExecEventKind]int{}
	for _, e := range events {
		kinds[e.Kind]++
		if e.Kind == EventToolCall && !strings.HasPrefix(e.ToolName, "remote_") {
			t.Errorf("tool call %q", e.ToolName)
		}
	}
	if kinds[EventToolCall] != 1 || kinds[EventToolResult] != 1 || kinds[EventUsage] == 0 || kinds[EventTurnEnd] != 1 {
		t.Fatalf("kinds = %v", kinds)
	}
	last := events[len(events)-1]
	if last.SessionID == "" {
		t.Fatal("turn_end must carry the session id for resume")
	}
	var usage *TelemetrySample
	for _, e := range events {
		if e.Kind == EventUsage {
			usage = e.Sample
		}
	}
	if usage.Turns != 1 || usage.InputTokens == 0 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestOpenCodeParserSynthetic(t *testing.T) {
	p := &opencodeParser{}
	lines := []string{
		`{"type":"step_start","sessionID":"ses_1"}`,
		`{"type":"tool_use","part":{"id":"t1","tool":"remote_run_command","state":{"status":"running","input":{"command":"make test"}}}}`,
		`{"type":"tool_use","part":{"id":"t1","tool":"remote_run_command","state":{"status":"error","error":"exit 2\nmore"}}}`,
		`{"type":"step_finish","part":{"cost":0.5,"tokens":{"input":100,"output":7}}}`,
		`{"type":"error","error":{"name":"APIError","data":{"message":"rate limited"}}}`,
		`not json`,
	}
	var events []ExecEvent
	for _, l := range lines {
		events = append(events, p.Parse([]byte(l))...)
	}
	if len(events) != 4 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Kind != EventToolCall || !strings.Contains(events[0].ToolBrief, "make test") {
		t.Errorf("call = %+v", events[0])
	}
	if !events[1].IsError || !strings.HasPrefix(events[1].ToolBrief, "exit 2") {
		t.Errorf("result = %+v", events[1])
	}
	if s := events[2].Sample; s == nil || *s.TotalCostUSD != 0.5 || s.InputTokens != 100 || s.Turns != 1 {
		t.Errorf("usage = %+v", events[2].Sample)
	}
	if events[3].Kind != EventError || events[3].Text != "rate limited" {
		t.Errorf("error = %+v", events[3])
	}
	p.Finish()
	// A second turn is counted, and totals keep growing.
	ev := p.Parse([]byte(`{"type":"step_finish","part":{"tokens":{"input":5,"output":1}}}`))
	if s := ev[0].Sample; s.Turns != 2 || s.InputTokens != 105 {
		t.Fatalf("second turn = %+v", s)
	}
}

func TestOpenCodeStartTelemetry(t *testing.T) {
	r := &fakeRunner{handle: func(runRequest) ([]byte, error) {
		return []byte(`{"prompts":1,"tokens":{"input":10,"output":2},"cost":0.01}`), nil
	}}
	oc := &OpenCode{run: r.run, PollInterval: 10 * 1e6}
	spec := &LaunchSpec{Command: "opencode", telemetryEnv: []string{"X=1"}, telemetryDir: t.TempDir()}
	got := make(chan TelemetrySample, 10)
	stop, err := oc.StartTelemetry(context.Background(), spec, func(s TelemetrySample) { got <- s })
	if err != nil {
		t.Fatal(err)
	}
	s := <-got
	stop()
	if s.Turns != 1 || s.InputTokens != 10 || *s.TotalCostUSD != 0.01 {
		t.Fatalf("sample = %+v", s)
	}
	if len(got) != 0 {
		t.Fatal("an unchanged sample must not be emitted twice")
	}
	if c := r.callsWith("stats", "--json", "--all", "--standalone"); len(c) == 0 || c[0].Env[0] != "X=1" {
		t.Fatal("stats must run with the session's stats env")
	}
	if _, err := oc.StartTelemetry(context.Background(), &LaunchSpec{}, func(TelemetrySample) {}); err == nil {
		t.Fatal("a foreign spec must be rejected")
	}
}
