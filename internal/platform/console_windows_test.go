package platform

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestBackgroundCommand(t *testing.T) {
	t.Parallel()
	cmd := &exec.Cmd{}
	BackgroundCommand(cmd)
	if a := cmd.SysProcAttr; a == nil || !a.HideWindow || a.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("visible background command: %+v", a)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	BackgroundCommand(cmd)
	if cmd.SysProcAttr.CreationFlags != windows.CREATE_SUSPENDED|windows.CREATE_NO_WINDOW {
		t.Fatal("lost process tree flags")
	}
}

// Run the test binary as a console application, just like a version probe.
// It must still return its output through the pipe without a console.
func TestBackgroundCommandNoConsole(t *testing.T) {
	if stage := os.Getenv("AL_TEST_CONSOLE_CHILD"); stage != "" {
		hwnd, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow").Call()
		if hwnd != 0 {
			t.Fatal("background command has a console window")
		}
		if stage == "1" {
			// Simulate a CLI wrapper launching another console program with
			// the default creation flags and its parent's standard handles.
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBackgroundCommandNoConsole$")
			child.Env = append(os.Environ(), "AL_TEST_CONSOLE_CHILD=2")
			child.Stdout, child.Stderr = os.Stdout, os.Stderr
			if err := child.Run(); err != nil {
				t.Fatal(err)
			}
			return
		}
		fmt.Println("probe completed")
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestBackgroundCommandNoConsole$")
	cmd.Env = append(os.Environ(), "AL_TEST_CONSOLE_CHILD=1")
	BackgroundCommand(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("probe completed")) {
		t.Fatalf("helper: %v, output %q", err, out)
	}
}
