package main

import (
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/borrower"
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
		{[]string{"use", "unknown", "--continue"}, "--continue requires"},
		{[]string{"use", "--provider", "deepseek", "--continue"}, "--continue requires"},
		{[]string{"use", "claude", "--peer-id", "x", "--peer", "y", "--continue"}, "--peer-id requires"},
		{[]string{"use", "--continue"}, "--continue requires"},
		{[]string{"use", "claude", "hello", "--continue"}, "--continue requires"},
		{[]string{"use", "codex", "--chat", "--continue"}, "--continue requires"},
		{[]string{"borrow", "claude", "--continue", "--", "--resume"}, "--continue requires"},
	}
	for _, c := range cases {
		h := newHarness(t)
		code := h.run(t, "", c.args...)
		if code == exitOK || !strings.Contains(h.stderr.String(), c.want) {
			t.Errorf("%v: exit %d, stderr %q", c.args, code, h.stderr.String())
		}
	}
}

func TestConversationContinuation(t *testing.T) {
	for _, tc := range []struct{ agent, latest, picker string }{
		{"claude", "--continue", "--resume"},
		{"codex", "resume --last", "resume"},
		{"opencode", "--continue", ""},
		{"agy", "--continue", ""},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			if got := strings.Join(continueArgs(tc.agent), " "); got != tc.latest {
				t.Fatalf("native continuation = %q, want %q", got, tc.latest)
			}
			a, out := lineApp("")
			lease := borrower.BorrowedLease{Agent: tc.agent, PeerName: "fedora-pc", PeerID: "paired-123"}
			a.printConversationHint(lease)
			base := "agent-lend use " + tc.agent + " --peer-id paired-123"
			if !strings.Contains(out.String(), base+" --continue") || tc.picker != "" && !strings.Contains(out.String(), base+" -- "+tc.picker) {
				t.Fatalf("bad continuation hint %q", out)
			}
			for _, peer := range []string{"--new", "test & whoami", "fake\x1b[2J", "$(echo x)", "two words"} {
				out.Reset()
				lease.PeerID = peer
				a.printConversationHint(lease)
				if strings.Contains(out.String(), "--peer") || strings.Contains(out.String(), peer) {
					t.Fatalf("unsafe command %q", out)
				}
			}
		})
	}
}
