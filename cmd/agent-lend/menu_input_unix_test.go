//go:build !windows

package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/creack/pty"
)

func TestPickerPTY(t *testing.T) {
	t.Parallel()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	term := &borrower.OSTerminal{In: slave, Out: slave}
	restore, err := term.MakeRaw()
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	a, _ := lineApp("")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	a.ctx = ctx
	if _, err := master.WriteString("\x1b[B\r\x1b[A\r\x1b"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 2} {
		if got, err := a.pickRaw(term, "Pick", []string{"a", "b", "c"}, 0); err != nil || got != want {
			t.Fatalf("got %d, %v, want %d", got, err, want)
		}
	}
	if _, err := a.pickRaw(term, "Pick", []string{"a", "b"}, 0); !errors.Is(err, errPickCancelled) {
		t.Fatalf("standalone Escape: %v", err)
	}
	cancel()
	if _, err := a.pickRaw(term, "Pick", []string{"a", "b"}, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("context cancellation: %v", err)
	}
}
