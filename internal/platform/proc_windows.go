//go:build windows

package platform

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type procTreeState struct {
	mu  sync.Mutex
	job windows.Handle
}

// ConfigureProcessGroup is a no-op on Windows; process trees are isolated via Job Objects
// in StartProcessTree.
func ConfigureProcessGroup(_ *exec.Cmd) {}

// StartProcessTree creates a Windows Job Object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
// starts cmd, and assigns the child process to the job so all descendants are killed together.
func StartProcessTree(cmd *exec.Cmd) (*ProcessTree, error) {
	if cmd == nil {
		return nil, errors.New("cmd must not be nil")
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

	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED

	if err := cmd.Start(); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	pid := uint32(cmd.Process.Pid)
	fail := func(err error) (*ProcessTree, error) {
		_ = windows.TerminateJobObject(job, 1)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = windows.CloseHandle(job)
		return nil, err
	}

	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false,
		pid,
	)
	if err != nil {
		return fail(fmt.Errorf("open child process %d: %w", pid, err))
	}
	assignErr := windows.AssignProcessToJobObject(job, procHandle)
	_ = windows.CloseHandle(procHandle)
	if assignErr != nil {
		return fail(fmt.Errorf("assign process %d to job object: %w", pid, assignErr))
	}
	if err := resumeProcessThreads(pid); err != nil {
		return fail(fmt.Errorf("resume process %d: %w", pid, err))
	}

	return &ProcessTree{
		cmd:   cmd,
		state: procTreeState{job: job},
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
		return fmt.Errorf("enumerate threads: %w", err)
	}
	resumed := 0
	for {
		if entry.OwnerProcessID == pid {
			if th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID); err == nil {
				if _, err := windows.ResumeThread(th); err == nil {
					resumed++
				}
				_ = windows.CloseHandle(th)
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

// Terminate terminates the Job Object and all descendant processes.
func (p *ProcessTree) Terminate() error {
	return p.Kill()
}

// Kill terminates the Job Object (exit code 1) and closes the job handle.
func (p *ProcessTree) Kill() error {
	if p == nil {
		return nil
	}
	p.state.mu.Lock()
	job := p.state.job
	p.state.job = 0
	p.state.mu.Unlock()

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

// Close closes the Job Object handle. Because JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE is set,
// closing the handle also terminates any remaining processes in the job.
func (p *ProcessTree) Close() error {
	if p == nil {
		return nil
	}
	p.state.mu.Lock()
	job := p.state.job
	p.state.job = 0
	p.state.mu.Unlock()

	if job == 0 {
		return nil
	}
	return windows.CloseHandle(job)
}
