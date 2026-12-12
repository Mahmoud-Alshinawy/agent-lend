package mcp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	defaultReadLines   = 500
	maxReadBytes       = 50 << 10
	maxLineChars       = 2000
	maxImageBytes      = 5 << 20
	maxEditFileBytes   = 10 << 20
	binarySniffBytes   = 8 << 10
	maxDirEntries      = 1000
	maxDiffOutputBytes = 20 << 10
)

type readFileInput struct {
	Path   string `json:"path" jsonschema:"file path, relative to the project directory or absolute"`
	Offset int    `json:"offset,omitempty" jsonschema:"1-based line number to start reading from (default 1)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"maximum number of lines to return (default 500)"`
}

type editFileInput struct {
	Path       string `json:"path" jsonschema:"file to edit, relative to the project directory or absolute"`
	OldString  string `json:"old_string" jsonschema:"exact text to replace, including whitespace and indentation"`
	NewString  string `json:"new_string" jsonschema:"replacement text"`
	ReplaceAll bool   `json:"replace_all,omitempty" jsonschema:"replace every occurrence instead of requiring a unique match"`
}

type writeFileInput struct {
	Path    string `json:"path" jsonschema:"file to create or overwrite; parent directories are created"`
	Content string `json:"content" jsonschema:"full file content"`
}

type listDirectoryInput struct {
	Path string `json:"path,omitempty" jsonschema:"directory to list (default: project directory)"`
}

func (s *Server) registerFSTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: protocol.ToolReadFile,
		Description: "Read a file from the borrower's machine. Text is returned with line numbers " +
			"(max 500 lines / 50KB per call; use offset and limit to page). PNG, JPEG and WebP " +
			"images up to 5MB are returned as images. Binary files are refused.",
		Annotations: &mcp.ToolAnnotations{Title: "Read file", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.readFile)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: protocol.ToolEditFile,
		Description: "Replace exact text in an existing file and return a unified diff. old_string must " +
			"match exactly once unless replace_all is true. Line endings (LF/CRLF) are preserved. " +
			"Read the file first so old_string matches its current content.",
		Annotations: &mcp.ToolAnnotations{Title: "Edit file", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(false)},
	}, s.editFile)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        protocol.ToolWriteFile,
		Description: "Create a file or overwrite it entirely with new content (atomic write). Prefer edit_file for changes to existing files.",
		Annotations: &mcp.ToolAnnotations{Title: "Write file", DestructiveHint: boolPtr(true), IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.writeFile)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        protocol.ToolListDirectory,
		Description: "List a directory's entries with their type (file, dir, symlink) and size in bytes.",
		Annotations: &mcp.ToolAnnotations{Title: "List directory", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: boolPtr(false)},
	}, s.listDirectory)
}

func (s *Server) readFile(ctx context.Context, _ *mcp.CallToolRequest, in readFileInput) (*mcp.CallToolResult, any, error) {
	if in.Offset < 0 || in.Limit < 0 {
		return nil, nil, errors.New("offset and limit must be positive")
	}
	f, rp, err := s.gate.Open(in.Path)
	if err != nil {
		return nil, nil, toolError(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, nil, fmt.Errorf("%s is a directory; use list_directory", rp.AbsPath)
	}

	head := make([]byte, binarySniffBytes)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	head = head[:n]

	if mime := imageMIME(head); mime != "" {
		if info.Size() > maxImageBytes {
			return nil, nil, fmt.Errorf("image %s is %d bytes; the limit is %d", rp.AbsPath, info.Size(), maxImageBytes)
		}
		rest, err := io.ReadAll(io.LimitReader(f, maxImageBytes))
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.ImageContent{MIMEType: mime, Data: append(head, rest...)},
		}}, nil, nil
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return nil, nil, fmt.Errorf("%s looks like a binary file (contains NUL bytes); it cannot be shown as text", rp.AbsPath)
	}

	offset := max(in.Offset, 1)
	limit := in.Limit
	if limit == 0 {
		limit = defaultReadLines
	}
	text, err := readLines(ctx, io.MultiReader(bytes.NewReader(head), f), offset, limit)
	if err != nil {
		return nil, nil, err
	}
	return textResult(text), nil, nil
}

const maxScanAfterCap = 4 << 20 // cap extra line-counting bytes scanned after output is full

