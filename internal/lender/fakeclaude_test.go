package lender

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// fakeProc is an in-memory Process: the lender writes stdin and reads
// stdout/stderr through pipes, as with a real child.
type fakeProc struct {
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter

	once   sync.Once
	done   chan struct{}
	code   int
	mu     sync.Mutex
	killed bool
}

func newFakeProc() *fakeProc {
	p := &fakeProc{done: make(chan struct{})}
	p.stdinR, p.stdinW = io.Pipe()
	p.stdoutR, p.stdoutW = io.Pipe()
	p.stderrR, p.stderrW = io.Pipe()
	return p
}

func (p *fakeProc) Stdin() io.WriteCloser { return p.stdinW }
func (p *fakeProc) Stdout() io.Reader     { return p.stdoutR }
func (p *fakeProc) Stderr() io.Reader     { return p.stderrR }
func (p *fakeProc) Wait() (int, error) {
	<-p.done
	return p.code, nil
}
func (p *fakeProc) Kill() error {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	p.finish(-1)
	return nil
}
func (p *fakeProc) wasKilled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.killed
}

func (p *fakeProc) finish(code int) {
	p.once.Do(func() {
		p.code = code
		_ = p.stdoutW.Close()
		_ = p.stderrW.Close()
		_ = p.stdinR.Close()
		close(p.done)
	})
}

// fakeTurnRec records one start of the fake claude.
type fakeTurnRec struct {
	Args      []string
	Env       []string
	Prompt    string
	SessionID string
	Resume    bool
	OneShot   bool
}

// fakeClaude stands in for `claude -p --input-format stream-json`. It
// checks the flags and the command guard on every run, keeps conversations
// in CLAUDE_CONFIG_DIR/projects like Claude does, and answers with
// stream-json. Behaviour hooks let tests script rate limits, slow turns and
// failures. It never runs the real claude.
type fakeClaude struct {
	mu         sync.Mutex
	recs       []fakeTurnRec
	violations []string
	started    chan *fakeTurn

	// turn overrides the default echo turn when set.
	turn func(ft *fakeTurn)
	// oneShot answers probes and summaries; default: a summary text.
	oneShot func(ft *fakeTurn)
	// startErr fails every start.
	startErr error
}

func newFakeClaude() *fakeClaude {
	return &fakeClaude{started: make(chan *fakeTurn, 64)}
}

func (fc *fakeClaude) Start(_ context.Context, spec ProcessSpec) (Process, error) {
	if fc.startErr != nil {
		return nil, fc.startErr
	}
	p := newFakeProc()
	ft := &fakeTurn{fc: fc, proc: p, spec: spec, ctrl: make(chan string, 8), lines: make(chan []byte, 8)}
	ft.configDir = envValue(spec.Env, "CLAUDE_CONFIG_DIR")
	ft.rec = fakeTurnRec{Args: spec.Args, Env: spec.Env}
	if v := flagValue(spec.Args, "--session-id"); v != "" {
		ft.rec.SessionID = v
	} else if v := flagValue(spec.Args, "--resume"); v != "" {
		ft.rec.SessionID, ft.rec.Resume = v, true
	} else {
		ft.rec.OneShot = true
	}
	fc.checkFlags(spec.Args)
	go ft.readStdin()
	go ft.run()
	return p, nil
}

func (fc *fakeClaude) checkFlags(args []string) {
	for _, want := range []string{"-p", "--disable-slash-commands", "--strict-mcp-config"} {
		if !slices.Contains(args, want) {
			fc.violate("missing flag " + want)
		}
	}
	if flagValue(args, "--input-format") != "stream-json" || flagValue(args, "--output-format") != "stream-json" {
		fc.violate("not a stream-json run")
	}
}

func (fc *fakeClaude) violate(msg string) {
	fc.mu.Lock()
	fc.violations = append(fc.violations, msg)
	fc.mu.Unlock()
}

func (fc *fakeClaude) records() []fakeTurnRec {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return append([]fakeTurnRec(nil), fc.recs...)
}

func (fc *fakeClaude) reset() {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.recs = nil
}

func (fc *fakeClaude) problems() []string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return append([]string(nil), fc.violations...)
}

// fakeTurn is one run of the fake claude.
type fakeTurn struct {
	fc        *fakeClaude
	proc      *fakeProc
	spec      ProcessSpec
	rec       fakeTurnRec
	configDir string
	lines     chan []byte
	ctrl      chan string // control request subtypes, such as "interrupt"
	wmu       sync.Mutex
}

func (ft *fakeTurn) readStdin() {
	sc := bufio.NewScanner(ft.proc.stdinR)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	defer close(ft.lines)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		var msg struct {
			Type    string `json:"type"`
			Request struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
		}
		if json.Unmarshal(line, &msg) == nil && msg.Type == "control_request" {
			select {
			case ft.ctrl <- msg.Request.Subtype:
			default:
			}
			continue
		}
		ft.lines <- line
	}
}

