package borrower

import (
	"io"
	"os"
)

// childPTY is a child process attached to a pseudo terminal.
type childPTY interface {
	io.Reader
	io.Writer
	// Resize changes the pseudo terminal's size.
	Resize(cols, rows int) error
	// Wait waits for the child and returns its exit code.
	Wait() (int, error)
	// Kill ends the child and its descendants.
	Kill() error
	// Close releases the pseudo terminal.
	Close() error
}

// signaller is a childPTY that can pass on a signal.
type signaller interface {
	Signal(sig os.Signal) error
}

// startPTY is replaced in tests.
var startPTY = startPlatformPTY
