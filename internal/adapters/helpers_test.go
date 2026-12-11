package adapters

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/agent-lend/agent-lend/internal/platform"
)

// fakeMCPAddr makes the test binary serve a fake `remote` MCP server when an
// agent starts it as `<test binary> _mcp-bridge` (see TestMain).
const fakeMCPAddr = "fake-mcp"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "_mcp-bridge" && os.Getenv("AGENT_LEND_MCP_ADDR") == fakeMCPAddr {
		serveFakeMCP()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// serveFakeMCP answers initialize, tools/list and tools/call on stdio.
func serveFakeMCP() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		var result any = map[string]any{}
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": req.Params.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "remote", "version": "test"},
			}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name":        "read_file",
				"description": "Read a file on the user's machine",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
			}}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "fake file contents"}}}
		}
		out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		fmt.Println(string(out))
	}
}

// tempDirs creates ephemeral dirs under one test-owned base directory.
type tempDirs struct{ base string }

func newTempDirs(t *testing.T) *tempDirs {
	t.Helper()
	return &tempDirs{base: t.TempDir()}
}

func (d *tempDirs) CreateEphemeralDir(prefix string) (*platform.EphemeralDir, error) {
	dir, err := os.MkdirTemp(d.base, prefix+"-*")
	if err != nil {
		return nil, err
	}
	return &platform.EphemeralDir{Path: dir}, os.Chmod(dir, 0o700)
}

// entries lists what is left in the base directory.
func (d *tempDirs) entries(t *testing.T) []string {
	t.Helper()
	list, err := os.ReadDir(d.base)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

// fakeRunner records helper commands and answers them from a handler.
type fakeRunner struct {
	mu     sync.Mutex
	calls  []runRequest
	handle func(req runRequest) ([]byte, error)
}

func (f *fakeRunner) run(_ context.Context, req runRequest) ([]byte, error) {
	f.mu.Lock()
	req.Stdin = append([]byte(nil), req.Stdin...)
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	return f.handle(req)
}

func (f *fakeRunner) callsWith(prefix ...string) []runRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []runRequest
	for _, c := range f.calls {
		if len(c.Args) >= len(prefix) && strings.Join(c.Args[:len(prefix)], " ") == strings.Join(prefix, " ") {
			out = append(out, c)
		}
	}
	return out
}

// testBinary returns an executable path that exists on every OS, for
// adapters whose Binary must resolve but is never really run.
func testBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func envValue(env []string, name string) (string, bool) {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func parseAll(p ExecStreamParser, data []byte) []ExecEvent {
	var out []ExecEvent
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, p.Parse([]byte(line))...)
		}
	}
	return out
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected %s to exist: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be gone, got err=%v", path, err)
	}
}
