//go:build windows

package lender

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	pty "github.com/aymanbagabas/go-pty"
	"golang.org/x/sys/windows"
)

type windowsPTYProcess struct {
	ptmx pty.Pty
	cmd  *pty.Cmd

	mu       sync.Mutex
	job      windows.Handle
	closed   bool
	waitOnce sync.Once
	exitCode int
	waitErr  error
}

func startPlatformPTY(ctx context.Context, spec ProcessSpec) (PTYProcess, error) {
	if spec.Path == "" {
		return nil, errors.New("pty command path must not be empty")
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("configure job object: %w", err)
	}

	ptmx, err := pty.New()
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("open conpty: %w", err)
	}

	cols, rows := normalizePTYSize(spec.Cols, spec.Rows)
	_ = ptmx.Resize(int(cols), int(rows))

	cmd := ptmx.CommandContext(ctx, spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_SUSPENDED,
	}

	if err := cmd.Start(); err != nil {
		_ = ptmx.Close()
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("start conpty command %q: %w", spec.Path, err)
	}

	pid := uint32(cmd.Process.Pid)
	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		pid,
	)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = ptmx.Close()
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("open conpty child process %d: %w", pid, err)
	}

	if err := windows.AssignProcessToJobObject(job, procHandle); err != nil {
		_ = windows.CloseHandle(procHandle)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = ptmx.Close()
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("assign process %d to job object: %w", pid, err)
	}
	_ = windows.CloseHandle(procHandle)

	if err := resumeProcessThreads(pid); err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
		_ = cmd.Wait()
		_ = ptmx.Close()
		return nil, fmt.Errorf("resume suspended process %d: %w", pid, err)
	}

	return &windowsPTYProcess{
		ptmx: ptmx,
		cmd:  cmd,
		job:  job,
	}, nil
}

func resumeProcessThreads(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("snapshot threads: %w", err)
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Thread32First(snap, &entry); err != nil {
		return fmt.Errorf("enumerate first thread: %w", err)
	}

	resumed := 0
	for {
		if entry.OwnerProcessID == pid {
			th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if err == nil {
				_, rErr := windows.ResumeThread(th)
				_ = windows.CloseHandle(th)
				if rErr == nil {
					resumed++
				}
			}
		}
		if err := windows.Thread32Next(snap, &entry); err != nil {
			break
		}
	}
	if resumed == 0 {
		return fmt.Errorf("no suspended thread found for pid %d", pid)
	}
	return nil
}

func (p *windowsPTYProcess) Read(b []byte) (int, error)  { return p.ptmx.Read(b) }
func (p *windowsPTYProcess) Write(b []byte) (int, error) { return p.ptmx.Write(b) }

func (p *windowsPTYProcess) Resize(cols, rows uint16) error {
	cols, rows = normalizePTYSize(cols, rows)
	return p.ptmx.Resize(int(cols), int(rows))
}

func (p *windowsPTYProcess) Wait() (int, error) {
	p.waitOnce.Do(func() {
		err := p.cmd.Wait()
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

func (p *windowsPTYProcess) Terminate() error {
	return p.Kill()
}

func (p *windowsPTYProcess) Kill() error {
	p.mu.Lock()
	job := p.job
	p.job = 0
	p.mu.Unlock()
	if job == 0 {
		return nil
	}
	termErr := windows.TerminateJobObject(job, 1)
	closeErr := windows.CloseHandle(job)
	if termErr != nil {
		return fmt.Errorf("terminate job object: %w", termErr)
	}
	return closeErr
}

func (p *windowsPTYProcess) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	job := p.job
	p.job = 0
	p.mu.Unlock()

	var jobErr error
	if job != 0 {
		jobErr = windows.CloseHandle(job)
	}
	ptyErr := p.ptmx.Close()
	return errors.Join(jobErr, ptyErr)
}
