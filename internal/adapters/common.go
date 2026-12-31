package adapters

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/platform"
)

const maxCommandOutput = 16 << 20

var versionPattern = regexp.MustCompile(`\d+\.\d+\.\d+`)

func parseVersion(out []byte) string {
	return versionPattern.FindString(string(out))
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

// runRequest describes one short helper command, such as a version probe.
type runRequest struct {
	Name    string
	Args    []string
	Env     []string
	Timeout time.Duration
}

// runner runs a helper command and returns its stdout. Tests replace it.
type runner func(ctx context.Context, req runRequest) ([]byte, error)

func execRun(ctx context.Context, req runRequest) ([]byte, error) {
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, req.Name, req.Args...)
	platform.BackgroundCommand(cmd)
	cmd.Env = platform.AgentEnv(req.Env)
	cmd.WaitDelay = 2 * time.Second
	stdout := &cappedBuffer{max: maxCommandOutput}
	stderr := &cappedBuffer{max: 4096}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(truncateUTF8(stdout.String(), 512))
		}
		if msg != "" {
			return stdout.Bytes(), fmt.Errorf("%s %s: %w: %s", filepath.Base(req.Name), strings.Join(req.Args, " "), err, msg)
		}
		return stdout.Bytes(), fmt.Errorf("%s %s: %w", filepath.Base(req.Name), strings.Join(req.Args, " "), err)
	}
	return stdout.Bytes(), nil
}

// cappedBuffer keeps at most max bytes and drops the rest.
type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); room > 0 {
		if len(p) > room {
			c.Buffer.Write(p[:room])
		} else {
			c.Buffer.Write(p)
		}
	}
	return len(p), nil
}

var _ io.Writer = (*cappedBuffer)(nil)

// resolveBinary finds name on PATH, or checks an absolute path.
func resolveBinary(name string) (string, error) {
	return platform.AgentPath(name)
}
