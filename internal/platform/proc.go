package platform

import (
	"os/exec"
	"syscall"
)

// ProcessTree tracks a spawned process and all of its descendants so the entire
// tree can be terminated reliably across Unix and Windows.
type ProcessTree struct {
	cmd   *exec.Cmd
	state procTreeState
}

// WaitForStartingPrograms returns once every program this process is starting
// right now has been loaded. Until then the new process holds copies of our open
// sockets, so a port or socket we just closed still looks in use to others.
// On macOS the new process can hold them slightly longer.
func WaitForStartingPrograms() {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
}
