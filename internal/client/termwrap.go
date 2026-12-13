package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
	"unicode/utf8"
)

// WrapOptions describes how to run a borrowed agent CLI in the terminal.
type WrapOptions struct {
	Term  Terminal
	Spec  LaunchSpec
	Dir   string
	Board *StatusBoard
	// Bar shows agent-lend's bottom status bar under the child.
	Bar bool
	// Now is replaced in tests.
	Now func() time.Time
	// Debounce is the bar redraw delay (default 100ms).
	Debounce time.Duration
	// Stdio is used when Term is not a terminal (default os stdio).
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

const (
	// barMinRows is the smallest terminal that gets a bar.
	barMinRows = 4
	// drainWait bounds how long output is drained after the child exits;
	// grandchildren can keep the pseudo terminal open.
	drainWait = 500 * time.Millisecond
)

// terminalReset undoes modes a crashed or killed child may have left on.
// Resetting the scroll region homes the cursor. Preserve the position
// returned by the child before the shell or exit summary writes anything.
const resetRegion = "\x1b7\x1b[r\x1b8"

const terminalReset = resetRegion +
	"\x1b[?25h" + // cursor visible
	"\x1b[0m" + // SGR
	"\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l" + // mouse
	"\x1b[?2004l" + // bracketed paste
	"\x1b[?1004l" + // focus events
	"\x1b[<u" // kitty keyboard flags

// RunWrapped runs the child described by opts.Spec and returns its exit
// code. With a terminal the child gets a pseudo terminal, so agent-lend can
// own the window title and (optionally) the bottom row; without one it
// inherits stdio directly.
func RunWrapped(ctx context.Context, opts WrapOptions) (int, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Debounce <= 0 {
		opts.Debounce = 100 * time.Millisecond
	}
	if opts.Term == nil || !opts.Term.IsTerminal() {
		return runInherited(ctx, opts)
	}
	w := &wrapper{opts: opts, out: opts.Term}
	return w.run(ctx)
}

func runInherited(ctx context.Context, opts WrapOptions) (int, error) {
	cmd := exec.CommandContext(ctx, opts.Spec.Path, opts.Spec.Args...)
	cmd.Env = opts.Spec.Env
	cmd.Dir = opts.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = opts.Stdin, opts.Stdout, opts.Stderr
	if cmd.Stdin == nil {
		cmd.Stdin = os.Stdin
	}
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

type wrapper struct {
	opts WrapOptions
	out  io.Writer

	mu      sync.Mutex // guards writes to out, filter, size, title
	filter  vtFilter
	cols    int
	rows    int
	bar     bool
	lastBar string
	title   string
	closed  bool

	kick chan struct{}
}

func (w *wrapper) run(ctx context.Context) (code int, err error) {
	cols, rows := w.opts.Term.Size()
	if cols == 0 || rows == 0 {
		cols, rows = 80, 24
	}
	w.cols, w.rows = int(cols), int(rows)
	w.bar = w.opts.Bar && w.rows >= barMinRows
	w.kick = make(chan struct{}, 1)
	w.filter.title = w.renderTitle
	w.filter.redraw = w.requestRedraw
	if w.bar {
		w.filter.barRow = w.rows
	}

	restore, err := w.opts.Term.MakeRaw()
	if err != nil {
		return 1, fmt.Errorf("terminal raw mode: %w", err)
	}
	defer func() {
		w.cleanup()
		_ = restore()
	}()

	w.setup()
	child, err := startPTY(w.opts.Spec.Path, w.opts.Spec.Args, w.opts.Spec.Env, w.opts.Dir, w.cols, w.childRows())
	if err != nil {
		return 1, err
	}
	defer child.Close()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	if w.opts.Board != nil {
		w.opts.Board.Watch(func(ProxyStatus) {
			w.requestRedraw()
			w.updateTitle()
		})
	}
	go w.redrawLoop(runCtx)
	go w.resizeLoop(runCtx, child)
	// Keyboard → child. This goroutine may stay blocked in Read after the
	// child exits; the process ends soon after.
	go func() { _, _ = io.Copy(child, w.opts.Term) }()

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		w.pump(child)
	}()

	waited := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = child.Kill()
		case <-waited:
		}
	}()
	code, err = child.Wait()
	close(waited)
	select {
	case <-drained:
	case <-time.After(drainWait):
	}
	return code, err
}

func (w *wrapper) childRows() int {
	if w.bar {
		return w.rows - 1
	}
	return w.rows
}

