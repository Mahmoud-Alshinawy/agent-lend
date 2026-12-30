package borrower

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/gate"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// handoffDirName holds session handoffs inside the project.
const handoffDirName = ".agent-lend"

// handoffOutcome reports what saving a handoff did, for the borrower.
type handoffOutcome struct {
	// RelPath is the saved file relative to the project, slash-separated.
	RelPath string
	// Notes are extra lines to print (the .gitignore update or a hint).
	Notes []string
}

// saveHandoff writes the handoff into <project>/.agent-lend/ through the
// security gate (0600, never through a symlink) and makes sure the
// project's .gitignore, if it has one, ignores that directory.
func saveHandoff(g *gate.Gate, h protocol.SessionHandoff, now time.Time) (handoffOutcome, error) {
	content := renderHandoffFile(h, now)
	base := "handoff-" + now.Local().Format("2006-01-02-1504")
	var out handoffOutcome
	for i := 1; ; i++ {
		name := base + ".md"
		if i > 1 {
			name = fmt.Sprintf("%s-%d.md", base, i)
		}
		rp, err := g.ResolvePath(filepath.Join(g.ProjectDir(), handoffDirName, name))
		if err != nil {
			return out, err
		}
		if _, err := rp.Root.Lstat(rp.RelPath); err == nil {
			if i >= 100 {
				return out, errors.New("too many handoff files with the same name")
			}
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return out, err
		}
		if err := g.WriteFileAtomic(rp, content, 0o600); err != nil {
			return out, err
		}
		out.RelPath = handoffDirName + "/" + name
		break
	}
	if note := ensureGitignore(g); note != "" {
		out.Notes = append(out.Notes, note)
	}
	return out, nil
}

// renderHandoffFile puts the summary first and the transcript after it.
func renderHandoffFile(h protocol.SessionHandoff, now time.Time) []byte {
	var b strings.Builder
	b.WriteString("# agent-lend session handoff\n\n")
	fmt.Fprintf(&b, "- Ended: %s\n", now.Local().Format("2006-01-02 15:04"))
	fmt.Fprintf(&b, "- Reason: %s\n\n", oneLine(h.Reason))
	if s := strings.TrimSpace(h.Summary); s != "" {
		b.WriteString("## Summary\n\n")
		b.WriteString(s)
		b.WriteString("\n\n")
	}
	b.WriteString(strings.TrimSpace(h.Transcript))
	b.WriteString("\n")
	return []byte(stripFileControls(b.String()))
}

// stripFileControls drops control characters other than newline and tab,
// so printing the file cannot drive the terminal.
func stripFileControls(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(stripControls(s)), " ")
}

// gitignoreEntries are the lines that already ignore the handoff directory.
var gitignoreEntries = map[string]bool{
	".agent-lend": true, ".agent-lend/": true, "/.agent-lend": true, "/.agent-lend/": true,
}

// ensureGitignore appends ".agent-lend/" to the project's root .gitignore
// when it exists and does not ignore the directory yet. It never creates a
// .gitignore. It returns a line for the borrower, or "".
func ensureGitignore(g *gate.Gate) string {
	rp, err := g.ResolvePath(filepath.Join(g.ProjectDir(), ".gitignore"))
	if err != nil {
		return ""
	}
	info, err := rp.Root.Lstat(rp.RelPath)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	data, err := rp.Root.ReadFile(rp.RelPath)
	if err != nil {
		return gitignoreHint(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if gitignoreEntries[strings.TrimSpace(line)] {
			return ""
		}
	}
	eol := []byte("\n")
	if bytes.Contains(data, []byte("\r\n")) {
		eol = []byte("\r\n")
	}
	updated := append([]byte(nil), data...)
	if len(updated) > 0 && !bytes.HasSuffix(updated, []byte("\n")) {
		updated = append(updated, eol...)
	}
	updated = append(updated, ".agent-lend/"...)
	updated = append(updated, eol...)
	if err := g.WriteFileAtomic(rp, updated, info.Mode().Perm()); err != nil {
		return gitignoreHint(err)
	}
	return "Added .agent-lend/ to .gitignore."
}

func gitignoreHint(err error) string {
	return fmt.Sprintf("Could not update .gitignore (%v). Add .agent-lend/ to it so handoffs are not committed.", err)
}
