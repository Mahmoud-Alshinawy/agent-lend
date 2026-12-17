package main

import "syscall"

// detachedProcess is DETACHED_PROCESS: no console is inherited or created.
const detachedProcess = 0x00000008

// detachedProcAttr starts a background daemon detached from the console so
// it outlives the api command.
func detachedProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: detachedProcess | syscall.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
}
