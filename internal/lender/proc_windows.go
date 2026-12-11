//go:build windows

package lender

import (
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// jobTree is a kill-on-close Job Object holding a process and its children.
type jobTree struct {
	mu  sync.Mutex
	job windows.Handle
}

// startProcessTree creates the process suspended, assigns it to a Job
// Object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE and only then resumes it,
// so no child can escape the job by starting before the assignment.
func startProcessTree(cmd *exec.Cmd) (processTree, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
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
	fail := func(err error) (processTree, error) {
		_ = windows.TerminateJobObject(job, 1)
		_ = cmd.Process.Kill()
		_ = windows.CloseHandle(job)
		return nil, err
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return fail(fmt.Errorf("open process %d: %w", pid, err))
	}
	err = windows.AssignProcessToJobObject(job, h)
	_ = windows.CloseHandle(h)
	if err != nil {
		return fail(fmt.Errorf("assign process %d to job object: %w", pid, err))
	}
	if err := resumeProcessThreads(pid); err != nil {
		return fail(fmt.Errorf("resume process %d: %w", pid, err))
	}
	return &jobTree{job: job}, nil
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

func (j *jobTree) Kill() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.job == 0 {
		return nil
	}
	return windows.TerminateJobObject(j.job, 1)
}

// Close releases the job handle; KILL_ON_JOB_CLOSE ends any survivors.
func (j *jobTree) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.job == 0 {
		return nil
	}
	err := windows.CloseHandle(j.job)
	j.job = 0
	return err
}
