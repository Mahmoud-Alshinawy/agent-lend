//go:build !windows

package platform

import "os/exec"

// BackgroundCommand is only needed for console helpers on Windows.
func BackgroundCommand(*exec.Cmd) {}
