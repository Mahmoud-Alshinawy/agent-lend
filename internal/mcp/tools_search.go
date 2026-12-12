package mcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Sriram-PR/go-ignore"
	"github.com/bmatcuk/doublestar/v4"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	defaultGlobResults = 500
	maxGlobResults     = 5000
	defaultGrepResults = 200
	maxGrepResults     = 2000
	maxGrepFileBytes   = 5 << 20
	maxGrepLineChars   = 500
)

type globInput struct {
	Pattern    string `json:"pattern" jsonschema:"glob pattern such as **/*.go or src/**/*.{ts,tsx}"`
	Path       string `json:"path,omitempty" jsonschema:"directory to search (default: project directory)"`
	MaxResults int    `json:"max_results,omitempty" jsonschema:"maximum paths to return (default 500)"`
}

type grepInput struct {
	Pattern         string `json:"pattern" jsonschema:"regular expression to search for"`
	Path            string `json:"path,omitempty" jsonschema:"directory or file to search (default: project directory)"`
	Glob            string `json:"glob,omitempty" jsonschema:"only search files matching this glob, e.g. *.go or src/**/*.ts"`
	CaseInsensitive bool   `json:"case_insensitive,omitempty" jsonschema:"match case-insensitively"`
	MaxResults      int    `json:"max_results,omitempty" jsonschema:"maximum matching lines to return (default 200)"`
}

func (s *Server) registerSearchTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: protocol.ToolGlob,
		Description: "Find files by glob pattern (supports ** and {a,b}). Respects .gitignore and skips .git. " +
			"Returns absolute paths sorted alphabetically.",
		Annotations: &mcp.ToolAnnotations{Title: "Find files", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.glob)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: protocol.ToolGrep,
		Description: "Search file contents with a regular expression. Respects .gitignore and skips binary files. " +
			"Returns matches as path:line:text.",
		Annotations: &mcp.ToolAnnotations{Title: "Search file contents", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.grep)
}

func (s *Server) glob(ctx context.Context, _ *mcp.CallToolRequest, in globInput) (*mcp.CallToolResult, any, error) {
	pattern := strings.TrimPrefix(filepath.ToSlash(in.Pattern), "./")
	if pattern == "" || !doublestar.ValidatePattern(pattern) {
		return nil, nil, fmt.Errorf("invalid glob pattern %q", in.Pattern)
	}
	limit := clampLimit(in.MaxResults, defaultGlobResults, maxGlobResults)
	rp, err := s.gate.ResolvePath(in.Path)
	if err != nil {
		return nil, nil, toolError(err)
	}

	var matches []string
	truncated := false
	err = walkTree(ctx, s.gate, rp, func(rel, abs string, d fs.DirEntry) error {
		if d.IsDir() || !doublestar.MatchUnvalidated(pattern, rel) {
			return nil
		}
		if len(matches) == limit {
			truncated = true
			return fs.SkipAll
		}
		matches = append(matches, abs)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(matches)
	if len(matches) == 0 {
		return textResult(fmt.Sprintf("No files matching %q under %s.", in.Pattern, rp.AbsPath)), nil, nil
	}
	text := strings.Join(matches, "\n")
	if truncated {
		text += fmt.Sprintf("\n[Stopped after %d results; narrow the pattern or path.]", limit)
	}
	return textResult(text), nil, nil
}

// walkTree walks the directory at rp through its os.Root, honoring nested .gitignore
// files, pruning .git and deny-listed directories, and passing slash-separated paths
// relative to rp alongside absolute host paths.
func walkTree(ctx context.Context, g *gate.Gate, rp gate.ResolvedPath, fn func(rel, abs string, d fs.DirEntry) error) error {
	sub, err := fs.Sub(rp.Root.FS(), rp.RelPath)
	if err != nil {
		return err
	}
	if info, err := fs.Stat(sub, "."); err != nil {
		return toolError(err)
	} else if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", rp.AbsPath)
	}
	return ignore.New().WalkDirFS(sub, ".", func(rel string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil || rel == "." {
			return nil
		}
		abs := filepath.Join(rp.AbsPath, filepath.FromSlash(rel))
		if g.MatchesDenyList(abs) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		return fn(rel, abs, d)
	})
}

func (s *Server) grep(ctx context.Context, _ *mcp.CallToolRequest, in grepInput) (*mcp.CallToolResult, any, error) {
	if in.Pattern == "" {
		return nil, nil, errors.New("pattern must not be empty")
	}
	expr := in.Pattern
	if in.CaseInsensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid regular expression: %w", err)
	}
	fileGlob := filepath.ToSlash(in.Glob)
	if fileGlob != "" && !doublestar.ValidatePattern(fileGlob) {
		return nil, nil, fmt.Errorf("invalid glob %q", in.Glob)
	}
	limit := clampLimit(in.MaxResults, defaultGrepResults, maxGrepResults)
	info, rp, err := s.gate.Stat(in.Path)
	if err != nil {
		return nil, nil, toolError(err)
	}

	var lines []string
	if !info.IsDir() {
		lines, err = s.grepOneFile(rp, re, limit)
	} else if rg := s.ripgrepPath(); rg != "" {
		lines, err = s.grepRipgrep(ctx, rg, rp, in, limit)
	} else {
		lines, err = s.grepWalk(ctx, rp, re, fileGlob, limit)
	}
	if err != nil {
		return nil, nil, err
	}
	if len(lines) == 0 {
		return textResult(fmt.Sprintf("No matches for %q under %s.", in.Pattern, rp.AbsPath)), nil, nil
	}
	text := strings.Join(lines, "\n")
	if len(lines) >= limit {
		text += fmt.Sprintf("\n[Stopped after %d matches; narrow the pattern, path or glob.]", limit)
	}
	return textResult(text), nil, nil
}

