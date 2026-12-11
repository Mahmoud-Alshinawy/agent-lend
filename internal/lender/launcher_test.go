package lender

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

type fakePlatform struct {
	baseDir string
	mu      sync.Mutex
	lastReq platform.ApprovalRequest
	outcome platform.ApprovalOutcome
	reqErr  error
}

func (f *fakePlatform) RequestApproval(_ context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	f.mu.Lock()
	f.lastReq = req
	outcome := f.outcome
	err := f.reqErr
	f.mu.Unlock()
	if err != nil {
		return platform.ApprovalResult{}, err
	}
	if outcome == "" {
		outcome = platform.ApprovedOnce
	}
	return platform.ApprovalResult{Outcome: outcome, Backend: "fake"}, nil
}

func (f *fakePlatform) Notify(_ context.Context, _ platform.Notification) error { return nil }

func (f *fakePlatform) CreateEphemeralDir(prefix string) (*platform.EphemeralDir, error) {
	if err := os.MkdirAll(f.baseDir, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(f.baseDir, prefix+"-*")
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	// InRAM false keeps the stale-workspace sweep out of the real temp dir.
	return &platform.EphemeralDir{Path: dir}, nil
}

func TestLauncher_BuildTurnSpec_HeadlessFlagsEnvAndConfigs(t *testing.T) {
	t.Parallel()

	credDir := t.TempDir()
	credFile := filepath.Join(credDir, ".credentials.json")
	if err := os.WriteFile(credFile, []byte(`{"token":"secret"}`), 0o600); err != nil {
		t.Fatalf("write creds: %v", err)
	}

	plat := &fakePlatform{baseDir: t.TempDir()}
	cfg := config.DefaultLenderConfig()
	launcher := NewLauncher(cfg, plat,
		WithSelfExecutable("/usr/local/bin/agent-lend"),
		WithCredentialsDir(credDir),
		WithLaunchStagger(0),
	)

	ws, err := launcher.PrepareLeaseWorkspace("lease-1", false)
	if err != nil {
		t.Fatalf("PrepareLeaseWorkspace: %v", err)
	}
	defer func() { _ = ws.Cleanup() }()
	if _, err := os.Stat(filepath.Join(ws.Dir.Path, ".credentials.json")); err != nil {
		t.Fatalf("expected .credentials.json link/copy in workspace: %v", err)
	}

	// Supply > 4 KiB system prompt context to verify the 4 KiB cap.
	spec, err := launcher.BuildTurnSpec(TurnLaunch{
		Workspace:           ws,
		SessionID:           "sess-1",
		Workdir:             "/home/borrower/repo",
		SystemPromptContext: strings.Repeat("x", MaxSystemPromptBytes+1024),
		ClaudeSessionID:     "11111111-2222-4333-8444-555555555555",
		MCPBridgeAddr:       "/tmp/mcp.sock",
		IPCSecret:           "test-secret",
	})
	if err != nil {
		t.Fatalf("BuildTurnSpec: %v", err)
	}

	envMap := envSliceToMap(spec.Env)
	wantEnv := map[string]string{
		"CLAUDE_CONFIG_DIR":                        ws.Dir.Path,
		"CLAUDE_SECURESTORAGE_CONFIG_DIR":          "",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"CLAUDE_CODE_DISABLE_TERMINAL_TITLE":       "1",
		"MCP_TOOL_TIMEOUT":                         "3600000",
		"CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT":        "0",
		EnvIPCSecret:                               "test-secret",
		EnvMCPBridgeAddr:                           "/tmp/mcp.sock",
	}
	for k, want := range wantEnv {
		if got, ok := envMap[k]; !ok || got != want {
			t.Errorf("env[%s] = %q (present=%v), want %q", k, got, ok, want)
		}
	}
	if _, ok := envMap["CLAUDE_CODE_SKIP_PROMPT_HISTORY"]; ok {
		t.Errorf("CLAUDE_CODE_SKIP_PROMPT_HISTORY must not be set: it stops --resume from finding the conversation")
	}

	// Headless stream-json with slash commands disabled: no TUI, no `!`
	// shell, no `/logout`.
	for _, want := range []string{"-p", "--verbose", "--disable-slash-commands", "--strict-mcp-config", "--include-partial-messages"} {
		if !slices.Contains(spec.Args, want) {
			t.Errorf("missing %s in %v", want, spec.Args)
		}
	}
	for flag, want := range map[string]string{
		"--input-format":    "stream-json",
		"--output-format":   "stream-json",
		"--tools":           ClaudeBuiltinToolsFlag,
		"--setting-sources": "",
		"--session-id":      "11111111-2222-4333-8444-555555555555",
		"--allowedTools":    strings.Join(protocol.PrefixedRemoteTools(), ","),
	} {
		if got := flagValue(spec.Args, flag); got != want {
			t.Errorf("%s = %q, want %q", flag, got, want)
		}
	}
	if slices.Contains(spec.Args, "--resume") {
		t.Errorf("a new conversation must not use --resume: %v", spec.Args)
	}
	if got := flagValue(spec.Args, "--append-system-prompt"); len(got) > MaxSystemPromptBytes {
		t.Errorf("--append-system-prompt length = %d, want <= %d", len(got), MaxSystemPromptBytes)
	}

	rawSettings, err := os.ReadFile(flagValue(spec.Args, "--settings"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(rawSettings, &settings); err != nil {
		t.Fatalf("unmarshal settings.json: %v", err)
	}
	for _, key := range []string{"statusLine", "disableAllHooks", "hooks"} {
		if _, ok := settings[key]; ok {
			t.Errorf("settings.json must not set %s: %s", key, rawSettings)
		}
	}
	var perms struct {
		Allow []string `json:"allow"`
	}
	_ = json.Unmarshal(settings["permissions"], &perms)
	if !slices.Equal(perms.Allow, protocol.PrefixedRemoteTools()) {
		t.Errorf("permissions.allow = %v, want %v", perms.Allow, protocol.PrefixedRemoteTools())
	}

	resumed, err := launcher.BuildTurnSpec(TurnLaunch{Workspace: ws, SessionID: "sess-1", ClaudeSessionID: "abc", Resume: true})
	if err != nil {
		t.Fatalf("BuildTurnSpec resume: %v", err)
	}
	if flagValue(resumed.Args, "--resume") != "abc" || slices.Contains(resumed.Args, "--session-id") {
		t.Errorf("resume args = %v, want --resume abc and no --session-id", resumed.Args)
	}

	// Private leases keep the session log too: without it the next turn
	// cannot resume. It lives in the lease workspace, wiped at lease end.
	wsPriv, err := launcher.PrepareLeaseWorkspace("lease-priv", true)
	if err != nil {
		t.Fatalf("PrepareLeaseWorkspace private: %v", err)
	}
	defer func() { _ = wsPriv.Cleanup() }()
	specPriv, err := launcher.BuildTurnSpec(TurnLaunch{Workspace: wsPriv, SessionID: "sess-priv", ClaudeSessionID: "x"})
	if err != nil {
		t.Fatalf("BuildTurnSpec private: %v", err)
	}
	if _, ok := envSliceToMap(specPriv.Env)["CLAUDE_CODE_SKIP_PROMPT_HISTORY"]; ok {
		t.Errorf("private turns must not skip the session log")
	}
}

func TestLauncher_SlotCapAndStagger(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultLenderConfig()
	cfg.MaxConcurrentSessions = 2
	stagger := 40 * time.Millisecond
	fc := newFakeClaude()
	launcher := NewLauncher(cfg, &fakePlatform{baseDir: t.TempDir()}, WithProcessRunner(fc), WithLaunchStagger(stagger))

	rel1, err := launcher.AcquireSlot()
	if err != nil {
		t.Fatalf("slot 1: %v", err)
	}
	rel2, err := launcher.AcquireSlot()
	if err != nil {
		t.Fatalf("slot 2: %v", err)
	}
	if _, err := launcher.AcquireSlot(); !errors.Is(err, ErrMaxSessionsReached) {
		t.Fatalf("slot 3 err = %v, want ErrMaxSessionsReached", err)
	}
	rel1()
	rel1() // releasing twice must not free a second slot
	rel3, err := launcher.AcquireSlot()
	if err != nil {
		t.Fatalf("slot after release: %v", err)
	}
	if _, err := launcher.AcquireSlot(); !errors.Is(err, ErrMaxSessionsReached) {
		t.Fatalf("double release freed an extra slot: %v", err)
	}
	rel2()
	rel3()

	ws, err := launcher.PrepareLeaseWorkspace("lease-cap", false)
	if err != nil {
		t.Fatalf("PrepareLeaseWorkspace: %v", err)
	}
	defer func() { _ = ws.Cleanup() }()
	start := time.Now()
	for i := 0; i < 2; i++ {
		p, err := launcher.StartTurn(context.Background(), TurnLaunch{Workspace: ws, SessionID: "s", ClaudeSessionID: "c"})
		if err != nil {
			t.Fatalf("StartTurn %d: %v", i, err)
		}
		_ = p.Kill()
	}
	if elapsed := time.Since(start); elapsed < stagger {
		t.Errorf("second start after %v, want >= %v stagger", elapsed, stagger)
	}

	cfg.AllowedModels = []string{"sonnet"}
	strict := NewLauncher(cfg, &fakePlatform{baseDir: t.TempDir()}, WithProcessRunner(fc), WithLaunchStagger(0))
	if _, err := strict.StartTurn(context.Background(), TurnLaunch{Workspace: ws, Model: "opus"}); !errors.Is(err, ErrModelNotAllowed) {
		t.Errorf("disallowed model err = %v", err)
	}
}

func TestDetectAuth401(t *testing.T) {
	t.Parallel()
	if msg, ok := DetectAuth401([]byte("Error: API Error: 401 authentication_error")); !ok || !strings.Contains(msg, "401") {
		t.Fatalf("expected 401 detection, got ok=%v msg=%q", ok, msg)
	}
	if _, ok := DetectAuth401([]byte("normal claude output")); ok {
		t.Fatalf("unexpected 401 detection on normal output")
	}
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func flagValue(args []string, flag string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}
