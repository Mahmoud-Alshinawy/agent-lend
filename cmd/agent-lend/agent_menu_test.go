package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

type fakeSource struct {
	list []protocol.LendableAgent
	err  error
}

func (f fakeSource) LendableAgents(context.Context) ([]protocol.LendableAgent, error) {
	return f.list, f.err
}

var mixedLendable = lendableAgents{
	{Name: "claude", Reason: "not installed on the lender", QuotaKind: protocol.QuotaPercentWindows},
	{Name: "codex", Available: true, QuotaKind: protocol.QuotaPercentWindows},
	{Name: "opencode", Available: true, USDVersion: protocol.USDVersion, QuotaKind: protocol.QuotaUSDTokensTurns, Modes: []string{protocol.ModeProxy}, Providers: []string{"openai", "groq"}, ProxyProviders: []string{"openai", "groq"}},
	{Name: "agy", Reason: "needs a Gemini API key; subscriptions can't be lent", QuotaKind: protocol.QuotaUSDTokensTurns},
}

// prepareLease runs the picker the way `use` does.
func prepareLease(a *app, src lendableSource, lender string, req *protocol.LeaseRequest, agentSpecified, interactive bool) error {
	req.Mode = protocol.ModeProxy
	list, err := a.borrowCatalog(context.Background(), src, lender)
	if err != nil {
		return err
	}
	_, err = a.prepareLeaseFromList(lender, req, agentSpecified, interactive, list)
	return err
}

func lineApp(stdin string) (*app, *bytes.Buffer) {
	var out, errBuf bytes.Buffer
	return newApp(streams{in: strings.NewReader(stdin), out: &out, err: &errBuf}), &errBuf
}

func TestPickAgent_OffersOnlyLendableAgents(t *testing.T) {
	t.Parallel()

	t.Run("unavailable agents are listed but refused", func(t *testing.T) {
		t.Parallel()
		// 1 (claude) and 4 (agy) are unavailable; 3 picks opencode, then
		// provider 2 (groq) from the lender's shared list.
		a, errBuf := lineApp("1\n4\n3\n2\n")
		req := protocol.LeaseRequest{}
		if err := a.pickAgent(&req, mixedLendable); err != nil {
			t.Fatal(err)
		}
		if err := a.pickOpenCodeProvider(&req, mixedLendable); err != nil {
			t.Fatal(err)
		}
		if req.Agent != "opencode" || req.Provider != "groq" {
			t.Fatalf("req = %+v", req)
		}
		out := errBuf.String()
		for _, want := range []string{
			"-) claude: not installed on the lender",
			"2) codex",
			"3) opencode",
			"-) agy: needs a Gemini API key; subscriptions can't be lent",
			"OpenCode provider:", "1) OpenAI", "2) groq",
			"That option isn't available; pick another.",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("picker output missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "1) claude") || strings.Contains(out, "4) agy") {
			t.Errorf("unavailable agent offered as a choice:\n%s", out)
		}
		if strings.Contains(out, "e.g. openrouter") {
			t.Errorf("provider asked as free text:\n%s", out)
		}
	})

	t.Run("enter picks the first lendable agent", func(t *testing.T) {
		t.Parallel()
		a, _ := lineApp("\n")
		req := protocol.LeaseRequest{}
		if err := a.pickAgent(&req, mixedLendable); err != nil || req.Agent != "codex" {
			t.Fatalf("agent = %q, %v; want codex", req.Agent, err)
		}
	})

	t.Run("raw picker skips disabled entries", func(t *testing.T) {
		t.Parallel()
		a, _ := lineApp("")
		term := &fakeRawTerm{chunks: [][]byte{
			[]byte("1"),      // disabled: ignored
			[]byte("\x1b[B"), // down from codex (1) -> opencode (2)
			[]byte("\x1b[B"), // down skips agy (3) and claude (0), wraps to codex (1)
			[]byte("\x1b[A"), // up skips claude (0) and agy (3) -> opencode (2)
			[]byte("\r"),
		}}
		labels := make([]string, len(mixedLendable))
		disabled := make([]bool, len(mixedLendable))
		for i, ag := range mixedLendable {
			labels[i], disabled[i] = agentLabel(ag), !ag.Available
		}
		idx, err := a.pickRawSome(term, "Agent:", labels, disabled, 1)
		if err != nil || idx != 2 {
			t.Fatalf("pickRawSome = %d, %v; want 2 (opencode)", idx, err)
		}
		if !strings.Contains(term.out.String(), "\x1b[2m1) claude: not installed on the lender") {
			t.Errorf("disabled entry not dimmed:\n%q", term.out.String())
		}
	})
}

