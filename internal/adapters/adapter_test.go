package adapters

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRegistryLookup(t *testing.T) {
	r := DefaultRegistry()
	tests := []struct {
		name string
		want string
		ok   bool
	}{
		{"codex", "codex", true},
		{"CODEX", "codex", true},
		{" opencode ", "opencode", true},
		{"agy", "agy", true},
		{"antigravity", "agy", true},
		{"Antigravity", "agy", true},
		{"claude", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, ok := r.Lookup(tt.name)
			if ok != tt.ok {
				t.Fatalf("Lookup(%q) ok = %v, want %v", tt.name, ok, tt.ok)
			}
			if ok && a.Name() != tt.want {
				t.Fatalf("Lookup(%q) = %s, want %s", tt.name, a.Name(), tt.want)
			}
		})
	}
	if got := strings.Join(r.Names(), ","); got != "agy,antigravity,codex,opencode" {
		t.Fatalf("Names() = %s", got)
	}
}

func TestRegistryResolveGatesExperimental(t *testing.T) {
	r := DefaultRegistry()
	tests := []struct {
		name     string
		allowExp bool
		wantErr  error
	}{
		{"codex", false, nil},
		{"opencode", false, nil},
		{"agy", false, ErrExperimentalAgent},
		{"antigravity", false, ErrExperimentalAgent},
		{"agy", true, nil},
		{"antigravity", true, nil},
		{"nope", true, ErrUnknownAgent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := r.Resolve(tt.name, tt.allowExp)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Resolve(%q, %v) err = %v, want %v", tt.name, tt.allowExp, err, tt.wantErr)
			}
			if tt.wantErr == nil && a == nil {
				t.Fatal("Resolve returned nil adapter")
			}
		})
	}
	_, err := r.Resolve("agy", false)
	if err == nil || !strings.Contains(err.Error(), "allow_experimental_agents") {
		t.Fatalf("experimental refusal should name the config switch, got %v", err)
	}
}

func TestNewRegistryRejectsDuplicates(t *testing.T) {
	if _, err := NewRegistry(NewCodex(), NewCodex()); err == nil {
		t.Fatal("expected duplicate name error")
	}
	if _, err := NewRegistry(NewAntigravity(), &aliasAdapter{Antigravity: NewAntigravity()}); err == nil {
		t.Fatal("expected duplicate alias error")
	}
	if _, err := NewRegistry(nil); err == nil {
		t.Fatal("expected nil adapter error")
	}
}

type aliasAdapter struct{ *Antigravity }

func (a *aliasAdapter) Name() string { return "other" }

func TestLimits(t *testing.T) {
	tests := []struct {
		a    Adapter
		want QuotaCapabilities
	}{
		{NewCodex(), QuotaCapabilities{FiveHourPct: true, WeeklyPct: true, Tokens: true, Turns: true}},
		{NewOpenCode(), QuotaCapabilities{USD: true}},
		{NewAntigravity(), QuotaCapabilities{FiveHourPct: true, WeeklyPct: true, Turns: true}},
	}
	for _, tt := range tests {
		t.Run(tt.a.Name(), func(t *testing.T) {
			if got := tt.a.Limits(); got != tt.want {
				t.Fatalf("Limits() = %+v, want %+v", got, tt.want)
			}
			if got := tt.a.Limits().HasPercentWindows(); got != (tt.a.Name() != "opencode") {
				t.Fatalf("HasPercentWindows() = %v", got)
			}
		})
	}
}

func TestTurnArgsValidation(t *testing.T) {
	var got struct{ prompt, resume string }
	spec := &LaunchSpec{turnArgs: func(prompt, resumeID string) ([]string, error) {
		got.prompt, got.resume = prompt, resumeID
		return []string{prompt}, nil
	}}
	tests := []struct {
		name    string
		prompt  string
		resume  string
		wantErr bool
	}{
		{"first turn", "hello", "", false},
		{"codex thread id", "hi", "01a26674-934e-7802-8b1c-efa06b470cde", false},
		{"opencode session id", "hi", "ses_d99b2b3d2ffeBAbgZ5TzzrQDwc", false},
		{"empty prompt", "  ", "", true},
		{"flag-shaped resume id", "hi", "--dangerously-bypass-approvals-and-sandbox", true},
		{"short flag resume id", "hi", "-x", true},
		{"path traversal resume id", "hi", "../x", true},
		{"resume id with space", "hi", "a b", true},
		{"resume id with newline", "hi", "a\nb", true},
		{"overlong resume id", "hi", strings.Repeat("a", 129), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := spec.TurnArgs(tt.prompt, tt.resume)
			if (err != nil) != tt.wantErr {
				t.Fatalf("TurnArgs err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got.resume != tt.resume {
				t.Fatalf("resume id passed as %q", got.resume)
			}
		})
	}
	if _, err := (&LaunchSpec{}).TurnArgs("x", ""); err == nil {
		t.Fatal("spec without a builder should fail")
	}
}

