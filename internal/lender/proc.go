package lender

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"sync"

	"github.com/agent-lend/agent-lend/internal/platform"
)

// ProcessSpec describes a headless Claude run. Borrowers never get a
// terminal on the lender: every run talks stream-json over pipes.
type ProcessSpec struct {
	Path string
	Args []string
	Env  []string
	Dir  string
}

// Process is a running headless Claude process tree.
type Process interface {
	Stdin() io.WriteCloser
	Stdout() io.Reader
	Stderr() io.Reader
	// Wait returns the exit code once stdout and stderr have been drained.
	Wait() (int, error)
	// Kill ends the whole process tree.
	Kill() error
}

// ProcessRunner starts headless Claude processes.
type ProcessRunner interface {
	Start(ctx context.Context, spec ProcessSpec) (Process, error)
}

// ExecRunner runs processes with os/exec in their own process group (Unix)
// or a kill-on-close Job Object created suspended (Windows).
type ExecRunner struct{}

type execProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.Reader
	stderr io.Reader
	tree   processTree

	waitOnce sync.Once
	code     int
	err      error
}

// processTree kills a started process and all its descendants.
type processTree interface {
	Kill() error
	Close() error
}

// Start launches spec with piped stdio.
func (ExecRunner) Start(_ context.Context, spec ProcessSpec) (Process, error) {
	if spec.Path == "" {
		return nil, errors.New("process path must not be empty")
	}
	if runtime.GOOS == "windows" {
		path, err := platform.AgentPath(spec.Path)
		if err != nil {
			return nil, err
		}
		spec.Path = path
	}
	cmd := exec.Command(spec.Path, spec.Args...)
	platform.BackgroundCommand(cmd)
	cmd.Dir = spec.Dir
	cmd.Env = platform.AgentEnv(spec.Env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	tree, err := startProcessTree(cmd)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Path, err)
	}
	return &execProcess{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr, tree: tree}, nil
}

func (p *execProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *execProcess) Stdout() io.Reader     { return p.stdout }
func (p *execProcess) Stderr() io.Reader     { return p.stderr }

func (p *execProcess) Wait() (int, error) {
	p.waitOnce.Do(func() {
		err := p.cmd.Wait()
		_ = p.tree.Close()
		var exitErr *exec.ExitError
		switch {
		case errors.As(err, &exitErr):
			p.code = exitErr.ExitCode()
		case err != nil:
			p.code, p.err = -1, err
		default:
			p.code = p.cmd.ProcessState.ExitCode()
		}
	})
	return p.code, p.err
}

func (p *execProcess) Kill() error { return p.tree.Kill() }
