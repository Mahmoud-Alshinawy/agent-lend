//go:build !unix && !windows

package platform

import (
	"errors"
	"os/exec"
)

type procTreeState struct{}

func ConfigureProcessGroup(_ *exec.Cmd) {}

func StartProcessTree(cmd *exec.Cmd) (*ProcessTree, error) {
	if cmd == nil {
		return nil, errors.New("cmd must not be nil")
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &ProcessTree{cmd: cmd}, nil
}

func (p *ProcessTree) Terminate() error { return p.Kill() }

func (p *ProcessTree) Kill() error {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

func (p *ProcessTree) Close() error { return nil }
