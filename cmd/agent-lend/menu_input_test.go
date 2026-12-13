package main

import (
	"errors"
	"testing"
)

func TestPickerMenuBoundaries(t *testing.T) {
	t.Parallel()
	// Reproduce four consecutive prompts with the input already queued.
	// Leave the entire cursor report for the child, including its ESC.
	const reply = "\x1b[42;1R"
	term := &fakeRawTerm{chunks: [][]byte{[]byte("\x1b[B\r\x1bOA\r2\r\x1b[1;2B\r" + reply)}}
	a, _ := lineApp("")
	for i, want := range []int{1, 2, 1, 1} {
		got, err := a.pickRaw(term, "Pick", []string{"a", "b", "c"}, 0)
		if err != nil || got != want {
			t.Fatalf("menu %d: got %d, %v, want %d", i, got, err, want)
		}
	}
	if len(term.chunks) != 1 || string(term.chunks[0]) != reply {
		t.Fatalf("child input stolen: %q", term.chunks)
	}
}

func TestPickerNeedsConfirmation(t *testing.T) {
	t.Parallel()
	for _, input := range []string{"2", "x", "\x1b[B", "\x1b[42;1R", "\x1b[1;2;3;4;5;1_", "\x1b[1;"} {
		a, _ := lineApp("")
		term := &fakeRawTerm{chunks: [][]byte{[]byte(input)}}
		if _, err := a.pickRaw(term, "Pick", []string{"a", "b"}, 0); !errors.Is(err, errPickCancelled) {
			t.Errorf("%q submitted without Enter: %v", input, err)
		}
	}
}

func TestPickerIgnoresReports(t *testing.T) {
	t.Parallel()
	a, _ := lineApp("")
	term := &fakeRawTerm{chunks: [][]byte{[]byte("\x1b"), []byte("["), []byte("42;1R\x1b[?1;2c\x1b]10;rgb:1/2/3\x1b\\\x1b[1;2;3;4;5;1_\r")}}
	if got, err := a.pickRaw(term, "Pick", []string{"a", "b", "c"}, 1); err != nil || got != 1 {
		t.Fatalf("terminal reports changed selection: %d, %v", got, err)
	}
}
