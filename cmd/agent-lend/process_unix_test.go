//go:build unix

package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// detach starts cmd without a controlling terminal.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// onTerminal starts cmd in the foreground of a new terminal. Its stdin stays
// what the caller set.
func onTerminal(t *testing.T, cmd *exec.Cmd) *os.File {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ptmx.Close() })
	defer func() { _ = tty.Close() }()
	if cmd.Stdin == nil {
		cmd.Stdin = tty
	}
	cmd.ExtraFiles = []*os.File{tty}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 3}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return ptmx
}

func exitOf(t *testing.T, cmd *exec.Cmd, within time.Duration) int {
	t.Helper()
	kill := time.AfterFunc(within, func() { _ = cmd.Process.Kill() })
	defer kill.Stop()
	_ = cmd.Wait()
	return cmd.ProcessState.ExitCode()
}

// With a terminal, the menus are asked there and the pipe is left alone.
func TestUse_AsksOnTheTerminalBehindAPipe(t *testing.T) {
	t.Parallel()
	asks := &recordApprovals{}
	p := newProcessPair(t, asks)
	cmd := p.command("input", "use", "claude", "--", "-p", "x")
	input := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(input, []byte(menuLikeInput), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(input)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	cmd.Stdin = f
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	ptmx := onTerminal(t, cmd)
	screen := &lockedBuffer{}
	go func() { _, _ = io.Copy(screen, ptmx) }()
	// Source, duration, 5-hour cap and weekly cap, by their number.
	for _, step := range []struct{ header, keys string }{
		{"Borrowing source", "\r"}, {"Duration", "3\r"}, {"Usage cap", "2\r"}, {"Weekly quota cap", "4\r"},
	} {
		for end := time.Now().Add(15 * time.Second); !strings.Contains(screen.String(), step.header); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				_ = cmd.Process.Kill()
				t.Fatalf("no menu %q; screen %q; output %s", step.header, screen.String(), out.String())
			}
		}
		_, _ = io.WriteString(ptmx, step.keys)
	}
	if got := p.file(t, "input"); got != menuLikeInput {
		t.Errorf("the agent got %q", got)
	}
	if code := exitOf(t, cmd, 20*time.Second); code != 0 {
		t.Errorf("exit %d\n%s", code, out.String())
	}
	if got := asks.all(); len(got) != 1 || got[0].Details.WeeklyPct != 20 {
		t.Errorf("requests = %+v", got)
	}
}

// One-off runs pass a signal on once, wait for the agent and clean up.
func TestUse_Interrupted(t *testing.T) {
	t.Parallel()
	terminal := func(send func(*exec.Cmd, *os.File)) func(*testing.T, *exec.Cmd) func() {
		return func(t *testing.T, cmd *exec.Cmd) func() {
			ptmx := onTerminal(t, cmd)
			go func() { _, _ = io.Copy(io.Discard, ptmx) }()
			return func() { send(cmd, ptmx) }
		}
	}
	plain := func(sig syscall.Signal) func(*testing.T, *exec.Cmd) func() {
		return func(t *testing.T, cmd *exec.Cmd) func() {
			detach(cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			return func() { _ = cmd.Process.Signal(sig) }
		}
	}
	ctrlC := func(_ *exec.Cmd, ptmx *os.File) { _, _ = ptmx.Write([]byte{3}) }
	kill := func(sig syscall.Signal) func(*exec.Cmd, *os.File) {
		return func(cmd *exec.Cmd, _ *os.File) { _ = cmd.Process.Signal(sig) }
	}
	for name, tc := range map[string]struct {
		agent string
		start func(*testing.T, *exec.Cmd) func()
		// wrapped gives the agent a terminal of its own.
		wrapped bool
		code    int
		got     string
	}{
		"interrupt":                     {"finish", plain(syscall.SIGINT), false, 130, "interrupt"},
		"terminate":                     {"finish", plain(syscall.SIGTERM), false, 143, "terminated"},
		"Ctrl+C":                        {"finish", terminal(ctrlC), false, 130, "interrupt"},
		"interrupt from another shell":  {"finish", terminal(kill(syscall.SIGINT)), false, 130, "terminated"},
		"terminate, agent on terminal":  {"finish", terminal(kill(syscall.SIGTERM)), true, 143, "terminated"},
		"interrupt, agent on terminal":  {"finish", terminal(kill(syscall.SIGINT)), true, 130, "interrupt"},
		"agent that does not end":       {"stubborn", plain(syscall.SIGINT), false, 130, ""},
		"not interrupted (the control)": {"input", plain(0), false, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProcessPair(t, approveAll{})
			cmd := p.command(tc.agent, "use", "claude", "x")
			var out lockedBuffer
			cmd.Stderr = &out
			if tc.wrapped {
				// Standard output must be the terminal too.
				cmd.Args = append([]string{"sh", "-c", `exec "$0" "$@" >&0`}, cmd.Args...)
				cmd.Path = "/bin/sh"
			} else {
				cmd.Stdout = &out
			}
			send := tc.start(t, cmd)
			if tc.agent != "input" {
				p.file(t, "started")
				time.Sleep(100 * time.Millisecond)
				send()
			}
			if code := exitOf(t, cmd, 30*time.Second); code != tc.code {
				t.Errorf("exit %d, want %d\n%s", code, tc.code, out.String())
			}
			if tc.agent == "finish" {
				if !p.has("finished") {
					t.Fatal("the agent was killed before it could finish")
				}
				if got := p.file(t, "finished"); got != tc.got {
					t.Errorf("the agent got the signals %q, want %q", got, tc.got)
				}
			}
			if !strings.Contains(out.String(), "session ended") {
				t.Errorf("no closing message:\n%s", out.String())
			}
		})
	}
}
