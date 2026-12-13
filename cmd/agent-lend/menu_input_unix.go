//go:build !windows

package main

import (
	"context"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func consoleMenuReader(in *os.File) (menuReader, error) {
	fds := []unix.PollFd{{Fd: int32(in.Fd()), Events: unix.POLLIN}}
	return vtMenuReader(func(ctx context.Context) (byte, error) {
		for {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			// Poll wakes immediately on input, even during the Escape timeout.
			n, err := unix.Poll(fds, 25)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return 0, err
			}
			if n > 0 {
				var b [1]byte
				_, err := io.ReadFull(in, b[:])
				return b[0], err
			}
		}
	}), nil
}