func (s *Server) ripgrepPath() string {
	if s.opts.disableRipgrep {
		return ""
	}
	p, err := exec.LookPath("rg")
	if err != nil {
		return ""
	}
	return p
}

// grepRipgrep runs rg with configuration files disabled (a .ripgreprc could otherwise
// turn on --follow or a --pre preprocessor) and filters every reported path through the gate.
func (s *Server) grepRipgrep(ctx context.Context, rg string, rp gate.ResolvedPath, in grepInput, limit int) ([]string, error) {
	args := []string{
		"--no-config", "--no-follow", "--null", "--line-number", "--no-heading", "--with-filename",
		"--color", "never", "--max-columns", fmt.Sprint(maxGrepLineChars), "--max-filesize", "5M",
	}
	if in.CaseInsensitive {
		args = append(args, "--ignore-case")
	}
	if in.Glob != "" {
		args = append(args, "--glob", in.Glob)
	}
	globFlag := "--glob"
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		globFlag = "--iglob"
	}
	for _, denied := range s.gate.SensitivePaths() {
		if rel, ok := relativeUnder(rp.AbsPath, denied); ok {
			args = append(args, globFlag, "!"+rel, globFlag, "!"+rel+"/**")
		}
	}
	args = append(args, "--regexp", in.Pattern, "--", ".")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, rg, args...)
	cmd.Dir = rp.AbsPath
	cmd.Env = withoutEnv(os.Environ(), "RIPGREP_CONFIG_PATH")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	var lines []string
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() && len(lines) < limit {
		name, rest, ok := strings.Cut(sc.Text(), "\x00")
		if !ok {
			continue
		}
		abs := filepath.Join(rp.AbsPath, filepath.FromSlash(strings.TrimPrefix(name, "./")))
		if s.gate.IsSensitivePath(abs) {
			continue
		}
		if _, err := s.gate.ResolvePath(abs); err != nil {
			continue
		}
		lines = append(lines, abs+":"+rest)
	}
	cancel()
	_, _ = io.Copy(io.Discard, stdout)
	err = cmd.Wait()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 && len(lines) == 0 {
		return nil, fmt.Errorf("ripgrep failed: %s", strings.TrimSpace(stderr.String()))
	}
	return lines, nil
}