// readBoundedLine reads one line from br, retaining at most maxKeep bytes in
// memory and discarding any remainder until '\n' or EOF so huge single-line
// files cannot OOM the borrower process.
func readBoundedLine(br *bufio.Reader, maxKeep int) (line string, truncated bool, bytesRead int, err error) {
	var b strings.Builder
	for {
		chunk, sliceErr := br.ReadSlice('\n')
		bytesRead += len(chunk)
		if b.Len() < maxKeep {
			remain := maxKeep - b.Len()
			if len(chunk) > remain {
				b.Write(chunk[:remain])
				truncated = true
			} else {
				b.Write(chunk)
			}
		} else if len(chunk) > 0 {
			truncated = true
		}
		if !errors.Is(sliceErr, bufio.ErrBufferFull) {
			return b.String(), truncated, bytesRead, sliceErr
		}
	}
}

// readLines returns lines [offset, offset+limit) numbered like `cat -n`, capped at
// maxReadBytes, with a trailing note telling the caller how to continue.
func readLines(ctx context.Context, r io.Reader, offset, limit int) (string, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var out strings.Builder
	lineNo, shown, lastShown := 0, 0, 0
	byteCapped, scanCapped := false, false
	extraScanned := 0
	for {
		if ctx != nil && ctx.Err() != nil {
			return "", ctx.Err()
		}
		keep := maxLineChars + 2
		if lineNo+1 < offset || shown >= limit || byteCapped {
			keep = 0
		}
		line, truncated, n, err := readBoundedLine(br, keep)
		if n == 0 && err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", err
		}
		lineNo++
		if lineNo < offset || shown >= limit || byteCapped {
			if shown >= limit || byteCapped {
				extraScanned += n
				if extraScanned >= maxScanAfterCap {
					scanCapped = true
					break
				}
			}
			if err != nil {
				break
			}
			continue
		}
		line = strings.TrimRight(line, "\r\n")
		if truncated || len(line) > maxLineChars {
			if len(line) > maxLineChars {
				line = line[:maxLineChars]
			}
			line += "… [line truncated]"
		}
		entry := fmt.Sprintf("%6d\t%s\n", lineNo, line)
		if out.Len()+len(entry) > maxReadBytes && shown > 0 {
			byteCapped = true
			continue
		}
		out.WriteString(entry)
		shown++
		lastShown = lineNo
		if err != nil {
			break
		}
	}
	total := lineNo
	switch {
	case total == 0:
		return "(empty file)", nil
	case offset > total:
		return "", fmt.Errorf("offset %d is past the end of the file (%d lines)", offset, total)
	case scanCapped:
		fmt.Fprintf(&out, "\n[Showing lines %d-%d (%d+ lines in file). Call read_file with offset=%d to continue.]", offset, lastShown, total, lastShown+1)
	case lastShown < total:
		fmt.Fprintf(&out, "\n[Showing lines %d-%d of %d. Call read_file with offset=%d to continue.]", offset, lastShown, total, lastShown+1)
	}
	return out.String(), nil
}

// imageMIME sniffs PNG, JPEG and WebP from content rather than trusting the extension.
func imageMIME(head []byte) string {
	if len(head) == 0 {
		return ""
	}
	switch ct := http.DetectContentType(head); ct {
	case "image/png", "image/jpeg", "image/webp":
		return ct
	}
	return ""
}

func (s *Server) editFile(ctx context.Context, _ *mcp.CallToolRequest, in editFileInput) (*mcp.CallToolResult, any, error) {
	if in.OldString == "" {
		return nil, nil, errors.New("old_string must not be empty; use write_file to create a file")
	}
	if in.OldString == in.NewString {
		return nil, nil, errors.New("old_string and new_string are identical; nothing to change")
	}
	rp, err := s.gate.CheckWrite(ctx, protocol.ToolEditFile, in.Path)
	if err != nil {
		return nil, nil, toolError(err)
	}
	info, err := rp.Root.Stat(rp.RelPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("%s does not exist; use write_file to create it", rp.AbsPath)
	}
	if err != nil {
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, nil, fmt.Errorf("%s is a directory", rp.AbsPath)
	}
	if info.Size() > maxEditFileBytes {
		return nil, nil, fmt.Errorf("%s is too large to edit (%d bytes)", rp.AbsPath, info.Size())
	}
	data, err := rp.Root.ReadFile(rp.RelPath)
	if err != nil {
		return nil, nil, err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, nil, fmt.Errorf("%s is a binary file and cannot be edited", rp.AbsPath)
	}
	content := string(data)
	oldStr, newStr := in.OldString, in.NewString
	if strings.Contains(content, "\r\n") {
		oldStr = toCRLF(oldStr)
		newStr = toCRLF(newStr)
	}

	count := strings.Count(content, oldStr)
	switch {
	case count == 0:
		return nil, nil, fmt.Errorf("old_string was not found in %s. Re-read the file and copy the exact text, including indentation", rp.AbsPath)
	case count > 1 && !in.ReplaceAll:
		return nil, nil, fmt.Errorf("old_string matches %d places in %s. Add surrounding lines to make it unique, or set replace_all", count, rp.AbsPath)
	}
	replacements := 1
	if in.ReplaceAll {
		replacements = -1
	}
	updated := strings.Replace(content, oldStr, newStr, replacements)

	if err := s.gate.WriteFileAtomic(rp, []byte(updated), info.Mode().Perm()); err != nil {
		return nil, nil, err
	}
	diff := unifiedDiff(rp.AbsPath, content, updated)
	return textResult(fmt.Sprintf("Edited %s (%d replacement(s)).\n\n%s", rp.AbsPath, count, diff)), nil, nil
}