// setup pushes the title, reserves the bottom row and draws the bar.
func (w *wrapper) setup() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.title = w.renderTitle("")
	s := titlePush + "\x1b]2;" + w.title + "\x07"
	if w.bar {
		// Scroll once if the cursor is on the last row, so it ends up
		// inside the region.
		s += "\r\n\x1b[A" + string(w.filter.region())
	}
	_, _ = io.WriteString(w.out, s)
	w.drawLocked(true)
}

// cleanup restores everything agent-lend and the child changed.
func (w *wrapper) cleanup() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	s := ""
	if w.filter.alt {
		s += "\x1b[?1049l"
	}
	s += terminalReset
	if w.bar {
		s += fmt.Sprintf("\x1b7\x1b[%d;1H\x1b[2K\x1b8", w.rows)
	}
	s += titlePop
	_, _ = io.WriteString(w.out, s)
}

// pump copies child output through the filter to the terminal.
func (w *wrapper) pump(child io.Reader) {
	buf := make([]byte, 32*1024)
	var out []byte
	for {
		n, err := child.Read(buf)
		if n > 0 {
			w.mu.Lock()
			out = w.filter.Process(out[:0], buf[:n])
			if !w.closed {
				_, _ = w.out.Write(out)
			}
			w.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (w *wrapper) requestRedraw() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// redrawLoop coalesces redraw requests into one draw per debounce period.
func (w *wrapper) redrawLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.kick:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(w.opts.Debounce):
		}
		// Drop requests that arrived while waiting; this draw covers them.
		select {
		case <-w.kick:
		default:
		}
		w.mu.Lock()
		w.drawLocked(true)
		w.mu.Unlock()
	}
}

func (w *wrapper) resizeLoop(ctx context.Context, child childPTY) {
	ch := w.opts.Term.Resizes(ctx)
	for range ch {
		cols, rows := w.opts.Term.Size()
		if cols == 0 || rows == 0 {
			continue
		}
		w.mu.Lock()
		w.cols, w.rows = int(cols), int(rows)
		wasBar := w.bar
		w.bar = w.opts.Bar && w.rows >= barMinRows
		s := ""
		if w.bar {
			w.filter.barRow = w.rows
			s = string(w.filter.region())
		} else {
			w.filter.barRow = 0
			if wasBar {
				s = resetRegion
			}
		}
		if !w.closed {
			_, _ = io.WriteString(w.out, s)
		}
		w.lastBar = ""
		w.mu.Unlock()
		_ = child.Resize(w.cols, w.childRows())
		w.requestRedraw()
	}
}

// drawLocked draws the bar on the last row; w.mu must be held.
func (w *wrapper) drawLocked(force bool) {
	if !w.bar || w.closed || w.opts.Board == nil {
		return
	}
	st := w.opts.Board.Get()
	text := barText(FormatStatusLine(st, w.opts.Now()), w.cols)
	if st.Balance.Version != 0 {
		text = usdBar(st, w.cols)
	}
	if !force && text == w.lastBar {
		return
	}
	w.lastBar = text
	// DECSC saves cursor, SGR and origin mode; origin mode is cleared so
	// CUP can reach the row below the region.
	s := fmt.Sprintf("\x1b7\x1b[?6l\x1b[%d;1H\x1b[0m\x1b[2K\x1b[7m%s\x1b[0m\x1b8", w.rows, text)
	_, _ = io.WriteString(w.out, s)
}

// barText pads or truncates s to exactly cols cells (one per rune; the
// status text is sanitised and narrow).
func barText(s string, cols int) string {
	if cols <= 0 {
		return ""
	}
	s = " " + s
	n := utf8.RuneCountInString(s)
	if n > cols {
		r := []rune(s)
		if cols > 1 {
			return string(r[:cols-1]) + "…"
		}
		return string(r[:cols])
	}
	for ; n < cols; n++ {
		s += " "
	}
	return s
}

func (w *wrapper) renderTitle(child string) string {
	if w.opts.Board == nil {
		return Badge
	}
	return FormatTitle(w.opts.Board.Get(), child)
}

// updateTitle rewrites the title after a status change.
func (w *wrapper) updateTitle() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.filter.state != vtGround {
		// Mid-sequence: the next child title or status change catches up.
		return
	}
	t := w.renderTitle(w.filter.childTitle)
	if t == w.title {
		return
	}
	w.title = t
	_, _ = io.WriteString(w.out, "\x1b]2;"+t+"\x07")
}
