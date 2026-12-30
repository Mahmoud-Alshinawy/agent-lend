package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestBudgetWarningBeforePicker(t *testing.T) {
	for _, agent := range []string{"opencode", "agy"} {
		src := fakeSource{list: []protocol.LendableAgent{{
			Name: agent, Available: true, USDVersion: protocol.USDVersion,
			Modes: []string{protocol.ModeProxy}, ProxyProviders: []string{"gemini"},
		}}}
		input := "1\n1\n"
		if agent == "opencode" {
			src.list[0].ProxyProviders = []string{"deepseek"}
			input += "1\n"
		}
		a, out := lineApp(input)
		req := protocol.LeaseRequest{Mode: protocol.ModeProxy}
		if err := a.prepareLease(t.Context(), src, "peer", &req, false, true); err != nil {
			t.Fatal(agent, err, out.String())
		}
		s := out.String()
		const warning = "A low balance can shorten replies or block new requests"
		if strings.Count(s, warning) != 1 || strings.Index(s, warning) >= strings.Index(s, "Select borrowing budget") {
			t.Errorf("%s: expected one warning before budget selection, got %q", agent, s)
		}
	}
}

func TestUSDPartialAndInvalid(t *testing.T) {
	src := fakeSource{list: []protocol.LendableAgent{{Name: "opencode", Available: true, USDVersion: 1, Providers: []string{"openai", "deepseek"}, ProxyProviders: []string{"deepseek"}}}}
	a, out := lineApp("1\n6\n2.50\n")
	r := protocol.LeaseRequest{Agent: "opencode", Mode: "proxy", MaxHours: 3}
	if err := a.prepareLease(t.Context(), src, "peer", &r, true, true); err != nil || r.Provider != "deepseek" || r.Budget != 250*proxypolicy.Cent || strings.Contains(out.String(), "OpenAI") {
		t.Fatalf("%+v %v %s", r, err, out)
	}
	for _, s := range []string{"-1", "0", "NaN", "Inf", "1.0001", "oops"} {
		a, _ := lineApp("6\n" + s + "\n")
		if err := a.pickUSD(&protocol.LeaseRequest{}); err == nil {
			t.Error(s)
		}
	}
	r.Budget = 0
	r.MaxUSD = 0
	if err := a.prepareLease(t.Context(), src, "peer", &r, true, false); err == nil || !strings.Contains(err.Error(), "--usd") {
		t.Fatal(err)
	}
	if err := a.prepareLease(t.Context(), fakeSource{}, "peer", &r, true, false); err == nil {
		t.Fatal("old lender accepted")
	}
	for _, cmd := range []string{"use", "borrow", "request"} {
		for _, arg := range []string{"--tokens=0", "--turns=0", "--5h=0", "--weekly=0", "--allow-rollover=false", "--usd=0", "--usd=NaN", "--usd=-1", "--usd=Inf"} {
			h := newHarness(t)
			if code := h.run(t, "", cmd, "--agent", "opencode", arg); code == exitOK || !strings.Contains(h.stderr.String(), "--usd") {
				t.Errorf("%s %s: %s", cmd, arg, h.stderr.String())
			}
		}
	}
}

func TestUSDNativeAliasesAndResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(`#!/bin/sh
case "$1" in session) echo '[]'; exit 0;; esac
printf '%s' "$*" > "$TEST_OPENCODE_ARGS"
case "$OPENCODE_CONFIG_CONTENT" in *127.0.0.1*deepseek*|*deepseek*127.0.0.1*) exit 0;; *) exit 2;; esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	args := filepath.Join(bin, "args")
	t.Setenv("TEST_OPENCODE_ARGS", args)
	t.Setenv("PATH", bin)
	t.Setenv("OPENCODE_CONFIG_CONTENT", "")
	l, u := newHarness(t), newHarness(t)
	reg, _ := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewOpenCode(), res: adapters.DetectResult{Agent: "opencode", Binary: "opencode", AuthOK: true, KeyProviders: []string{"deepseek"}}})
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.AllowedOpenCodeProviders = []string{"deepseek"}
	cfg.AutoApproveTrusted = true
	approver := &countingApprover{}
	d, err := daemon.StartDaemon(context.Background(), daemon.DaemonOptions{Paths: l.paths, Config: &cfg, Lender: lender.DaemonOptions{Platform: approver, Adapters: reg}})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()
	pairWith(t, l, u)
	for i, cmd := range []string{"borrow", "use"} {
		if u.run(t, "", cmd, "opencode", "--provider", "deepseek", "--usd", "2.50", "--hours", "3", "--no-bar") != exitOK || !strings.Contains(u.stderr.String(), "Budget       $2.50") {
			t.Fatal(u.stderr.String())
		}
		for _, want := range []string{"agent-lend stop", "Lease expires", "--peer-id", "latest local conversation may be personal"} {
			if !strings.Contains(u.stderr.String(), want) {
				t.Errorf("missing %q in %s", want, u.stderr.String())
			}
		}
		if got, err := os.ReadFile(args); err != nil || string(got) != "--standalone" || !strings.Contains(u.stderr.String(), "--continue") {
			t.Fatalf("unexpected first launch %q, %v, %s", got, err, u.stderr.String())
		}
		if u.run(t, "", cmd, "opencode", "--provider", "deepseek", "--continue") != exitOK || !strings.Contains(u.stderr.String(), "Resuming") || approver.n.Load() != int32(i+1) {
			t.Fatal(u.stderr.String(), approver.n.Load())
		}
		if got, err := os.ReadFile(args); err != nil || string(got) != "--standalone --continue" {
			t.Fatalf("unexpected continuation %q, %v", got, err)
		}
	}

	path := u.paths.PeersPath()
	peer, err := borrower.FindLender(path, "", "")
	if err != nil {
		t.Fatal(err)
	}
	peer.Name = "renamed"
	if err := borrower.SaveLender(path, peer); err != nil {
		t.Fatal(err)
	}
	other := peer
	other.ID, other.Name = "other", peer.ID
	other.SPKIPin = "sha256:" + strings.Repeat("0", 64)
	if err := borrower.SaveLender(path, other); err != nil {
		t.Fatal(err)
	}
	if u.run(t, "", "use", "opencode", "--continue") == exitOK || !strings.Contains(u.stderr.String(), "several lenders") {
		t.Fatal(u.stderr.String())
	}
	if u.run(t, "", "use", "opencode", "--continue", "--peer", peer.ID) == exitOK || !strings.Contains(u.stderr.String(), "ambiguous") {
		t.Fatal(u.stderr.String())
	}
	book := borrower.NewLeaseBook(u.paths.DataDir)
	leases, err := book.Active(peer.ID, "opencode")
	if err != nil || len(leases) != 2 {
		t.Fatal(leases, err)
	}
	for _, choice := range [][]string{{"--peer-id", peer.ID}, {"--peer", peer.Name}} {
		if u.run(t, "2\n", "use", "opencode", "--continue", choice[0], choice[1]) != exitOK ||
			!strings.Contains(u.stderr.String(), leases[1].LeaseID+" on renamed") || approver.n.Load() != 2 {
			t.Fatal(u.stderr.String(), approver.n.Load())
		}
	}
	if l.run(t, "", "revoke", leases[1].LeaseID) != exitOK {
		t.Fatal(l.stderr.String())
	}
	if u.run(t, "2\n", "use", "opencode", "--continue", "--peer-id", peer.ID, "--provider", "deepseek") != exitOK || approver.n.Load() != 3 {
		t.Fatal(u.stderr.String(), approver.n.Load())
	}
}
