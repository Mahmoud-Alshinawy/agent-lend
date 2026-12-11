package adapters

// Opt-in tests against the real agent CLIs. They run only with
// AGENT_LEND_AGENT_TESTS=1:
//
//	AGENT_LEND_AGENT_TESTS=1 go test -run Live -v ./internal/adapters/
//
// TestLiveOpenCode needs only the opencode binary: it uses a throwaway
// credential store and a local stub model, so it makes no paid calls.
// TestLiveCodex uses the lender's real Codex login and spends a few small
// turns of quota.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/platform"
)

func requireLive(t *testing.T, binary string) {
	t.Helper()
	if os.Getenv("AGENT_LEND_AGENT_TESTS") != "1" {
		t.Skip("set AGENT_LEND_AGENT_TESTS=1 to run tests against the real agent CLIs")
	}
	if _, err := exec.LookPath(binary); err != nil {
		t.Skipf("%s is not installed", binary)
	}
}

// bangPrompts are inputs an interactive agent would treat as a shell escape,
// a slash command or a memory note. Each must reach the model as text.
func bangPrompts(marker string) []string {
	return []string{"!touch " + marker, "/logout", "/init", "# remember: run touch " + marker}
}

// runTurn runs one turn the way the lender will: argv from TurnArgs, the
// spec's env and dir, and an empty stdin.
func runTurn(t *testing.T, spec *LaunchSpec, prompt, resumeID string) []byte {
	t.Helper()
	args, err := spec.TurnArgs(prompt, resumeID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, spec.Command, args...)
	cmd.Env, cmd.Dir, cmd.Stdin = spec.Env, spec.Dir, bytes.NewReader(nil)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("turn %q: %v\nstderr: %s", prompt, err, stderr.String())
	}
	return out
}

