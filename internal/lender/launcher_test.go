package lender

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

type mockPTYProcess struct {
	inR, inW   *io.PipeReader
	inWriter   *io.PipeWriter
	outR       *io.PipeReader
	outWriter  *io.PipeWriter
	waitCh     chan struct{}
	exitCode   int
	mu         sync.Mutex
	cols, rows uint16
	terminated bool
	killed     bool
	closeOnce  sync.Once
}

func newMockPTYProcess() *mockPTYProcess {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	return &mockPTYProcess{
		inR:       inR,
		inWriter:  inW,
		outR:      outR,
		outWriter: outW,
		waitCh:    make(chan struct{}),
	}
}

func (m *mockPTYProcess) Read(b []byte) (int, error)  { return m.outR.Read(b) }
func (m *mockPTYProcess) Write(b []byte) (int, error) { return m.inWriter.Write(b) }
func (m *mockPTYProcess) Resize(cols, rows uint16) error {
	m.mu.Lock()
	m.cols, m.rows = cols, rows
	m.mu.Unlock()
	return nil
}
func (m *mockPTYProcess) Wait() (int, error) {
	<-m.waitCh
	return m.exitCode, nil
}
func (m *mockPTYProcess) Terminate() error {
	m.mu.Lock()
	m.terminated = true
	m.mu.Unlock()
	m.finish(0)
	return nil
}
func (m *mockPTYProcess) Kill() error {
	m.mu.Lock()
	m.killed = true
	m.mu.Unlock()
	m.finish(137)
	return nil
}
func (m *mockPTYProcess) Close() error {
	m.finish(0)
	return nil
}
func (m *mockPTYProcess) finish(code int) {
	m.closeOnce.Do(func() {
		m.exitCode = code
		_ = m.inWriter.Close()
		_ = m.outWriter.Close()
		close(m.waitCh)
	})
}

type mockPTYRunner struct {
	mu    sync.Mutex
	specs []ProcessSpec
	procs []*mockPTYProcess
	onNew func(ProcessSpec, *mockPTYProcess)
}

func (r *mockPTYRunner) Start(_ context.Context, spec ProcessSpec) (PTYProcess, error) {
	p := newMockPTYProcess()
	r.mu.Lock()
	r.specs = append(r.specs, spec)
	r.procs = append(r.procs, p)
	cb := r.onNew
	r.mu.Unlock()
	if cb != nil {
		cb(spec, p)
	}
	return p, nil
}

