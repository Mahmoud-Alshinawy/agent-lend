package main

import (
	"bufio"
	"errors"
	"io"
	"os"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"golang.org/x/term"
)

// errNoTerminal means a question could not be asked.
var errNoTerminal = errors.New("this needs an answer, but standard input is not a terminal and there is no other one to ask on. Pass the choice on the command line (see -h) or run it in a terminal")

// stdinIsData reports whether standard input is a pipe or a file. It belongs
// to the agent CLI then, or holds something else that is no answer to a menu.
func (a *app) stdinIsData() bool {
	f, ok := a.in.(*os.File)
	return ok && !term.IsTerminal(int(f.Fd()))
}

// canAsk reports whether there is somebody to ask.
func (a *app) canAsk() bool {
	if !a.stdinIsData() {
		return true
	}
	_, err := a.controllingTerminal()
	return err == nil
}

// canPick reports whether a menu with arrow keys can be shown.
func (a *app) canPick() bool {
	return a.canUseRawPicker() || a.stdinIsData() && a.canAsk()
}

// controllingTerminal opens the terminal this process runs in, past any
// redirection. It stays open until the process ends.
func (a *app) controllingTerminal() (*borrower.OSTerminal, error) {
	if a.tty == nil {
		t, err := a.openTTY()
		if err != nil {
			return nil, errNoTerminal
		}
		a.tty = t
	}
	return a.tty, nil
}

func openTTY() (*borrower.OSTerminal, error) {
	in, out := ttyNames()
	r, err := os.OpenFile(in, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	w, err := os.OpenFile(out, os.O_RDWR, 0)
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	t := &borrower.OSTerminal{In: r, Out: w}
	if !t.IsTerminal() || !ownsTerminal(r) {
		_ = r.Close()
		_ = w.Close()
		return nil, errNoTerminal
	}
	return t, nil
}

// questions returns where typed answers are read and where questions are shown.
func (a *app) questions() (answers *bufio.Reader, questions io.Writer, err error) {
	if a.stdin == nil {
		in := a.in
		if a.stdinIsData() {
			t, err := a.controllingTerminal()
			if err != nil {
				return nil, nil, err
			}
			in = t.In
		}
		a.stdin = bufio.NewReader(in)
	}
	if a.tty != nil {
		return a.stdin, a.tty.Out, nil
	}
	return a.stdin, a.err, nil
}
