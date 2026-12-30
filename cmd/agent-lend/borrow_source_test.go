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

func TestBorrowSourcePicker(t *testing.T) {
	proxy := []string{protocol.ModeProxy}
	metered := protocol.LendableAgent{
		Name: "opencode", Available: true, Modes: []string{protocol.ModeProxy, protocol.ModeChat}, USDVersion: protocol.USDVersion,
		Providers: []string{"opencode-go", "openai", "opencode"}, ProxyProviders: []string{"opencode-go", "openai", "opencode"},
	}
	list := []protocol.LendableAgent{
		{Name: "claude", Reason: "subscription login unavailable"},
		{Name: "codex", Available: true, Modes: proxy, CodexFiveHour: true},
		metered,
	}
	t.Run("OpenCode Go unavailable and Zen metered", func(t *testing.T) {
		a, out := lineApp("1\n2\n2\n3\n")
		agent, req, err := a.prepareProxyRequest(t.Context(), fakeSource{list: list}, "peer", proxyRun{
			agent: "opencode", agentSpecified: true, interactive: true, pickSource: true,
			req: protocol.LeaseRequest{Agent: "opencode"},
		})
		if err != nil || agent != "opencode" || req.Agent != "opencode" || req.Provider != "opencode" ||
			req.USDVersion != protocol.USDVersion || req.Budget != 200*proxypolicy.Cent {
			t.Fatalf("agent %q request %+v, err %v\n%s", agent, req, err, out)
		}
		for _, want := range []string{"quota telemetry unavailable", "That option isn't available", "OpenCode Console (Zen) pay-as-you-go", "USD", "$0.22"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("missing %q in %s", want, out)
			}
		}
	})
	t.Run("Go catalog enables subscription quota", func(t *testing.T) {
		a, out := lineApp("1\n1\n2\n3\n")
		agents := append(append([]protocol.LendableAgent{}, list...), protocol.LendableAgent{
			Name: openCodeGo, Available: true, Modes: proxy, ProxyProviders: []string{openCodeGo},
		})
		agent, req, err := a.prepareProxyRequest(t.Context(), fakeSource{list: agents}, "peer", proxyRun{
			agent: "opencode", agentSpecified: true, interactive: true, pickSource: true,
			req: protocol.LeaseRequest{Agent: "opencode"},
		})
		if err != nil || agent != "opencode" || req.Agent != openCodeGo || req.Provider != openCodeGo ||
			req.RequestedModel != "" || req.WeeklyPct != 10 || req.FiveHourPct != 20 ||
			req.USDVersion != 0 || req.Budget != 0 || strings.Contains(out.String(), "Select borrowing budget") {
			t.Fatalf("agent %q request %+v, err %v\n%s", agent, req, err, out)
		}
	})
	t.Run("Codex API key requests the OpenAI USD proxy", func(t *testing.T) {
		a, out := lineApp("2\n1\n")
		agent, req, err := a.prepareProxyRequest(t.Context(), fakeSource{list: list}, "peer", proxyRun{
			agent: "codex", agentSpecified: true, interactive: true, pickSource: true,
			req: protocol.LeaseRequest{Agent: "codex"},
		})
		if err != nil || agent != "codex" || req.Agent != "opencode" || req.Provider != "openai" ||
			req.Budget != 50*proxypolicy.Cent || req.WeeklyPct != 0 || req.FiveHourPct != 0 {
			t.Fatalf("agent %q request %+v, err %v\n%s", agent, req, err, out)
		}
	})
	t.Run("Claude API key unavailable even if another key is shared", func(t *testing.T) {
		a, _ := lineApp("")
		_, _, err := a.prepareProxyRequest(t.Context(), fakeSource{list: list}, "peer", proxyRun{
			agent: "claude", agentSpecified: true, source: sourceAPIKey,
			req: protocol.LeaseRequest{Agent: "claude", Budget: 200 * proxypolicy.Cent, MaxUSD: 2},
		})
		if err == nil || !strings.Contains(err.Error(), "verified Anthropic API key") {
			t.Fatal(err)
		}
	})
	t.Run("chat picker omits Zen and Go", func(t *testing.T) {
		a, out := lineApp("1\n1\n")
		req := protocol.LeaseRequest{Agent: "opencode", Mode: protocol.ModeChat}
		if err := a.prepareLease(t.Context(), fakeSource{list: list}, "peer", &req, true, true); err != nil ||
			req.Provider != "openai" || strings.Contains(out.String(), "Zen") || strings.Contains(out.String(), openCodeGo) {
			t.Fatalf("request %+v, err %v\n%s", req, err, out)
		}
		req.Provider = "opencode"
		if err := a.prepareLease(t.Context(), fakeSource{list: list}, "peer", &req, true, false); err == nil || !strings.Contains(err.Error(), "requires native mode") {
			t.Fatal(err)
		}
	})
}

