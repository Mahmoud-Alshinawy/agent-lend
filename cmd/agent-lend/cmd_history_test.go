package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/service"
)

func TestClaudeSessionMode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		args       []string
		recordable bool
		inject     bool
		existingID string
		resumeKind string
	}{
		{"empty interactive", nil, true, true, "", borrower.ResumeSessionID},
		{"print prompt", []string{"-p", "hello"}, true, true, "", borrower.ResumeSessionID},
		{"print with no-session-persistence", []string{"-p", "--no-session-persistence", "hello"}, false, false, "", ""},
		{"help flag", []string{"--help"}, false, false, "", ""},
		{"short help", []string{"-h"}, false, false, "", ""},
		{"version flag", []string{"--version"}, false, false, "", ""},
		{"subcommand doctor", []string{"doctor"}, false, false, "", ""},
		{"subcommand after value flag", []string{"--model", "sonnet", "mcp"}, false, false, "", ""},
		{"explicit session-id", []string{"--session-id", "abc-123"}, true, false, "abc-123", borrower.ResumeSessionID},
		{"explicit resume id", []string{"--resume", "def-456"}, true, false, "def-456", borrower.ResumeSessionID},
		{"explicit continue", []string{"--continue"}, true, false, "", borrower.ResumeCWDLatest},
		{"fork session", []string{"--resume", "def-456", "--fork-session"}, true, false, "", borrower.ResumeCWDLatest},
		{"bundled short -cp", []string{"-cp", "hi"}, true, false, "", borrower.ResumeCWDLatest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, inj, id, kind := claudeSessionMode(tc.args)
			if rec != tc.recordable || inj != tc.inject || id != tc.existingID || kind != tc.resumeKind {
				t.Fatalf("claudeSessionMode(%v) = (%v,%v,%q,%q), want (%v,%v,%q,%q)",
					tc.args, rec, inj, id, kind, tc.recordable, tc.inject, tc.existingID, tc.resumeKind)
			}
		})
	}
}

func TestHistoryResumeArgs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		entry borrower.BorrowedSession
		want  string
	}{
		{borrower.BorrowedSession{Agent: "claude", AgentSessionID: "u-1"}, "--resume u-1"},
		{borrower.BorrowedSession{Agent: "claude"}, "--continue"},
		{borrower.BorrowedSession{Agent: "codex", AgentSessionID: "u-2"}, "resume u-2"},
		{borrower.BorrowedSession{Agent: "codex"}, "resume --last"},
		{borrower.BorrowedSession{Agent: "opencode", AgentSessionID: "ses_1"}, "--session ses_1"},
		{borrower.BorrowedSession{Agent: "opencode"}, "--continue"},
		{borrower.BorrowedSession{Agent: "agy", AgentSessionID: "conv-1"}, "--conversation=conv-1"},
		{borrower.BorrowedSession{Agent: "agy"}, "--continue"},
	}
	for _, tc := range cases {
		got := strings.Join(historyResumeArgs(tc.entry), " ")
		if got != tc.want {
			t.Errorf("historyResumeArgs(%+v) = %q, want %q", tc.entry, got, tc.want)
		}
	}
}

