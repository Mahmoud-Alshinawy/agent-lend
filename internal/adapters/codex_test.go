package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	testAuthJSON = `{"auth_mode":"chatgpt","tokens":{"account_id":"acct-1","access_token":"a1","refresh_token":"r1"}}`
	testCatalog  = `{"client_version":"0.175.0","models":[{"slug":"m1","apply_patch_tool_type":"freeform","tool_mode":"code_mode_only","multi_agent_version":"v2","experimental_supported_tools":["clock"],"supports_search_tool":true,"node_repl_disabled":false,"future_field":7}]}`
)

// promptInput renders a fake `codex debug prompt-input` document.
func promptInput(namespaces map[string][]string) []byte {
	var tools []any
	for ns, names := range namespaces {
		var inner []any
		for _, n := range names {
			inner = append(inner, map[string]any{"type": "function", "name": n})
		}
		tools = append(tools, map[string]any{"type": "namespace", "name": ns, "tools": inner})
	}
	doc := []any{
		map[string]any{"type": "additional_tools", "role": "developer", "tools": tools},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "hi"}}},
	}
	out, _ := json.Marshal(doc)
	return out
}

// codexFixture is a lender CODEX_HOME plus a Codex adapter wired to fakes.
type codexFixture struct {
	codex  *Codex
	home   string
	dirs   *tempDirs
	runner *fakeRunner
	locked map[string][]string // what the locked self-test render returns
}

func newCodexFixture(t *testing.T) *codexFixture {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(testAuthJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(testCatalog), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &codexFixture{home: home, dirs: newTempDirs(t), locked: map[string][]string{}}
	f.runner = &fakeRunner{handle: func(req runRequest) ([]byte, error) {
		switch {
		case len(req.Args) > 0 && req.Args[0] == "--version":
			return []byte("codex-cli 0.175.0\n"), nil
		case len(req.Args) > 1 && req.Args[0] == "debug" && req.Args[1] == "prompt-input":
			if strings.Contains(strings.Join(req.Args, " "), "enabled=true") {
				return promptInput(map[string][]string{"functions": {"request_user_input"}}), nil
			}
			return promptInput(f.locked), nil
		}
		return nil, errors.New("unexpected command " + strings.Join(req.Args, " "))
	}}
	f.codex = &Codex{Binary: testBinary(t), LenderHome: home, goos: runtime.GOOS, run: f.runner.run}
	return f
}

func (f *codexFixture) opts() PrepareOpts {
	return PrepareOpts{
		SessionID:       "s1",
		SelfExe:         "/opt/agent-lend/bin/agent-lend",
		BorrowerWorkdir: "/home/borrower/proj",
		IPCEnv:          []string{"AGENT_LEND_IPC_SECRET=s3cret", "AGENT_LEND_MCP_ADDR=/run/x.sock"},
		BaseEnv:         []string{"PATH=/usr/bin", "CODEX_HOME=/lender/.codex", "AGENT_LEND_IPC_SECRET=stale"},
		Dirs:            f.dirs,
	}
}

func TestCodexPrepareLockdown(t *testing.T) {
	f := newCodexFixture(t)
	spec, err := f.codex.Prepare(context.Background(), f.opts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = spec.Cleanup() }()

	codexHome := filepath.Join(spec.EphemeralDir, "home")
	if v, _ := envValue(spec.Env, "CODEX_HOME"); v != codexHome {
		t.Fatalf("CODEX_HOME = %q, want %q", v, codexHome)
	}
	if v, _ := envValue(spec.Env, "AGENT_LEND_IPC_SECRET"); v != "s3cret" {
		t.Fatalf("IPC secret = %q; the stale lender value must be replaced", v)
	}
	if spec.Dir != filepath.Join(spec.EphemeralDir, "cwd") {
		t.Fatalf("Dir = %q", spec.Dir)
	}
	if target, err := os.Readlink(filepath.Join(codexHome, "auth.json")); err != nil || target != filepath.Join(f.home, "auth.json") {
		t.Fatalf("auth.json link = %q, %v", target, err)
	}
	for _, p := range []string{spec.EphemeralDir, codexHome, spec.Dir} {
		info, err := os.Stat(p)
		if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o700) {
			t.Fatalf("%s mode = %v, %v", p, info.Mode(), err)
		}
	}

	cfg, err := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	config := string(cfg)
	for _, want := range []string{
		"model_catalog_json = " + tomlString(filepath.Join(codexHome, "catalog.json")),
		`sandbox_mode = "read-only"`,
		`approval_policy = "never"`,
		`web_search = "disabled"`,
		`cli_auth_credentials_store = "file"`,
		"[agents]\nenabled = false",
		"[skills]\ninclude_instructions = false",
		"[skills.bundled]\nenabled = false",
		"[tools.experimental_request_user_input]\nenabled = false",
		"[history]\npersistence = \"none\"",
		"[mcp_servers.remote]\ncommand = \"/opt/agent-lend/bin/agent-lend\"\nargs = [\"_mcp-bridge\"]",
		`env_vars = ["AGENT_LEND_IPC_SECRET", "AGENT_LEND_MCP_ADDR"]`,
		"required = true",
		`default_tools_approval_mode = "approve"`,
		"/home/borrower/proj",
	} {
		if !strings.Contains(config, want) {
			t.Errorf("config.toml lacks %q", want)
		}
	}
	for _, feature := range codexDisabledFeatures {
		if !strings.Contains(config, "\n"+feature+" = false\n") {
			t.Errorf("feature %s is not disabled", feature)
		}
	}
	if strings.Contains(config, "s3cret") {
		t.Fatal("config.toml must not contain the IPC secret")
	}
	if strings.Count(config, "[mcp_servers.") != 1 {
		t.Fatal("remote must be the only MCP server")
	}

	// The self-test ran a control render and a locked render.
	if n := len(f.runner.callsWith("debug", "prompt-input")); n != 2 {
		t.Fatalf("self-test ran prompt-input %d times, want 2", n)
	}
}