func TestPrepareLease(t *testing.T) {
	t.Parallel()

	t.Run("nothing lendable fails in one line before any question", func(t *testing.T) {
		t.Parallel()
		a, errBuf := lineApp("1\n")
		src := fakeSource{list: []protocol.LendableAgent{mixedLendable[0], mixedLendable[3]}}
		req := protocol.LeaseRequest{Agent: "claude"}
		err := prepareLease(a, src, "alice", &req, false, true)
		want := "alice has no agents to lend right now (claude: not installed on the lender; agy: needs a Gemini API key; subscriptions can't be lent)"
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		if errBuf.Len() != 0 {
			t.Errorf("printed before failing:\n%s", errBuf.String())
		}
	})

	t.Run("flags are checked against the list", func(t *testing.T) {
		t.Parallel()
		src := fakeSource{list: mixedLendable}
		for _, tt := range []struct{ agent, provider, want string }{
			{"agy", "", "agy: needs a Gemini API key; subscriptions can't be lent"},
			{"antigravity", "", "agy: needs a Gemini API key; subscriptions can't be lent"},
			{"claude", "", "claude: not installed on the lender"},
			{"opencode", "anthropic", `opencode: lender hasn't shared provider "anthropic" (shared: openai, groq)`},
			{"opencode", "", "opencode: pass --provider (shared: openai, groq)"},
		} {
			a, _ := lineApp("")
			req := protocol.LeaseRequest{Agent: tt.agent, Provider: tt.provider}
			err := prepareLease(a, src, "alice", &req, true, false)
			if err == nil || err.Error() != tt.want {
				t.Errorf("--agent %s --provider %q: err = %v, want %q", tt.agent, tt.provider, err, tt.want)
			}
		}
		a, _ := lineApp("")
		req := protocol.LeaseRequest{Agent: "opencode", Provider: "GROQ", MaxUSD: 1, Budget: 1000000000000}
		if err := prepareLease(a, src, "alice", &req, true, false); err != nil || req.Provider != "groq" {
			t.Errorf("shared provider: err = %v, provider = %q", err, req.Provider)
		}
	})

	t.Run("old lender falls back to every agent", func(t *testing.T) {
		t.Parallel()
		a, errBuf := lineApp("4\n")
		var lendable lendableAgents
		lendable, err := a.fetchLendable(context.Background(), fakeSource{}, "alice")
		if err != nil || lendable != nil {
			t.Fatalf("fetchLendable = %v, %v", lendable, err)
		}
		req := protocol.LeaseRequest{Agent: "codex"}
		if err := prepareLease(a, fakeSource{}, "alice", &req, true, false); err != nil {
			t.Fatalf("old lender refused a flag: %v", err)
		}
		req = protocol.LeaseRequest{}
		if err := a.pickAgent(&req, lendable); err != nil || req.Agent != "agy" {
			t.Fatalf("agent = %q, %v", req.Agent, err)
		}
		if !strings.Contains(errBuf.String(), "4) agy") {
			t.Errorf("old-lender picker:\n%s", errBuf.String())
		}
		a, errBuf = lineApp("openrouter/anthropic\n")
		req = protocol.LeaseRequest{Agent: "opencode"}
		if err := a.pickOpenCodeProvider(&req, nil); err != nil || req.Provider != "openrouter/anthropic" {
			t.Fatalf("provider = %q, %v", req.Provider, err)
		}
		if !strings.Contains(errBuf.String(), "OpenCode provider (e.g.") {
			t.Errorf("old lender should get the free-text provider prompt:\n%s", errBuf.String())
		}
	})

	t.Run("a failed list call warns and falls back", func(t *testing.T) {
		t.Parallel()
		a, errBuf := lineApp("")
		l, err := a.fetchLendable(context.Background(), fakeSource{err: errors.New("lender error unavailable: busy")}, "al\x1b[2Jice")
		if err != nil || l != nil {
			t.Fatalf("fetchLendable = %v, %v", l, err)
		}
		if !strings.Contains(errBuf.String(), "Couldn't get alice's list") {
			t.Errorf("warning = %q", errBuf.String())
		}
	})
}

type stubDetect struct {
	adapters.Adapter
	res adapters.DetectResult
}

func (s *stubDetect) Detect(context.Context) adapters.DetectResult { return s.res }

type countingApprover struct {
	approveAll
	n atomic.Int32
}

func (c *countingApprover) RequestApproval(ctx context.Context, r platform.ApprovalRequest) (platform.ApprovalResult, error) {
	c.n.Add(1)
	return c.approveAll.RequestApproval(ctx, r)
}

