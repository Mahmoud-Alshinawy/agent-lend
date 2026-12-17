package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/platform"
)

const (
	// leaseDirPrefix and ownerMarkerFile match internal/lender's lease
	// workspaces, so its startup sweep also removes orphaned adapter dirs.
	leaseDirPrefix  = "agent-lend-lease-"
	ownerMarkerFile = ".agent-lend-owner"

	// remoteServer is the MCP server name every adapter configures.
	remoteServer = "remote"

	// MaxInstructionBytes caps the instructions given to the agent.
	MaxInstructionBytes = 4 * 1024

	maxCommandOutput = 16 << 20
	maxBriefRunes    = 160
	maxBriefValue    = 48
)

var (
	resumeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	versionPattern  = regexp.MustCompile(`\d+\.\d+\.\d+`)
)

// newSessionDir creates the session's private ephemeral dir and marks it
// with the owning process so a later daemon start can sweep it.
func newSessionDir(dirs EphemeralDirMaker, agent, sessionID string) (*platform.EphemeralDir, error) {
	if dirs == nil {
		return nil, errors.New("PrepareOpts.Dirs must not be nil")
	}
	dir, err := dirs.CreateEphemeralDir(leaseDirPrefix + agent + "-" + sanitizeID(sessionID))
	if err != nil {
		return nil, fmt.Errorf("create ephemeral dir: %w", err)
	}
	marker := filepath.Join(dir.Path, ownerMarkerFile)
	if err := os.WriteFile(marker, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		_ = dir.Cleanup()
		return nil, fmt.Errorf("mark ephemeral dir owner: %w", err)
	}
	return dir, nil
}

// mkdirsPrivate creates each directory with mode 0700.
func mkdirsPrivate(paths ...string) error {
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(p, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// buildEnv copies base without the variables drop selects, then appends add.
// drop receives upper-cased names, because Windows names are case-insensitive.
func buildEnv(base []string, drop func(upperName string) bool, add ...string) []string {
	if base == nil {
		base = os.Environ()
	}
	out := make([]string, 0, len(base)+len(add))
	for _, kv := range base {
		name, _, ok := strings.Cut(kv, "=")
		if ok && drop(strings.ToUpper(name)) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, add...)
}

// isAgentLendVar matches the IPC variables the lender sets per session.
func isAgentLendVar(upperName string) bool {
	return strings.HasPrefix(upperName, "AGENT_LEND_")
}

// linkOrCopy symlinks src to dst. On Windows, where symlinks usually need
// extra privileges, it falls back to a 0600 copy that Cleanup wipes.
func linkOrCopy(src, dst, goos string) error {
	err := os.Symlink(src, dst)
	if err == nil || goos != "windows" {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o600)
}

// writePrivate writes a 0600 file.
func writePrivate(path string, data []byte) error {
	return os.WriteFile(path, data, 0o600)
}

// writeJSONPrivate writes v as indented JSON with mode 0600.
func writeJSONPrivate(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(path, append(data, '\n'))
}

// agentInstructions tells the agent that its only tools run on the borrower's
// machine, then appends the borrower's context. The result is capped at
// MaxInstructionBytes.
func agentInstructions(opts PrepareOpts) string {
	var b strings.Builder
	b.WriteString("You have no local tools. Every file, shell and web operation must use the tools of the `remote` MCP server. They run on the user's machine, not on the machine you run on.")
	if opts.BorrowerWorkdir != "" {
		fmt.Fprintf(&b, " The user's workspace directory is %s; use it for relative paths.", opts.BorrowerWorkdir)
	}
	if extra := strings.TrimSpace(opts.SystemPromptContext); extra != "" {
		b.WriteString("\n\n")
		b.WriteString(extra)
	}
	return truncateUTF8(b.String(), MaxInstructionBytes)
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

func validResumeID(id string) bool {
	return resumeIDPattern.MatchString(id)
}

// sanitizeID keeps the characters that are safe in a directory name.
func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "session"
	}
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

// tomlString encodes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlStringArray(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = tomlString(s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// hookCommand renders a shell command line that runs `exe sub`. Agents run
// hook commands through `sh -c` on Unix and `cmd /c` on Windows.
func hookCommand(exe, sub, goos string) string {
	if goos == "windows" {
		return `"` + strings.ReplaceAll(exe, `"`, `\"`) + `" ` + sub
	}
	return `'` + strings.ReplaceAll(exe, `'`, `'\''`) + `' ` + sub
}

func parseVersion(out []byte) string {
	return versionPattern.FindString(string(out))
}

// versionAtLeast compares dotted numeric versions.
func versionAtLeast(have, want string) bool {
	h := strings.Split(have, ".")
	w := strings.Split(want, ".")
	for i := range w {
		var hv, wv int
		if i < len(h) {
			hv, _ = strconv.Atoi(h[i])
		}
		wv, _ = strconv.Atoi(w[i])
		if hv != wv {
			return hv > wv
		}
	}
	return true
}

// runRequest describes one short helper command, such as a version probe.
type runRequest struct {
	Name    string
	Args    []string
	Env     []string
	Dir     string
	Stdin   []byte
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
	cmd.Dir = req.Dir
	cmd.Stdin = bytes.NewReader(req.Stdin)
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

// briefArgs renders tool arguments as one short line. Long strings, such as
// file contents being written, are cut to a few dozen characters.
func briefArgs(raw json.RawMessage) string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) == 0 {
		return briefText(string(raw))
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		var s string
		if err := json.Unmarshal(obj[k], &s); err == nil {
			parts = append(parts, k+"="+strconv.Quote(cutRunes(s, maxBriefValue)))
			continue
		}
		parts = append(parts, k+"="+cutRunes(compactJSON(obj[k]), maxBriefValue))
	}
	return cutRunes(strings.Join(parts, ", "), maxBriefRunes)
}

// briefText reduces free text to its first line, cut to maxBriefRunes.
func briefText(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i]) + " …"
	}
	return cutRunes(s, maxBriefRunes)
}

