package mcp

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func seedSearchTree(t *testing.T, f *fixture) {
	t.Helper()
	mustWrite(t, filepath.Join(f.project, ".gitignore"), "build/\n*.log\n")
	mustWrite(t, filepath.Join(f.project, "main.go"), "package main\n// needle here\n")
	mustWrite(t, filepath.Join(f.project, "pkg", "util.go"), "package pkg\nvar Needle = 1\n")
	mustWrite(t, filepath.Join(f.project, "pkg", "util_test.go"), "package pkg\n")
	mustWrite(t, filepath.Join(f.project, "web", "app.ts"), "const needle = 1\n")
	mustWrite(t, filepath.Join(f.project, "build", "out.go"), "package build // needle\n")
	mustWrite(t, filepath.Join(f.project, "debug.log"), "needle\n")
	mustWrite(t, filepath.Join(f.project, ".git", "config"), "needle\n")
	mustWrite(t, filepath.Join(f.project, "blob.bin"), "needle\x00\x01")
}

func TestGlob(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureOpts{})
	seedSearchTree(t, f)

	text, isErr := f.call(t, "glob", map[string]any{"pattern": "**/*.go"})
	if isErr {
		t.Fatal(text)
	}
	for _, want := range []string{"main.go", filepath.Join("pkg", "util.go"), filepath.Join("pkg", "util_test.go")} {
		if !strings.Contains(text, filepath.Join(f.project, want)) {
			t.Errorf("missing %s in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "build") {
		t.Errorf("gitignored dir listed:\n%s", text)
	}

	text, _ = f.call(t, "glob", map[string]any{"pattern": "*.{go,ts}", "path": "web"})
	if !strings.Contains(text, "app.ts") || strings.Contains(text, "main.go") {
		t.Errorf("scoped glob:\n%s", text)
	}
	text, _ = f.call(t, "glob", map[string]any{"pattern": "**/*.go", "max_results": 1})
	if !strings.Contains(text, "Stopped after 1") {
		t.Errorf("limit not applied:\n%s", text)
	}
	if _, isErr = f.call(t, "glob", map[string]any{"pattern": "[unclosed"}); !isErr {
		t.Error("invalid pattern accepted")
	}
	if _, isErr = f.call(t, "glob", map[string]any{"pattern": "*", "path": ".."}); !isErr {
		t.Error("glob outside roots accepted")
	}
}

func TestGlobSkipsSensitiveUnderAllowHome(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureOpts{allowHome: true})
	text, _ := f.call(t, "glob", map[string]any{"pattern": "**/id_*", "path": f.home})
	if strings.Contains(text, ".ssh") {
		t.Fatalf("sensitive file listed:\n%s", text)
	}
}

func TestGrep(t *testing.T) {
	t.Parallel()
	for _, useRG := range []bool{false, true} {
		name := "go"
		if useRG {
			name = "ripgrep"
			if _, err := exec.LookPath("rg"); err != nil {
				t.Log("rg not installed; skipping ripgrep variant")
				continue
			}
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, fixtureOpts{allowHome: true, server: Options{disableRipgrep: !useRG}})
			seedSearchTree(t, f)

			text, isErr := f.call(t, "grep", map[string]any{"pattern": "needle"})
			if isErr {
				t.Fatal(text)
			}
			if !strings.Contains(text, filepath.Join(f.project, "main.go")+":2:// needle here") {
				t.Errorf("missing main.go match:\n%s", text)
			}
			for _, bad := range []string{"build", "debug.log", ".git", "blob.bin", "Needle"} {
				if strings.Contains(text, bad) {
					t.Errorf("unexpected %q in:\n%s", bad, text)
				}
			}

			text, _ = f.call(t, "grep", map[string]any{"pattern": "needle", "case_insensitive": true, "glob": "*.go"})
			if !strings.Contains(text, "util.go:2:var Needle") || strings.Contains(text, "app.ts") {
				t.Errorf("glob/case filter:\n%s", text)
			}

			text, _ = f.call(t, "grep", map[string]any{"pattern": "needle", "path": f.home})
			if strings.Contains(text, ".ssh") || strings.Contains(text, "PRIVATE") {
				t.Errorf("sensitive content leaked:\n%s", text)
			}

			text, _ = f.call(t, "grep", map[string]any{"pattern": "needle", "path": "main.go"})
			if !strings.Contains(text, "main.go:2:") {
				t.Errorf("single-file grep:\n%s", text)
			}

			text, _ = f.call(t, "grep", map[string]any{"pattern": "nothing-matches-this"})
			if !strings.Contains(text, "No matches") {
				t.Errorf("no-match text:\n%s", text)
			}
		})
	}
}

func TestGrepRejectsBadInput(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureOpts{})
	for _, args := range []map[string]any{
		{"pattern": ""},
		{"pattern": "("},
		{"pattern": "x", "path": "../.ssh"},
	} {
		if text, isErr := f.call(t, "grep", args); !isErr {
			t.Errorf("grep %v accepted: %s", args, text)
		}
	}
}

func TestRelativeUnder(t *testing.T) {
	t.Parallel()
	if rel, ok := relativeUnder("/home/u", "/home/u/.ssh"); !ok || rel != ".ssh" {
		t.Errorf("got %q %v", rel, ok)
	}
	if _, ok := relativeUnder("/home/u/proj", "/home/u/.ssh"); ok {
		t.Error("unexpected match")
	}
	if _, ok := relativeUnder("/home/u", "/home/user/.ssh"); ok {
		t.Error("prefix must stop at path boundary")
	}
}
