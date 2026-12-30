// Package e2e drives a real lender daemon and borrower client over loopback
// TLS 1.3 + Yamux. Claude is replaced by a scripted PTY process and every
// approval dialog by a fake, so no test launches claude or shows a window.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// helperEnv selects a helper role when the test binary re-executes itself
// as the `_mcp-bridge` or `_statusline` program Claude would spawn.
const helperEnv = "AGENT_LEND_E2E_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "mcp-bridge" {
		if err := lender.RunMCPBridge(context.Background(), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// helperCommand runs a helper role with the environment the lender gave
// Claude. bin is the agent-lend binary, or "" to re-execute this test binary.
func helperCommand(ctx context.Context, bin, role string, env []string) *exec.Cmd {
	var cmd *exec.Cmd
	if bin == "" {
		cmd = exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
		env = append(env, helperEnv+"="+role)
	} else {
		cmd = exec.CommandContext(ctx, bin, "_"+role)
	}
	cmd.Env = env
	return cmd
}

// fakePlatform approves (or denies) lease requests without a dialog and
// tracks every ephemeral directory so tests can check they are wiped.
type fakePlatform struct {
	base    string
	approve bool

	mu       sync.Mutex
	requests []platform.ApprovalRequest
	dirs     []string
}

func (p *fakePlatform) RequestApproval(_ context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.approve {
		return platform.ApprovalResult{Outcome: platform.ApprovedOnce, Backend: "fake"}, nil
	}
	return platform.ApprovalResult{Outcome: platform.Denied, Backend: "fake"}, nil
}

func (p *fakePlatform) Notify(context.Context, platform.Notification) error { return nil }

func (p *fakePlatform) CreateEphemeralDir(prefix string) (*platform.EphemeralDir, error) {
	if err := os.MkdirAll(p.base, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(p.base, prefix)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.dirs = append(p.dirs, dir)
	p.mu.Unlock()
	return &platform.EphemeralDir{Path: dir}, nil
}

func (p *fakePlatform) lastRequest() platform.ApprovalRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		return platform.ApprovalRequest{}
	}
	return p.requests[len(p.requests)-1]
}

func (p *fakePlatform) createdDirs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.dirs...)
}

// fakeApprover stands in for the borrower's native approval dialog.
type fakeApprover struct {
	mu     sync.Mutex
	bodies []string
}

func (a *fakeApprover) RequestApproval(_ context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	a.mu.Lock()
	a.bodies = append(a.bodies, req.Body)
	a.mu.Unlock()
	return platform.ApprovalResult{Outcome: platform.ApprovedOnce, Backend: "fake"}, nil
}

func (a *fakeApprover) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.bodies)
}

// claudeScript is what the mock Claude does once started.
type claudeScript struct {
	// helperBin runs the MCP bridge and status line ("" = this test binary).
	helperBin string
	// readFile is read through the borrower's remote MCP tools at startup.
	readFile string
	// runArgv, if set, is executed through run_command at startup.
	runArgv []string
	// statusLine is sent through the status line helper at startup.
	statusLine string
}

// mockRunner starts scripted Claude processes instead of the real CLI.
type mockRunner struct {
	script claudeScript

	mu    sync.Mutex
	procs []*mockProc
}

func (r *mockRunner) Start(_ context.Context, spec lender.ProcessSpec) (lender.Process, error) {
	p := newMockProc(spec)
	r.mu.Lock()
	r.procs = append(r.procs, p)
	r.mu.Unlock()
	go p.run(r.script)
	return p, nil
}

func (r *mockRunner) started() []*mockProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*mockProc(nil), r.procs...)
}

// mockProc is a fake pipe-based Claude process speaking stream-json.
type mockProc struct {
	spec lender.ProcessSpec
	ctx  context.Context
	stop context.CancelFunc

	inR, outR, errR *io.PipeReader
	inW, outW, errW *io.PipeWriter

	done     chan struct{}
	exitOnce sync.Once
	code     int
}

func newMockProc(spec lender.ProcessSpec) *mockProc {
	ctx, cancel := context.WithCancel(context.Background())
	p := &mockProc{spec: spec, ctx: ctx, stop: cancel, done: make(chan struct{})}
	p.inR, p.inW = io.Pipe()
	p.outR, p.outW = io.Pipe()
	p.errR, p.errW = io.Pipe()
	return p
}

