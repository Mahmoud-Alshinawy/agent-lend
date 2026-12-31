package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// Scripts and habits from the time of chat mode get a reason, not a run in
// another mode or an unknown-flag error.
func TestChatRemoved_CommandsAndFlags(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"use", "claude", "--chat"},
		{"use", "--chat=true", "codex", "fix it"},
		{"use", "claude", "--exec", "hi", "--mode", "auto"},
		{"use", "claude", "--allow=/tmp"},
		{"use", "claude", "--turns", "3"},
		{"use", "claude", "--private"},
		{"request", "--agent", "claude"},
		{"open", "--lease", "l1"},
		{"stop", "--summary"},
		{"release", "--summary", "l1"},
		{"peers", "trust", "bob", "--turns", "5"},
		{"config", "set", "lender.max_concurrent_sessions", "3"},
		{"config", "get", "lender.allow_experimental_agents"},
	} {
		h := newHarness(t)
		if code := h.run(t, "", args...); code != exitUsage || !strings.Contains(h.stderr.String(), "chat mode") || !strings.Contains(h.stderr.String(), "was removed") {
			t.Errorf("%v: exit %d, stderr %q", args, code, h.stderr.String())
		}
	}
}

// Agents and hooks set up by an older version must not find a command that
// still acts for a lender.
func TestChatRemoved_InternalCommands(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"_mcp-bridge", "_agy-hook"} {
		h := newHarness(t)
		if code := h.run(t, "{}", name); code != exitUsage || h.stdout.Len() != 0 {
			t.Errorf("%s: exit %d, stdout %q", name, code, h.stdout.String())
		}
	}
}

