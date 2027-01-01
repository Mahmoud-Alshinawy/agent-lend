//go:build windows

package borrower

import (
	"os"
	"time"
)

// closeGrace is shorter than the 5 seconds that Windows gives this process
// when the console window closes or the user signs out.
const closeGrace = 2 * time.Second

// stopChild waits for the child to end, then kills it. Nothing is passed on:
// Windows sends Ctrl+C and close events to every process of the console.
func stopChild(p *os.Process, sig os.Signal, exited <-chan struct{}) {
	grace := stopGrace
	if sig != os.Interrupt {
		grace = closeGrace
	}
	if !waitExit(exited, grace) {
		_ = p.Kill()
	}
}

// signalledCode maps a child that Ctrl+C ended.
func signalledCode(st *os.ProcessState) int {
	const controlCExit = 0xC000013A
	if uint32(st.ExitCode()) == controlCExit {
		return 130
	}
	return 0
}
