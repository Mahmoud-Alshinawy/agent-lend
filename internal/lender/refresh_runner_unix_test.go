//go:build unix

package lender

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRefreshRunnerClosesInputAfterReply(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-app-server")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nread request\necho '{\"id\":2}'\nread more\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	out, err := runRefreshCmd(nil)(ctx, refreshCmd{name: bin, stdin: []byte("request\n"), doneMarker: `"id":2`})
	if err != nil || ctx.Err() != nil || string(out) != "{\"id\":2}\n" {
		t.Fatalf("reply %q, command error %v, context error %v", out, err, ctx.Err())
	}
}
