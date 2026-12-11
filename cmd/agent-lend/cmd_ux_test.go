package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/config"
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

func TestStop_HelpAndFlagRouting(t *testing.T) {
	t.Parallel()

	t.Run("help lists stop flags", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
		if code := a.run(context.Background(), []string{"stop", "-h"}); code != exitOK {
			t.Fatalf("stop -h exit = %d, want 0 (stderr: %s)", code, errBuf.String())
		}
		help := errBuf.String() + out.String()
		for _, want := range []string{"stop", "-peer", "-summary", "-reason"} {
			if !strings.Contains(help, want) {
				t.Errorf("stop -h missing %q:\n%s", want, help)
			}
		}
	})

	t.Run("peer flag does not misroute to revoke", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
		cfgDir, dataDir := t.TempDir(), t.TempDir()
		a.paths = func() (config.Paths, error) {
			return config.Paths{ConfigDir: cfgDir, DataDir: dataDir}, nil
		}
		code := a.run(context.Background(), []string{"stop", "--peer", "mahmoud"})
		if code == exitOK {
			t.Fatalf("expected error with no paired peers, got exit 0")
		}
		if strings.Contains(errBuf.String(), "flag provided but not defined") {
			t.Fatalf("stop --peer misrouted to revoke: %s", errBuf.String())
		}
	})

	t.Run("conflicting reason and peer flags rejected", func(t *testing.T) {
		t.Parallel()
		var out, errBuf bytes.Buffer
		a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
		code := a.run(context.Background(), []string{"stop", "--reason", "done", "--peer", "mahmoud"})
		if code != exitUsage {
			t.Fatalf("exit = %d, want %d (stderr: %s)", code, exitUsage, errBuf.String())
		}
	})
}

func TestLend_HelpWorks(t *testing.T) {
	t.Parallel()
	var out, errBuf bytes.Buffer
	a := newApp(streams{in: strings.NewReader(""), out: &out, err: &errBuf})
	if code := a.run(context.Background(), []string{"lend", "-h"}); code != exitOK {
		t.Fatalf("lend -h exit = %d, want 0 (stderr: %s)", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String()+out.String(), "Usage:") {
		t.Errorf("lend -h did not print usage: out=%q err=%q", out.String(), errBuf.String())
	}
}
