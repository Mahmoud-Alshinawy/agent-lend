package borrower

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Environment shared between `agent-lend use` and `agent-lend _statusline`.
const (
	EnvStatusAddr      = "AGENT_LEND_STATUS_ADDR"
	EnvStatusKey       = "AGENT_LEND_STATUS_KEY"
	EnvChainStatusLine = "AGENT_LEND_CHAIN_STATUSLINE"
)

// statusBudget bounds our own part of the status line.
const statusBudget = 40 * time.Millisecond

// chainBudget bounds the borrower's own status line command.
const chainBudget = time.Second

// FetchStatus asks the running `use` process for the lease status. It never
// takes longer than budget.
func FetchStatus(addr, key string, budget time.Duration) (ProxyStatus, error) {
	var st ProxyStatus
	if addr == "" || key == "" {
		return st, fmt.Errorf("no status socket")
	}
	deadline := time.Now().Add(budget)
	c, err := net.DialTimeout("tcp", addr, budget)
	if err != nil {
		return st, err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(deadline)
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+StatusPath, nil)
	req.Header.Set(StatusKeyHeader, key)
	req.Close = true
	if err := req.Write(c); err != nil {
		return st, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		return st, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return st, fmt.Errorf("status %d", resp.StatusCode)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&st)
	return st, err
}

// RunStatusLine implements `agent-lend _statusline`: Claude Code pipes its
// status JSON in and shows what we print. Our badge comes first; the
// borrower's own status line command, if any, follows on the same line.
func RunStatusLine(stdin io.Reader, stdout io.Writer, getenv func(string) string) error {
	in, _ := io.ReadAll(io.LimitReader(stdin, 1<<20))

	type chained struct{ out string }
	chainCh := make(chan chained, 1)
	if cmd := strings.TrimSpace(getenv(EnvChainStatusLine)); cmd != "" {
		go func() { chainCh <- chained{runChained(cmd, in)} }()
	} else {
		chainCh <- chained{}
	}

	line := Badge
	if st, err := FetchStatus(getenv(EnvStatusAddr), getenv(EnvStatusKey), statusBudget); err == nil {
		line = FormatStatusLine(st, time.Now())
	}
	theirs := (<-chainCh).out
	if theirs == "" {
		_, err := fmt.Fprintln(stdout, line)
		return err
	}
	first, rest, _ := strings.Cut(theirs, "\n")
	out := line + " │ " + first
	if rest != "" {
		out += "\n" + rest
	}
	_, err := fmt.Fprintln(stdout, strings.TrimRight(out, "\n"))
	return err
}

// runChained runs the borrower's own statusLine command with the same input.
func runChained(command string, in []byte) string {
	ctx, cancel := context.WithTimeout(context.Background(), chainBudget)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		if bash, err := exec.LookPath("bash"); err == nil {
			cmd = exec.CommandContext(ctx, bash, "-c", command)
		} else {
			cmd = exec.CommandContext(ctx, "cmd", "/C", command)
		}
	} else {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", command)
	}
	cmd.Stdin = bytes.NewReader(in)
	cmd.WaitDelay = 200 * time.Millisecond
	out, _ := cmd.Output()
	if len(out) > 8<<10 {
		out = out[:8<<10]
	}
	return strings.TrimRight(string(out), "\r\n")
}