func (ft *fakeTurn) run() {
	line, ok := <-ft.lines
	if !ok {
		ft.proc.finish(1)
		return
	}
	var msg struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(line, &msg); err != nil || msg.Type != "user" || msg.Message.Role != "user" {
		ft.fc.violate("first stdin line is not a user message: " + string(line))
	}
	ft.rec.Prompt = msg.Message.Content
	// Anything that would read as a command must arrive guarded.
	if trimmed := strings.TrimLeft(ft.rec.Prompt, " \t\r\n"); trimmed != "" && strings.ContainsRune("/!#", rune(trimmed[0])) {
		ft.fc.violate("unguarded command-like prompt: " + ft.rec.Prompt)
	}
	ft.fc.mu.Lock()
	ft.fc.recs = append(ft.fc.recs, ft.rec)
	ft.fc.mu.Unlock()
	select {
	case ft.fc.started <- ft:
	default:
	}

	switch {
	case ft.rec.OneShot && ft.fc.oneShot != nil:
		ft.fc.oneShot(ft)
	case ft.rec.OneShot:
		ft.textReply("## Goal\nfake summary")
		ft.result("success", false, "fake summary", 0.001)
		ft.exit(0)
	case ft.rec.Resume && !ft.hasLog():
		ft.result("error_during_execution", true, "No conversation found with session ID: "+ft.rec.SessionID, 0)
		ft.exit(1)
	case ft.fc.turn != nil:
		ft.fc.turn(ft)
	default:
		ft.echo()
	}
}

// echo is the default turn: it answers "echo: <prompt>".
func (ft *fakeTurn) echo() {
	ft.init()
	reply := "echo: " + unneutralize(ft.rec.Prompt)
	ft.textReply(reply)
	ft.log(reply)
	ft.result("success", false, reply, 0.01)
	ft.exit(0)
}

func (ft *fakeTurn) emit(v any) {
	b, _ := json.Marshal(v)
	ft.wmu.Lock()
	defer ft.wmu.Unlock()
	_, _ = ft.proc.stdoutW.Write(append(b, '\n'))
}

func (ft *fakeTurn) init() {
	ft.emit(map[string]any{"type": "system", "subtype": "init", "session_id": ft.rec.SessionID})
}

func (ft *fakeTurn) textReply(text string) {
	ft.emit(map[string]any{"type": "stream_event", "event": map[string]any{
		"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": text},
	}})
	ft.emit(map[string]any{"type": "assistant", "message": map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
	}})
}

func (ft *fakeTurn) toolUse(name string, input map[string]any) {
	ft.emit(map[string]any{"type": "assistant", "message": map[string]any{
		"content": []any{map[string]any{"type": "tool_use", "name": name, "input": input}},
	}})
}

func (ft *fakeTurn) rateLimit(fiveHour, sevenDay float64, fiveReset, sevenReset time.Time) {
	ft.emit(map[string]any{"type": "rate_limit_event", "rate_limit_info": map[string]any{
		"status": "allowed",
		"unifiedWindows": map[string]any{
			"five_hour": map[string]any{"utilization": fiveHour / 100, "resetsAt": fiveReset.Unix(), "status": "allowed"},
			"seven_day": map[string]any{"utilization": sevenDay / 100, "resetsAt": sevenReset.Unix(), "status": "allowed"},
		},
	}})
}

func (ft *fakeTurn) result(subtype string, isErr bool, text string, cost float64) {
	ft.emit(map[string]any{"type": "result", "subtype": subtype, "is_error": isErr, "result": text, "total_cost_usd": cost})
}

func (ft *fakeTurn) stderr(s string) {
	_, _ = io.WriteString(ft.proc.stderrW, s)
}

// waitStdinClosed waits until the lender closes stdin after the result.
func (ft *fakeTurn) waitStdinClosed() {
	for range ft.lines {
	}
}

func (ft *fakeTurn) exit(code int) {
	ft.waitStdinClosedWithin(2 * time.Second)
	ft.proc.finish(code)
}

func (ft *fakeTurn) waitStdinClosedWithin(d time.Duration) {
	done := make(chan struct{})
	go func() {
		ft.waitStdinClosed()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
	}
}

func (ft *fakeTurn) logPath() string {
	return filepath.Join(ft.configDir, "projects", "-fake", ft.rec.SessionID+".jsonl")
}

func (ft *fakeTurn) hasLog() bool {
	_, err := os.Stat(ft.logPath())
	return err == nil
}

// log appends this turn to the conversation's session log, the way Claude
// keeps it (user text, assistant text, tool calls and tool results).
func (ft *fakeTurn) log(reply string, extra ...map[string]any) {
	_ = os.MkdirAll(filepath.Dir(ft.logPath()), 0o700)
	f, err := os.OpenFile(ft.logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	write := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = f.Write(append(b, '\n'))
	}
	write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": ft.rec.Prompt}})
	for _, e := range extra {
		write(e)
	}
	write(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": reply}}}})
}

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v
		}
	}
	return ""
}

func (fc *fakeClaude) String() string { return fmt.Sprintf("fakeClaude(%d runs)", len(fc.records())) }