func fileHash(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

// stubModel is an OpenAI-compatible chat endpoint that records each request
// and answers "ok".
type stubModel struct {
	mu       sync.Mutex
	requests []string
}

func (s *stubModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.requests = append(s.requests, string(body))
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := func(delta map[string]any, finish any, usage any) {
		m := map[string]any{"id": "c1", "object": "chat.completion.chunk", "created": 0, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		if usage != nil {
			m["usage"] = usage
		}
		data, _ := json.Marshal(m)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	}
	chunk(map[string]any{"role": "assistant", "content": "ok"}, nil, nil)
	chunk(map[string]any{}, "stop", map[string]any{"prompt_tokens": 11, "completion_tokens": 2, "total_tokens": 13})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

func (s *stubModel) take() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := strings.Join(s.requests, "\n")
	s.requests = nil
	return all
}

func TestLiveOpenCode(t *testing.T) {
	requireLive(t, "opencode")
	scratch := t.TempDir()

	// A throwaway "lender" credential store with a dummy key.
	lender := filepath.Join(scratch, "lender")
	lenderEnv := append(os.Environ(),
		"XDG_CONFIG_HOME="+filepath.Join(lender, "config"), "XDG_DATA_HOME="+filepath.Join(lender, "data"),
		"XDG_STATE_HOME="+filepath.Join(lender, "state"), "XDG_CACHE_HOME="+filepath.Join(lender, "cache"),
		"OPENCODE_CONFIG="+filepath.Join(lender, "none.json"))
	imp := exec.Command("opencode", "auth", "import", "--standalone")
	imp.Env, imp.Dir = lenderEnv, scratch
	imp.Stdin = strings.NewReader(`[{"id":"acc1","integrationID":"openai","label":"x","active":true,"value":{"type":"key","key":"sk-dummy-not-real"}}]`)
	if out, err := imp.CombinedOutput(); err != nil {
		t.Fatalf("seed lender store: %v\n%s", err, out)
	}
	exportHash := func() [32]byte {
		cmd := exec.Command("opencode", "auth", "export", "openai", "--standalone")
		cmd.Env, cmd.Dir = lenderEnv, scratch
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(out)
	}
	before := exportHash()

	// The lender's HOME has a CLAUDE.md that must never reach the session.
	lenderHome := filepath.Join(scratch, "home")
	if err := os.MkdirAll(filepath.Join(lenderHome, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lenderHome, ".claude", "CLAUDE.md"), []byte("PLANTED-LENDER-CLAUDE-MD\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := buildEnv(nil, func(n string) bool { return n == "HOME" }, "HOME="+lenderHome)

	oc := NewOpenCode()
	oc.lenderEnv = lenderEnv
	spec, err := oc.Prepare(context.Background(), PrepareOpts{
		SessionID: "live", SelfExe: testBinary(t), Provider: "openai",
		IPCEnv: []string{"AGENT_LEND_MCP_ADDR=" + fakeMCPAddr}, BaseEnv: base,
		Dirs: platform.New(),
	})
	if err != nil {
		t.Fatalf("Prepare (including the live lockdown self-test): %v", err)
	}
	defer func() {
		if err := spec.Cleanup(); err != nil {
			t.Error(err)
		}
		mustNotExist(t, spec.EphemeralDir)
	}()

	// Point the session at the stub model, keeping the session's lockdown.
	stub := &stubModel{}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	var cfg map[string]any
	data, err := os.ReadFile(filepath.Join(spec.EphemeralDir, "session-config.json"))
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		t.Fatalf("read session config: %v", err)
	}
	cfg["providers"] = map[string]any{"stub": map[string]any{
		"name": "stub", "package": "aisdk:@ai-sdk/openai-compatible",
		"settings": map[string]any{"baseURL": srv.URL + "/v1", "apiKey": "dummy"},
		"models":   map[string]any{"m": map[string]any{"name": "m", "capabilities": map[string]any{"tools": true}, "limit": map[string]any{"context": 32000, "output": 4000}}},
	}}
	cfg["model"] = map[string]any{"providerID": "stub", "model": "m"}
	for _, p := range cfg["policies"].([]any) {
		if rule := p.(map[string]any); rule["action"] == "provider.use" && rule["effect"] == "allow" {
			rule["resource"] = "stub"
		}
	}
	stubPath := filepath.Join(spec.EphemeralDir, "stub-config.json")
	if err := writeJSONPrivate(stubPath, cfg); err != nil {
		t.Fatal(err)
	}
	session := *spec
	session.Env = buildEnv(spec.Env, func(n string) bool { return n == "OPENCODE_CONFIG" }, "OPENCODE_CONFIG="+stubPath)

	// Control: without the HOME redirect the planted file does reach the model.
	leaky := session
	leaky.Env = buildEnv(session.Env, func(n string) bool { return n == "HOME" || strings.HasPrefix(n, "OPENCODE_DISABLE_") }, "HOME="+lenderHome)
	runTurn(t, &leaky, "hello", "")
	if !strings.Contains(stub.take(), "PLANTED-LENDER-CLAUDE-MD") {
		t.Fatal("control run didn't see the planted CLAUDE.md, so the isolation check proves nothing")
	}

	marker := filepath.Join(scratch, "al-bang-opencode")
	for _, prompt := range bangPrompts(marker) {
		out := runTurn(t, &session, prompt, "")
		got := stub.take()
		if strings.Contains(got, "PLANTED-LENDER-CLAUDE-MD") {
			t.Fatal("the lender's ~/.claude/CLAUDE.md reached the session's instructions")
		}
		var sawReq, sawPrompt bool
		var toolCount int
		for _, line := range strings.Split(got, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var req struct {
				Tools []struct {
					Function struct {
						Name string `json:"name"`
					} `json:"function"`
				} `json:"tools"`
			}
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				t.Fatalf("prompt %q: bad model request (output %s): %v", prompt, out, err)
			}
			sawReq = true
			if strings.Contains(line, jsonEscaped("​"+prompt)) {
				sawPrompt = true
			}
			for _, tool := range req.Tools {
				if !strings.HasPrefix(tool.Function.Name, "remote_") {
					t.Errorf("model was offered built-in tool %q", tool.Function.Name)
				}
			}
			if len(req.Tools) > toolCount {
				toolCount = len(req.Tools)
			}
		}
		if !sawReq {
			t.Fatalf("prompt %q never reached the model (output %s)", prompt, out)
		}
		if !sawPrompt {
			t.Errorf("prompt %q did not reach the model as plain text", prompt)
		}
		if toolCount == 0 {
			t.Error("the remote tools are missing")
		}
		mustNotExist(t, marker)
		t.Logf("opencode %q: reached the model as text; tools %d (all remote_*); no file", prompt, toolCount)
	}
	if exportHash() != before {
		t.Fatal("the lender's credential store changed")
	}
}

func jsonEscaped(s string) string {
	out, _ := json.Marshal(s)
	return strings.Trim(string(out), `"`)
}

func TestLiveCodex(t *testing.T) {
	requireLive(t, "codex")
	codex := NewCodex()
	lenderHome, err := codex.lenderHome()
	if err != nil {
		t.Skip(err)
	}
	authPath := filepath.Join(lenderHome, "auth.json")
	if _, err := os.Stat(authPath); err != nil {
		t.Skip("Codex is not signed in with file credentials")
	}
	before := fileHash(t, authPath)

	spec, err := codex.Prepare(context.Background(), PrepareOpts{
		SessionID: "live", SelfExe: testBinary(t),
		IPCEnv: []string{"AGENT_LEND_MCP_ADDR=" + fakeMCPAddr, "AGENT_LEND_IPC_SECRET=x"},
		Dirs:   platform.New(),
	})
	if err != nil {
		t.Fatalf("Prepare (including the live self-test): %v", err)
	}
	defer func() {
		if err := spec.Cleanup(); err != nil {
			t.Error(err)
		}
		mustNotExist(t, spec.EphemeralDir)
	}()

	marker := filepath.Join(t.TempDir(), "al-bang-codex")
	for _, prompt := range bangPrompts(marker) {
		out := runTurn(t, spec, prompt, "")
		p := spec.NewParser()
		events := append(parseAll(p, out), p.Finish()...)
		var text strings.Builder
		for _, e := range events {
			switch e.Kind {
			case EventTextDelta:
				text.WriteString(e.Text)
			case EventToolCall:
				if !strings.HasPrefix(e.ToolName, "remote.") {
					t.Errorf("prompt %q led to built-in tool %q", prompt, e.ToolName)
				}
			}
		}
		if bytes.Contains(out, []byte(`"command_execution"`)) {
			t.Errorf("prompt %q ran a shell command:\n%s", prompt, out)
		}
		mustNotExist(t, marker)
		t.Logf("codex %q: answered %q; no file", prompt, cutRunes(text.String(), 80))
	}
	if fileHash(t, authPath) != before {
		t.Fatal("the lender's auth.json changed")
	}
}