func TestLauncher_BuildProcessSpec_EnvFlagsAndConfigs(t *testing.T) {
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

	// 1. Default (non-private) workspace: CLAUDE_CODE_SKIP_PROMPT_HISTORY must NOT be set.
	ws, err := launcher.PrepareLeaseWorkspace("lease-1", false)
	if err != nil {
		t.Fatalf("PrepareLeaseWorkspace: %v", err)
	}
	defer func() { _ = ws.Cleanup() }()

	if _, err := os.Stat(filepath.Join(ws.Dir.Path, ".credentials.json")); err != nil {
		t.Fatalf("expected .credentials.json link/copy in workspace: %v", err)
	}

	// Supply > 4 KiB system prompt context to verify 4 KiB cap.
	oversizedPrompt := strings.Repeat("x", MaxSystemPromptBytes+1024)
	spec, err := launcher.BuildProcessSpec(LaunchRequest{
		Workspace:           ws,
		SessionID:           "sess-1",
		Workdir:             "/home/borrower/repo",
		SystemPromptContext: oversizedPrompt,
		MCPBridgeAddr:       "/tmp/mcp.sock",
		StatusLineAddr:      "/tmp/sl.sock",
		IPCSecret:           "test-secret",
	})
	if err != nil {
		t.Fatalf("BuildProcessSpec: %v", err)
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
		EnvStatusLineAddr:                          "/tmp/sl.sock",
	}
	for k, want := range wantEnv {
		if got, ok := envMap[k]; !ok || got != want {
			t.Errorf("env[%s] = %q (present=%v), want %q", k, got, ok, want)
		}
	}
	if _, ok := envMap["CLAUDE_CODE_SKIP_PROMPT_HISTORY"]; ok {
		t.Errorf("CLAUDE_CODE_SKIP_PROMPT_HISTORY should NOT be set when private=false")
	}

	// Verify CLI flags and 4 KiB system prompt cap.
	if !slices.Contains(spec.Args, "--strict-mcp-config") {
		t.Errorf("missing --strict-mcp-config in %v", spec.Args)
	}
	if got := flagValue(spec.Args, "--tools"); got != ClaudeBuiltinToolsFlag {
		t.Errorf("--tools = %q, want %q", got, ClaudeBuiltinToolsFlag)
	}
	if got := flagValue(spec.Args, "--setting-sources"); got != "" {
		t.Errorf("--setting-sources = %q, want empty", got)
	}
	wantAllowed := strings.Join(protocol.PrefixedRemoteTools(), ",")
	if got := flagValue(spec.Args, "--allowedTools"); got != wantAllowed {
		t.Errorf("--allowedTools = %q, want %q", got, wantAllowed)
	}
	promptVal := flagValue(spec.Args, "--append-system-prompt")
	if len(promptVal) > MaxSystemPromptBytes {
		t.Errorf("--append-system-prompt length = %d, want <= %d", len(promptVal), MaxSystemPromptBytes)
	}

	// Verify settings.json contents.
	settingsPath := flagValue(spec.Args, "--settings")
	rawSettings, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var parsedSettings struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
		StatusLine struct {
			Type            string `json:"type"`
			Command         string `json:"command"`
			RefreshInterval int    `json:"refreshInterval"`
			Padding         int    `json:"padding"`
		} `json:"statusLine"`
	}
	if err := json.Unmarshal(rawSettings, &parsedSettings); err != nil {
		t.Fatalf("unmarshal settings.json: %v", err)
	}
	// disableAllHooks also turns off the custom statusLine, which is the only
	// quota telemetry interactive sessions produce.
	var rawKeys map[string]json.RawMessage
	if err := json.Unmarshal(rawSettings, &rawKeys); err != nil {
		t.Fatalf("unmarshal settings.json keys: %v", err)
	}
	if _, ok := rawKeys["disableAllHooks"]; ok {
		t.Errorf("settings.json must not set disableAllHooks: %s", rawSettings)
	}
	if parsedSettings.StatusLine.Type != "command" || !strings.HasSuffix(parsedSettings.StatusLine.Command, " _statusline") {
		t.Errorf("statusLine = %+v, want command ending in _statusline", parsedSettings.StatusLine)
	}
	if !slices.Equal(parsedSettings.Permissions.Allow, protocol.PrefixedRemoteTools()) {
		t.Errorf("permissions.allow = %v, want %v", parsedSettings.Permissions.Allow, protocol.PrefixedRemoteTools())
	}
	if parsedSettings.StatusLine.RefreshInterval != 5 || parsedSettings.StatusLine.Padding != 0 {
		t.Errorf("statusLine = %+v, want refreshInterval=5 padding=0", parsedSettings.StatusLine)
	}

	// 2. Private workspace MUST set CLAUDE_CODE_SKIP_PROMPT_HISTORY=1.
	wsPriv, err := launcher.PrepareLeaseWorkspace("lease-priv", true)
	if err != nil {
		t.Fatalf("PrepareLeaseWorkspace private: %v", err)
	}
	defer func() { _ = wsPriv.Cleanup() }()
	specPriv, err := launcher.BuildProcessSpec(LaunchRequest{Workspace: wsPriv, SessionID: "sess-priv"})
	if err != nil {
		t.Fatalf("BuildProcessSpec private: %v", err)
	}
	if envSliceToMap(specPriv.Env)["CLAUDE_CODE_SKIP_PROMPT_HISTORY"] != "1" {
		t.Errorf("expected CLAUDE_CODE_SKIP_PROMPT_HISTORY=1 for private lease")
	}
}