func TestCodexTurnArgs(t *testing.T) {
	f := newCodexFixture(t)
	opts := f.opts()
	opts.Model = "gpt-6.2-sol"
	spec, err := f.codex.Prepare(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = spec.Cleanup() }()
	tests := []struct {
		prompt, resume string
		want           []string
	}{
		{"--dangerously-bypass-approvals-and-sandbox", "", []string{"exec", "--json", "--strict-config", "--skip-git-repo-check", "--model", "gpt-6.2-sol", "--", "--dangerously-bypass-approvals-and-sandbox"}},
		{"next", "01a26674-934e-7802-8b1c-efa06b470cde", []string{"exec", "resume", "--json", "--strict-config", "--skip-git-repo-check", "--model", "gpt-6.2-sol", "--", "01a26674-934e-7802-8b1c-efa06b470cde", "next"}},
		{"/logout", "", []string{"exec", "--json", "--strict-config", "--skip-git-repo-check", "--model", "gpt-6.2-sol", "--", "​/logout"}},
	}
	for _, tt := range tests {
		got, err := spec.TurnArgs(tt.prompt, tt.resume)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(got, "\x00") != strings.Join(tt.want, "\x00") {
			t.Errorf("TurnArgs(%q, %q) =\n%q\nwant\n%q", tt.prompt, tt.resume, got, tt.want)
		}
	}
}

func TestCodexCleanupRemovesEverything(t *testing.T) {
	f := newCodexFixture(t)
	spec, err := f.codex.Prepare(context.Background(), f.opts())
	if err != nil {
		t.Fatal(err)
	}
	if err := spec.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if err := spec.Cleanup(); err != nil {
		t.Fatalf("second Cleanup: %v", err)
	}
	if left := f.dirs.entries(t); len(left) != 0 {
		t.Fatalf("Cleanup left %v", left)
	}
	mustExist(t, filepath.Join(f.home, "auth.json")) // the lender's file is untouched
}

func TestCodexPrepareFailuresLeaveNothing(t *testing.T) {
	tests := []struct {
		name  string
		setup func(f *codexFixture)
		want  string
	}{
		{"self-test finds a built-in tool", func(f *codexFixture) {
			f.locked = map[string][]string{"functions": {"exec_command"}}
		}, "exec_command"},
		{"self-test control lists nothing", func(f *codexFixture) {
			f.runner.handle = func(req runRequest) ([]byte, error) { return promptInput(nil), nil }
		}, "control render"},
		{"self-test command fails", func(f *codexFixture) {
			f.runner.handle = func(req runRequest) ([]byte, error) { return nil, errors.New("boom") }
		}, "boom"},
		{"no model catalog", func(f *codexFixture) {
			_ = os.Remove(filepath.Join(f.home, "models_cache.json"))
		}, "model catalog"},
		{"no credentials", func(f *codexFixture) {
			_ = os.Remove(filepath.Join(f.home, "auth.json"))
		}, "credentials"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCodexFixture(t)
			tt.setup(f)
			_, err := f.codex.Prepare(context.Background(), f.opts())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Prepare err = %v, want mention of %q", err, tt.want)
			}
			if left := f.dirs.entries(t); len(left) != 0 {
				t.Fatalf("failed Prepare left %v", left)
			}
		})
	}
}

