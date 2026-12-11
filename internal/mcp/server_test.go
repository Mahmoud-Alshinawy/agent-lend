package mcp

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

type fakeApprover struct {
	mu       sync.Mutex
	outcome  platform.ApprovalOutcome
	requests []platform.ApprovalRequest
}

func (f *fakeApprover) RequestApproval(_ context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	return platform.ApprovalResult{Outcome: f.outcome}, nil
}

func (f *fakeApprover) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

type fixture struct {
	home     string
	project  string
	approver *fakeApprover
	server   *Server
	client   *mcp.ClientSession

	progressMu sync.Mutex
	progress   []*mcp.ProgressNotificationParams
}

type fixtureOpts struct {
	mode           gate.Mode
	outcome        platform.ApprovalOutcome
	allowHome      bool
	allowLocalhost bool
	server         Options
}

// newFixture builds a fake home with a project and secrets, a gate over it, and an
// MCP client connected to the server through in-memory transports.
func newFixture(t *testing.T, o fixtureOpts) *fixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{
		home:     filepath.Join(base, "home"),
		project:  filepath.Join(base, "home", "proj"),
		approver: &fakeApprover{outcome: o.outcome},
	}
	mustMkdir(t, f.project)
	mustMkdir(t, filepath.Join(f.home, ".ssh"))
	mustWrite(t, filepath.Join(f.home, ".ssh", "id_ed25519"), "PRIVATE KEY needle\n")

	if o.mode == "" {
		o.mode = gate.ModeAuto
	}
	cfg := gate.Config{
		ProjectDir:          f.project,
		Mode:                o.mode,
		Approver:            f.approver,
		AuditLogPath:        filepath.Join(base, "audit.log"),
		AllowLocalhostFetch: o.allowLocalhost,
		HomeDir:             f.home,
		AppPaths:            &config.Paths{ConfigDir: filepath.Join(f.home, ".config", "agent-lend"), DataDir: filepath.Join(f.home, ".local", "share", "agent-lend")},
	}
	if o.allowHome {
		cfg.AllowDirs = []string{f.home}
	}
	g, err := gate.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })

	o.server.disableRipgrep = o.server.disableRipgrep || os.Getenv("AGENT_LEND_TEST_NO_RG") != ""
	srv, err := New(g, o.server)
	if err != nil {
		t.Fatal(err)
	}
	f.server = srv
	t.Cleanup(func() { _ = srv.Close() })

	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.mcp.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			f.progressMu.Lock()
			f.progress = append(f.progress, req.Params)
			f.progressMu.Unlock()
		},
	})
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	f.client = cs
	return f
}

func (f *fixture) call(t *testing.T, name string, args map[string]any) (string, bool) {
	t.Helper()
	return f.callCtx(t, context.Background(), name, args)
}

func (f *fixture) callCtx(t *testing.T, ctx context.Context, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := f.client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return resultText(res), res.IsError
}

func resultText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestListToolsAndAnnotations(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureOpts{})
	res, err := f.client.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*mcp.Tool{}
	var names []string
	for _, tool := range res.Tools {
		byName[tool.Name] = tool
		names = append(names, tool.Name)
	}
	want := protocol.CanonicalRemoteTools()
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}

	readOnly := []string{protocol.ToolReadFile, protocol.ToolListDirectory, protocol.ToolGlob, protocol.ToolGrep, protocol.ToolReadCommandOutput, protocol.ToolWebFetch}
	for _, n := range readOnly {
		if a := byName[n].Annotations; a == nil || !a.ReadOnlyHint {
			t.Errorf("%s should be read-only", n)
		}
	}
	destructive := []string{protocol.ToolEditFile, protocol.ToolWriteFile, protocol.ToolRunCommand, protocol.ToolStartCommand, protocol.ToolStopCommand}
	for _, n := range destructive {
		a := byName[n].Annotations
		if a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
			t.Errorf("%s should be destructive", n)
		}
	}
	for _, n := range []string{protocol.ToolWriteFile, protocol.ToolStopCommand, protocol.ToolReadFile} {
		if !byName[n].Annotations.IdempotentHint {
			t.Errorf("%s should be idempotent", n)
		}
	}
	if byName[protocol.ToolEditFile].Annotations.IdempotentHint {
		t.Error("edit_file must not be idempotent")
	}
}

func TestServeOverStream(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureOpts{})
	serverConn, clientConn := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.server.Serve(ctx, serverConn) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "lender", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.IOTransport{Reader: clientConn, Writer: clientConn}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cs.ListTools(ctx, nil)
	if err != nil || len(res.Tools) != len(protocol.CanonicalRemoteTools()) {
		t.Fatalf("ListTools = %v, %v", res, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	_ = cs.Close()
}

func TestNewRequiresGate(t *testing.T) {
	t.Parallel()
	if _, err := New(nil, Options{}); err == nil {
		t.Fatal("expected error")
	}
}