func TestTurnArgsNeutralizesCommandPrefixes(t *testing.T) {
	var got string
	spec := &LaunchSpec{turnArgs: func(prompt, _ string) ([]string, error) {
		got = prompt
		return nil, nil
	}}
	tests := []struct {
		prompt string
		want   string
	}{
		{"/logout", "\u200b/logout"},
		{"!touch /tmp/x", "\u200b!touch /tmp/x"},
		{"#remember this", "\u200b#remember this"},
		{"fix the bug in /src", "fix the bug in /src"},
		{"--help", "--help"},
		{" /init", "\u200b /init"},
	}
	for _, tt := range tests {
		t.Run(tt.prompt, func(t *testing.T) {
			if _, err := spec.TurnArgs(tt.prompt, ""); err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("prompt passed as %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDetectResultUsable(t *testing.T) {
	tests := []struct {
		name string
		r    DetectResult
		want bool
	}{
		{"ready", DetectResult{Binary: "/bin/x", AuthOK: true}, true},
		{"no binary", DetectResult{AuthOK: true}, false},
		{"signed out", DetectResult{Binary: "/bin/x"}, false},
		{"problem", DetectResult{Binary: "/bin/x", AuthOK: true, Problem: "old"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.r.Usable(); got != tt.want {
				t.Fatalf("Usable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTomlString(t *testing.T) {
	tests := []struct{ in, want string }{
		{`plain`, `"plain"`},
		{`say "hi"`, `"say \"hi\""`},
		{`C:\Users\me`, `"C:\\Users\\me"`},
		{"two\nlines\ttab\r", `"two\nlines\ttab\r"`},
		{"bell\x07del\x7f", `"bell\u0007del\u007F"`},
		{"ünïcode ✓", `"ünïcode ✓"`},
	}
	for _, tt := range tests {
		if got := tomlString(tt.in); got != tt.want {
			t.Errorf("tomlString(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
	if got := tomlStringArray([]string{"a", `b"`}); got != `["a", "b\""]` {
		t.Errorf("tomlStringArray = %s", got)
	}
}

func TestBuildEnv(t *testing.T) {
	base := []string{"PATH=/bin", "codex_home=/old", "AGENT_LEND_MCP_ADDR=stale", "HOME=/home/l", "NOEQUALS"}
	got := buildEnv(base, func(n string) bool { return n == "CODEX_HOME" || isAgentLendVar(n) }, "CODEX_HOME=/new", "AGENT_LEND_MCP_ADDR=fresh")
	want := []string{"PATH=/bin", "HOME=/home/l", "NOEQUALS", "CODEX_HOME=/new", "AGENT_LEND_MCP_ADDR=fresh"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("buildEnv = %v, want %v", got, want)
	}
}

func TestBriefs(t *testing.T) {
	long := strings.Repeat("secret file body ", 200)
	args := briefArgs([]byte(`{"path":"src/main.go","content":"` + long + `","line":3}`))
	if strings.Contains(args, strings.Repeat("secret file body ", 4)) {
		t.Fatalf("briefArgs leaked long content: %q", args)
	}
	if !strings.HasPrefix(args, `content="secret`) || !strings.Contains(args, `line=3`) || len([]rune(args)) > maxBriefRunes {
		t.Fatalf("briefArgs = %q", args)
	}
	if got := briefArgs([]byte(`not json`)); got != "not json" {
		t.Fatalf("briefArgs(non-object) = %q", got)
	}
	if got := briefText("first line\nsecond line"); got != "first line …" {
		t.Fatalf("briefText = %q", got)
	}
	if got := briefResult(long); got != "ok (3400 bytes)" {
		t.Fatalf("briefResult = %q", got)
	}
	if got := briefResult(""); got != "ok (no output)" {
		t.Fatalf("briefResult(empty) = %q", got)
	}
}

func TestVersionAtLeast(t *testing.T) {
	tests := []struct {
		have, want string
		ok         bool
	}{
		{"0.175.0", "0.175.0", true},
		{"0.176.1", "0.175.0", true},
		{"1.0.0", "0.175.0", true},
		{"0.174.9", "0.175.0", false},
		{"2.5.0", "2.5.0", true},
		{"1.9.9", "2.5.0", false},
		{"", "1.0.0", false},
	}
	for _, tt := range tests {
		if got := versionAtLeast(tt.have, tt.want); got != tt.ok {
			t.Errorf("versionAtLeast(%q, %q) = %v", tt.have, tt.want, got)
		}
	}
	if got := parseVersion([]byte("codex-cli 0.175.0\n")); got != "0.175.0" {
		t.Errorf("parseVersion = %q", got)
	}
}

func TestNewSessionDirMarksOwner(t *testing.T) {
	dirs := newTempDirs(t)
	dir, err := newSessionDir(dirs, "codex", "sess/../1 2")
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(dir.Path)
	if !strings.HasPrefix(name, "agent-lend-lease-codex-sess12-") {
		t.Fatalf("dir name %q lacks the sweepable prefix", name)
	}
	data, err := os.ReadFile(filepath.Join(dir.Path, ownerMarkerFile))
	if err != nil || strings.TrimSpace(string(data)) == "" {
		t.Fatalf("owner marker: %q, %v", data, err)
	}
	if _, err := newSessionDir(nil, "codex", "x"); err == nil {
		t.Fatal("nil Dirs should fail")
	}
}

func TestLinkOrCopyWindowsFallback(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(src, []byte(`{"k":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// An existing dst makes the symlink fail, which exercises the copy.
	dst := filepath.Join(dir, "copy.json")
	if err := os.WriteFile(dst, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := linkOrCopy(src, dst, "windows"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != `{"k":1}` {
		t.Fatalf("copy = %q, %v", data, err)
	}
	if err := linkOrCopy(src, dst, "linux"); err == nil {
		t.Fatal("non-Windows must not fall back to a copy")
	}
}

func TestPathInside_LinkedRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), root); err != nil {
		t.Fatal(err)
	}
	if !pathInside(filepath.Join(root, "not", "made", "yet.db"), root) {
		t.Error("a missing folder under a linked root counts as outside")
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(root, "broken")); err != nil {
		t.Fatal(err)
	}
	if pathInside(filepath.Join(root, "broken", "x.db"), root) {
		t.Error("a broken link counts as inside")
	}
}

func TestPathInside(t *testing.T) {
	root := t.TempDir()
	tests := []struct {
		path string
		want bool
	}{
		{filepath.Join(root, "xdg", "data", "opencode", "opencode.db"), true},
		{filepath.Join(root, "..", "elsewhere", "opencode.db"), false},
		{filepath.Join(filepath.Dir(root), "opencode.db"), false},
		{"relative/opencode.db", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := pathInside(tt.path, root); got != tt.want {
			t.Errorf("pathInside(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestPollLoopStopIsBounded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("timing-sensitive")
	}
	old := stopTimeout
	stopTimeout = 100 * time.Millisecond
	defer func() { stopTimeout = old }()
	block := make(chan struct{})
	defer close(block)
	calls := make(chan struct{}, 10)
	stop := pollLoop(context.Background(), time.Hour, func(ctx context.Context) {
		calls <- struct{}{}
		<-block // a stalled read
	})
	<-calls
	start := time.Now()
	stop()
	if d := time.Since(start); d > 2*stopTimeout+time.Second {
		t.Fatalf("stop took %v", d)
	}
	stop() // idempotent
}

func TestPollLoopFinalPoll(t *testing.T) {
	var n int
	done := make(chan struct{})
	stop := pollLoop(context.Background(), time.Hour, func(context.Context) {
		n++
		if n == 1 {
			close(done)
		}
	})
	<-done
	stop()
	if n != 2 {
		t.Fatalf("poll ran %d times, want an initial and a final poll", n)
	}
}

func TestNeutralizePrompt_LeadingWhitespace(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"   !cmd", zeroWidthSpace + "   !cmd"},
		{"\t/logout", zeroWidthSpace + "\t/logout"},
		{"\n #note", zeroWidthSpace + "\n #note"},
		{"  hello world", "  hello world"},
	}
	for _, tt := range tests {
		if got := neutralizePrompt(tt.in); got != tt.want {
			t.Errorf("neutralizePrompt(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
