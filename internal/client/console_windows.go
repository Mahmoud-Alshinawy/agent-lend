//go:build windows

package client

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableVTOutput makes the Windows console interpret ANSI sequences, which
// older consoles do not do by default. x/term's raw mode covers input only.
func enableVTOutput(f *os.File) (restore func(), err error) {
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return func() {}, nil // not a console; nothing to change
	}
	if err := windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
		return nil, err
	}
	return func() { _ = windows.SetConsoleMode(h, mode) }, nil
}
