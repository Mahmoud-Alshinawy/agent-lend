package main

import (
	"context"
	"io"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
)

// Read only one key at a time. A speculative stdin read can steal the next
// menu's first arrow, the answer to a line prompt, or a child's terminal reply.
type menuReader func(context.Context) (string, error)

func newMenuReader(t borrower.Terminal) (menuReader, error) {
	if term, ok := t.(*borrower.OSTerminal); ok {
		return consoleMenuReader(term.In)
	}
	// In-memory terminals used in tests.
	return vtMenuReader(func(ctx context.Context) (byte, error) {
		var b [1]byte
		_, err := io.ReadFull(t, b[:])
		return b[0], err
	}), nil
}

// An isolated Escape cancels. CSI and SS3 arrows can arrive one byte at a
// time. Consume other terminal reports in full, including their numeric fields.
func vtMenuReader(read func(context.Context) (byte, error)) menuReader {
	return func(ctx context.Context) (string, error) {
		b, err := read(ctx)
		if err != nil {
			return "", err
		}
		if b != 0x1b {
			return string(b), nil
		}
		seq, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		b, err = read(seq)
		if err != nil {
			if err == context.DeadlineExceeded && ctx.Err() == nil {
				return "esc", nil
			}
			return "", err
		}
		switch b {
		case '[', 'O':
			var params []byte
			for {
				b, err = read(seq)
				if err != nil {
					return "", err
				}
				switch b {
				case 'A':
					return "up", nil
				case 'B':
					return "down", nil
				case '~':
					switch string(params) {
					case "5":
						return "pgup", nil
					case "6":
						return "pgdn", nil
					}
					return "", nil
				}
				if b >= 0x40 && b <= 0x7e {
					return "", nil
				}
				if len(params) < 8 {
					params = append(params, b)
				}
			}
		case ']', 'P', '_', '^':
			// OSC, DCS, APC or PM. Ignore until BEL or string terminator.
			escaped := false
			for {
				b, err = read(seq)
				if err != nil || b == 7 || (escaped && b == '\\') {
					return "", err
				}
				escaped = b == 0x1b
			}
		}
		return "", nil
	}
}
