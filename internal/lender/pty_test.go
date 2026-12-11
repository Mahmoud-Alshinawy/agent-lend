//go:build unix

package lender

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestDefaultPTYRunner_UnixRunAndTerminate(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	runner := DefaultPTYRunner{}
	proc, err := runner.Start(ctx, ProcessSpec{
		Path: "/bin/sh",
		Args: []string{"-c", "echo hello-from-pty"},
		Cols: 80,
		Rows: 24,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = proc.Close() }()

	if err := proc.Resize(100, 30); err != nil {
		t.Fatalf("Resize: %v", err)
	}

	var out bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&out, proc)
	}()

	code, err := proc.Wait()
	if err != nil || code != 0 {
		t.Fatalf("Wait() = (%d, %v), want (0, nil)", code, err)
	}
	// The parent holds the PTY slave open, so the reader never sees EOF by
	// itself. Give it a moment to drain the child's output before closing.
	select {
	case <-readDone:
	case <-time.After(300 * time.Millisecond):
	}
	_ = proc.Close()
	<-readDone

	if !strings.Contains(out.String(), "hello-from-pty") {
		t.Fatalf("PTY output = %q, want to contain hello-from-pty", out.String())
	}
}
