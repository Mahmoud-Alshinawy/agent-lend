//go:build windows

package platform

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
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

	if err := cmd.Start(); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	const statusPending uint32 = 259 // STILL_ACTIVE

	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		uint32(cmd.Process.Pid),
	)
	if err != nil {
		// Fast child process already exited before OpenProcess ran.
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			_ = windows.CloseHandle(job)
			return &ProcessTree{cmd: cmd}, nil
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("open child process %d: %w", cmd.Process.Pid, err)
	}
	assignErr := windows.AssignProcessToJobObject(job, procHandle)
	if assignErr != nil {
		var exitCode uint32
		if getErr := windows.GetExitCodeProcess(procHandle, &exitCode); getErr == nil && exitCode != statusPending {
			_ = windows.CloseHandle(procHandle)
			_ = windows.CloseHandle(job)
			return &ProcessTree{cmd: cmd}, nil
		}
		_ = windows.CloseHandle(procHandle)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("assign process %d to job object: %w", cmd.Process.Pid, assignErr)
	}
	_ = windows.CloseHandle(procHandle)

	return &ProcessTree{
		cmd:   cmd,
		state: procTreeState{job: job},
	}, nil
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
