//go:build unix

package platform

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
)

type procTreeState struct {
	mu   sync.Mutex
	pgid int
}

// ConfigureProcessGroup places cmd into its own process group so all descendants
// can be signaled together.
func ConfigureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// StartProcessTree configures process-group isolation, starts cmd, and returns a handle
// capable of terminating the entire process tree.
func StartProcessTree(cmd *exec.Cmd) (*ProcessTree, error) {
	if cmd == nil {
		return nil, errors.New("cmd must not be nil")
	}
	ConfigureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pgid := cmd.Process.Pid
	if g, err := syscall.Getpgid(cmd.Process.Pid); err == nil && g > 0 {
		pgid = g
	}
	return &ProcessTree{
		cmd:   cmd,
		state: procTreeState{pgid: pgid},
	}, nil
}

// Terminate sends SIGTERM to the entire process group.
func (p *ProcessTree) Terminate() error {
	return p.signal(syscall.SIGTERM)
}

// Kill sends SIGKILL to the entire process group.
func (p *ProcessTree) Kill() error {
	return p.signal(syscall.SIGKILL)
}

// Close clears the tracked process group so subsequent signal calls are safe no-ops.
func (p *ProcessTree) Close() error {
	if p == nil {
		return nil
	}
	p.state.mu.Lock()
	p.state.pgid = 0
	p.state.mu.Unlock()
	return nil
}

func (p *ProcessTree) signal(sig syscall.Signal) error {
	if p == nil {
		return nil
	}
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	pgid := p.state.pgid
	if pgid <= 0 {
		return nil
	}
	if err := syscall.Kill(-pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("signal process group -%d (%v): %w", pgid, sig, err)
	}
	return nil
}
