package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	maxCommandTimeout  = 10 * time.Minute
	outputBufferBytes  = 1 << 20
	maxResultOutput    = 30 << 10
	maxReadOutputBytes = 50 << 10
	stopGracePeriod    = 3 * time.Second
	maxRetainedJobs    = 64
)

type commandInput struct {
	Command        string   `json:"command,omitempty" jsonschema:"shell command line (bash on Linux/macOS, PowerShell on Windows); mutually exclusive with argv"`
	Argv           []string `json:"argv,omitempty" jsonschema:"program and arguments executed directly without a shell; mutually exclusive with command"`
	Cwd            string   `json:"cwd,omitempty" jsonschema:"working directory (default: project directory)"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty" jsonschema:"run_command only: kill the command after this many seconds (default 60, max 600)"`
}

type jobIDInput struct {
	JobID string `json:"job_id" jsonschema:"job id returned by start_command"`
}

func (s *Server) registerExecTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: protocol.ToolRunCommand,
		Description: "Run a command on the borrower's machine and wait for it to finish (default timeout 60s). " +
			"Returns exit code, stdout and stderr. The borrower may be asked to approve the command. " +
			"Use start_command for servers, watchers or anything long-running.",
		Annotations: &mcp.ToolAnnotations{Title: "Run command", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, s.runCommand)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: protocol.ToolStartCommand,
		Description: "Start a long-running command in the background and return a job_id. Poll it with " +
			"read_command_output and end it with stop_command. The borrower may be asked to approve the command.",
		Annotations: &mcp.ToolAnnotations{Title: "Start background command", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	}, s.startCommand)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        protocol.ToolReadCommandOutput,
		Description: "Return stdout/stderr a background job produced since the last read, plus whether it is still running and its exit code.",
		Annotations: &mcp.ToolAnnotations{Title: "Read command output", ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.readCommandOutput)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        protocol.ToolStopCommand,
		Description: "Stop a background job and every process it started.",
		Annotations: &mcp.ToolAnnotations{Title: "Stop command", DestructiveHint: boolPtr(true), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.stopCommand)
}

func (s *Server) checkCommand(ctx context.Context, tool string, in commandInput) (gate.CommandRequest, error) {
	hasCmd := strings.TrimSpace(in.Command) != ""
	if hasCmd == (len(in.Argv) > 0) {
		return gate.CommandRequest{}, errors.New("provide exactly one of command (a shell string) or argv (a program and its arguments)")
	}
	if len(in.Argv) > 0 && strings.TrimSpace(in.Argv[0]) == "" {
		return gate.CommandRequest{}, errors.New("argv[0] must name a program")
	}
	req := gate.CommandRequest{Command: in.Command, Argv: in.Argv, Cwd: in.Cwd}
	rp, err := s.gate.CheckCommand(ctx, tool, req)
	if err != nil {
		return gate.CommandRequest{}, toolError(err)
	}
	if info, err := rp.Root.Stat(rp.RelPath); err != nil || !info.IsDir() {
		return gate.CommandRequest{}, fmt.Errorf("working directory %s does not exist or is not a directory", rp.AbsPath)
	}
	req.Cwd = rp.AbsPath
	return req, nil
}

func (s *Server) runCommand(ctx context.Context, req *mcp.CallToolRequest, in commandInput) (*mcp.CallToolResult, any, error) {
	timeout := s.opts.CommandTimeout
	if in.TimeoutSeconds > 0 {
		timeout = min(time.Duration(in.TimeoutSeconds)*time.Second, maxCommandTimeout)
	}
	cmdReq, err := s.checkCommand(ctx, protocol.ToolRunCommand, in)
	if err != nil {
		return nil, nil, err
	}
	j, err := s.jobs.start(cmdReq, false)
	if err != nil {
		return nil, nil, err
	}
	defer s.jobs.remove(j.id)

	var token any
	if req != nil && req.Params != nil {
		token = req.Params.GetProgressToken()
	}
	ticker := time.NewTicker(s.opts.ProgressInterval)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var stopReason string
wait:
	for {
		select {
		case <-j.done:
			break wait
		case <-ticker.C:
			if token != nil && req.Session != nil {
				elapsed := time.Since(j.started).Round(time.Second)
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
					ProgressToken: token,
					Progress:      elapsed.Seconds(),
					Message:       fmt.Sprintf("still running after %s", elapsed),
				})
			}
		case <-timer.C:
			stopReason = fmt.Sprintf("timed out after %s and was killed", timeout)
			j.kill()
			<-j.done
			break wait
		case <-ctx.Done():
			j.kill()
			<-j.done
			return nil, nil, ctx.Err()
		}
	}

	var out strings.Builder
	if stopReason != "" {
		fmt.Fprintf(&out, "Command %s. Use start_command for long-running work.\n", stopReason)
	} else {
		fmt.Fprintf(&out, "Exit code: %d\n", j.exitCode())
	}
	writeStream(&out, "stdout", j.stdout.tail(maxResultOutput))
	writeStream(&out, "stderr", j.stderr.tail(maxResultOutput))
	return textResult(out.String()), nil, nil
}

