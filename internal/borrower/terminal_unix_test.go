//go:build unix

package borrower

import (
	"io"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func TestTerminalCloseBlockedWrite(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	if _, err := term.MakeRaw(int(slave.Fd())); err != nil {
		t.Fatal(err)
	}
	if err := unix.SetNonblock(int(master.Fd()), true); err != nil {
		t.Fatal(err)
	}
	child := &unixPTY{f: master}
	if err := child.Resize(80, 24); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := child.Write(make([]byte, 4<<20)); done <- err }()
	// Confirm input actually reached the slave before closing the master.
	if _, err := io.ReadFull(slave, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	go child.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("unexpected complete write")
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not interrupt blocked PTY write")
	}
}