func TestBorrowSourceLeaseMatching(t *testing.T) {
	usd := protocol.Balance{Version: protocol.USDVersion, Limit: 200 * proxypolicy.Cent}
	sub := borrower.BorrowedLease{Mode: protocol.ModeProxy, Agent: "claude"}
	paid := borrower.BorrowedLease{Mode: protocol.ModeProxy, Agent: "claude", Provider: "anthropic", Balance: usd}
	legacy := borrower.BorrowedLease{Mode: protocol.ModeProxy, Agent: "opencode", Provider: "anthropic", Balance: usd}
	goLease := borrower.BorrowedLease{Mode: protocol.ModeProxy, Agent: "opencode", Provider: openCodeGo}
	mislabelledGo := goLease
	mislabelledGo.Balance = usd
	tests := []struct {
		name  string
		agent string
		use   borrowSource
		lease borrower.BorrowedLease
		want  bool
	}{
		{"Claude default", "claude", "", sub, true},
		{"Claude default skips paid", "claude", "", paid, false},
		{"Paid Claude skips subscription", "claude", sourceAPIKey, sub, false},
		{"Paid Claude", "claude", sourceAPIKey, paid, true},
		{"Paid Claude skips OpenCode", "claude", sourceAPIKey, legacy, false},
		{"OpenCode default", "opencode", "", legacy, true},
		{"OpenCode default skips Go", "opencode", "", goLease, false},
		{"OpenCode Go", "opencode", sourceSubscription, goLease, true},
		{"OpenCode Go skips paid", "opencode", sourceSubscription, legacy, false},
		{"OpenCode skips old USD Go marker", "opencode", sourceAPIKey, mislabelledGo, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := proxyRun{agent: tc.agent, agentSpecified: true, source: tc.use}
			if got := r.matchesLease(tc.lease); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	status := protocol.LeaseStatus{Mode: protocol.ModeProxy, Agent: "opencode", Provider: "anthropic", Balance: usd}
	if err := validateProxyBilling(paid, status); err != nil {
		t.Fatal(err)
	}
	for _, mismatch := range []protocol.LeaseStatus{
		{Mode: protocol.ModeProxy, Agent: "claude"},
		{Mode: protocol.ModeProxy, Agent: "codex", Provider: "anthropic", Balance: usd},
		{Mode: protocol.ModeProxy, Agent: "opencode", Provider: "openai", Balance: usd},
		{Mode: protocol.ModeProxy, Agent: "opencode", Provider: "anthropic"},
		{Mode: protocol.ModeChat, Agent: "opencode", Provider: "anthropic", Balance: usd},
	} {
		if err := validateProxyBilling(paid, mismatch); err == nil {
			t.Errorf("accepted mismatched status %+v", mismatch)
		}
	}
	paid.PeerID = "peer"
	goLease.PeerID = "peer"
	legacy.PeerID = "peer"
	for _, tc := range []struct {
		lease borrower.BorrowedLease
		want  string
	}{
		{paid, "agent-lend use claude --peer-id peer --source api-key"},
		{goLease, "agent-lend use opencode --peer-id peer --source subscription"},
		{legacy, "agent-lend use opencode --peer-id peer --provider anthropic"},
	} {
		if got := proxyResumeCommand(tc.lease); got != tc.want {
			t.Errorf("resume command %q, want %q", got, tc.want)
		}
	}
}

func TestBorrowSourceOlderCatalog(t *testing.T) {
	a, out := lineApp("")
	req := proxyRun{agent: "codex", agentSpecified: true, req: protocol.LeaseRequest{Agent: "codex"}}
	if _, _, err := a.prepareProxyRequest(t.Context(), fakeSource{}, "peer", req); err == nil || !strings.Contains(err.Error(), "too old for proxy mode") {
		t.Fatal(err)
	}
	req.source = sourceAPIKey
	if _, _, err := a.prepareProxyRequest(t.Context(), fakeSource{}, "peer", req); err == nil || !strings.Contains(err.Error(), "api-key unavailable") {
		t.Fatal(err)
	}
	req = proxyRun{agent: "opencode", agentSpecified: true, req: protocol.LeaseRequest{
		Agent: "opencode", Provider: "legacy-provider", Budget: 200 * proxypolicy.Cent, MaxUSD: 2,
	}}
	agents := []protocol.LendableAgent{{
		Name: "opencode", Available: true, Modes: []string{protocol.ModeProxy}, USDVersion: protocol.USDVersion,
		Providers: []string{"legacy-provider"}, ProxyProviders: []string{"legacy-provider"},
	}}
	agent, request, err := a.prepareProxyRequest(t.Context(), fakeSource{list: agents}, "peer", req)
	if err != nil || agent != "opencode" || request.Agent != "opencode" || request.Provider != "legacy-provider" || request.USDVersion != protocol.USDVersion {
		t.Fatalf("agent %q request %+v, err %v\n%s", agent, request, err, out)
	}
}

func TestBorrowSourceFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"claude", "--source", "other"}, "--source must be"},
		{[]string{"claude", "--source", "api-key", "--provider", "openai"}, "cannot be used"},
		{[]string{"claude", "--source", "api-key", "--weekly", "5"}, "does not accept --weekly"},
		{[]string{"codex", "--source", "api-key", "--chat"}, "requires native"},
		{[]string{"opencode", "--source", "subscription", "--usd", "2"}, "does not accept --usd"},
		{[]string{"opencode", "--source", "api-key", "--provider", openCodeGo}, "uses --source subscription"},
		{[]string{"opencode", "--provider", openCodeGo, "--usd", "2"}, "does not accept --usd"},
		{[]string{"opencode", "--source", "subscription", "--tokens", "50"}, "percentage caps"},
	} {
		h := newHarness(t)
		if h.run(t, "", append([]string{"use"}, tc.args...)...) != exitUsage || !strings.Contains(h.stderr.String(), tc.want) {
			t.Errorf("%v: %s", tc.args, h.stderr.String())
		}
	}
}

