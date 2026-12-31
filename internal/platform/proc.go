package platform

import (
	"os/exec"
)

// ProcessTree tracks a spawned process and all of its descendants so the entire
// tree can be terminated reliably across Unix and Windows.
type ProcessTree struct {
	cmd   *exec.Cmd
	state procTreeState
}