func (p *mockProc) Stdin() io.WriteCloser { return p.inW }
func (p *mockProc) Stdout() io.Reader     { return p.outR }
func (p *mockProc) Stderr() io.Reader     { return p.errR }

func (p *mockProc) Wait() (int, error) {
	<-p.done
	return p.code, nil
}

func (p *mockProc) Kill() error { p.exit(137); return nil }

func (p *mockProc) exit(code int) {
	p.exitOnce.Do(func() {
		p.code = code
		p.stop()
		_ = p.outW.Close()
		_ = p.errW.Close()
		_ = p.inR.Close()
		close(p.done)
	})
}

func (p *mockProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *mockProc) emit(v any) {
	b, _ := json.Marshal(v)
	_, _ = p.outW.Write(append(b, '\n'))
}

func (p *mockProc) emitText(text string) {
	p.emit(map[string]any{
		"type": "stream_event",
		"event": map[string]any{
			"type":  "content_block_delta",
			"delta": map[string]any{"type": "text_delta", "text": text},
		},
	})
}

func (p *mockProc) isOneShot() bool {
	for _, kv := range p.spec.Env {
		if strings.HasPrefix(kv, "AGENT_LEND_MCP_ADDR=") {
			return false
		}
	}
	return true
}

func (p *mockProc) run(s claudeScript) {
	// Read the user prompt line from stdin.
	sc := bufio.NewScanner(p.inR)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	var prompt string
	if sc.Scan() {
		var msg struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) == nil {
			prompt = msg.Message.Content
		}
	}

	p.emit(map[string]any{"type": "system", "subtype": "init", "session_id": "mock-sess"})

	if p.isOneShot() {
		now := time.Now().UTC()
		p.emit(map[string]any{
			"type": "rate_limit_event",
			"rate_limit_info": map[string]any{
				"unifiedWindows": map[string]any{
					"five_hour": map[string]any{"utilization": 0.10, "resetsAt": now.Add(4 * time.Hour).Unix()},
					"seven_day": map[string]any{"utilization": 0.20, "resetsAt": now.Add(72 * time.Hour).Unix()},
				},
			},
		})
		p.emitText("ok")
		p.emit(map[string]any{"type": "result", "subtype": "success", "total_cost_usd": 0.001})
		p.exit(0)
		return
	}

	// A hostile remote tries to read the clipboard and retitle the window.
	p.emitText("\x1b]52;c;?\x07\x1b]2;pwned\x07\x1b[32mclaude-mock ready\x1b[0m\n")

	if s.readFile != "" && (strings.Contains(prompt, "run-tools") || strings.Contains(prompt, "summarize")) {
		calls := []toolCall{{"read_file", map[string]any{"path": s.readFile}}}
		if len(s.runArgv) > 0 {
			calls = append(calls, toolCall{"run_command", map[string]any{"argv": s.runArgv}})
		}
		results, err := callTools(p.ctx, helperCommand(p.ctx, s.helperBin, "mcp-bridge", p.spec.Env), calls)
		if err != nil {
			p.emitText("TOOL-ERROR:" + err.Error() + "\n")
		}
		for _, r := range results {
			p.emitText("TOOL:" + r + "\n")
		}
	}

	p.emitText("echo:" + prompt + "\n")
	p.emit(map[string]any{"type": "result", "subtype": "success", "total_cost_usd": 0.25})
	p.exit(0)
}