func TestHistoryCLIFlagsAndSanitization(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	if code := h.run(t, "", "history", "--list"); code != exitOK || !strings.Contains(h.stdout.String(), "No borrowed session history") {
		t.Fatalf("empty history --list exited %d, out=%q err=%q", code, h.stdout.String(), h.stderr.String())
	}

	hb := borrower.NewHistoryBook(h.paths.DataDir)
	now := time.Now().UTC()
	e1, err := hb.Upsert(borrower.BorrowedSession{
		Agent:      "claude",
		Mode:       protocol.ModeProxy,
		PeerID:     "p-alice",
		PeerName:   "alice\x1b[31m",
		LeaseID:    "lease-1",
		WorkingDir: "/tmp/proj-a",
		LastUsedAt: now.Add(-10 * time.Minute),
		LeaseState: "active",
		Usage:      borrower.SessionUsage{Requests: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := hb.Upsert(borrower.BorrowedSession{
		Agent:      "opencode",
		Provider:   "deepseek",
		Mode:       protocol.ModeProxy,
		PeerID:     "p-bob",
		PeerName:   "bob",
		LeaseID:    "lease-2",
		WorkingDir: "/tmp/proj-b",
		LastUsedAt: now.Add(-2 * time.Minute),
		LeaseState: "ended",
		Usage:      borrower.SessionUsage{UsedUSD: 0.42},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Alias `sessions` + `--list` shows newest first, sanitized.
	if code := h.run(t, "", "sessions", "--list"); code != exitOK {
		t.Fatalf("sessions --list exited %d, err=%s", code, h.stderr.String())
	}
	out := h.stdout.String()
	if strings.Contains(out, "\x1b") {
		t.Fatalf("escape sequence leaked into history --list output: %q", out)
	}
	if !strings.Contains(out, e2.ID) || !strings.Contains(out, e1.ID) || !strings.Contains(out, "$0.42") || !strings.Contains(out, "4 reqs") {
		t.Fatalf("unexpected history --list output:\n%s", out)
	}

	// Filter by --agent and --peer.
	if code := h.run(t, "", "history", "--list", "--agent", "claude", "--peer", "alice"); code != exitOK {
		t.Fatalf("filtered history exited %d, err=%s", code, h.stderr.String())
	}
	if !strings.Contains(h.stdout.String(), e1.ID) || strings.Contains(h.stdout.String(), e2.ID) {
		t.Fatalf("filter failed: %s", h.stdout.String())
	}

	// --delete removes one entry.
	if code := h.run(t, "", "history", "--delete", e2.ID); code != exitOK {
		t.Fatalf("--delete exited %d, err=%s", code, h.stderr.String())
	}
	list, _ := hb.List()
	if len(list) != 1 || list[0].ID != e1.ID {
		t.Fatalf("after --delete got %+v", list)
	}

	// --clear empties all history.
	if code := h.run(t, "", "history", "--clear"); code != exitOK {
		t.Fatalf("--clear exited %d, err=%s", code, h.stderr.String())
	}
	if list, _ := hb.List(); len(list) != 0 {
		t.Fatalf("after --clear got %+v", list)
	}

	// Extra positional arg rejected.
	if code := h.run(t, "", "history", "extra"); code != exitUsage {
		t.Fatalf("history extra exited %d, want exitUsage", code)
	}
}

func TestHistoryContinueActiveAndExpiredLease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	bin := t.TempDir()
	argsFile := filepath.Join(bin, "claude-args")
	cwdFile := filepath.Join(bin, "claude-cwd")
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
case "$1" in
  --version) echo "2.1.0 (Claude Code)"; exit 0;;
  auth) echo '{"loggedIn":true}'; exit 0;;
esac
printf '%s' "$*" > "`+argsFile+`"
pwd > "`+cwdFile+`"
exit 0
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	credsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(credsDir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"tok","expiresAt":9999999999999}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	l, u := newHarness(t), newHarness(t)
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.ClaudeBinary = filepath.Join(bin, "claude")
	cfg.AutoApproveTrusted = false
	approver := &countingApprover{}
	d, err := service.StartDaemon(context.Background(), service.DaemonOptions{
		Paths:  l.paths,
		Config: &cfg,
		Lender: lender.DaemonOptions{
			Platform:     approver,
			LauncherOpts: []lender.LauncherOption{lender.WithCredentialsDir(credsDir)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()
	pairWith(t, l, u)

	// Start a fresh borrowed Claude session in workDir.
	if code := u.run(t, "", "use", "claude", "--project", workDir, "--hours", "1", "--no-bar"); code != exitOK {
		t.Fatalf("initial use claude failed (%d): %s", code, u.stderr.String())
	}
	firstArgs, err := os.ReadFile(argsFile)
	if err != nil || !strings.Contains(string(firstArgs), "--session-id ") {
		t.Fatalf("expected --session-id injected on fresh claude launch, got %q (%v)", firstArgs, err)
	}
	hb := borrower.NewHistoryBook(u.paths.DataDir)
	entries, err := hb.List()
	if err != nil || len(entries) != 1 || entries[0].AgentSessionID == "" {
		t.Fatalf("expected 1 recorded session with AgentSessionID, got %+v (%v)", entries, err)
	}
	capturedID := entries[0].AgentSessionID
	if approver.n.Load() != 1 {
		t.Fatalf("approvals = %d, want 1", approver.n.Load())
	}

	// Case A: Continue from `agent-lend history` while lease is still active (no new approval popup!).
	if code := u.run(t, "1\n", "history"); code != exitOK {
		t.Fatalf("history continue (active) failed (%d): %s", code, u.stderr.String())
	}
	secondArgs, err := os.ReadFile(argsFile)
	if err != nil || !strings.Contains(string(secondArgs), "--resume "+capturedID) {
		t.Fatalf("expected --resume %s, got %q (%v)", capturedID, secondArgs, err)
	}
	gotCwd, _ := os.ReadFile(cwdFile)
	if strings.TrimSpace(string(gotCwd)) != workDir {
		t.Fatalf("continued cwd = %q, want %q", strings.TrimSpace(string(gotCwd)), workDir)
	}
	if approver.n.Load() != 1 {
		t.Fatalf("Case A should not trigger a new approval, approvals = %d", approver.n.Load())
	}

	// Case B: Stop the lease, then continue from `agent-lend history` -> requests new lease and resumes exact session!
	if code := u.run(t, "", "stop", entries[0].LeaseID); code != exitOK {
		t.Fatalf("stop lease failed (%d): %s", code, u.stderr.String())
	}
	if code := u.run(t, "1\n1\n1\n1\n", "history"); code != exitOK {
		t.Fatalf("history continue (expired lease) failed (%d): %s", code, u.stderr.String())
	}
	thirdArgs, err := os.ReadFile(argsFile)
	if err != nil || !strings.Contains(string(thirdArgs), "--resume "+capturedID) {
		t.Fatalf("Case B expected --resume %s, got %q (%v)", capturedID, thirdArgs, err)
	}
	if approver.n.Load() != 2 {
		t.Fatalf("Case B should request a fresh lease approval, approvals = %d, want 2", approver.n.Load())
	}

	// Case C: Missing saved directory in non-TTY mode returns actionable error.
	missingDir := filepath.Join(t.TempDir(), "deleted-dir")
	_, _ = hb.Upsert(borrower.BorrowedSession{
		Agent:      "claude",
		Mode:       protocol.ModeProxy,
		PeerID:     entries[0].PeerID,
		PeerName:   entries[0].PeerName,
		LeaseID:    "expired-lease",
		WorkingDir: missingDir,
		LastUsedAt: time.Now().UTC().Add(time.Minute),
		LeaseState: "ended",
	})
	if code := u.run(t, "1\n", "history"); code != exitError || !strings.Contains(u.stderr.String(), "no longer exists") {
		t.Fatalf("Case C missing dir exited %d, stderr=%q", code, u.stderr.String())
	}
}
