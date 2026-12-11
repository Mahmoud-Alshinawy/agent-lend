//go:build unix

package platform

import (
	"bufio"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStartProcessTree_KillsGrandchild(t *testing.T) {
	t.Parallel()

	// Spawn a shell that starts a background sleep grandchild and prints the grandchild PID.
	cmd := exec.Command("sh", "-c", "sleep 60 & echo $!; wait")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe() error = %v", err)
	}

	tree, err := StartProcessTree(cmd)
	if err != nil {
		t.Fatalf("StartProcessTree() error = %v", err)
	}
	defer tree.Close()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = tree.Kill()
		t.Fatalf("read grandchild pid: %v", err)
	}
	grandchildPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || grandchildPID <= 0 {
		_ = tree.Kill()
		t.Fatalf("invalid grandchild pid %q: %v", line, err)
	}

	if err := tree.Kill(); err != nil {
		t.Fatalf("Kill() error = %v", err)
	}
	_ = cmd.Wait()

	if err := tree.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	// Signaling after Close() must be a safe no-op.
	if err := tree.Kill(); err != nil {
		t.Fatalf("Kill() after Close() error = %v", err)
	}
	if err := tree.Terminate(); err != nil {
		t.Fatalf("Terminate() after Close() error = %v", err)
	}

	// Poll briefly for the kernel to reap the killed grandchild.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(grandchildPID, 0); err != nil {
			return // grandchild is gone
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("grandchild pid %d is still alive after ProcessTree.Kill()", grandchildPID)
}
