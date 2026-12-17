//go:build !windows

package main

import "syscall"

// detachedProcAttr starts a background daemon in its own session so it
// outlives the api command and its terminal.
func detachedProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
