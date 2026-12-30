//go:build !windows

package borrower

import (
	"context"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// enableVTOutput is a no-op: Unix terminals always interpret ANSI sequences.
func enableVTOutput(*os.File, bool) (func(), error) { return func() {}, nil }

// CopyInput polls before reading raw input so idle stdin can be handed back without
// closing the shell's descriptor or consuming its next command.
func (t *OSTerminal) CopyInput(ctx context.Context, child io.Writer) {
	fds := []unix.PollFd{{Fd: int32(t.In.Fd()), Events: unix.POLLIN}}
	buf := make([]byte, 32*1024)
	for ctx.Err() == nil {
		n, err := unix.Poll(fds, 25)
		if err == unix.EINTR {
			continue
		}
		if err != nil || ctx.Err() != nil {
			return
		}
		if n == 0 {
			continue
		}
		n, err = t.Read(buf)
		if err != nil || n == 0 {
			return
		}
		if _, err := child.Write(buf[:n]); err != nil {
			return
		}
	}
}
