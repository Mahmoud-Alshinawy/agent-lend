package borrower

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCleanupPreservesShellCursor(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		alt, bar bool
	}{
		{"native status", false, false},
		{"bar", false, true},
		{"child left alternate screen", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			screen := newVTScreen(80, 24)
			screen.Write([]byte("previous shell output\x1b[24;1Hbottom row"))
			if tt.alt {
				screen.Write([]byte("\x1b[?1049h"))
			}
			screen.Write([]byte("\x1b[1;23r\x1b[12;1H"))
			w := wrapper{out: screen, bar: tt.bar, rows: 24}
			w.filter.alt = tt.alt
			w.cleanup()
			screen.Write([]byte("Borrowed session ended"))
			if screen.alt || screen.bot != 23 || screen.Row(0) != "previous shell output" || screen.Row(11) != "Borrowed session ended" || (screen.Row(23) == "") != tt.bar {
				t.Fatalf("bad handoff: alt=%v bottom=%d rows %q, %q, %q", screen.alt, screen.bot, screen.Row(0), screen.Row(11), screen.Row(23))
			}
		})
	}
}

func TestKeyboardHandoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, seq, ending string }{
		{"no pushes", "", ""},
		{"balanced agy", "\x1b[?1049h\x1b[>5u\x1b[<1u\x1b[?1049l", ""},
		{"nested pushes", "\x1b[>7u\x1b[>7u\x1b[>7u\x1b[<u", "\x1b[<2u"},
		{"balanced bulk pop", "\x1b[>7u\x1b[>7u\x1b[<2u", ""},
		{"interrupted on both screens", "\x1b[>1u\x1b[?1049h\x1b[>2u\x1b[>7u", "\x1b[<2u\x1b[?1049l\x1b[<1u"},
		{"terminal reset", "\x1b[>u\x1bc", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf strings.Builder
			w := wrapper{out: &buf}
			for i := range tc.seq {
				w.filter.Process(nil, []byte{tc.seq[i]})
			}
			w.cleanup()
			if want := tc.ending + terminalReset + titlePop; buf.String() != want {
				t.Fatalf("cleanup %q, want %q", buf.String(), want)
			}
		})
	}
	var f vtFilter
	got := string(f.Process(nil, []byte("\x1b[?1049h\x1b[>5u\x1b[?1049l")))
	if got != "\x1b[?1049h\x1b[>5u\x1b[<1u\x1b[?1049l" {
		t.Fatalf("unbalanced alternate screen keyboard mode: %q", got)
	}
}

func TestNativeConsoleHandoff(t *testing.T) {
	t.Parallel()
	screen := newVTScreen(80, 24)
	screen.Write([]byte("main console\x1b[?1049hchild still in alternate buffer"))
	w := wrapper{out: screen}
	w.cleanupNative(true)
	if screen.alt || screen.Row(0) != "main console" {
		t.Fatalf("abnormal child exit left the alternate buffer active: %q", screen.Row(0))
	}
	var out strings.Builder
	w = wrapper{out: &out}
	w.cleanupNative(false)
	if strings.Contains(out.String(), "\x1b[?1049l") {
		t.Fatalf("normal exit repeated the child's screen restore: %q", out.String())
	}
}

func TestKeyboardHandoffPreservesCaller(t *testing.T) {
	// Each screen already has a mode owned by the caller. The child can
	// only pop its own pushes, even if it requests a bulk reset.
	var f vtFilter
	in := "\x1b[<u\x1b[>1u\x1b[?1049h\x1b[>5u\x1b[<3u\x1b[?1049l\x1b[<2u"
	want := "\x1b[>1u\x1b[?1049h\x1b[>5u\x1b[<1u\x1b[?1049l\x1b[<1u"
	if got := string(f.Process(nil, []byte(in))); got != want {
		t.Fatalf("keyboard output %q, want %q", got, want)
	}
}

