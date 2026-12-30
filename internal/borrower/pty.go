package borrower

import "io"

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

// startPTY is replaced in tests.
var startPTY = startPlatformPTY
