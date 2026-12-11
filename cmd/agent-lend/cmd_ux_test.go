package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestSuggestCommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want string
	}{
		{"ues", "use"},
		{"invte", "invite"},
		{"statu", "status"},
		{"lnd", "lend"},
		{"stp", "stop"},
		{"frobnicate", ""},
	}
	for _, tt := range tests {
		if got := suggestCommand(tt.in); got != tt.want {
			t.Errorf("suggestCommand(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRun_GroupedHelpAndTypoSuggestion(t *testing.T) {
	t.Parallel()

	var out, errBuf bytes.Buffer
	a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
	if code := a.run(context.Background(), []string{"--help"}); code != exitOK {
		t.Fatalf("--help exit = %d, want 0", code)
	}
	help := out.String()
	for _, section := range []string{"Setup:", "Lend:", "Borrow:", "use", "lend", "invite", "stop"} {
		if !strings.Contains(help, section) {
			t.Errorf("--help missing %q:\n%s", section, help)
		}
	}

	out.Reset()
	errBuf.Reset()
	if code := a.run(context.Background(), []string{"invte"}); code != exitUsage {
		t.Fatalf("typo exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errBuf.String(), "Did you mean 'invite'?") {
		t.Errorf("typo stderr missing suggestion:\n%s", errBuf.String())
	}
}

func TestUse_PositionalValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"too many positional args", []string{"use", "claude", "hello", "extra"}, "at most [agent] [prompt]"},
		{"exec plus positional prompt", []string{"use", "--exec", "a", "b"}, "both --exec and a positional prompt"},
		{"invalid positional agent with prompt", []string{"use", "bogus", "fix it"}, "unsupported agent"},
		{"invalid --agent flag", []string{"use", "--agent", "bogus"}, "unsupported agent"},
		{"negative --turns", []string{"use", "--turns", "-1"}, "must not be negative"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out, errBuf bytes.Buffer
			a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
			code := a.run(context.Background(), tt.args)
			if code != exitUsage {
				t.Fatalf("exit = %d, want %d (stderr: %s)", code, exitUsage, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tt.wantErr) {
				t.Errorf("stderr = %q, want substring %q", errBuf.String(), tt.wantErr)
			}
		})
	}
}
