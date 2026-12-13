//go:build integration

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/service"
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

// TestIntegration_CLI runs the compiled binary for every borrower step and
// for the MCP bridge and status line helpers Claude would spawn.
func TestIntegration_CLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("XDG path overrides do not apply on Windows")
	}
	bin := buildCLI(t)
	now := time.Now().UTC()
	w := newWorld(t, claudeScript{
		helperBin:  bin,
		readFile:   "hello.txt",
		runArgv:    []string{"echo", "ran-on-borrower"},
		statusLine: statusPayload(5, now.Add(3*time.Hour), 10, now.Add(48*time.Hour), 0.1),
	})
	borrower := cli{bin: bin, root: filepath.Dir(filepath.Dir(w.borrowerPaths.ConfigDir))}
	lenderCLI := cli{bin: bin, root: filepath.Dir(filepath.Dir(w.lenderPaths.ConfigDir))}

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

	out, errOut, code = borrower.run(t, "", "request", "--hours", "1", "--weekly", "20",
		"--mode", "auto", "--project", w.project, "--exec", "summarize hello.txt")
	if code != 0 {
		t.Fatalf("request --exec: %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	for _, want := range []string{"borrower-secret-sauce", "ran-on-borrower"} {
		if !strings.Contains(out, want) {
			t.Errorf("request --exec output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b]52") {
		t.Error("OSC 52 reached stdout")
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
	resp, err := service.Call(context.Background(), w.lenderPaths, service.ControlRequest{Op: service.OpStatus})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range resp.Status.Leases {
		if l.ID == leaseID && l.State != "released" {
			t.Errorf("lease %s state %s, want released", l.ID, l.State)
		}
	}

	// The token stays in peers.json (0600) and never reaches argv or output.
	info, err := os.Stat(w.borrowerPaths.PeersPath())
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
