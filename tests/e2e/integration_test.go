//go:build integration

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/daemon"
)

// buildCLI compiles cmd/agent-lend into a temporary directory.
func buildCLI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(shortTempDir(t), "agent-lend")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/agent-lend")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build agent-lend: %v\n%s", err, out)
	}
	return bin
}

// waitFor polls cond until it holds or the timeout passes.
func waitFor(tb testing.TB, what string, timeout time.Duration, cond func() bool) {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			tb.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type cli struct {
	bin  string
	root string // XDG root for this side
}

func (c cli) run(t *testing.T, stdin string, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Env = append(os.Environ(),
		"XDG_CONFIG_HOME="+filepath.Join(c.root, "config"),
		"XDG_DATA_HOME="+filepath.Join(c.root, "data"),
	)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("running CLI: %v", err)
	}
	return stdout.String(), stderr.String(), code
}

// fakeClaudeEnv makes the test binary act as the borrower's own Claude CLI.
const fakeClaudeEnv = "AGENT_LEND_E2E_CLAUDE"

func TestMain(m *testing.M) {
	if os.Getenv(fakeClaudeEnv) != "" {
		os.Exit(fakeClaude(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeClaude answers `claude [flags] --print -- PROMPT` through the API it was
// pointed at.
func fakeClaude(args []string) int {
	if len(args) < 3 || args[len(args)-3] != "--print" || args[len(args)-2] != "--" {
		fmt.Fprintf(os.Stderr, "unexpected arguments: %q\n", args)
		return 2
	}
	body, _ := json.Marshal(map[string]any{
		"model": "claude-haiku-4-5", "max_tokens": 5, "stream": true,
		"messages": []map[string]string{{"role": "user", "content": args[len(args)-1]}},
	})
	req, err := http.NewRequest(http.MethodPost, os.Getenv("ANTHROPIC_BASE_URL")+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return 2
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("ANTHROPIC_AUTH_TOKEN"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	defer resp.Body.Close()
	_, _ = io.Copy(os.Stdout, resp.Body)
	fmt.Println(args[len(args)-1])
	return 0
}

// TestIntegration_CLI runs the compiled binary for every borrower step. The
// agent CLI it starts is a fake.
func TestIntegration_CLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("XDG path overrides do not apply on Windows")
	}
	bin := buildCLI(t)
	up := &e2eUpstream{reset: time.Now().Add(3 * time.Hour)}
	w, _, _ := proxyWorld(t, up, noAdapters)
	borrower := cli{bin: bin, root: shortTempDir(t)}
	lenderCLI := cli{bin: bin, root: filepath.Dir(filepath.Dir(w.lenderPaths.ConfigDir))}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "claude"), []byte("#!/bin/sh\n"+fakeClaudeEnv+"=1 exec '"+self+"' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, errOut, code := lenderCLI.run(t, "", "invite")
	if code != 0 {
		t.Fatalf("invite: %d %s", code, errOut)
	}
	var args []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "agent-lend join ") {
			args = strings.Fields(line)[1:]
		}
	}
	if len(args) != 2 || strings.Contains(out, "Pairing code:") {
		t.Fatal("expected a join command with a single private token")
	}

	// Run the printed command with empty stdin. A second machine must not
	// be able to reuse the same command after the first one succeeds.
	if _, errOut, code = borrower.run(t, "", args...); code != 0 || strings.Contains(errOut, "Pairing code:") {
		t.Fatalf("one-paste join failed or prompted for a code (exit %d)", code)
	}
	other := cli{bin: bin, root: shortTempDir(t)}
	if stdout, stderr, exit := other.run(t, "", args...); exit == 0 || strings.Contains(stdout+stderr, args[1]) {
		t.Fatal("replayed invite was accepted or echoed")
	}

	out, errOut, code = borrower.run(t, "", "use", "claude", "--hours", "1", "--weekly", "20",
		"--project", t.TempDir(), "--exec", "--model is not a flag here")
	if code != 0 {
		t.Fatalf("use --exec: %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	for _, want := range []string{"PONG", "--model is not a flag here"} {
		if !strings.Contains(out, want) {
			t.Errorf("use --exec output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out+errOut, e2eLenderToken) {
		t.Error("the lender's token reached the borrower")
	}

	out, _, code = borrower.run(t, "", "status", "--json")
	var report struct {
		Borrowed []struct {
			LeaseID string `json:"lease_id"`
		} `json:"borrowed"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &report) != nil || len(report.Borrowed) != 1 {
		t.Fatalf("borrower status: %d %s", code, out)
	}
	leaseID := report.Borrowed[0].LeaseID

	if out, errOut, code = borrower.run(t, "", "release"); code != 0 || !strings.Contains(out, leaseID) {
		t.Fatalf("release: %d %s %s", code, out, errOut)
	}
	resp, err := daemon.Call(context.Background(), w.lenderPaths, daemon.ControlRequest{Op: daemon.OpStatus})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range resp.Status.Leases {
		if l.ID == leaseID && l.State != "released" {
			t.Errorf("lease %s state %s, want released", l.ID, l.State)
		}
	}

	// The token stays in peers.json (0600) and never reaches argv or output.
	info, err := os.Stat(filepath.Join(borrower.root, "config", "agent-lend", "peers.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("borrower peers.json: %v %v", info, err)
	}

	// doctor may warn about this machine (no claude, no desktop) but must
	// see the running daemon through the control channel.
	out, errOut, code = lenderCLI.run(t, "", "doctor")
	if code > 1 || !strings.Contains(out, "[ok  ] daemon") {
		t.Errorf("doctor exit %d:\n%s%s", code, out, errOut)
	}
}
