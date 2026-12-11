package gate

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathTraversal(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	g := newTestGate(t, env.config(ModeAuto, &fakeApprover{}))

	tests := []struct {
		name    string
		target  string
		wantErr error
	}{
		{"relative inside", "main.go", nil},
		{"root itself", ".", nil},
		{"new file", "sub/dir/new.txt", nil},
		{"dotdot to sibling", "../../outside/secret.txt", ErrPathOutsideRoots},
		{"dotdot to home", "..", ErrPathOutsideRoots},
		{"dotdot hidden in middle", "sub/../../../outside/secret.txt", ErrPathOutsideRoots},
		{"absolute outside", env.outside, ErrPathOutsideRoots},
		{"dotdot to ssh", "../.ssh/id_ed25519", ErrSensitivePath},
		{"absolute ssh", filepath.Join(env.home, ".ssh"), ErrSensitivePath},
		{"absolute bashrc", filepath.Join(env.home, ".bashrc"), ErrSensitivePath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rp, err := g.ResolvePath(tt.target)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if rp.Root == nil || rp.RootDir != env.project {
					t.Fatalf("bad resolved path: %+v", rp)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestResolvePathRejectsNullByte(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	g := newTestGate(t, env.config(ModeAuto, &fakeApprover{}))
	if _, err := g.ResolvePath("main.go\x00.txt"); err == nil {
		t.Fatal("expected null byte error")
	}
}

func TestSymlinkEscapes(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	mustSymlink(t, env.outside, filepath.Join(env.project, "out-link"))
	mustSymlink(t, filepath.Join(env.project, "out-link"), filepath.Join(env.project, "chain-link"))
	mustSymlink(t, filepath.Join(env.home, ".ssh"), filepath.Join(env.project, "ssh-link"))
	mustSymlink(t, filepath.Join(env.outside, "missing"), filepath.Join(env.project, "dangling"))
	mustSymlink(t, filepath.Join(env.project, "main.go"), filepath.Join(env.outside, "into-project"))
	g := newTestGate(t, env.config(ModeAuto, &fakeApprover{}))

	tests := []struct {
		target  string
		wantErr error
	}{
		{"out-link/secret.txt", ErrPathOutsideRoots},
		{"chain-link/secret.txt", ErrPathOutsideRoots},
		{"ssh-link/id_ed25519", ErrSensitivePath},
		{"dangling", ErrPathOutsideRoots},
		{"dangling/new.txt", ErrPathOutsideRoots},
		{filepath.Join(env.outside, "into-project"), ErrPathOutsideRoots},
	}
	for _, tt := range tests {
		if _, err := g.ResolvePath(tt.target); !errors.Is(err, tt.wantErr) {
			t.Errorf("ResolvePath(%q) err = %v, want %v", tt.target, err, tt.wantErr)
		}
	}
}

func TestDenyListHoldsUnderAllowHome(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	mustSymlink(t, filepath.Join(env.home, ".claude"), filepath.Join(env.project, "claude-link"))
	g := newTestGate(t, env.config(ModeAuto, &fakeApprover{}, env.home))

	allowed := []string{
		filepath.Join(env.home, "notes.txt"),
		filepath.Join(env.home, "proj", "main.go"),
	}
	for _, p := range allowed {
		if _, err := g.ResolvePath(p); err != nil {
			t.Errorf("ResolvePath(%q) unexpected error: %v", p, err)
		}
	}

	blocked := []string{
		filepath.Join(env.home, ".ssh", "id_ed25519"),
		filepath.Join(env.home, ".ssh"),
		filepath.Join(env.home, ".bashrc"),
		filepath.Join(env.home, ".zshrc"),
		filepath.Join(env.home, ".gnupg", "x"),
		filepath.Join(env.home, ".aws", "credentials"),
		filepath.Join(env.home, ".kube", "config"),
		filepath.Join(env.home, ".docker", "config.json"),
		filepath.Join(env.home, ".npmrc"),
		filepath.Join(env.home, ".netrc"),
		filepath.Join(env.home, ".git-credentials"),
		filepath.Join(env.home, ".config", "autostart", "evil.desktop"),
		filepath.Join(env.home, ".config", "agent-lend", "lender.json"),
		filepath.Join(env.home, ".local", "share", "agent-lend", "audit.log"),
		filepath.Join(env.home, ".mozilla", "firefox", "profile"),
		filepath.Join(env.home, "Library", "Keychains", "login.keychain-db"),
		filepath.Join(env.home, "Library", "LaunchAgents", "x.plist"),
		filepath.Join(env.home, "AppData", "Roaming", "Microsoft", "Windows", "Start Menu", "Programs", "Startup", "x.lnk"),
		filepath.Join(env.home, ".zshenv"),
		filepath.Join(env.home, ".gitconfig"),
		filepath.Join(env.home, ".config", "git", "config"),
		filepath.Join(env.home, ".config", "fish", "config.fish"),
		filepath.Join(env.home, ".config", "systemd", "user", "x.service"),
		filepath.Join(env.home, ".local", "bin", "git"),
		filepath.Join(env.home, ".config", "gh", "hosts.yml"),
		filepath.Join(env.home, ".config", "gcloud", "credentials.db"),
		filepath.Join(env.home, ".azure", "msal_token_cache.json"),
		filepath.Join(env.home, ".cargo", "credentials.toml"),
		filepath.Join(env.home, ".password-store", "x.gpg"),
		filepath.Join(env.home, ".local", "share", "keyrings", "login.keyring"),
		filepath.Join(env.home, "Documents", "PowerShell", "profile.ps1"),
		filepath.Join(env.home, "Documents", "WindowsPowerShell", "profile.ps1"),
		filepath.Join(env.project, "claude-link", "settings.json"),
		filepath.Join(env.project, "..", ".ssh", "id_ed25519"),
	}
	for _, p := range blocked {
		if _, err := g.ResolvePath(p); !errors.Is(err, ErrSensitivePath) {
			t.Errorf("ResolvePath(%q) err = %v, want ErrSensitivePath", p, err)
		}
	}

	entries, _, err := g.ReadDir(env.home)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		switch e.Name() {
		case ".ssh", ".bashrc", ".claude":
			t.Errorf("ReadDir leaked sensitive entry %q", e.Name())
		}
	}
}

func TestDenyListCaseFoldedOnDarwinAndWindows(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{"darwin", "windows"} {
		p := &fsPolicy{goos: goos, denyPaths: []string{normalizeForCompare("/Users/u/.ssh", goos)}}
		if !p.matchesDenyList("/Users/u/.SSH/id_rsa") {
			t.Errorf("%s: case-variant path not blocked", goos)
		}
	}
	p := &fsPolicy{goos: "linux", denyPaths: []string{normalizeForCompare("/home/u/.ssh", "linux")}}
	if p.matchesDenyList("/home/u/.SSH/id_rsa") {
		t.Error("linux: case-sensitive path should not be folded")
	}
	if p.matchesDenyList("/home/u/.sshfoo") {
		t.Error("deny prefix must stop at path boundary")
	}
}

func TestWriteFileAtomic(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	g := newTestGate(t, env.config(ModeAuto, &fakeApprover{}))

	rp, err := g.ResolvePath("nested/dir/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.WriteFileAtomic(rp, []byte("hello"), 0); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(env.project, "nested", "dir", "file.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("read back %q, %v", got, err)
	}

	script := filepath.Join(env.project, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rp, err = g.ResolvePath("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.WriteFileAtomic(rp, []byte("#!/bin/sh\necho hi\n"), 0); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if isUnixLike() && info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755 preserved", info.Mode().Perm())
	}

	leftovers, _ := filepath.Glob(filepath.Join(env.project, ".*.tmp-*"))
	if len(leftovers) != 0 {
		t.Errorf("temp files left behind: %v", leftovers)
	}
}

func TestWindowsAmbiguousPaths(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	cfg := env.config(ModeAuto, &fakeApprover{}, env.home)
	cfg.GOOS = "windows"
	g := newTestGate(t, cfg)

	blocked := []string{
		filepath.Join(env.home, ".npmrc::$DATA"),
		filepath.Join(env.home, ".git-credentials."),
		filepath.Join(env.home, ".git-credentials "),
		filepath.Join(env.home, ".ssh.", "id_ed25519"),
		"main.go:stream",
		"notes.txt.",
	}
	for _, p := range blocked {
		if _, err := g.ResolvePath(p); !errors.Is(err, ErrAmbiguousPath) {
			t.Errorf("ResolvePath(%q) err = %v, want ErrAmbiguousPath", p, err)
		}
	}
	for _, p := range []string{"main.go", "./sub/../main.go", filepath.Join(env.home, "notes.txt")} {
		if _, err := g.ResolvePath(p); err != nil {
			t.Errorf("ResolvePath(%q) unexpected error: %v", p, err)
		}
	}
}

func TestIsAmbiguousWindowsPath(t *testing.T) {
	t.Parallel()
	tests := map[string]bool{
		`C:\Users\u\proj\main.go`:      false,
		`c:/Users/u/proj`:              false,
		`C:\Users\u\.npmrc::$DATA`:     true,
		`C:\Users\u\.npmrc:x`:          true,
		`C:\Users\u\.git-credentials.`: true,
		`C:\Users\u\dir \file`:         true,
		`C:\Users\u\..\u\file`:         false,
		`\\server\share\file.txt`:      false,
	}
	for p, want := range tests {
		if got := isAmbiguousWindowsPath(p); got != want {
			t.Errorf("isAmbiguousWindowsPath(%q) = %v, want %v", p, got, want)
		}
	}
}