func TestLauncher_ExecRunsUseStreamJSON(t *testing.T) {
	t.Parallel()

	launcher := NewLauncher(config.DefaultLenderConfig(), &fakePlatform{baseDir: t.TempDir()}, WithLaunchStagger(0))
	ws, err := launcher.PrepareLeaseWorkspace("lease-exec", false)
	if err != nil {
		t.Fatalf("PrepareLeaseWorkspace: %v", err)
	}
	defer func() { _ = ws.Cleanup() }()

	spec, err := launcher.BuildProcessSpec(LaunchRequest{Workspace: ws, SessionID: "exec-1", ExecPrompt: "run tests"})
	if err != nil {
		t.Fatalf("BuildProcessSpec: %v", err)
	}
	if got := flagValue(spec.Args, "-p"); got != "run tests" {
		t.Errorf("-p = %q, want %q", got, "run tests")
	}
	if got := flagValue(spec.Args, "--output-format"); got != "stream-json" {
		t.Errorf("--output-format = %q, want stream-json", got)
	}
	if !slices.Contains(spec.Args, "--verbose") {
		t.Errorf("exec args missing --verbose: %v", spec.Args)
	}

	interactive, err := launcher.BuildProcessSpec(LaunchRequest{Workspace: ws, SessionID: "term-1"})
	if err != nil {
		t.Fatalf("BuildProcessSpec interactive: %v", err)
	}
	for _, flag := range []string{"-p", "--output-format", "--verbose"} {
		if slices.Contains(interactive.Args, flag) {
			t.Errorf("interactive args must not contain %s: %v", flag, interactive.Args)
		}
	}
}

func TestLauncher_ConcurrencyCapAndStagger(t *testing.T) {
	t.Parallel()

	plat := &fakePlatform{baseDir: t.TempDir()}
	runner := &mockPTYRunner{}
	cfg := config.DefaultLenderConfig()
	cfg.MaxConcurrentSessions = 2

	stagger := 40 * time.Millisecond
	launcher := NewLauncher(cfg, plat, WithPTYRunner(runner), WithLaunchStagger(stagger))
	ws, err := launcher.PrepareLeaseWorkspace("lease-cap", false)
	if err != nil {
		t.Fatalf("PrepareLeaseWorkspace: %v", err)
	}
	defer func() { _ = ws.Cleanup() }()

	start := time.Now()
	_, rel1, err := launcher.StartSession(context.Background(), LaunchRequest{Workspace: ws, SessionID: "s1"})
	if err != nil {
		t.Fatalf("StartSession 1: %v", err)
	}
	defer rel1()

	_, rel2, err := launcher.StartSession(context.Background(), LaunchRequest{Workspace: ws, SessionID: "s2"})
	if err != nil {
		t.Fatalf("StartSession 2: %v", err)
	}
	defer rel2()

	if elapsed := time.Since(start); elapsed < stagger {
		t.Errorf("second launch completed in %v, want >= %v stagger", elapsed, stagger)
	}

	// 3rd concurrent session must fail with ErrMaxSessionsReached.
	if _, _, err := launcher.StartSession(context.Background(), LaunchRequest{Workspace: ws, SessionID: "s3"}); !errors.Is(err, ErrMaxSessionsReached) {
		t.Fatalf("3rd concurrent session err = %v, want ErrMaxSessionsReached", err)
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

func TestFormatStatusLineCommand(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		exe  string
		goos string
		want string
	}{
		{
			name: "unix plain path",
			exe:  "/usr/local/bin/agent-lend",
			goos: "linux",
			want: `'/usr/local/bin/agent-lend' _statusline`,
		},
		{
			name: "unix shell metacharacters and single quote",
			exe:  "/tmp/$HOME/`id`/o'reilly/agent-lend",
			goos: "darwin",
			want: `'/tmp/$HOME/` + "`id`" + `/o'\''reilly/agent-lend' _statusline`,
		},
		{
			name: "windows path preserves single backslashes",
			exe:  `C:\Program Files\agent-lend\agent-lend.exe`,
			goos: "windows",
			want: `"C:\Program Files\agent-lend\agent-lend.exe" _statusline`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := formatStatusLineCommand(tt.exe, tt.goos); got != tt.want {
				t.Fatalf("formatStatusLineCommand(%q, %q) = %q, want %q", tt.exe, tt.goos, got, tt.want)
			}
		})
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
