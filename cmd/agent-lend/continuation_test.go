package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestContinuationPeerReplacement(t *testing.T) {
	h := newHarness(t)
	path := h.paths.PeersPath()
	save := func(id, name string) {
		t.Helper()
		if err := borrower.SaveLender(path, config.Peer{ID: id, Name: name, Role: config.RoleLender, Token: "stub", SPKIPin: "sha256:00", AddedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	save("other", "original")
	save("original", "box")
	a, out := lineApp("")
	a.printConversationHint(borrower.BorrowedLease{PeerID: "original", PeerName: "box", Agent: "claude"})
	save("replacement", "box")
	for _, cmd := range strings.Split(out.String(), "`") {
		if !strings.HasSuffix(cmd, " --continue") {
			continue
		}
		args := strings.Fields(cmd)
		if args[3] == "--peer" {
			p, err := borrower.FindLender(path, args[4], "")
			if err == nil {
				t.Fatalf("old command %s redirected to %s", cmd, p.ID)
			}
		}
		if h.run(t, "", args[1:]...) == exitOK || !strings.Contains(h.stderr.String(), "no paired lender with ID") {
			t.Fatal(h.stderr.String())
		}
		return
	}
	t.Fatal("no continuation command", out.String())
}

func TestLocalHistoryLaunch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	px, err := borrower.StartLocalProxy(borrower.LocalProxyOptions{Conn: &borrower.Conn{}})
	if err != nil {
		t.Fatal(err)
	}
	defer px.Close()
	for _, agent := range []string{"claude", "codex", "opencode", "agy"} {
		t.Run(agent, func(t *testing.T) {
			dir, other := t.TempDir(), t.TempDir()
			script := `#!/bin/sh
case " $* " in
  *" --continue "*|*" resume --last "*) read -r selected < latest ;;
  *" --resume borrowed "*|*" resume borrowed "*|*" --session borrowed "*|*" --conversation=borrowed "*) selected=borrowed ;;
  *) selected=fresh ;;
esac
printf '%s|%s' "$PWD" "$selected"
`
			if err := os.WriteFile(filepath.Join(bin, agent), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			launch := func(cwd string, args []string, want string) {
				t.Helper()
				spec, err := borrower.BuildLaunch(borrower.LaunchParams{Agent: agent, Provider: "deepseek", ProxyURL: px.URL(), Secret: "stub", AgentArgs: args, Cwd: cwd, BaseEnv: []string{"HOME=" + bin}})
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), spec.Path, spec.Args...)
				cmd.Dir, cmd.Env = cwd, spec.Env
				got, err := cmd.Output()
				if err != nil || string(got) != cwd+"|"+want {
					t.Fatalf("args %q result %q err %v", spec.Args, got, err)
				}
			}
			latest := func(cwd, id string) {
				if err := os.WriteFile(filepath.Join(cwd, "latest"), []byte(id+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			launch(dir, nil, "fresh")
			latest(dir, "borrowed")
			latest(dir, "personal")
			launch(dir, nil, "fresh")
			launch(dir, continueArgs(agent), "personal")
			latest(other, "other-project")
			launch(other, continueArgs(agent), "other-project")
			pick := map[string]string{"claude": "--resume", "codex": "resume", "opencode": "--session", "agy": "--conversation"}
			launch(dir, []string{pick[agent], "borrowed"}, "borrowed")
			a, out := lineApp("")
			a.printProxyBanner(borrower.BorrowedLease{Agent: agent}, borrower.ProxyStatus{Lender: "box"}, px, borrower.LaunchSpec{}, false)
			if !strings.Contains(out.String(), "latest local conversation may be personal") || !strings.Contains(out.String(), "shared with box") {
				t.Error(out.String())
			}
		})
	}
}

func TestProxySummaryAvailability(t *testing.T) {
	now := time.Unix(1800000000, 0)
	lease := borrower.BorrowedLease{Agent: "claude", PeerID: "abc"}
	for _, tc := range []struct {
		name   string
		status borrower.ProxyStatus
		want   string
	}{
		{"ended", borrower.ProxyStatus{Ended: true}, "Lease ended"},
		{"paused", borrower.ProxyStatus{Paused: true}, "Lease paused"},
		{"stale", borrower.ProxyStatus{}, "Could not confirm"},
		{"expired", borrower.ProxyStatus{}, "Lease expired"},
		{"blocked", borrower.ProxyStatus{MaxTokens: 100, TokenUsage: protocol.TokenUsage{Requests: 1, Incomplete: 1}}, "Generation blocked"},
		{"pending", borrower.ProxyStatus{MaxTokens: 100, TokenUsage: protocol.TokenUsage{Pending: true}}, "unconfirmed"},
		{"in flight", borrower.ProxyStatus{MaxTokens: 100, TokenUsage: protocol.TokenUsage{Pending: true, InFlight: true}}, "in flight"},
		{"limit", borrower.ProxyStatus{MaxTokens: 100, TokenUsage: protocol.TokenUsage{Requests: 1, Input: 100}}, "limit reached"},
		{"withheld", borrower.ProxyStatus{Balance: protocol.Balance{Version: 1, Limit: 100, Reserved: 50, Uncertain: 50}}, "Withheld"},
		{"exhausted", borrower.ProxyStatus{Balance: protocol.Balance{Version: 1, Limit: 100, Confirmed: 100}}, "exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, out := lineApp("")
			l := lease
			if tc.name == "expired" {
				l.ExpiresAt = &now
			}
			a.writeProxySummary(l, tc.status, borrower.ProxyStats{Requests: 1, Generations: 1}, tc.name != "stale", now)
			if !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "--continue") || strings.Contains(out.String(), "Resume with") || tc.status.GenerationBlocked() && strings.Contains(out.String(), "Wait for") {
				t.Error(out.String())
			}
		})
	}
	for _, tc := range []struct {
		usage         protocol.TokenUsage
		stats         borrower.ProxyStats
		session, want string
	}{
		{protocol.TokenUsage{Requests: 1}, borrower.ProxyStats{Requests: 1, Generations: 1, Complete: 1}, "0 in / 0 out tokens.", "Lease total: 0 input, 0 output"},
		{protocol.TokenUsage{Requests: 2, Input: 10, Incomplete: 1}, borrower.ProxyStats{Requests: 2, Generations: 2, Complete: 1, InputTokens: 10}, "10 in / 0 out tokens (partial)", "Incomplete token data"},
		{protocol.TokenUsage{}, borrower.ProxyStats{Requests: 1, Generations: 1}, "session token usage unavailable", "Lease token usage unavailable"},
	} {
		a, out := lineApp("")
		a.writeProxySummary(lease, borrower.ProxyStatus{TokenUsage: tc.usage}, tc.stats, true, now)
		if !strings.Contains(out.String(), tc.session) || !strings.Contains(out.String(), tc.want) || !strings.Contains(out.String(), "--peer-id abc --continue") {
			t.Error(out.String())
		}
	}
}