func TestOpenCodeGoConfigOptIn(t *testing.T) {
	h := newHarness(t)
	const key = "lender.opencode_go_enabled"
	if h.run(t, "", "config", "get", key) != exitOK || strings.TrimSpace(h.stdout.String()) != "false" {
		t.Fatal(h.stdout.String(), h.stderr.String())
	}
	if h.run(t, "", "config", "set", key, "true") != exitOK ||
		!strings.Contains(h.stderr.String(), "Use balance is off") || !strings.Contains(h.stderr.String(), "$0") {
		t.Fatal(h.stdout.String(), h.stderr.String())
	}
	if h.run(t, "", "config", "get", key) != exitOK || strings.TrimSpace(h.stdout.String()) != "true" {
		t.Fatal(h.stdout.String(), h.stderr.String())
	}
}

func TestNativeAPIKeyBorrowAndResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	l, u := newHarness(t), newHarness(t)
	reg, err := adapters.NewRegistry(&stubDetect{Adapter: adapters.NewOpenCode(), res: adapters.DetectResult{
		Agent: "opencode", Binary: "opencode", AuthOK: true, KeyProviders: []string{"anthropic", "openai"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.ClaudeBinary = filepath.Join(bin, "lender-claude-absent")
	cfg.AllowedOpenCodeProviders = []string{"anthropic", "openai"}
	d, err := daemon.StartDaemon(context.Background(), daemon.DaemonOptions{
		Paths: l.paths, Config: &cfg, Lender: lender.DaemonOptions{
			Platform: approveAll{}, Adapters: reg,
			LauncherOpts: []lender.LauncherOption{lender.WithCredentialsDir(t.TempDir())},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop()
	pairWith(t, l, u)
	for _, tc := range []struct{ agent, provider, script string }{
		{"claude", "anthropic", `case "$ANTHROPIC_BASE_URL" in http://127.0.0.1:*) test -n "$ANTHROPIC_AUTH_TOKEN";; *) exit 3;; esac`},
		{"codex", "openai", `case "$*" in *agentlend_api*127.0.0.1*) test -n "$AGENT_LEND_PROXY_TOKEN";; *) exit 3;; esac`},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(bin, tc.agent), []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			args := []string{"use", tc.agent, "--source", "api-key"}
			if u.run(t, "", append(args, "--usd", "2", "--no-bar")...) != exitOK {
				t.Fatal(u.stderr.String())
			}
			book := borrower.NewLeaseBook(u.paths.DataDir)
			leases, err := book.Active("", tc.agent)
			if err != nil || len(leases) != 1 || leases[0].Provider != tc.provider || leases[0].Balance.Version != protocol.USDVersion {
				t.Fatalf("saved leases %+v, %v", leases, err)
			}
			if u.run(t, "", args...) != exitOK || !strings.Contains(u.stderr.String(), "Resuming "+tc.agent+" lease "+leases[0].LeaseID) {
				t.Fatal(u.stderr.String())
			}
			if u.run(t, "", "use", tc.agent) == exitOK || strings.Contains(u.stderr.String(), "Resuming") {
				t.Fatal(u.stderr.String())
			}
		})
	}
}