func TestChatRemoved_HistoryEntry(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	if err := borrower.SaveLender(h.paths.PeersPath(), config.Peer{ID: "p1", Name: "alice", Role: config.RoleLender, Token: "tok", Endpoints: config.PeerEndpoints{LAN: "127.0.0.1:1"}}); err != nil {
		t.Fatal(err)
	}
	entry, err := borrower.NewHistoryBook(h.paths.DataDir).Upsert(borrower.BorrowedSession{
		Agent: "codex", Mode: protocol.ModeChat, PeerID: "p1", PeerName: "alice", LeaseID: "l1", WorkingDir: t.TempDir(), LastUsedAt: time.Now().UTC(), LeaseState: "ended", ResumeKind: "chat-session",
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := h.run(t, "", "history", "--list"); code != exitOK || !strings.Contains(h.stdout.String(), entry.ID) || !strings.Contains(h.stdout.String(), "[chat]") {
		t.Errorf("history --list: exit %d\n%s", code, h.stdout.String())
	}
	if code := h.run(t, "1\n", "history"); code != exitError || !strings.Contains(h.stderr.String(), "chat mode was removed. Start a new one with `agent-lend use codex`") {
		t.Errorf("resume: exit %d, stderr %q", code, h.stderr.String())
	}
}

// A turn cap can't be enforced any more, so a rule that has one stops
// approving instead of becoming looser.
func TestChatRemoved_SavedTurnCapNeverAutoApproves(t *testing.T) {
	t.Parallel()
	policy := &config.AutoApprovePolicy{Enabled: true, MaxHours: 2, MaxTurns: 7}
	if policy.Allows("claude", false, false, time.Hour, 0, 0, 0, 0) {
		t.Error("a rule with a turn cap approved a request without one")
	}
	if got := formatAutoApprove(policy); !strings.Contains(got, "popup") || !strings.Contains(got, "7 turns") {
		t.Errorf("shown as %q", got)
	}
}

// oneOffPrompts can be mistaken for flags, subcommands or shell syntax.
var oneOffPrompts = []string{"fix the bug", "--model=other", "-c", "resume", "--dangerously-skip-permissions", "$(touch x); `id` \"q\"\nline two"}

func TestPromptArgs_StayOnePrompt(t *testing.T) {
	stubAgentCLIs(t)
	for _, tt := range []struct {
		agent, model string
		want         func(prompt string) []string
		modelSetting string
	}{
		{"claude", "opus", func(p string) []string { return []string{"--print", "--", p} }, "ANTHROPIC_MODEL=opus"},
		{"codex", "gpt-x", func(p string) []string { return []string{"exec", "--", p} }, `model="gpt-x"`},
		{"opencode", "m", func(p string) []string { return []string{"run", "--standalone", "--", p} }, `"model":"openrouter/m"`},
		{"agy", "", func(p string) []string {
			if p[0] == '-' {
				p = " " + p
			}
			return []string{"--print=" + p}
		}, ""},
	} {
		for _, prompt := range oneOffPrompts {
			params := borrower.LaunchParams{
				Agent: tt.agent, ProxyURL: "http://127.0.0.1:1", Secret: "s", Model: tt.model,
				StateDir: t.TempDir(), AgentArgs: proxyRun{prompt: prompt}.args(tt.agent),
			}
			if tt.agent == "opencode" {
				params.Provider = "openrouter"
			}
			spec, err := borrower.BuildLaunch(params)
			if err != nil {
				t.Errorf("%s %q: %v", tt.agent, prompt, err)
				continue
			}
			want := tt.want(prompt)
			if len(spec.Args) < len(want) || strings.Join(spec.Args[len(spec.Args)-len(want):], "\x00") != strings.Join(want, "\x00") {
				t.Errorf("%s %q: args %q, want them to end in %q", tt.agent, prompt, spec.Args, want)
			}
			if !strings.Contains(strings.Join(append(spec.Args, spec.Env...), "\n"), tt.modelSetting) {
				t.Errorf("%s %q: the lease's model was dropped", tt.agent, prompt)
			}
			for _, a := range spec.Args[:len(spec.Args)-len(want)] {
				if strings.Contains(a, "permission") || strings.Contains(a, "sandbox") || strings.Contains(a, "approval") || strings.Contains(a, "--auto") {
					t.Errorf("%s: %q changes the borrower's permission settings", tt.agent, a)
				}
			}
		}
	}
}

// The prompt reaches the borrower's own CLI, which talks to the lender.
func TestUse_OneOffPrompt(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("shell fixture")
	}
	p := newAPIPair(t)
	bin := t.TempDir()
	if err := os.WriteFile(bin+"/claude", []byte("#!/bin/sh\nfor a; do last=$a; done\nprintf '%s|%s|%s' \"$ANTHROPIC_BASE_URL\" \"$#\" \"$last\" > \"$TEST_CLAUDE_OUT\"\nexit 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	out := bin + "/out"
	t.Setenv("PATH", bin)
	t.Setenv("TEST_CLAUDE_OUT", out)
	for _, args := range [][]string{
		{"use", "claude", "say hi", "--hours", "1"},
		{"use", "claude", "--exec", "--model=x"},
		{"use", "claude", "--", "-p", "native"},
	} {
		prompt := args[2]
		if prompt == "--exec" || prompt == "--" {
			prompt = args[len(args)-1]
		}
		if code := p.borrower.run(t, "", args...); code != 5 {
			t.Fatalf("%v: exit %d, want the CLI's own 5: %s", args, code, p.borrower.stderr.String())
		}
		got, err := os.ReadFile(out)
		if err != nil || !strings.HasPrefix(string(got), "http://127.0.0.1:") || !strings.HasSuffix(string(got), "|"+prompt) {
			t.Errorf("%v ran claude with %q, %v", args, got, err)
		}
	}
	for _, args := range [][]string{{"use", "claude", " "}, {"use", "claude", "--exec", ""}, {"use", "claude", "hi", "--", "-p"}} {
		if code := p.borrower.run(t, "", args...); code != exitUsage || !strings.Contains(p.borrower.stderr.String(), "prompt") {
			t.Errorf("%v: exit %d, %s", args, code, p.borrower.stderr.String())
		}
	}
}
