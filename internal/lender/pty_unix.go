//go:build unix

package lender

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"

	pty "github.com/aymanbagabas/go-pty"
)

type unixPTYProcess struct {
	ptmx pty.Pty
	cmd  *pty.Cmd

	mu       sync.Mutex
	pgid     int
	closed   bool
	waitOnce sync.Once
	exitCode int
	waitErr  error
}

func startPlatformPTY(ctx context.Context, spec ProcessSpec) (PTYProcess, error) {
	if spec.Path == "" {
		return nil, errors.New("pty command path must not be empty")
	}

	ptmx, err := pty.New()
	if err != nil {
		return nil, fmt.Errorf("open pty: %w", err)
	}

	cols, rows := normalizePTYSize(spec.Cols, spec.Rows)
	_ = ptmx.Resize(int(cols), int(rows))

	cmd := ptmx.CommandContext(ctx, spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	// go-pty sets Setsid=true and Setctty=true on Unix, which creates a new
	// session and process group led by the child (pgid == pid).

	if err := cmd.Start(); err != nil {
		_ = ptmx.Close()
		return nil, fmt.Errorf("start pty command %q: %w", spec.Path, err)
	}

	pgid := cmd.Process.Pid
	if g, err := syscall.Getpgid(cmd.Process.Pid); err == nil && g > 0 {
		pgid = g
	}

	return &unixPTYProcess{
		ptmx: ptmx,
		cmd:  cmd,
		pgid: pgid,
	}, nil
}

func (p *unixPTYProcess) Read(b []byte) (int, error)  { return p.ptmx.Read(b) }
func (p *unixPTYProcess) Write(b []byte) (int, error) { return p.ptmx.Write(b) }

func (p *unixPTYProcess) Resize(cols, rows uint16) error {
	cols, rows = normalizePTYSize(cols, rows)
	return p.ptmx.Resize(int(cols), int(rows))
}

func (p *unixPTYProcess) Wait() (int, error) {
	p.waitOnce.Do(func() {
		err := p.cmd.Wait()
		p.mu.Lock()
		p.pgid = 0
		p.mu.Unlock()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				p.exitCode = exitErr.ExitCode()
				p.waitErr = err
				return
			}
			p.exitCode = -1
			p.waitErr = err
			return
		}
		if p.cmd.ProcessState != nil {
			p.exitCode = p.cmd.ProcessState.ExitCode()
		}
	})
	return p.exitCode, p.waitErr
}

func (p *unixPTYProcess) Terminate() error {
	return p.signalGroup(syscall.SIGTERM)
}

func (p *unixPTYProcess) Kill() error {
	return p.signalGroup(syscall.SIGKILL)
}

func (p *unixPTYProcess) signalGroup(sig syscall.Signal) error {
	p.mu.Lock()
	pgid := p.pgid
	p.mu.Unlock()
	if pgid <= 0 {
		return nil
	}
	if err := syscall.Kill(-pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("signal pty process group -%d (%v): %w", pgid, sig, err)
	}
	return nil
}

func (p *unixPTYProcess) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	return p.ptmx.Close()
}