// toCRLF converts LF line endings in s to CRLF without doubling existing CRLFs.
func toCRLF(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

func (s *Server) writeFile(ctx context.Context, _ *mcp.CallToolRequest, in writeFileInput) (*mcp.CallToolResult, any, error) {
	rp, err := s.gate.CheckWrite(ctx, protocol.ToolWriteFile, in.Path)
	if err != nil {
		return nil, nil, toolError(err)
	}
	verb := "Created"
	if info, err := rp.Root.Stat(rp.RelPath); err == nil {
		if info.IsDir() {
			return nil, nil, fmt.Errorf("%s is a directory", rp.AbsPath)
		}
		verb = "Overwrote"
	}
	if err := s.gate.WriteFileAtomic(rp, []byte(in.Content), 0); err != nil {
		return nil, nil, err
	}
	return textResult(fmt.Sprintf("%s %s (%d bytes).", verb, rp.AbsPath, len(in.Content))), nil, nil
}

func (s *Server) listDirectory(_ context.Context, _ *mcp.CallToolRequest, in listDirectoryInput) (*mcp.CallToolResult, any, error) {
	entries, rp, err := s.gate.ReadDir(in.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("directory %s does not exist", rp.AbsPath)
		}
		return nil, nil, toolError(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var out strings.Builder
	fmt.Fprintf(&out, "%s\n", rp.AbsPath)
	for i, e := range entries {
		if i == maxDirEntries {
			fmt.Fprintf(&out, "[%d more entries not shown]\n", len(entries)-maxDirEntries)
			break
		}
		kind, size := "file", int64(0)
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			kind = "symlink"
		case e.IsDir():
			kind = "dir"
		}
		if info, err := e.Info(); err == nil && kind == "file" {
			size = info.Size()
		}
		name := e.Name()
		if kind == "dir" {
			name += "/"
		}
		fmt.Fprintf(&out, "%-7s %10d  %s\n", kind, size, name)
	}
	if len(entries) == 0 {
		out.WriteString("(empty directory)\n")
	}
	return textResult(out.String()), nil, nil
}

// unifiedDiff renders a single-hunk unified diff covering the changed region of
// before→after with three lines of context.
func unifiedDiff(name, before, after string) string {
	a := strings.SplitAfter(before, "\n")
	b := strings.SplitAfter(after, "\n")
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	const ctxLines = 3
	start := max(pre-ctxLines, 0)
	endA := min(len(a)-suf+ctxLines, len(a))
	endB := min(len(b)-suf+ctxLines, len(b))

	var out strings.Builder
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	fmt.Fprintf(&out, "--- a/%s\n+++ b/%s\n", base, base)
	fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", start+1, endA-start, start+1, endB-start)
	writeLines := func(prefix string, lines []string) {
		for _, l := range lines {
			if l == "" {
				continue
			}
			out.WriteString(prefix + strings.TrimRight(l, "\r\n") + "\n")
		}
	}
	writeLines(" ", a[start:pre])
	writeLines("-", a[pre:len(a)-suf])
	writeLines("+", b[pre:len(b)-suf])
	writeLines(" ", a[len(a)-suf:endA])

	if out.Len() > maxDiffOutputBytes {
		return out.String()[:maxDiffOutputBytes] + "\n[diff truncated]"
	}
	return out.String()
}
