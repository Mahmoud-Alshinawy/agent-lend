package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// recordApprovals approves every lease and keeps the requests.
type recordApprovals struct {
	approveAll
	mu   sync.Mutex
	asks []platform.ApprovalRequest
}

func (r *recordApprovals) RequestApproval(ctx context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	r.mu.Lock()
	r.asks = append(r.asks, req)
	r.mu.Unlock()
	return r.approveAll.RequestApproval(ctx, req)
}

func (r *recordApprovals) all() []platform.ApprovalRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]platform.ApprovalRequest(nil), r.asks...)
}

// Lines that would answer every menu: 8 hours, no 5-hour cap, 20% weekly.
const menuLikeInput = "4\n4\n4\nthe rest\n"

// Without a terminal, piped input reaches the agent whole and sets no cap.
func TestUse_PipedInputReachesTheAgent(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"no limits":     {"use", "claude", "--", "-p", "x"},
		"limits given":  {"use", "claude", "--5h", "10", "--", "-p", "x"},
		"one-off":       {"use", "claude", "x"},
		"agent unnamed": {"use", "--", "-p", "x"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			asks := &recordApprovals{}
			p := newProcessPair(t, asks)
			cmd := p.command("input", args...)
			detach(cmd)
			cmd.Stdin = strings.NewReader(menuLikeInput)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := p.file(t, "input"); got != menuLikeInput {
				t.Errorf("the agent got %q", got)
			}
			got := asks.all()
			if len(got) != 1 || got[0].Details.WeeklyPct != 0 {
				t.Errorf("requests = %+v", got)
			}
			if told := strings.Contains(string(out), "--hours, --5h, --weekly"); told != (name == "no limits" || name == "agent unnamed") {
				t.Errorf("output:\n%s", out)
			}
		})
	}
}

// Other menus stop instead of reading an answer from a pipe or a file.
func TestMenus_IgnorePipedInput(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	if err := h.paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(input, []byte("2\n2\n2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(h.paths.ConfigDir)
	f, err := os.Open(input)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	cmd := (&processPair{env: append(os.Environ(), "AL_TEST_AGENT_LEND=1", "HOME="+root,
		"XDG_CONFIG_HOME="+root, "XDG_DATA_HOME="+root, "APPDATA="+root, "LOCALAPPDATA="+root)}).command("", "init")
	detach(cmd)
	cmd.Stdin = f
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "not a terminal") {
		t.Errorf("init = %v\n%s", err, out)
	}
}

// A CLI that can't be given the prompt is found out before the lender is asked.
func TestUse_UnknownShimIsRefusedFirst(t *testing.T) {
	// If the check fails to stop the run, no real CLI may start.
	t.Setenv("PATH", t.TempDir())
	asks := &recordApprovals{}
	p := &apiPair{lender: newHarness(t), borrower: newHarness(t)}
	p.daemon = startAPILender(t, p.lender, asks)
	var inv struct {
		InviteToken string `json:"invite_token"`
	}
	p.lender.apiJSON(t, &inv, "api", "invite")
	var joined map[string]any
	p.borrower.apiJSONInput(t, inv.InviteToken+"\n", &joined, "api", "join", "--invite", "-", "--host", p.daemon.Addr(), "--alias", "friend")

	shim := filepath.Join(t.TempDir(), "claude.cmd")
	if err := os.WriteFile(shim, []byte("@echo off\r\nwsl claude %*\r\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"prompt":         {"use", "claude", "hi"},
		"agent unnamed":  {"use", "hi"},
		"agent's own -p": {"use", "claude", "--5h", "10", "--", "-p", "say \"hi\" & exit"},
	} {
		var errs strings.Builder
		a := newApp(streams{in: strings.NewReader(""), out: &errs, err: &errs})
		a.paths = func() (config.Paths, error) { return p.borrower.paths, nil }
		a.findCLI = func(string) (string, error) { return shim, nil }
		if code := a.run(context.Background(), args); code != exitError || !strings.Contains(errs.String(), "can't pass a prompt safely") {
			t.Errorf("%s: exit %d\n%s", name, code, errs.String())
		}
	}
	if got := asks.all(); len(got) != 0 {
		t.Errorf("the lender was asked %d times", len(got))
	}
}
