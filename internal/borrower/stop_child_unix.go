//go:build unix

package borrower

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// stopChild passes sig on, and kills a child that does not end in time.
func stopChild(p *os.Process, sig os.Signal, exited <-chan struct{}) {
	if sig == os.Interrupt && terminalForeground() {
		// Ctrl+C reached the child too. If the signal came from elsewhere, it
		// did not, and the next step ends the child.
		if waitExit(exited, stopGrace) {
			return
		}
		sig = syscall.SIGTERM
	}
	if p.Signal(sig) == nil && waitExit(exited, stopGrace) {
		return
	}
	_ = p.Kill()
}

// terminalForeground reports whether this process group is the one that the
// terminal sends Ctrl+C to.
func terminalForeground() bool {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return false
	}
	defer func() { _ = tty.Close() }()
	fg, err := unix.IoctlGetInt(int(tty.Fd()), unix.TIOCGPGRP)
	return err == nil && fg == unix.Getpgrp()
}

func signalledCode(st *os.ProcessState) int {
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return 0
}