// grepWalk is the pure-Go fallback: a .gitignore-aware walk feeding a worker pool.
func (s *Server) grepWalk(ctx context.Context, rp gate.ResolvedPath, re *regexp.Regexp, fileGlob string, limit int) ([]string, error) {
	type job struct {
		idx      int
		rel, abs string
	}
	var files []job
	err := walkTree(ctx, s.gate, rp, func(rel, abs string, d fs.DirEntry) error {
		if d.IsDir() || !d.Type().IsRegular() && d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		if fileGlob != "" && !matchFileGlob(fileGlob, rel) {
			return nil
		}
		files = append(files, job{idx: len(files), rel: rel, abs: abs})
		return nil
	})
	if err != nil {
		return nil, err
	}

	results := make([][]string, len(files))
	var found atomic.Int64
	jobs := make(chan job)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if found.Load() >= int64(limit) {
					continue
				}
				if s.gate.IsSensitivePath(j.abs) {
					continue
				}
				f, err := rp.Root.Open(filepath.ToSlash(filepath.Join(rp.RelPath, j.rel)))
				if err != nil {
					continue
				}
				matches := grepReader(f, j.abs, re, limit)
				_ = f.Close()
				results[j.idx] = matches
				found.Add(int64(len(matches)))
			}
		}()
	}
	for _, j := range files {
		if ctx.Err() != nil {
			break
		}
		jobs <- j
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var lines []string
	for _, r := range results {
		for _, l := range r {
			if len(lines) == limit {
				return lines, nil
			}
			lines = append(lines, l)
		}
	}
	return lines, nil
}

func (s *Server) grepOneFile(rp gate.ResolvedPath, re *regexp.Regexp, limit int) ([]string, error) {
	f, err := rp.Root.Open(rp.RelPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return grepReader(f, rp.AbsPath, re, limit), nil
}

// grepReader returns up to limit "path:line:text" matches, skipping oversized and binary files.
func grepReader(f *os.File, abs string, re *regexp.Regexp, limit int) []string {
	if info, err := f.Stat(); err != nil || info.Size() > maxGrepFileBytes {
		return nil
	}
	br := bufio.NewReader(f)
	if head, _ := br.Peek(binarySniffBytes); bytes.IndexByte(head, 0) >= 0 {
		return nil
	}
	var out []string
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 64<<10), maxGrepFileBytes)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if !re.MatchString(line) {
			continue
		}
		if len(line) > maxGrepLineChars {
			line = line[:maxGrepLineChars] + "…"
		}
		out = append(out, fmt.Sprintf("%s:%d:%s", abs, n, line))
		if len(out) == limit {
			break
		}
	}
	return out
}

// matchFileGlob applies a glob to the base name when it has no slash (like rg --glob).
func matchFileGlob(pattern, rel string) bool {
	if !strings.Contains(pattern, "/") {
		return doublestar.MatchUnvalidated(pattern, filepath.Base(rel))
	}
	return doublestar.MatchUnvalidated(strings.TrimPrefix(pattern, "/"), rel)
}

// relativeUnder returns target relative to dir in slash form when target is inside dir.
// Both paths are compared case-insensitively to match the gate's folded deny list.
func relativeUnder(dir, target string) (string, bool) {
	d := strings.ToLower(filepath.ToSlash(filepath.Clean(dir)))
	t := strings.ToLower(filepath.ToSlash(filepath.Clean(target)))
	if !strings.HasPrefix(t, strings.TrimSuffix(d, "/")+"/") {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.FromSlash(target))
	if err != nil || strings.HasPrefix(rel, "..") {
		// Paths differ only by case; fall back to the suffix of the folded target.
		return t[len(strings.TrimSuffix(d, "/"))+1:], true
	}
	return filepath.ToSlash(rel), true
}

func withoutEnv(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !strings.EqualFold(k, key) {
			out = append(out, kv)
		}
	}
	return out
}

func clampLimit(v, def, hi int) int {
	if v <= 0 {
		return def
	}
	return min(v, hi)
}
