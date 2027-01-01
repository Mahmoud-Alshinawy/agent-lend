//go:build !windows

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

func ttyNames() (in, out string) { return "/dev/tty", "/dev/tty" }

// ownsTerminal reports whether this process may use the terminal. Reading it
// from the background would only suspend the process.
func ownsTerminal(tty *os.File) bool {
	fg, err := unix.IoctlGetInt(int(tty.Fd()), unix.TIOCGPGRP)
	return err == nil && fg == unix.Getpgrp()
}
