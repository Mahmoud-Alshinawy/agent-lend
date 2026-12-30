//go:build windows

package borrower

import (
	"context"
	"time"
)

const resizePollInterval = 100 * time.Millisecond

// watchResize polls the console size, since Windows has no SIGWINCH.
func watchResize(ctx context.Context, t *OSTerminal) <-chan struct{} {
	out := make(chan struct{}, 1)
	go func() {
		defer close(out)
		ticker := time.NewTicker(resizePollInterval)
		defer ticker.Stop()
		cols, rows := t.Size()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c, r := t.Size()
				if c == cols && r == rows {
					continue
				}
				cols, rows = c, r
				select {
				case out <- struct{}{}:
				default:
				}
			}
		}
	}()
	return out
}
