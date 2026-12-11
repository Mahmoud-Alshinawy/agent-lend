package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/service"
)

type harness struct {
	paths  config.Paths
	stdout bytes.Buffer
	stderr bytes.Buffer
	runs   []string // commands the fake installer ran
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	// Short root: the daemon's control socket lives under DataDir.
	root, err := os.MkdirTemp("", "al-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return &harness{paths: config.Paths{ConfigDir: filepath.Join(root, "c"), DataDir: filepath.Join(root, "d")}}
}

func (h *harness) run(t *testing.T, stdin string, args ...string) int {
	t.Helper()
	h.stdout.Reset()
	h.stderr.Reset()
	a := newApp(streams{in: strings.NewReader(stdin), out: &h.stdout, err: &h.stderr})
	a.paths = func() (config.Paths, error) { return h.paths, nil }
	a.installer = func() (*service.Installer, error) {
		return &service.Installer{
			GOOS: "linux",
			Home: filepath.Dir(h.paths.ConfigDir),
			Exe:  "/usr/local/bin/agent-lend",
			Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				h.runs = append(h.runs, name+" "+strings.Join(args, " "))
				return nil, nil
			},
		}, nil
	}
	return a.run(context.Background(), args)
}

func TestRun_UsageAndExitCodes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{name: "no args prints help", wantCode: exitOK, wantOut: "Setup:"},
		{name: "help hides internal commands", args: []string{"help"}, wantCode: exitOK, wantOut: "Borrow:"},
		{name: "unknown command", args: []string{"frobnicate"}, wantCode: exitUsage, wantErr: `unknown command "frobnicate"`},
		{name: "bad flag", args: []string{"status", "--bogus"}, wantCode: exitUsage, wantErr: "flag provided but not defined"},
		{name: "command help", args: []string{"request", "-h"}, wantCode: exitOK, wantErr: "-allow-rollover"},
		{name: "version", args: []string{"--version"}, wantCode: exitOK, wantOut: "agent-lend dev"},
		{name: "join needs pin", args: []string{"join", "ABCD-EFGH"}, wantCode: exitUsage, wantErr: "--pin"},
		{name: "revoke rejects extra args", args: []string{"revoke", "a", "b"}, wantCode: exitUsage, wantErr: "at most one lease id"},
		{name: "request rejects other agents", args: []string{"request", "--agent", "bogus-agent"}, wantCode: exitUsage, wantErr: "unsupported agent"},
		{name: "request bounds percentages", args: []string{"request", "--weekly", "150"}, wantCode: exitUsage, wantErr: "--weekly"},
		{name: "request validates mode", args: []string{"request", "--mode", "yolo"}, wantCode: exitUsage},
		{name: "pair without daemon", args: []string{"pair"}, wantCode: exitError, wantErr: "daemon is not running"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			code := h.run(t, "", tt.args...)
			if code != tt.wantCode {
				t.Errorf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, tt.wantCode, h.stdout.String(), h.stderr.String())
			}
			if !strings.Contains(h.stdout.String(), tt.wantOut) {
				t.Errorf("stdout missing %q:\n%s", tt.wantOut, h.stdout.String())
			}
			if !strings.Contains(h.stderr.String(), tt.wantErr) {
				t.Errorf("stderr missing %q:\n%s", tt.wantErr, h.stderr.String())
			}
			if strings.Contains(h.stdout.String(), "_mcp-bridge") {
				t.Error("help lists a hidden command")
			}
		})
	}
}

