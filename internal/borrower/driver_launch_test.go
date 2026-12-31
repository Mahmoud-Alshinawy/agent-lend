package borrower

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestBuildLaunch_DriverMode(t *testing.T) {
	old := lookPath
	lookPath = func(string) (string, error) { return "", errors.New("not installed") }
	t.Cleanup(func() { lookPath = old })

	base := []string{"PATH=/bin", "ANTHROPIC_API_KEY=mine", EnvStatusAddr + "=old"}
	p := LaunchParams{
		Agent: "codex", ProxyURL: "http://127.0.0.1:5555", Secret: "al-secret",
		StatusAddr: "127.0.0.1:6666", StatusKey: "k", BaseEnv: base,
	}
	// Without Driver a missing CLI is an error.
	if _, err := BuildLaunch(p); !errors.Is(err, ErrAgentNotInstalled) {
		t.Fatalf("non-driver launch without codex: %v", err)
	}

	p.Driver = true
	spec, err := BuildLaunch(p)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(spec.Args, " ")
	for _, want := range []string{
		"model_provider=agentlend",
		`model_providers.agentlend.base_url="http://127.0.0.1:5555"`,
		"model_providers.agentlend.requires_openai_auth=false",
		"model_providers.agentlend.supports_websockets=false",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("codex driver args missing %s: %s", want, args)
		}
	}
	if strings.Contains(args, "tui.status_line") {
		t.Errorf("driver args configure the TUI status line: %s", args)
	}
	if !slices.Contains(spec.Env, EnvProxyToken+"=al-secret") {
		t.Errorf("env = %v", spec.Env)
	}
	for _, kv := range spec.Env {
		if strings.HasPrefix(kv, EnvStatusAddr+"=") || strings.HasPrefix(kv, EnvStatusKey+"=") {
			t.Errorf("driver env carries the status channel: %s", kv)
		}
	}
	if spec.Path != "" {
		t.Errorf("path = %q", spec.Path)
	}

	// The interactive launch keeps the TUI status line and gets the same
	// app-server-compatible provider.
	lookPath = func(name string) (string, error) { return "/bin/" + name, nil }
	p.Driver = false
	spec, err = BuildLaunch(p)
	if err != nil {
		t.Fatal(err)
	}
	args = strings.Join(spec.Args, " ")
	if !strings.Contains(args, "requires_openai_auth=false") || !strings.Contains(args, "supports_websockets=false") || !strings.Contains(args, "tui.status_line") {
		t.Errorf("codex args = %s", args)
	}

	// Claude in driver mode never injects the status-line settings.
	p = LaunchParams{
		Agent: "claude", ProxyURL: "http://127.0.0.1:5555", Secret: "al-secret", BaseEnv: base, Driver: true,
		StatusLine: StatusLineDecision{Inject: true, Chain: "echo hi"},
	}
	spec, err = BuildLaunch(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Args) != 0 || spec.NativeStatus {
		t.Errorf("claude driver args = %v", spec.Args)
	}
	env := strings.Join(spec.Env, "\n")
	if !strings.Contains(env, "ANTHROPIC_BASE_URL=http://127.0.0.1:5555") || !strings.Contains(env, "ANTHROPIC_AUTH_TOKEN=al-secret") ||
		strings.Contains(env, "ANTHROPIC_API_KEY=mine") || strings.Contains(env, EnvChainStatusLine) || strings.Contains(env, EnvStatusAddr) {
		t.Errorf("claude driver env = %v", spec.Env)
	}
}

func TestSanitizeLendableAgents_UsageSummary(t *testing.T) {
	t.Parallel()
	high, low := 250.0, -3.0
	out := SanitizeLendableAgents([]protocol.LendableAgent{
		{Name: "claude", Usage: &protocol.AgentUsageSummary{FiveHourPct: &high, WeeklyPct: &low, ReservePct: 400}},
		{Name: "codex"},
	})
	u := out[0].Usage
	if u == nil || *u.FiveHourPct != 100 || *u.WeeklyPct != 0 || u.ReservePct != 100 {
		t.Errorf("usage = %+v", u)
	}
	if high != 250 {
		t.Error("sanitizing mutated the lender's value")
	}
	if out[1].Usage != nil {
		t.Errorf("codex usage = %+v", out[1].Usage)
	}
}

func TestHasFlag_StopsAtPrompt(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--print", "--", "--model=x"}, {"--", "--model", "x"}, {"--models"}} {
		if hasFlag(args, "--model") {
			t.Errorf("%q counts as passing --model", args)
		}
	}
	for _, args := range [][]string{{"--model", "x"}, {"-p", "--model=x", "--", "hi"}} {
		if !hasFlag(args, "--model") {
			t.Errorf("%q does not count as passing --model", args)
		}
	}
	if d := DecideClaudeStatusLine(t.TempDir(), []string{"--print", "--", "--settings=x"}, func(string) string { return "" }); strings.Contains(d.Why, "your own --settings") {
		t.Errorf("a prompt was read as --settings: %+v", d)
	}
}