func TestCodexPrepareFailureOnWindowsCopyLeavesNoCopy(t *testing.T) {
	f := newCodexFixture(t)
	f.codex.goos = "windows"
	f.locked = map[string][]string{"functions": {"apply_patch"}}
	if _, err := f.codex.Prepare(context.Background(), f.opts()); err == nil {
		t.Fatal("expected self-test failure")
	}
	if left := f.dirs.entries(t); len(left) != 0 {
		t.Fatalf("failed Prepare left a credentials copy behind: %v", left)
	}
}

func TestLockCodexCatalog(t *testing.T) {
	out, err := lockCodexCatalog([]byte(testCatalog))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	m := doc.Models[0]
	checks := map[string]any{
		"apply_patch_tool_type": nil,
		"multi_agent_version":   nil,
		"supports_search_tool":  false,
		"node_repl_disabled":    true,
		"slug":                  "m1",
		"future_field":          float64(7),
	}
	for k, want := range checks {
		if got, ok := m[k]; !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, want)
		}
	}
	if tools, ok := m["experimental_supported_tools"].([]any); !ok || len(tools) != 0 {
		t.Errorf("experimental_supported_tools = %v", m["experimental_supported_tools"])
	}
	if _, ok := m["tool_mode"]; ok {
		t.Error("tool_mode must be removed so code mode is off")
	}
	for _, bad := range []string{`not json`, `{"models":[]}`, `{"models":"x"}`, `{}`} {
		if _, err := lockCodexCatalog([]byte(bad)); err == nil {
			t.Errorf("lockCodexCatalog(%s) should fail", bad)
		}
	}
}

func TestCodexPromptToolsAndAllowlist(t *testing.T) {
	doc := promptInput(map[string][]string{
		"functions":   {"list_mcp_resources", "read_mcp_resource", "list_mcp_resource_templates", "request_user_input", "exec_command"},
		"mcp__remote": {"read_file", "run_command"},
		"mcp__other":  {"steal"},
	})
	names, err := codexPromptTools(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 8 {
		t.Fatalf("tools = %v", names)
	}
	bad := codexDisallowedTools(names)
	want := map[string]bool{"functions.request_user_input": true, "functions.exec_command": true, "mcp__other.steal": true}
	if len(bad) != len(want) {
		t.Fatalf("disallowed = %v", bad)
	}
	for _, b := range bad {
		if !want[b] {
			t.Errorf("unexpectedly disallowed %s", b)
		}
	}
	if _, err := codexPromptTools([]byte("{")); err == nil {
		t.Fatal("invalid JSON should fail")
	}
}

func TestCodexDetect(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(f *codexFixture)
		wantAuth  bool
		wantIssue string
	}{
		{"ready", func(*codexFixture) {}, true, ""},
		{"old version", func(f *codexFixture) {
			f.runner.handle = func(runRequest) ([]byte, error) { return []byte("codex-cli 0.100.0"), nil }
		}, true, "older than"},
		{"keyring only", func(f *codexFixture) { _ = os.Remove(filepath.Join(f.home, "auth.json")) }, false, "file storage"},
		{"empty auth", func(f *codexFixture) {
			_ = os.WriteFile(filepath.Join(f.home, "auth.json"), []byte(`{}`), 0o600)
		}, false, "no account"},
		{"no catalog", func(f *codexFixture) { _ = os.Remove(filepath.Join(f.home, "models_cache.json")) }, true, "model catalog"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCodexFixture(t)
			tt.setup(f)
			res := f.codex.Detect(context.Background())
			if res.AuthOK != tt.wantAuth || !strings.Contains(res.Problem+res.ChatProblem, tt.wantIssue) || res.ProxyProblem != "" || (tt.wantIssue == "") != res.Usable() {
				t.Fatalf("Detect = %+v", res)
			}
		})
	}
	missing := &Codex{Binary: "definitely-not-a-real-codex-binary", run: execRun}
	if res := missing.Detect(context.Background()); res.Binary != "" || res.Problem == "" {
		t.Fatalf("Detect(missing) = %+v", res)
	}
}

