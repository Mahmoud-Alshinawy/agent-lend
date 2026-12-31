package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// npmLauncher installs the npm launcher with script as the program it starts,
// and returns the command that runs it. A non-empty platform replaces
// process.platform.
func npmLauncher(t *testing.T, platform, script string) *exec.Cmd {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the fake program is a shell script")
	}
	dir := t.TempDir()
	write := func(name, data string, mode os.FileMode) string {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	src, err := os.ReadFile(filepath.Join("..", "..", "npm", "agent-lend", "bin", "agent-lend.js"))
	if err != nil {
		t.Fatal(err)
	}
	launcher := write("agent-lend/bin/agent-lend.js", string(src), 0o755)
	write("agent-lend/package.json", `{"name":"agent-lend"}`, 0o644)
	suffix, bin := runtime.GOOS+"-"+map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH], "agent-lend"
	args := []string{launcher}
	if platform != "" {
		fake := write("platform.js", `Object.defineProperty(process, "platform", {value: "`+platform+`"});`, 0o644)
		suffix, bin = platform+"-"+strings.SplitN(suffix, "-", 2)[1], "agent-lend.exe"
		args = []string{"--require", fake, launcher}
	}
	pkg := "agent-lend/node_modules/agent-lend-" + suffix
	write(pkg+"/package.json", `{"name":"agent-lend-`+suffix+`"}`, 0o644)
	write(pkg+"/bin/"+bin, "#!/bin/sh\n"+script+"\n", 0o755)
	return exec.Command(node, args...)
}

func launcherStatus(t *testing.T, err error) int {
	t.Helper()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	if exit == nil {
		return 0
	}
	return exit.ExitCode()
}

// The launcher tests are not parallel: a process being started briefly holds this one's open ports,
// which other tests check are free.
func TestNPMLauncher_ExitStatus(t *testing.T) {
	for _, tt := range []struct {
		name, platform, script string
		want                   int
	}{
		{"success", "", "exit 0", 0},
		{"failure", "", "exit 3", 3},
		{"SIGHUP", "", "kill -HUP $$", 129},
		{"SIGINT", "", "kill -INT $$", 130},
		{"SIGKILL", "", "kill -KILL $$", 137},
		{"SIGTERM", "", "kill -TERM $$", 143},
		{"stopped on Windows", "win32", "kill -TERM $$", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := launcherStatus(t, npmLauncher(t, tt.platform, tt.script).Run()); got != tt.want {
				t.Errorf("exit status %d, want %d", got, tt.want)
			}
		})
	}
}

// Ctrl+C reaches both processes. The launcher must wait for the program, which
// may treat it as an ordinary key, and then report the program's own status.
func TestNPMLauncher_Signals(t *testing.T) {
	for _, tt := range []struct {
		name   string
		sig    syscall.Signal
		script string
		want   int
	}{
		{"program ignores Ctrl+C", syscall.SIGINT, `trap "" INT; echo ready; sleep 0.5; exit 5`, 5},
		{"SIGTERM is passed on", syscall.SIGTERM, `trap "exit 6" TERM; echo ready; while :; do sleep 0.1; done`, 6},
		{"program dies of SIGTERM", syscall.SIGTERM, `echo ready; exec sleep 30`, 143},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := npmLauncher(t, "", tt.script)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			guard := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
			defer guard.Stop()
			if _, err := io.ReadFull(out, make([]byte, len("ready\n"))); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Process.Signal(tt.sig); err != nil {
				t.Fatal(err)
			}
			if got := launcherStatus(t, cmd.Wait()); got != tt.want {
				t.Errorf("exit status %d, want %d", got, tt.want)
			}
		})
	}
}
