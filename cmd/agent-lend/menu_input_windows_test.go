package main

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"golang.org/x/sys/windows"
)

func TestWindowsPicker(t *testing.T) {
	if os.Getenv("AGENT_LEND_PICKER_HELPER") != "1" {
		// Give the helper its own console. Never enqueue keys in the caller's.
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsPicker$")
		cmd.Env = append(os.Environ(), "AGENT_LEND_PICKER_HELPER=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE, HideWindow: true}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("console helper: %v\n%s", err, out)
		}
		return
	}
	open := func(name string) *os.File {
		f, err := os.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	term := &borrower.OSTerminal{In: open("CONIN$"), Out: open("CONOUT$")}
	h := windows.Handle(term.In.Fd())
	var initial, final uint32
	if err := windows.GetConsoleMode(h, &initial); err != nil {
		t.Fatal(err)
	}
	key := func(vk, ch uint16) consoleKeyRecord {
		return consoleKeyRecord{eventType: windows.KEY_EVENT, down: 1, repeat: 1, virtual: vk, char: ch}
	}
	enter := key(windows.VK_RETURN, '\r')
	release := enter
	release.down = 0
	events := []consoleKeyRecord{
		release, {eventType: windows.FOCUS_EVENT}, key('X', 'x'), key(windows.VK_DOWN, 0), enter,
		release, key(windows.VK_UP, 0), enter,
		release, key('2', '2'), key(windows.VK_DOWN, 0), enter,
	}
	var n uint32
	write := windows.NewLazySystemDLL("kernel32.dll").NewProc("WriteConsoleInputW")
	ok, _, callErr := write.Call(uintptr(h), uintptr(unsafe.Pointer(&events[0])), uintptr(len(events)), uintptr(unsafe.Pointer(&n)))
	if ok == 0 || int(n) != len(events) {
		t.Fatalf("WriteConsoleInputW: %d, %v", n, callErr)
	}
	a, _ := lineApp("")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a.ctx = ctx
	for i, want := range []int{1, 2, 2} {
		if got, err := a.pickRaw(term, "Pick", []string{"a", "b", "c"}, 0); err != nil || got != want {
			t.Fatalf("menu %d: got %d, %v, want %d", i, got, err, want)
		}
	}
	if err := windows.GetConsoleMode(h, &final); err != nil || initial != final {
		t.Fatalf("mode before %#x after %#x: %v", initial, final, err)
	}
}
