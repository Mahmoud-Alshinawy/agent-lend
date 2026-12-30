//go:build windows

package borrower

import (
	"context"
	"io"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32Console       = windows.NewLazySystemDLL("kernel32.dll")
	procPeekConsoleInputW = kernel32Console.NewProc("PeekConsoleInputW")
	procReadConsoleInputW = kernel32Console.NewProc("ReadConsoleInputW")
)

const consoleKeyEvent = 0x0001

// inputRecord matches Win32 INPUT_RECORD (20 bytes on x86/x64/arm64).
type inputRecord struct {
	EventType uint16
	_         uint16
	Event     [16]byte
}

func consoleHasKeyInput(h windows.Handle) (ready bool, ok bool) {
	var rec inputRecord
	var count uint32
	for {
		r1, _, _ := procPeekConsoleInputW.Call(uintptr(h), uintptr(unsafe.Pointer(&rec)), 1, uintptr(unsafe.Pointer(&count)))
		if r1 == 0 {
			return false, false
		}
		if count == 0 {
			return false, true
		}
		if rec.EventType == consoleKeyEvent {
			keyDown := *(*uint32)(unsafe.Pointer(&rec.Event[0]))
			wchar := *(*uint16)(unsafe.Pointer(&rec.Event[10]))
			if keyDown != 0 && wchar != 0 {
				return true, true
			}
		}
		// Consume non-character / key-up records so WaitForSingleObject doesn't spin.
		r1, _, _ = procReadConsoleInputW.Call(uintptr(h), uintptr(unsafe.Pointer(&rec)), 1, uintptr(unsafe.Pointer(&count)))
		if r1 == 0 || count == 0 {
			return false, false
		}
	}
}

// enableVTOutput makes the Windows console interpret ANSI sequences, which
// older consoles do not do by default. x/term's raw mode covers input only.
func enableVTOutput(f *os.File, relay bool) (restore func(), err error) {
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return func() {}, nil // not a console; nothing to change
	}
	next := mode | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	if relay {
		// ConPTY expects VT delayed wrap. Otherwise a full-width repaint
		// scrolls the outer console immediately at the bottom-right cell.
		next |= windows.DISABLE_NEWLINE_AUTO_RETURN
	}
	if err := windows.SetConsoleMode(h, next); err != nil {
		return nil, err
	}
	return func() { _ = windows.SetConsoleMode(h, mode) }, nil
}

// CopyInput waits for console input before reading so idle stdin can be handed
// back to the shell without cancelling an active ReadConsole or consuming its
// next command. If a ReadConsole is already in flight on exit, CancelIoEx unblocks it.
func (t *OSTerminal) CopyInput(ctx context.Context, child io.Writer) {
	h := windows.Handle(t.In.Fd())
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 32*1024)
		for ctx.Err() == nil {
			ev, err := windows.WaitForSingleObject(h, 25)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				return
			}
			if ev == uint32(windows.WAIT_TIMEOUT) {
				continue
			}
			if ready, ok := consoleHasKeyInput(h); ok && !ready {
				continue
			}
			n, err := t.Read(buf)
			if err != nil || n == 0 || ctx.Err() != nil {
				return
			}
			if _, err := child.Write(buf[:n]); err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	// Retry if cancellation raced the start of ReadConsole. Bound the
	// wait for drivers without cancellation support, and never issue a
	// cancellation after returning control to the shell.
	deadline := time.NewTimer(drainWait)
	defer deadline.Stop()
	for {
		_ = windows.CancelIoEx(h, nil)
		select {
		case <-done:
			return
		case <-deadline.C:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}
