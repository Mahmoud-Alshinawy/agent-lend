package main

import (
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestSplitAgentArgs(t *testing.T) {
	own, agent, ok := splitAgentArgs([]string{"claude", "--5h", "10", "--", "--resume", "--", "x"})
	if !ok || strings.Join(own, " ") != "claude --5h 10" || strings.Join(agent, " ") != "--resume -- x" {
		t.Fatalf("own=%v agent=%v ok=%v", own, agent, ok)
	}
	own = append(own, "more")
	if agent[0] != "--resume" {
		t.Fatal("own and agent args share storage")
	}
	if _, _, ok := splitAgentArgs([]string{"claude"}); ok {
		t.Fatal("found -- where there is none")
	}
}

func TestProxySupported(t *testing.T) {
	if err := proxySupported(nil, "alice", "claude", ""); err == nil || !strings.Contains(err.Error(), "lender needs to update agent-lend") {
		t.Errorf("nil list: %v", err)
	}
	old := lendableAgents{{Name: "claude", Available: true}}
	if err := proxySupported(old, "alice", "claude", ""); err == nil || !strings.Contains(err.Error(), "lender needs to update agent-lend") {
		t.Errorf("old lender: %v", err)
	}
	cur := lendableAgents{
		{Name: "claude", Available: true, Modes: []string{"proxy", "chat"}},
		{Name: "agy", Available: true, Modes: []string{"chat"}},
		{Name: "opencode", Available: true, Modes: []string{"proxy", "chat"}, Providers: []string{"deepseek", "groq"}, ProxyProviders: []string{"deepseek"}},
	}
	if err := proxySupported(cur, "alice", "claude", ""); err != nil {
		t.Errorf("claude: %v", err)
	}
	if err := proxySupported(cur, "alice", "agy", ""); err == nil || !strings.Contains(err.Error(), "--chat") {
		t.Errorf("agy: %v", err)
	}
	if err := proxySupported(cur, "alice", "opencode", "DeepSeek"); err != nil {
		t.Errorf("opencode deepseek: %v", err)
	}
	if err := proxySupported(cur, "alice", "opencode", "groq"); err == nil {
		t.Error("opencode groq accepted without an endpoint")
	}
	_ = protocol.ModeProxy
}

func TestUseProxyFlagErrors(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"use", "claude", "--bar", "--no-bar"}, "either --bar or --no-bar"},
		{[]string{"use", "codex", "--usd", "5"}, "--usd caps need --chat"},
		{[]string{"use", "claude", "--chat", "--", "--resume"}, "only runs in proxy mode"},
		{[]string{"use", "claude", "hello", "--", "--resume"}, "only runs in proxy mode"},
	}
	for _, c := range cases {
		h := newHarness(t)
		code := h.run(t, "", c.args...)
		if code == exitOK || !strings.Contains(h.stderr.String(), c.want) {
			t.Errorf("%v: exit %d, stderr %q", c.args, code, h.stderr.String())
		}
	}
}