func TestParse_Interspersed(t *testing.T) {
	t.Parallel()
	a := newApp(streams{err: &bytes.Buffer{}})
	fs := a.flags("x", "")
	pin := fs.String("pin", "", "")
	var allow listFlag
	fs.Var(&allow, "allow", "")
	pos, err := parse(fs, []string{"CODE", "--pin", "sha256:aa", "--allow", "/a,/b", "--allow=/c", "--", "--literal"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(pos, " ") != "CODE --literal" || *pin != "sha256:aa" || allow.String() != "/a,/b,/c" {
		t.Errorf("pos=%q pin=%q allow=%q", pos, *pin, allow)
	}
}

func TestConfig_SetGet(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	steps := []struct {
		args     []string
		wantCode int
		wantOut  string
	}{
		{[]string{"config", "get", "lender.reserve_pct"}, exitOK, "25\n"},
		{[]string{"config", "set", "lender.reserve_pct", "30"}, exitOK, ""},
		{[]string{"config", "get", "lender.reserve_pct"}, exitOK, "30\n"},
		{[]string{"config", "set", "lender.approval_timeout", "90s"}, exitOK, ""},
		{[]string{"config", "get", "lender.approval_timeout"}, exitOK, "1m30s\n"},
		{[]string{"config", "set", "lender.allowed_models", "opus, sonnet"}, exitOK, ""},
		{[]string{"config", "get", "lender.allowed_models"}, exitOK, "opus,sonnet\n"},
		{[]string{"config", "set", "borrower.prefer_tailscale", "true"}, exitOK, ""},
		{[]string{"config", "get", "borrower.prefer_tailscale"}, exitOK, "true\n"},
		{[]string{"config", "set", "lender.reserve_pct", "lots"}, exitUsage, ""},
		{[]string{"config", "set", "lender.approval_timeout", "soon"}, exitUsage, ""},
		{[]string{"config", "get", "lender.nope"}, exitUsage, ""},
		{[]string{"config", "get", "nope"}, exitUsage, ""},
		{[]string{"config", "set", "lender.max_concurrent_sessions", "0"}, exitError, ""},
	}
	for _, s := range steps {
		if code := h.run(t, "", s.args...); code != s.wantCode || (s.wantOut != "" && h.stdout.String() != s.wantOut) {
			t.Errorf("%v: exit %d stdout %q stderr %q; want exit %d stdout %q", s.args, code, h.stdout.String(), h.stderr.String(), s.wantCode, s.wantOut)
		}
	}
	info, err := os.Stat(h.paths.LenderConfigPath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("lender.json: %v %v", info, err)
	}
}

func TestInit_Wizard(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// Role=1 (lend+borrow), Reserve=4 (custom 30), Auto-start=1 (yes).
	if code := h.run(t, "1\n4\n30\n1\n", "init", "--name", "studio"); code != exitOK {
		t.Fatalf("init exit %d: %s", code, h.stderr.String())
	}
	lcfg, err := config.LoadLenderConfig(h.paths.LenderConfigPath())
	if err != nil || lcfg.ReservePct != 30 || lcfg.DisplayName != "studio" {
		t.Errorf("lender config = %+v, %v", lcfg, err)
	}
	bcfg, err := config.LoadBorrowerConfig(h.paths.BorrowerConfigPath())
	if err != nil || bcfg.DisplayName != "studio" {
		t.Errorf("borrower config = %+v, %v", bcfg, err)
	}
	if len(h.runs) == 0 || !strings.Contains(strings.Join(h.runs, "\n"), "systemctl --user enable agent-lend.service") {
		t.Errorf("auto-start not installed: %q", h.runs)
	}
}

func TestInit_BorrowOnlyAsksOneQuestion(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// Role=2 (borrow only) -> done in one choice, never writes lender.json.
	if code := h.run(t, "2\n", "init", "--name", "laptop"); code != exitOK {
		t.Fatalf("init exit %d: %s", code, h.stderr.String())
	}
	if _, err := os.Stat(h.paths.LenderConfigPath()); !os.IsNotExist(err) {
		t.Error("borrow-only init wrote lender.json")
	}
	bcfg, err := config.LoadBorrowerConfig(h.paths.BorrowerConfigPath())
	if err != nil || bcfg.DisplayName != "laptop" {
		t.Errorf("borrower config = %+v, %v", bcfg, err)
	}
}

func TestInit_RejectsBadReserve(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// Role=1, Reserve=4 (custom), then 100 (invalid) -> q to cancel.
	if code := h.run(t, "1\n4\n100\nq\n", "init"); code != exitOK {
		t.Errorf("exit %d, want cancel exitOK (stderr: %s)", code, h.stderr.String())
	}
	if !strings.Contains(h.stderr.String(), "between 1 and 99") {
		t.Errorf("expected range hint in stderr:\n%s", h.stderr.String())
	}
}

func TestStatus_JSONWithoutDaemon(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	if code := h.run(t, "", "status", "--json"); code != exitOK {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	var report map[string]any
	if err := json.Unmarshal(h.stdout.Bytes(), &report); err != nil {
		t.Fatalf("status --json is not JSON: %v\n%s", err, h.stdout.String())
	}
	if b, ok := report["borrowed"].([]any); !ok || len(b) != 0 || report["lender"] != nil {
		t.Errorf("report = %v", report)
	}
}

type approveAll struct{}

func (approveAll) RequestApproval(context.Context, platform.ApprovalRequest) (platform.ApprovalResult, error) {
	return platform.ApprovalResult{Outcome: platform.ApprovedOnce}, nil
}
func (approveAll) Notify(context.Context, platform.Notification) error { return nil }
func (approveAll) CreateEphemeralDir(prefix string) (*platform.EphemeralDir, error) {
	d, err := os.MkdirTemp("", prefix)
	return &platform.EphemeralDir{Path: d}, err
}

func TestPairJoinStatusRevoke(t *testing.T) {
	t.Parallel()
	lenderSide := newHarness(t)
	borrower := newHarness(t)

	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender box"
	d, err := service.StartDaemon(context.Background(), service.DaemonOptions{
		Paths:  lenderSide.paths,
		Config: &cfg,
		Lender: lender.DaemonOptions{Platform: approveAll{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	if code := lenderSide.run(t, "", "pair"); code != exitOK {
		t.Fatalf("pair exit %d: %s", code, lenderSide.stderr.String())
	}
	out := lenderSide.stdout.String()
	code := regexp.MustCompile(`Pairing code: (\S+)`).FindStringSubmatch(out)
	joinLine := regexp.MustCompile(`(?m)^  (agent-lend join .*)$`).FindStringSubmatch(out)
	if code == nil || joinLine == nil {
		t.Fatalf("pair output:\n%s", out)
	}
	if !strings.Contains(joinLine[1], "alend1:") {
		t.Errorf("join command should use compact invite token: %s", joinLine[1])
	}
	if strings.Contains(joinLine[1], code[1]) {
		t.Error("the printed join command embeds the pairing code")
	}

	// Run the printed compact join command; the code arrives on stdin, not argv.
	args := strings.Fields(joinLine[1])[1:]
	if c := borrower.run(t, code[1]+"\n", args...); c != exitOK {
		t.Fatalf("join exit %d: %s", c, borrower.stderr.String())
	}
	if !strings.Contains(borrower.stderr.String(), "Pairing code:") {
		t.Error("join did not prompt for the code")
	}
	peers, err := config.LoadPeers(borrower.paths.PeersPath())
	if err != nil || len(peers.Peers) != 1 || peers.Peers[0].Token == "" || peers.Peers[0].Name != "lender box" {
		t.Fatalf("borrower peers = %+v, %v", peers, err)
	}
	token := peers.Peers[0].Token
	if strings.Contains(borrower.stdout.String()+borrower.stderr.String(), token) {
		t.Error("join printed the bearer token")
	}
	bcfg, _ := config.LoadBorrowerConfig(borrower.paths.BorrowerConfigPath())
	if bcfg.DefaultPeer != "lender box" {
		t.Errorf("default peer = %q", bcfg.DefaultPeer)
	}

	if c := lenderSide.run(t, "", "status", "--json"); c != exitOK {
		t.Fatalf("status exit %d: %s", c, lenderSide.stderr.String())
	}
	var report statusReport
	if err := json.Unmarshal(lenderSide.stdout.Bytes(), &report); err != nil || report.Lender == nil || report.Lender.Addr != d.Addr() {
		t.Fatalf("status = %s (%v)", lenderSide.stdout.String(), err)
	}

	if c := lenderSide.run(t, "", "revoke", "lease-missing"); c != exitError || !strings.Contains(lenderSide.stderr.String(), "not found") {
		t.Errorf("revoke of unknown lease: exit %d, %s", c, lenderSide.stderr.String())
	}
	if c := borrower.run(t, "", "release"); c != exitError || !strings.Contains(borrower.stderr.String(), "no matching lease") {
		t.Errorf("release with no lease: exit %d, %s", c, borrower.stderr.String())
	}
}

func TestDaemon_StopsOnCancel(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveLenderConfig(filepath.Join(h.paths.ConfigDir, "lender.json"), cfg); err != nil {
		t.Fatal(err)
	}
	a := newApp(streams{in: strings.NewReader(""), out: &h.stdout, err: &h.stderr})
	a.paths = func() (config.Paths, error) { return h.paths, nil }
	a.daemon = func(o *service.DaemonOptions) { o.Lender.Platform = approveAll{} }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- a.run(ctx, []string{"daemon"}) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := service.Call(context.Background(), h.paths, service.ControlRequest{Op: service.OpStatus}); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon never answered on the control channel")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case code := <-done:
		if code != exitOK && code != exitInterrupted {
			t.Errorf("daemon exit %d: %s", code, h.stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not stop")
	}
}

func TestShellArg(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"192.168.1.5:7433", "192.168.1.5:7433"},
		{"box.tail-net.ts.net:7433", "box.tail-net.ts.net:7433"},
		{"[fd7a::1]:7433", "'[fd7a::1]:7433'"},
		{"lender box", "'lender box'"},
		{"o'neil", `'o'\''neil'`},
		{"", "''"},
	}
	for _, tt := range tests {
		if got := shellArg(tt.in); got != tt.want {
			t.Errorf("shellArg(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}
