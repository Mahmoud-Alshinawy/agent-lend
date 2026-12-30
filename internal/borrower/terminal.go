package borrower

import (
	"context"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// Terminal is the borrower's local terminal: keyboard in, screen out.
type Terminal interface {
	io.Reader
	io.Writer
	// IsTerminal reports whether input and output are an interactive TTY.
	IsTerminal() bool
	// Size returns the current window size, or 0,0 if unknown.
	Size() (cols, rows uint16)
	// MakeRaw switches input to raw mode and returns a function restoring it.
	MakeRaw() (restore func() error, err error)
	// Resizes signals window size changes; the channel closes when ctx ends.
	Resizes(ctx context.Context) <-chan struct{}
	// Env returns a variable from the borrower's environment (TERM, COLORTERM).
	Env(key string) string
}

// OSTerminal is the process's own stdin/stdout.
type OSTerminal struct {
	In  *os.File
	Out *os.File
}

// StdTerminal returns the process terminal.
func StdTerminal() *OSTerminal { return &OSTerminal{In: os.Stdin, Out: os.Stdout} }

func (t *OSTerminal) Read(p []byte) (int, error)  { return t.In.Read(p) }
func (t *OSTerminal) Write(p []byte) (int, error) { return t.Out.Write(p) }

func (t *OSTerminal) IsTerminal() bool {
	return term.IsTerminal(int(t.In.Fd())) && term.IsTerminal(int(t.Out.Fd()))
}

func (t *OSTerminal) Size() (uint16, uint16) {
	w, h, err := term.GetSize(int(t.Out.Fd()))
	if err != nil || w <= 0 || h <= 0 {
		return 0, 0
	}
	return clampDim(w), clampDim(h)
}

func (t *OSTerminal) MakeRaw() (func() error, error) {
	restoreOut, err := enableVTOutput(t.Out, true)
	if err != nil {
		return nil, err
	}
	fd := int(t.In.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		restoreOut()
		return nil, err
	}
	return func() error {
		defer restoreOut()
		return term.Restore(fd, old)
	}, nil
}

func (t *OSTerminal) Resizes(ctx context.Context) <-chan struct{} {
	return watchResize(ctx, t)
}

func (t *OSTerminal) Env(key string) string { return os.Getenv(key) }

func clampDim(v int) uint16 {
	if v > 0xffff {
		return 0xffff
	}
	return uint16(v)
}

// Window titles use xterm's title stack so the borrower's own title comes
// back when the session ends, whatever it was.
const (
	titlePush = "\x1b[22;0t"
	titlePop  = "\x1b[23;0t"
)

// sessionTitle builds "[BORROWED: <peer>/<agent>] <dir>" with control
// characters removed, since the peer name originates from the lender.
func sessionTitle(peer, agent, dir string) string {
	return sessionTitleWithTag("", peer, agent, dir)
}

func sessionTitleWithTag(tag, peer, agent, dir string) string {
	if agent == "" {
		agent = "claude"
	}
	prefix := ""
	if tag != "" {
		prefix = tag + " "
	}
	return "\x1b]2;" + stripControls(prefix+"[BORROWED: "+peer+"/"+agent+"] "+dir) + "\x07"
}

func stripControls(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}