func TestTerminalLaunchFailurePreservesShell(t *testing.T) {
	term := newFakeTerm(80, 24)
	_, _ = term.Write([]byte("before\x1b[24;1Hshell history\x1b[2;1H"))
	code, err := RunWrapped(context.Background(), WrapOptions{
		Term: term, Bar: true, Spec: LaunchSpec{Path: filepath.Join(t.TempDir(), "missing.exe")},
	})
	if code == 0 || err == nil || !term.restored || term.row(23) != "shell history" || term.row(0) != "before" || term.scr.title != "" || len(term.scr.titleStack) != 0 {
		t.Fatalf("exit %d, %v, restored %v, last row %q, title %q", code, err, term.restored, term.row(23), term.scr.title)
	}
}

func TestTerminalRedirectedLaunchFailure(t *testing.T) {
	var buf strings.Builder
	_, err := RunWrapped(context.Background(), WrapOptions{
		Stdout: &buf, Stderr: &buf, Spec: LaunchSpec{Path: filepath.Join(t.TempDir(), "missing.exe"), NativeStatus: true},
	})
	if err == nil || buf.Len() != 0 {
		t.Fatalf("error %v, redirected %q", err, buf.String())
	}
}

// The fake terminal's pipe represents an idle keyboard.
func (f *fakeTerm) CopyInput(ctx context.Context, dst io.Writer) {
	stop := context.AfterFunc(ctx, func() { _ = f.in.Close() })
	defer stop()
	_, _ = io.Copy(dst, f)
}

type handoffTerm struct {
	*fakeTerm
	output strings.Builder
}

func (term *handoffTerm) Write(b []byte) (int, error) {
	_, _ = term.output.Write(b)
	return term.fakeTerm.Write(b)
}

type cancelPTY struct{ *fakePTY }

func (p cancelPTY) Kill() error { p.exit <- 130; return nil }

func TestTerminalResizeAndHandoff(t *testing.T) {
	for _, test := range []struct {
		name string
		code int
	}{{"normal", 0}, {"cancel", 130}} {
		t.Run(test.name, func(t *testing.T) {
			term := &handoffTerm{fakeTerm: newFakeTerm(80, 24)}
			term.scr.title = "shell title"
			child := withFakePTY(t)
			startPTY = func(_ string, _, _ []string, _ string, _, _ int) (childPTY, error) { return cancelPTY{child}, nil }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan int, 1)
			go func() {
				code, err := RunWrapped(ctx, WrapOptions{Term: term, Bar: true})
				if err != nil {
					t.Errorf("run: %v", err)
				}
				done <- code
			}()
			_, _ = io.WriteString(child.outW, "\x1b]2;child\a\x1b[>1u\x1b[?1049h\x1b[>5u\x1b[?25l\x1b[?2026h\x1b[?7lpaint")
			// Keep the emulator's existing buffers and title while reporting new dimensions.
			term.mu.Lock()
			term.cols = 70
			term.mu.Unlock()
			term.resize <- struct{}{}
			waitFor(t, "resize", func() bool {
				child.mu.Lock()
				defer child.mu.Unlock()
				return len(child.sizes) > 0 && child.sizes[0] == [2]int{70, 23}
			})
			_, _ = io.WriteString(child.outW, "more")
			term.resize <- struct{}{}
			if test.code == 0 {
				child.exit <- 0
			} else {
				cancel()
			}
			select {
			case code := <-done:
				if code != test.code {
					t.Fatalf("exit %d", code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("terminal cleanup hung")
			}
			out := term.output.String()
			for _, mode := range [][2]string{{"?25l", "?25h"}, {"?7l", "?7h"}, {"?2026h", "?2026l"}} {
				if strings.LastIndex(out, mode[0]) < 0 || strings.LastIndex(out, mode[1]) < strings.LastIndex(out, mode[0]) {
					t.Errorf("mode %v not restored in %q", mode, out)
				}
			}
			if !strings.Contains(out, "\x1b[<1u\x1b[?1049l\x1b[<1u") {
				t.Errorf("keyboard handoff %q", out)
			}
			_, _ = term.Write([]byte("\r\nnext command"))
			if !term.restored || term.scr.alt || term.scr.title != "shell title" || len(term.scr.titleStack) != 0 || term.scr.Row(term.scr.y) != "next command" {
				t.Fatalf("bad handoff: title %q, alt %v, row %q", term.scr.title, term.scr.alt, term.scr.Row(term.scr.y))
			}
		})
	}
}
