//go:build windows

package client

import (
	"context"
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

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

// CopyInput cancels pending console input without closing the shell's stdin.
func (t *OSTerminal) CopyInput(ctx context.Context, child io.Writer) {
	h := windows.Handle(t.In.Fd())
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 32*1024)
		for ctx.Err() == nil {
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