// TestUse_RefusesUnlendableAgentsBeforeApproval runs the CLI against a real
// lender whose agents are stubbed: a flag naming something the lender can't
// lend fails with the lender's reason, and no approval is ever requested.
func TestUse_RefusesUnlendableAgentsBeforeApproval(t *testing.T) {
	stubAgentCLIs(t)
	lenderSide := newHarness(t)
	borrower := newHarness(t)

	oc := adapters.DetectResult{Agent: "opencode", Binary: "/usr/bin/opencode", AuthOK: true, KeyProviders: []string{"openai", "anthropic"}}
	reg := adapters.NewRegistry(
		&stubDetect{Adapter: adapters.NewCodex(), res: adapters.DetectResult{Agent: "codex", Problem: "codex is not installed"}},
		&stubDetect{Adapter: adapters.NewOpenCode(), res: oc},
	)
	approver := &countingApprover{}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender box"
	cfg.ClaudeBinary = "/nonexistent/agent-lend-test/claude"
	cfg.AllowedOpenCodeProviders = []string{"openai"}
	d, err := daemon.StartDaemon(context.Background(), daemon.DaemonOptions{
		Paths:  lenderSide.paths,
		Config: &cfg,
		Lender: lender.ServerOptions{Platform: approver, Adapters: reg},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	pairWith(t, lenderSide, borrower)

	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"use", "agy", "--usd", "1", "--exec", "hi"}, "agy: needs a Gemini API key; subscriptions can't be lent"},
		{[]string{"use", "codex", "--hours", "1"}, "codex: not installed on the lender"},
		{[]string{"use", "claude", "hi"}, "claude: not installed on the lender"},
		{[]string{"use", "--agent", "opencode", "--provider", "anthropic", "--usd", "1", "--exec", "hi"}, `opencode: lender hasn't shared provider "anthropic" (shared: openai)`},
	} {
		code := borrower.run(t, "", tt.args...)
		stderr := borrower.stderr.String()
		if code != exitError || !strings.Contains(stderr, tt.want) {
			t.Errorf("%v: exit %d, stderr:\n%s\nwant %q", tt.args, code, stderr, tt.want)
		}
		if strings.Contains(stderr, "Waiting for") {
			t.Errorf("%v asked for approval:\n%s", tt.args, stderr)
		}
	}
	if n := approver.n.Load(); n != 0 {
		t.Errorf("%d approval dialogs shown; refused requests must not reach the lender's approval step", n)
	}

	// doctor asks the running daemon, which re-detects with its own config.
	if code := lenderSide.run(t, "", "doctor"); code != exitOK && code != exitError {
		t.Fatalf("doctor exit %d", code)
	}
	doc := lenderSide.stdout.String()
	for _, want := range []string{
		"agent:agy",
		"not lendable: needs a Gemini API key; subscriptions can't be lent",
		"fix: agent-lend config gemini",
		"agent:opencode",
		"lendable: /usr/bin/opencode; providers: openai",
		"fix: install codex, or: agent-lend config set lender.codex_binary /path/to/codex",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("doctor output missing %q:\n%s", want, doc)
		}
	}
}

func TestCodexProxyWindowPicker(t *testing.T) {
	for _, tc := range []struct {
		name         string
		confirmed    bool
		input        string
		five, weekly float64
	}{
		{"unconfirmed defaults to capped weekly", false, "\n\n", 0, 5},
		{"weekly custom", false, "2\n4\n7.5\n", 0, 7.5},
		{"confirmed allows both", true, "2\n2\n3\n", 20, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			a := newApp(streams{in: strings.NewReader(tc.input), out: &output, err: &output})
			req := protocol.LeaseRequest{Agent: "codex", Mode: protocol.ModeProxy}
			list := lendableAgents{{Name: "codex", Available: true, CodexFiveHour: tc.confirmed}}
			if err := a.pickLeaseRequestFrom(&req, true, list); err != nil {
				t.Fatal(err)
			}
			if req.FiveHourPct != tc.five || req.WeeklyPct != tc.weekly || strings.Contains(output.String(), "No 5-hour cap") != tc.confirmed || strings.Contains(output.String(), "No weekly cap") != tc.confirmed {
				t.Fatalf("wrong caps %+v, menu %s", req, output.String())
			}
		})
	}
}

func TestBorrowCatalog_ChatOnlyLender(t *testing.T) {
	t.Parallel()
	for agent, want := range map[string]string{
		"codex": "lender offers only chat mode, which was removed",
		"agy":   "lender hasn't shared a Gemini API key",
	} {
		a, _ := lineApp("")
		src := fakeSource{list: []protocol.LendableAgent{{Name: agent, Available: true, Modes: []string{protocol.ModeChat}}}}
		req := protocol.LeaseRequest{Agent: agent}
		if err := prepareLease(a, src, "test", &req, true, false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", agent, err)
		}
		if !src.list[0].Available {
			t.Errorf("%s: the lender's list was modified", agent)
		}
	}
}

// stubAgentCLIs puts agent CLIs on PATH that are found but never run.
func stubAgentCLIs(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex", "opencode", "agy"} {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
}