// briefResult summarizes a tool result by size, never by content.
func briefResult(output string) string {
	n := len(output)
	if n == 0 {
		return "ok (no output)"
	}
	return fmt.Sprintf("ok (%d bytes)", n)
}

func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return string(raw)
	}
	return b.String()
}

func f64(v float64) *float64 { return &v }
func i64(v int64) *int64     { return &v }

// sampleChanged reports whether b differs from a.
func sampleChanged(a, b TelemetrySample) bool {
	return !eqF(a.FiveHourUsedPct, b.FiveHourUsedPct) || !eqI(a.FiveHourResetsAt, b.FiveHourResetsAt) ||
		!eqF(a.SevenDayUsedPct, b.SevenDayUsedPct) || !eqI(a.SevenDayResetsAt, b.SevenDayResetsAt) ||
		!eqF(a.TotalCostUSD, b.TotalCostUSD) ||
		a.InputTokens != b.InputTokens || a.OutputTokens != b.OutputTokens || a.Turns != b.Turns
}

func eqF(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func eqI(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// stopTimeout bounds how long stop waits for an in-flight or final poll,
// in case a read stalls (an NFS home, for example). Tests shorten it.
var stopTimeout = 5 * time.Second

// pollLoop calls poll every interval until stop is called, then once more.
// stop waits at most stopTimeout for each of the in-flight and final polls.
func pollLoop(ctx context.Context, interval time.Duration, poll func(context.Context)) (stop func()) {
	timeout := stopTimeout
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			poll(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			waitAtMost(done, timeout)
			final := make(chan struct{})
			go func() {
				defer close(final)
				fctx, fcancel := context.WithTimeout(context.Background(), timeout)
				defer fcancel()
				poll(fctx)
			}()
			waitAtMost(final, timeout)
		})
	}
}

func waitAtMost(ch <-chan struct{}, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	}
}
