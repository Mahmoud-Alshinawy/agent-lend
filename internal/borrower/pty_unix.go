//go:build unix

package borrower

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

type unixPTY struct {
	f   *os.File
	cmd *exec.Cmd
}

func startPlatformPTY(path string, args, env []string, dir string, cols, rows int) (childPTY, error) {
	cmd := exec.Command(path, args...)
	cmd.Env = env
	cmd.Dir = dir
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return nil, err
	}
	// The PTY library calls Fd during setup, putting the master in
	// blocking mode. Restore polling so Close interrupts both directions.
	if err := unix.SetNonblock(int(f.Fd()), true); err != nil {
		_ = f.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	return &unixPTY{f: f, cmd: cmd}, nil
}

func (p *unixPTY) Read(b []byte) (int, error)  { return p.f.Read(b) }
func (p *unixPTY) Write(b []byte) (int, error) { return p.f.Write(b) }

func (p *unixPTY) Resize(cols, rows int) error {
	// pty.Setsize calls Fd, which would re-enable blocking writes.
	raw, err := p.f.SyscallConn()
	if err != nil {
		return err
	}
	var resizeErr error
	if err := raw.Control(func(fd uintptr) {
		resizeErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: uint16(rows)})
	}); err != nil {
		return err
	}
	return resizeErr
}

func (p *unixPTY) Wait() (int, error) {
	return childExit(p.cmd.Wait())
}

// Signal signals the child's foreground processes.
func (p *unixPTY) Signal(sig os.Signal) error {
	n, ok := sig.(syscall.Signal)
	if !ok || p.cmd.Process == nil {
		return errors.ErrUnsupported
	}
	return syscall.Kill(-p.cmd.Process.Pid, n)
}

// Kill signals the child's session: pty.Start makes it a session leader.
func (p *unixPTY) Kill() error {
	if p.cmd.Process == nil {
		return nil
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGHUP)
	return syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
}

func (p *unixPTY) Close() error { return p.f.Close() }
