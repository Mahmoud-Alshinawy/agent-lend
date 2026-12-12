package lender

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	probeTimeout   = 30 * time.Second
	summaryTimeout = 60 * time.Second
	// summaryInputBytes is how much of the transcript's end the summary sees.
	summaryInputBytes = 60 * 1024
)

// oneShot is the outcome of a single tool-less Haiku run.
type oneShot struct {
	Text      string
	RateLimit *StatusLinePayload
	Cost      float64
}

// RunOneShot runs `claude -p --model haiku --tools ""` once with prompt in a
// throwaway isolated config dir: no tools, no MCP servers, no settings, no
// commands. The probe and the handoff summary use it.
func (l *Launcher) RunOneShot(ctx context.Context, prompt string) (oneShot, error) {
	dir, err := l.plat.CreateEphemeralDir("agent-lend-oneshot")
	if err != nil {
		return oneShot{}, fmt.Errorf("create one-shot config dir: %w", err)
	}
	defer func() { _ = dir.Cleanup() }()
	if err := l.linkCredentials(dir.Path); err != nil {
		return oneShot{}, err
	}

	args := append([]string(nil), headlessFlags...)
	args = append(args, "--model", "haiku", "--tools", "")
	spec := ProcessSpec{
		Path: l.claudeBinary(),
		Args: args,
		Env:  isolatedEnv(os.Environ(), dir.Path, true),
		Dir:  dir.Path,
	}
	if err := l.waitStagger(ctx); err != nil {
		return oneShot{}, err
	}
	proc, err := l.runner.Start(ctx, spec)
	if err != nil {
		return oneShot{}, err
	}

	var (
		mu      sync.Mutex
		stdinMu sync.Mutex
		out     oneShot
		text    strings.Builder
		failed  string
	)
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(io.Discard, proc.Stderr())
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		parseStreamJSON(proc.Stdout(), streamHandlers{
			textDelta:     func(t string) { mu.Lock(); text.WriteString(t); mu.Unlock() },
			assistantText: func(t string) { mu.Lock(); text.WriteString(t); mu.Unlock() },
			telemetry: func(p StatusLinePayload) {
				mu.Lock()
				defer mu.Unlock()
				if p.RateLimits != nil {
					cp := p
					out.RateLimit = &cp
				}
				if p.Cost != nil {
					out.Cost = p.Cost.TotalCostUSD
				}
			},
			result: func(r streamResult) {
				mu.Lock()
				if r.IsError {
					failed = firstLine(r.Text, 200)
				}
				mu.Unlock()
				stdinMu.Lock()
				_ = proc.Stdin().Close()
				stdinMu.Unlock()
			},
		})
	}()

	stdinMu.Lock()
	werr := writeUserMessage(proc.Stdin(), prompt)
	stdinMu.Unlock()
	if werr != nil {
		_ = proc.Kill()
	}
	select {
	case <-done:
	case <-ctx.Done():
		_ = proc.Kill()
		<-done
	}
	<-stderrDone
	_, _ = proc.Wait()

	mu.Lock()
	defer mu.Unlock()
	out.Text = strings.TrimSpace(text.String())
	switch {
	case ctx.Err() != nil:
		return out, ctx.Err()
	case failed != "":
		return out, errors.New(failed)
	}
	return out, nil
}

// writeUserMessage sends one stream-json user turn.
func writeUserMessage(w io.Writer, text string) error {
	msg := map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": text},
		"parent_tool_use_id": nil,
		"session_id":         "",
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// writeInterrupt asks a running stream-json turn to stop; the conversation
// stays intact (verified on Claude Code 2.1.339).
func writeInterrupt(w io.Writer, id string) error {
	b, err := json.Marshal(map[string]any{
		"type":       "control_request",
		"request_id": id,
		"request":    map[string]any{"subtype": "interrupt"},
	})
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}
