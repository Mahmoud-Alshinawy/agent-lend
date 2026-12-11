//go:build unix

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/platform"
)

func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
}

func TestRunCommand(t *testing.T) {
	t.Parallel()
	skipOnWindows(t)
	f := newFixture(t, fixtureOpts{})
	mustMkdir(t, filepath.Join(f.project, "sub"))

	text, isErr := f.call(t, "run_command", map[string]any{"command": "echo out; echo err >&2; pwd; exit 3", "cwd": "sub"})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{"Exit code: 3", "--- stdout ---\nout\n" + filepath.Join(f.project, "sub"), "--- stderr ---\nerr"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}

	text, isErr = f.call(t, "run_command", map[string]any{"argv": []string{"echo", "a b", "$HOME"}})
	if isErr || !strings.Contains(text, "a b $HOME") {
		t.Errorf("argv not passed literally:\n%s", text)
	}

	for _, args := range []map[string]any{
		{},
		{"command": "ls", "argv": []string{"ls"}},
		{"command": "ls", "cwd": "missing"},
		{"command": "ls", "cwd": ".."},
	} {
		if text, isErr := f.call(t, "run_command", args); !isErr {
			t.Errorf("run_command %v accepted: %s", args, text)
		}
	}
}

func TestRunCommandTimeoutKillsTree(t *testing.T) {
	t.Parallel()
	skipOnWindows(t)
	f := newFixture(t, fixtureOpts{})
	start := time.Now()
	text, _ := f.call(t, "run_command", map[string]any{
		"command":         "sleep 30 & echo $! > child.pid; wait",
		"timeout_seconds": 1,
	})
	if !strings.Contains(text, "timed out after 1s") {
		t.Fatalf("no timeout notice:\n%s", text)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("timeout took %s", time.Since(start))
	}
	assertProcessGone(t, filepath.Join(f.project, "child.pid"))
}

func TestRunCommandCancellationKillsTree(t *testing.T) {
	t.Parallel()
	skipOnWindows(t)
	f := newFixture(t, fixtureOpts{})
	ctx, cancel := context.WithCancel(context.Background())
	pidFile := filepath.Join(f.project, "child.pid")
	go func() {
		waitFor(t, func() bool { _, err := os.Stat(pidFile); return err == nil })
		cancel()
	}()
	_, err := f.client.CallTool(ctx, callParams("run_command", map[string]any{"command": "sleep 30 & echo $! > child.pid; wait"}))
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	assertProcessGone(t, pidFile)
}

func TestRunCommandProgress(t *testing.T) {
	t.Parallel()
	skipOnWindows(t)
	f := newFixture(t, fixtureOpts{server: Options{ProgressInterval: 100 * time.Millisecond}})
	params := callParams("run_command", map[string]any{"command": "sleep 0.5"})
	params.SetProgressToken("tok-1")
	res, err := f.client.CallTool(context.Background(), params)
	if err != nil || res.IsError {
		t.Fatalf("%v %s", err, resultText(res))
	}
	waitFor(t, func() bool {
		f.progressMu.Lock()
		defer f.progressMu.Unlock()
		return len(f.progress) >= 2
	})
	f.progressMu.Lock()
	defer f.progressMu.Unlock()
	if f.progress[0].ProgressToken != "tok-1" || f.progress[1].Progress < f.progress[0].Progress {
		t.Errorf("bad progress: %+v", f.progress)
	}
}

func TestRunCommandDeniedInAskMode(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureOpts{mode: gate.ModeAsk, outcome: platform.Denied})
	text, isErr := f.call(t, "run_command", map[string]any{"command": "echo should-not-run > ran.txt"})
	if !isErr || !strings.Contains(text, "denied") {
		t.Fatalf("expected denial: %s", text)
	}
	if _, err := os.Stat(filepath.Join(f.project, "ran.txt")); err == nil {
		t.Fatal("denied command ran")
	}
}

func TestBackgroundJobLifecycle(t *testing.T) {
	t.Parallel()
	skipOnWindows(t)
	f := newFixture(t, fixtureOpts{})
	text, isErr := f.call(t, "start_command", map[string]any{"command": "printf 'F%sF\\n' 1; sleep 0.3; printf 'S%sS\\n' 2; sleep 30 & echo $! > child.pid; wait"})
	if isErr {
		t.Fatal(text)
	}
	id := regexp.MustCompile(`job-\d+`).FindString(text)
	if id == "" {
		t.Fatalf("no job id in %q", text)
	}

	var seen strings.Builder
	waitFor(t, func() bool {
		out, _ := f.call(t, "read_command_output", map[string]any{"job_id": id})
		seen.WriteString(out)
		return strings.Contains(seen.String(), "S2S")
	})
	if strings.Count(seen.String(), "F1F") != 1 {
		t.Errorf("output not incremental:\n%s", seen.String())
	}
	if !strings.Contains(seen.String(), "is running") {
		t.Errorf("status missing:\n%s", seen.String())
	}

	pidFile := filepath.Join(f.project, "child.pid")
	waitFor(t, func() bool { _, err := os.Stat(pidFile); return err == nil })
	text, _ = f.call(t, "stop_command", map[string]any{"job_id": id})
	if !strings.Contains(text, "was stopped") {
		t.Errorf("stop status:\n%s", text)
	}
	assertProcessGone(t, filepath.Join(f.project, "child.pid"))

	text, _ = f.call(t, "stop_command", map[string]any{"job_id": id})
	if !strings.Contains(text, "was stopped") {
		t.Errorf("second stop should be idempotent:\n%s", text)
	}
	if _, isErr := f.call(t, "read_command_output", map[string]any{"job_id": "job-999"}); !isErr {
		t.Error("unknown job accepted")
	}
}

func TestServerCloseStopsJobs(t *testing.T) {
	t.Parallel()
	skipOnWindows(t)
	f := newFixture(t, fixtureOpts{})
	if text, isErr := f.call(t, "start_command", map[string]any{"command": "sleep 30 & echo $! > child.pid; wait"}); isErr {
		t.Fatal(text)
	}
	pidFile := filepath.Join(f.project, "child.pid")
	waitFor(t, func() bool { _, err := os.Stat(pidFile); return err == nil })
	_ = f.server.Close()
	assertProcessGone(t, pidFile)
}

func TestOutputBuffer(t *testing.T) {
	t.Parallel()
	b := newOutputBuffer(4)
	_, _ = b.Write([]byte("abcdefghij"))
	c, next := b.readFrom(0, 100)
	if c.dropped != 6 || c.text != "ghij" || next != 10 {
		t.Fatalf("readFrom = %+v next=%d", c, next)
	}
	_, _ = b.Write([]byte("kl"))
	c, next = b.readFrom(next, 1)
	if c.text != "k" || !c.more || next != 11 {
		t.Fatalf("partial read = %+v next=%d", c, next)
	}
	if tail := b.tail(3); tail.text != "jkl" {
		t.Fatalf("tail = %+v", tail)
	}
}

func assertProcessGone(t *testing.T, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return syscall.Kill(pid, 0) != nil })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 10s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
