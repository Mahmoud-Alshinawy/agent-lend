package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestNaNAndInfFlagsRejected(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	cases := [][]string{
		{"use", "codex", "--weekly", "NaN"},
		{"use", "codex", "--5h", "NaN"},
		{"use", "codex", "--hours", "NaN"},
		{"use", "codex", "--hours", "+Inf"},
		{"use", "codex", "--hours", "-Inf"},
		{"request", "--weekly", "NaN"},
		{"request", "--5h", "NaN"},
		{"request", "--hours", "NaN"},
		{"request", "--hours", "+Inf"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			if code := h.run(t, "", args...); code != exitUsage {
				t.Fatalf("%v exited %d (want exitUsage %d), stderr=%s", args, code, exitUsage, h.stderr.String())
			}
		})
	}
}

func TestZeroArgCommandsRejectExtraPositionalArgs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	cases := [][]string{
		{"version", "extra"},
		{"status", "extra"},
		{"doctor", "extra"},
		{"watch", "extra"},
		{"init", "extra"},
		{"invite", "extra"},
		{"peers", "list", "extra"},
		{"request", "extra"},
		{"open", "extra"},
		{"daemon", "extra"},
		{"lend", "extra"},
		{"lend", "--bogus"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			if code := h.run(t, "", args...); code != exitUsage {
				t.Fatalf("%v exited %d (want exitUsage %d), stderr=%s", args, code, exitUsage, h.stderr.String())
			}
		})
	}
}

func TestLendRejectsBogusFlagEvenWhenDaemonRunning(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	d, err := daemon.StartDaemon(context.Background(), daemon.DaemonOptions{Paths: h.paths, Config: &cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()

	if code := h.run(t, "", "lend", "--bogus"); code != exitUsage {
		t.Fatalf("lend --bogus with running daemon exited %d (want exitUsage), stdout=%q stderr=%q", code, h.stdout.String(), h.stderr.String())
	}
	if code := h.run(t, "", "lend"); code != exitOK || !strings.Contains(h.stdout.String(), "already running") {
		t.Fatalf("lend with running daemon exited %d stdout=%q stderr=%q", code, h.stdout.String(), h.stderr.String())
	}
}

func TestProviderZenCanonicalization(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"zen", "ZEN", "opencode-zen", "opencode", " zen "} {
		if got := canonicalProvider(raw); got != proxypolicy.OpenCodeConsoleProvider {
			t.Errorf("canonicalProvider(%q) = %q, want %q", raw, got, proxypolicy.OpenCodeConsoleProvider)
		}
	}
	for _, raw := range []string{"go", "opencode-go", "GO"} {
		if got := canonicalProvider(raw); got != proxypolicy.OpenCodeGoProvider {
			t.Errorf("canonicalProvider(%q) = %q, want %q", raw, got, proxypolicy.OpenCodeGoProvider)
		}
	}

	list := lendableAgents{{
		Name:           "opencode",
		Available:      true,
		Modes:          []string{protocol.ModeProxy},
		Providers:      []string{proxypolicy.OpenCodeConsoleProvider},
		ProxyProviders: []string{proxypolicy.OpenCodeConsoleProvider},
	}}
	if err := list.check("opencode", "zen"); err != nil {
		t.Fatalf("list.check(opencode, zen) error = %v", err)
	}
}

func TestContinueEquivalentArgsRequireExplicitLender(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for _, p := range []config.Peer{
		{ID: "peer-a", Name: "alice", Role: config.RoleLender, Token: "tok-a", SPKIPin: "sha256:00", AddedAt: time.Now()},
		{ID: "peer-b", Name: "bob", Role: config.RoleLender, Token: "tok-b", SPKIPin: "sha256:01", AddedAt: time.Now()},
	} {
		if err := borrower.SaveLender(h.paths.PeersPath(), p); err != nil {
			t.Fatal(err)
		}
	}
	cases := [][]string{
		{"use", "claude", "--", "--continue"},
		{"use", "claude", "--", "-c"},
		{"use", "claude", "--", "--resume", "abc"},
		{"use", "codex", "--", "resume", "--last"},
		{"use", "codex", "--", "exec", "resume", "--last"},
		{"use", "opencode", "--provider", "deepseek", "--", "-c"},
		{"use", "opencode", "--provider", "deepseek", "--", "--session", "ses_1"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			if code := h.run(t, "", args...); code != exitError || !strings.Contains(strings.ToLower(h.stderr.String()), "several") {
				t.Fatalf("%v exited %d, stderr=%q (want multiple-lender error)", args, code, h.stderr.String())
			}
		})
	}
}

func TestStatusSanitizesLenderEscapeSequences(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	exp := time.Now().Add(time.Hour)
	book := borrower.NewLeaseBook(h.paths.DataDir)
	if err := book.Add(borrower.BorrowedLease{
		LeaseID:   "\x1b]52;c;cHduZWQ=\x07lease-1",
		PeerID:    "peer-1",
		PeerName:  "evil\x1b[31mlender",
		Agent:     "claude\x1b[2J",
		ExpiresAt: &exp,
	}); err != nil {
		t.Fatal(err)
	}
	if code := h.run(t, "", "status"); code != exitOK {
		t.Fatalf("status exited %d, stderr=%q", code, h.stderr.String())
	}
	if strings.Contains(h.stdout.String(), "\x1b") {
		t.Fatalf("status leaked ANSI/OSC escape sequences: %q", h.stdout.String())
	}
}