func (s *Server) startCommand(ctx context.Context, _ *mcp.CallToolRequest, in commandInput) (*mcp.CallToolResult, any, error) {
	cmdReq, err := s.checkCommand(ctx, protocol.ToolStartCommand, in)
	if err != nil {
		return nil, nil, err
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	j, err := s.jobs.start(cmdReq, true)
	if err != nil {
		return nil, nil, err
	}
	return textResult(fmt.Sprintf("Started job_id %s in %s.\nUse read_command_output to see its output and stop_command to end it.", j.id, cmdReq.Cwd)), nil, nil
}

func (s *Server) readCommandOutput(_ context.Context, _ *mcp.CallToolRequest, in jobIDInput) (*mcp.CallToolResult, any, error) {
	j, err := s.jobs.get(in.JobID)
	if err != nil {
		return nil, nil, err
	}
	var out strings.Builder
	out.WriteString(j.statusLine() + "\n")
	writeStream(&out, "stdout", j.readNew(j.stdout, &j.stdoutPos))
	writeStream(&out, "stderr", j.readNew(j.stderr, &j.stderrPos))
	return textResult(out.String()), nil, nil
}

func (s *Server) stopCommand(_ context.Context, _ *mcp.CallToolRequest, in jobIDInput) (*mcp.CallToolResult, any, error) {
	j, err := s.jobs.get(in.JobID)
	if err != nil {
		return nil, nil, err
	}
	j.stop()
	var out strings.Builder
	out.WriteString(j.statusLine() + "\n")
	writeStream(&out, "stdout", j.readNew(j.stdout, &j.stdoutPos))
	writeStream(&out, "stderr", j.readNew(j.stderr, &j.stderrPos))
	return textResult(out.String()), nil, nil
}

func writeStream(out *strings.Builder, name string, data streamChunk) {
	if len(data.text) == 0 && data.dropped == 0 {
		return
	}
	fmt.Fprintf(out, "--- %s ---\n", name)
	if data.dropped > 0 {
		fmt.Fprintf(out, "[%d earlier bytes not shown]\n", data.dropped)
	}
	out.WriteString(data.text)
	if !strings.HasSuffix(data.text, "\n") {
		out.WriteString("\n")
	}
	if data.more {
		out.WriteString("[more output available; call read_command_output again]\n")
	}
}

// jobManager tracks every process the server started so they can be listed,
// polled and torn down when the session ends.
type jobManager struct {
	mu      sync.Mutex
	closed  bool
	maxJobs int
	nextID  int
	jobs    map[string]*job
}

func newJobManager(maxJobs int) *jobManager {
	return &jobManager{maxJobs: maxJobs, jobs: make(map[string]*job)}
}

func (m *jobManager) start(req gate.CommandRequest, background bool) (*job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("session closed; cannot start new commands")
	}
	running := 0
	for _, j := range m.jobs {
		if j.running() {
			running++
		}
	}
	if running >= m.maxJobs {
		return nil, fmt.Errorf("too many running commands (%d); stop a background job first", running)
	}
	m.pruneLocked()

	m.nextID++
	id := fmt.Sprintf("job-%d", m.nextID)
	j, err := startJob(id, req)
	if err != nil {
		return nil, fmt.Errorf("start command: %w", err)
	}
	j.background = background
	m.jobs[id] = j
	return j, nil
}

// pruneLocked drops the oldest finished background jobs beyond maxRetainedJobs.
func (m *jobManager) pruneLocked() {
	var finished []*job
	for _, j := range m.jobs {
		if !j.running() {
			finished = append(finished, j)
		}
	}
	if len(finished) < maxRetainedJobs {
		return
	}
	sort.Slice(finished, func(a, b int) bool { return finished[a].started.Before(finished[b].started) })
	for _, j := range finished[:len(finished)-maxRetainedJobs+1] {
		delete(m.jobs, j.id)
	}
}

func (m *jobManager) get(id string) (*job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || !j.background {
		return nil, fmt.Errorf("unknown job_id %q; it may have been stopped and pruned", id)
	}
	return j, nil
}

func (m *jobManager) remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.jobs, id)
}

func (m *jobManager) stopAll() {
	m.mu.Lock()
	m.closed = true
	all := make([]*job, 0, len(m.jobs))
	for _, j := range m.jobs {
		all = append(all, j)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, j := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j.stop()
		}()
	}
	wg.Wait()
}

type job struct {
	id         string
	display    string
	started    time.Time
	background bool
	tree       *platform.ProcessTree
	stdout     *outputBuffer
	stderr     *outputBuffer
	done       chan struct{}

	mu        sync.Mutex
	code      int
	killed    bool
	waitErr   error
	stdoutPos int64
	stderrPos int64
}

