//go:build unix

package lender

import (
	"os/exec"

	"github.com/agent-lend/agent-lend/internal/platform"
)

// startProcessTree starts cmd as the leader of a new process group so Kill
// reaches every descendant (the MCP bridge helper included).
func startProcessTree(cmd *exec.Cmd) (processTree, error) {
	return platform.StartProcessTree(cmd)
}