func scanCR(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

type toolCall struct {
	name string
	args map[string]any
}

// callTools speaks newline-delimited JSON-RPC MCP through the bridge, like
// Claude does, and returns each tool's text result.
func callTools(ctx context.Context, cmd *exec.Cmd, calls []toolCall) ([]string, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	dec := json.NewDecoder(stdout)
	enc := json.NewEncoder(stdin)
	next := 0
	request := func(method string, params any) (json.RawMessage, error) {
		next++
		id := next
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			return nil, err
		}
		for {
			var msg struct {
				ID     *int            `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := dec.Decode(&msg); err != nil {
				return nil, fmt.Errorf("%s: %w (bridge stderr: %s)", method, err, stderr.String())
			}
			if msg.ID == nil || *msg.ID != id {
				continue // notification
			}
			if msg.Error != nil {
				return nil, errors.New(msg.Error.Message)
			}
			return msg.Result, nil
		}
	}

	if _, err := request("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "claude-mock", "version": "0"},
	}); err != nil {
		return nil, err
	}
	if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return nil, err
	}

	var out []string
	for _, c := range calls {
		raw, err := request("tools/call", map[string]any{"name": c.name, "arguments": c.args})
		if err != nil {
			return out, err
		}
		var res struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return out, err
		}
		var text strings.Builder
		for _, part := range res.Content {
			text.WriteString(part.Text)
		}
		if res.IsError {
			return out, fmt.Errorf("%s failed: %s", c.name, text.String())
		}
		out = append(out, strings.ReplaceAll(strings.TrimSpace(text.String()), "\n", " "))
	}
	return out, nil
}

// pipeTerminal is a borrower terminal backed by pipes.
type pipeTerminal struct {
	in  *io.PipeReader
	key *io.PipeWriter

	mu  sync.Mutex
	out bytes.Buffer
}

func newPipeTerminal() *pipeTerminal {
	r, w := io.Pipe()
	return &pipeTerminal{in: r, key: w}
}

func (t *pipeTerminal) Read(p []byte) (int, error) { return t.in.Read(p) }

func (t *pipeTerminal) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.out.Write(p)
}

func (t *pipeTerminal) IsTerminal() bool               { return false }
func (t *pipeTerminal) Size() (uint16, uint16)         { return 120, 40 }
func (t *pipeTerminal) MakeRaw() (func() error, error) { return func() error { return nil }, nil }
func (t *pipeTerminal) Env(key string) string {
	return map[string]string{"TERM": "xterm-256color"}[key]
}
func (t *pipeTerminal) Resizes(ctx context.Context) <-chan struct{} { return closedOnDone(ctx) }

func closedOnDone(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch
}

func (t *pipeTerminal) screen() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.out.String()
}

func (t *pipeTerminal) typeKeys(tb testing.TB, s string) {
	tb.Helper()
	if _, err := io.WriteString(t.key, s); err != nil {
		tb.Fatalf("type %q: %v", s, err)
	}
}

// waitFor polls cond until it holds or the timeout passes.
func waitFor(tb testing.TB, what string, timeout time.Duration, cond func() bool) {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			tb.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// checkNoGoroutineLeak waits for the goroutine count to fall back to base.
func checkNoGoroutineLeak(tb testing.TB, base int) {
	tb.Helper()
	if runtime.GOOS == "windows" {
		base++ // go-winio keeps one goroutine for pipes until the process exits.
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= base {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			buf = buf[:runtime.Stack(buf, true)]
			tb.Fatalf("goroutines: %d now, %d at start\n%s", n, base, buf)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// shortTempDir keeps Unix socket paths under the sun_path limit.
func shortTempDir(tb testing.TB) string {
	tb.Helper()
	dir, err := os.MkdirTemp("", "al-e2e-")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// sidePaths lays out paths the way XDG resolution would for root.
func sidePaths(root string) config.Paths {
	return config.Paths{
		ConfigDir: filepath.Join(root, "config", config.AppName),
		DataDir:   filepath.Join(root, "data", config.AppName),
	}
}

// statusPayload renders a Claude Code statusLine JSON payload.
func statusPayload(fiveHourPct float64, fiveHourReset time.Time, weeklyPct float64, weeklyReset time.Time, costUSD float64) string {
	b, _ := json.Marshal(map[string]any{
		"session_id": "claude-session",
		"cost":       map[string]any{"total_cost_usd": costUSD},
		"rate_limits": map[string]any{
			"five_hour": map[string]any{"utilization": fiveHourPct, "resets_at": fiveHourReset.UTC().Format(time.RFC3339)},
			"seven_day": map[string]any{"utilization": weeklyPct, "resets_at": weeklyReset.UTC().Format(time.RFC3339)},
		},
	})
	return string(b)
}

func statusSample(fiveHourPct float64, fiveHourReset time.Time, weeklyPct float64, weeklyReset time.Time) lender.StatusLinePayload {
	var p lender.StatusLinePayload
	_ = json.Unmarshal([]byte(statusPayload(fiveHourPct, fiveHourReset, weeklyPct, weeklyReset, 0)), &p)
	return p
}