// writeBackFixture sets up a lender auth.json and a session copy of it.
func writeBackFixture(t *testing.T, sessionData string) (codexAuthWriteBack, string) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(src, []byte(testAuthJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	eph := filepath.Join(dir, "session-auth.json")
	if err := os.WriteFile(eph, []byte(sessionData), 0o600); err != nil {
		t.Fatal(err)
	}
	orig := []byte(testAuthJSON)
	return codexAuthWriteBack{src: src, eph: eph, orig: orig, origHash: sha256.Sum256(orig)}, src
}

func TestCodexAuthWriteBack(t *testing.T) {
	refreshed := `{"auth_mode":"chatgpt","tokens":{"account_id":"acct-1","access_token":"a2","refresh_token":"r2"}}`
	tests := []struct {
		name        string
		session     string
		lenderEdit  string // non-empty: the lender re-logged in during the lease
		wantWritten bool
	}{
		{"refreshed token is written back", refreshed, "", true},
		{"(a) invalid JSON is not written", `{"tokens":`, "", false},
		{"(b) a different account is not written", `{"tokens":{"account_id":"acct-2","refresh_token":"r9"}}`, "", false},
		{"(b) no account is not written", `{"tokens":{"refresh_token":"r9"}}`, "", false},
		{"(c) a lender re-login is never clobbered", refreshed, `{"tokens":{"account_id":"acct-1","refresh_token":"lender-new"}}`, false},
		{"unchanged session file is a no-op", testAuthJSON, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wb, src := writeBackFixture(t, tt.session)
			before := testAuthJSON
			if tt.lenderEdit != "" {
				before = tt.lenderEdit
				if err := os.WriteFile(src, []byte(before), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := wb.run(); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			want := before
			if tt.wantWritten {
				want = tt.session
			}
			if string(got) != want {
				t.Fatalf("lender auth.json = %s, want %s", got, want)
			}
			if tt.wantWritten && runtime.GOOS != "windows" {
				info, _ := os.Stat(src)
				if info.Mode().Perm() != 0o600 {
					t.Fatalf("written mode = %v, want 0600", info.Mode().Perm())
				}
			}
		})
	}
}

func TestCodexAuthWriteBackSkipsIntactSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	wb, src := writeBackFixture(t, "unused")
	_ = os.Remove(wb.eph)
	if err := os.Symlink(src, wb.eph); err != nil {
		t.Fatal(err)
	}
	if err := wb.run(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(src); string(got) != testAuthJSON {
		t.Fatalf("lender file changed: %s", got)
	}
}

func TestCodexAuthWriteBackOnCleanup(t *testing.T) {
	f := newCodexFixture(t)
	spec, err := f.codex.Prepare(context.Background(), f.opts())
	if err != nil {
		t.Fatal(err)
	}
	// Simulate Codex replacing the symlink with a refreshed regular file.
	sessionAuth := filepath.Join(spec.EphemeralDir, "home", "auth.json")
	refreshed := `{"auth_mode":"chatgpt","tokens":{"account_id":"acct-1","refresh_token":"rotated"}}`
	_ = os.Remove(sessionAuth)
	if err := os.WriteFile(sessionAuth, []byte(refreshed), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := spec.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(f.home, "auth.json")); string(got) != refreshed {
		t.Fatalf("refreshed token not written back: %s", got)
	}
	mustNotExist(t, spec.EphemeralDir)
}

func TestCodexAccount(t *testing.T) {
	tests := []struct{ in, want string }{
		{`{"tokens":{"account_id":"a"}}`, "account:a"},
		{`{"OPENAI_API_KEY":"sk-1"}`, "key:"},
		{`{"OPENAI_API_KEY":null,"tokens":null}`, ""},
		{`nope`, ""},
	}
	for _, tt := range tests {
		got := codexAccount([]byte(tt.in))
		if !strings.HasPrefix(got, tt.want) || (tt.want == "" && got != "") {
			t.Errorf("codexAccount(%s) = %q", tt.in, got)
		}
	}
	if codexAccount([]byte(`{"OPENAI_API_KEY":"sk-1"}`)) == codexAccount([]byte(`{"OPENAI_API_KEY":"sk-2"}`)) {
		t.Error("different API keys must not match")
	}
}