func startJob(id string, req gate.CommandRequest) (*job, error) {
	cmd := buildCmd(req)
	cmd.Dir = req.Cwd
	cmd.Env = os.Environ()
	j := &job{
		id:      id,
		display: req.Display(),
		stdout:  newOutputBuffer(outputBufferBytes),
		stderr:  newOutputBuffer(outputBufferBytes),
		done:    make(chan struct{}),
	}
	cmd.Stdout = j.stdout
	cmd.Stderr = j.stderr
	// Background grandchildren may hold the output pipes open after the leader exits.
	cmd.WaitDelay = 2 * time.Second

	tree, err := platform.StartProcessTree(cmd)
	if err != nil {
		return nil, err
	}
	j.tree = tree
	j.started = time.Now()
	go func() {
		err := cmd.Wait()
		// Reap anything the command left running in its process group / job object.
		_ = tree.Kill()
		_ = tree.Close()
		j.mu.Lock()
		j.waitErr = err
		j.code = -1
		if cmd.ProcessState != nil {
			j.code = cmd.ProcessState.ExitCode()
		}
		j.mu.Unlock()
		close(j.done)
	}()
	return j, nil
}

// buildCmd runs shell strings through bash (or sh) on Unix and PowerShell on Windows;
// argv requests execute the program directly.
func buildCmd(req gate.CommandRequest) *exec.Cmd {
	if len(req.Argv) > 0 {
		return exec.Command(req.Argv[0], req.Argv[1:]...)
	}
	if runtime.GOOS == "windows" {
		return exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", req.Command)
	}
	shell := "/bin/sh"
	if p, err := exec.LookPath("bash"); err == nil {
		shell = p
	}
	return exec.Command(shell, "-c", req.Command)
}

func (j *job) running() bool {
	select {
	case <-j.done:
		return false
	default:
		return true
	}
}

func (j *job) exitCode() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.code
}

func (j *job) kill() {
	j.mu.Lock()
	j.killed = true
	j.mu.Unlock()
	_ = j.tree.Kill()
}

// stop asks the process tree to exit, then kills it after a grace period.
func (j *job) stop() {
	if !j.running() {
		return
	}
	j.mu.Lock()
	j.killed = true
	j.mu.Unlock()
	_ = j.tree.Terminate()
	select {
	case <-j.done:
	case <-time.After(stopGracePeriod):
		_ = j.tree.Kill()
		<-j.done
	}
}

func (j *job) statusLine() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch {
	case j.running():
		return fmt.Sprintf("Job %s is running (started %s ago): %s", j.id, time.Since(j.started).Round(time.Second), j.display)
	case j.killed:
		return fmt.Sprintf("Job %s was stopped (exit code %d): %s", j.id, j.code, j.display)
	default:
		return fmt.Sprintf("Job %s exited with code %d: %s", j.id, j.code, j.display)
	}
}

func (j *job) readNew(b *outputBuffer, pos *int64) streamChunk {
	j.mu.Lock()
	defer j.mu.Unlock()
	chunk, next := b.readFrom(*pos, maxReadOutputBytes)
	*pos = next
	return chunk
}

type streamChunk struct {
	text    string
	dropped int64
	more    bool
}

// outputBuffer keeps the most recent output of a stream and tracks absolute offsets
// so readers can resume where they stopped.
type outputBuffer struct {
	mu    sync.Mutex
	buf   []byte
	start int64
	limit int
}

func newOutputBuffer(limit int) *outputBuffer {
	return &outputBuffer{limit: limit}
}

func (b *outputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	// Compact only once the buffer doubles so steady-state writes stay amortized O(len(p)).
	if len(b.buf) > 2*b.limit {
		over := len(b.buf) - b.limit
		b.buf = append(b.buf[:0:0], b.buf[over:]...)
		b.start += int64(over)
	}
	return len(p), nil
}

// readFrom returns up to maxBytes starting at absolute offset off and the offset to resume from.
func (b *outputBuffer) readFrom(off int64, maxBytes int) (streamChunk, int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var c streamChunk
	if off < b.start {
		c.dropped = b.start - off
		off = b.start
	}
	end := b.start + int64(len(b.buf))
	stop := min(end, off+int64(maxBytes))
	c.text = string(b.buf[off-b.start : stop-b.start])
	c.more = stop < end
	return c, stop
}

// tail returns the last maxBytes of retained output.
func (b *outputBuffer) tail(maxBytes int) streamChunk {
	b.mu.Lock()
	defer b.mu.Unlock()
	end := b.start + int64(len(b.buf))
	from := max(end-int64(maxBytes), 0)
	var c streamChunk
	if from < b.start {
		from = b.start
	}
	c.dropped = from
	c.text = string(b.buf[from-b.start:])
	return c
}
