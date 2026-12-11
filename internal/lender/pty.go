package lender

import (
	"context"
	"io"
)

// ProcessSpec describes a process to spawn inside a PTY.
type ProcessSpec struct {
	Path string
	Args []string
	Env  []string
	Dir  string
	Cols uint16
	Rows uint16
}

// PTYProcess represents a running child process attached to a pseudo-terminal.
type PTYProcess interface {
	io.ReadWriteCloser
	Resize(cols, rows uint16) error
	Wait() (int, error)
	Terminate() error
	Kill() error
}

// PTYRunner spawns PTYProcess instances.
type PTYRunner interface {
	Start(ctx context.Context, spec ProcessSpec) (PTYProcess, error)
}

// DefaultPTYRunner uses github.com/aymanbagabas/go-pty with OS-specific process-tree isolation.
type DefaultPTYRunner struct{}

// Start spawns spec attached to a cross-platform pseudo-terminal.
func (DefaultPTYRunner) Start(ctx context.Context, spec ProcessSpec) (PTYProcess, error) {
	return startPlatformPTY(ctx, spec)
}

func normalizePTYSize(cols, rows uint16) (uint16, uint16) {
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	return cols, rows
}
