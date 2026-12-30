package borrower

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"reflect"
	"testing"
	"time"

	"golang.org/x/term"
)

// The outer PTY gives the wrapper a real terminal even on headless CI. The
// inner executable behaves like an agent that exits without restoring input.
// On Windows this exercises both direct Claude rendering and nested ConPTY.
func TestBorrowedTerminalHandoff(t *testing.T) {
	const role = "AGENT_LEND_TEST_TERMINAL_ROLE"
	const run = "-test.run=^TestBorrowedTerminalHandoff$"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	switch mode := os.Getenv(role); mode {
	case "child":
		if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
			t.Fatal(err)
		}
		fmt.Print("\x1b[?1049h\x1b[?25l\x1b[?7lchild\r\n")
		os.Exit(7)
	case "native", "bar":
		fd := int(os.Stdin.Fd())
		before, err := term.GetState(fd)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(role, "child")
		spec := LaunchSpec{Path: self, Args: []string{run}, Env: os.Environ(), NativeStatus: mode == "native"}
		code, err := RunWrapped(context.Background(), WrapOptions{
			Spec: spec, Term: StdTerminal(), Board: NewStatusBoard("tester", "claude"), Bar: mode == "bar",
		})
		if err != nil || code != 7 {
			t.Fatalf("child exit = %d, %v", code, err)
		}
		if after, err := term.GetState(fd); err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("terminal input changed: %v -> %v (%v)", before, after, err)
		}
		fmt.Println("SHELL_READY")
		var input string
		timeout := time.AfterFunc(2*time.Second, func() { os.Exit(8) })
		if _, err := fmt.Scanln(&input); err != nil || input != "next" {
			t.Fatalf("shell input = %q, %v", input, err)
		}
		timeout.Stop()
		fmt.Println("HANDOFF_OK")
		return
	}
	for _, mode := range []string{"bar", "native"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(role, mode)
			p, err := startPlatformPTY(self, []string{run}, os.Environ(), t.TempDir(), 80, 24)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			var buf bytes.Buffer
			drained := make(chan struct{})
			go func() {
				sent := false
				for {
					var b [4096]byte
					n, err := p.Read(b[:])
					buf.Write(b[:n])
					if !sent && bytes.Contains(buf.Bytes(), []byte("SHELL_READY")) {
						sent = true
						_, _ = io.WriteString(p, "next\r")
					}
					if err != nil {
						break
					}
				}
				close(drained)
			}()
			watchdog := time.AfterFunc(20*time.Second, func() { _ = p.Kill() })
			code, err := p.Wait()
			watchdog.Stop()
			select {
			case <-drained:
			case <-time.After(5 * time.Second):
				t.Fatal("terminal output never closed")
			}
			if err != nil || code != 0 || !bytes.Contains(buf.Bytes(), []byte("HANDOFF_OK")) {
				t.Fatalf("wrapper exit = %d, %v, output %q", code, err, buf.Bytes())
			}
		})
	}
}
