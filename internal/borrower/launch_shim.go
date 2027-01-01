package borrower

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// npmTarget matches the last line of the .cmd file npm writes for a command:
// the program it starts, and whether Node.js runs it.
var npmTarget = regexp.MustCompile(`(?m)("%_prog%"\s+)?"%dp0%\\?([^"%]+)"\s+%\*\s*$`)

// pnpm and Yarn 1 write a plainer file: a few fixed lines around one command,
// which Node.js runs unless runner is empty.
var (
	shimCommand  = regexp.MustCompile(`^(?:(?:"([^"%]+\\node\.exe|%~dp0\\node\.exe)"|(node))\s+)?"(%~dp0\\)?([^"%]+)"\s+%\*$`)
	shimNodePath = regexp.MustCompile(`^SET "NODE_PATH=([^"%]+)(;%NODE_PATH%)?"$`)
	shimFixed    = regexp.MustCompile(`^(?:|SETLOCAL|\)|\) ELSE \(|IF NOT DEFINED NODE_PATH \(|IF EXIST "%~dp0\\node\.exe" \(|SET PATHEXT=%PATHEXT:;\.JS;=;%)$`)
	// pnpm 12 can put these lines first, to let pnpm pick a project's own
	// version. What follows them is the installed command.
	shimPnpmPick = regexp.MustCompile(`^(?:IF DEFINED PNPM_SHIM_BYPASS GOTO :pnpm_shim_fallback|IF NOT EXIST "%~dp0\\[^"%]+\.exe" GOTO :pnpm_shim_fallback|"%~dp0\\[^"%]+\.exe" --shim "[^"%]*" "%~f0" .*-- %\*|EXIT /B|:pnpm_shim_fallback)$`)
)

// maxShimDepth bounds .cmd files that start another one, as Yarn's global
// commands do.
const maxShimDepth = 3

// shim is what a generated .cmd file starts.
type shim struct {
	target string
	// node is set when Node.js runs target. nodes lists the copies the file
	// names, in order; the one on PATH is used when none of them exists.
	node     bool
	nodes    []string
	nodePath string
}

func isBatch(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".cmd" || ext == ".bat"
}

// parseShim reads a file written by npm, pnpm or Yarn 1. Anything it does not
// know in full is refused, since it may do more than start a program.
func parseShim(script, dir string) (shim, bool) {
	local := func(rel string) string {
		return filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(rel, `\`, "/")))
	}
	if m := npmTarget.FindStringSubmatch(script); m != nil {
		// npm prefers the Node.js installed beside the shim.
		return shim{target: local(m[2]), node: m[1] != "", nodes: []string{local("node.exe")}}, true
	}
	var s shim
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimPrefix(strings.TrimSpace(line), "@")
		if m := shimNodePath.FindStringSubmatch(line); m != nil {
			if s.nodePath != "" && s.nodePath != m[1] {
				return s, false
			}
			s.nodePath = m[1]
			continue
		}
		if shimFixed.MatchString(line) || shimPnpmPick.MatchString(line) {
			continue
		}
		m := shimCommand.FindStringSubmatch(line)
		if m == nil {
			return s, false
		}
		target, node := m[4], m[1] != "" || m[2] != ""
		if m[3] != "" {
			target = local(target)
		}
		if s.target != "" && (s.target != target || s.node != node) {
			return s, false
		}
		s.target, s.node = target, node
		if rel, ok := strings.CutPrefix(m[1], `%~dp0\`); ok {
			s.nodes = append(s.nodes, local(rel))
		} else if m[1] != "" {
			s.nodes = append(s.nodes, m[1])
		}
	}
	return s, s.target != ""
}

// WithoutShim starts the program behind a generated .cmd file directly.
// cmd.exe would parse the arguments again, so quotes, "&" or "%" in a prompt
// could end it early or run another command. Other launchers are returned
// unchanged. Bun needs nothing here: it installs commands as .exe files.
func WithoutShim(spec LaunchSpec) (LaunchSpec, error) {
	unknown := fmt.Errorf("can't pass a prompt safely through %s. Start the agent without a prompt and type it there", spec.Path)
	path, env := spec.Path, spec.Env
	for depth := 0; isBatch(path); depth++ {
		if depth == maxShimDepth {
			return spec, unknown
		}
		script, err := os.ReadFile(path)
		if err != nil {
			return spec, err
		}
		s, ok := parseShim(string(script), filepath.Dir(path))
		if !ok {
			return spec, unknown
		}
		if _, err := os.Stat(s.target); err != nil {
			return spec, unknown
		}
		if s.nodePath != "" {
			env = withNodePath(env, s.nodePath)
		}
		if !s.node {
			if !isBatch(s.target) && !strings.EqualFold(filepath.Ext(s.target), ".exe") {
				return spec, unknown
			}
			path = s.target
			continue
		}
		node := ""
		for _, n := range s.nodes {
			if _, err := os.Stat(n); err == nil {
				node = n
				break
			}
		}
		if node == "" {
			if node, err = lookPath("node"); err != nil || isBatch(node) {
				return spec, unknown
			}
		}
		spec.Args = append([]string{s.target}, spec.Args...)
		path = node
	}
	spec.Path, spec.Env = path, env
	return spec, nil
}

// withNodePath puts dirs first in NODE_PATH, as the shim would.
func withNodePath(env []string, dirs string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "NODE_PATH") {
			if v != "" {
				dirs += ";" + v
			}
			continue
		}
		out = append(out, kv)
	}
	return append(out, "NODE_PATH="+dirs)
}

// cmdSpecials are the characters that cmd.exe may act on inside an argument.
const cmdSpecials = "\"%&|<>^!()\r\n"

// PassesText reports whether args hold text that must not go through a .cmd
// file, such as a prompt given to the agent CLI itself.
func PassesText(args []string) bool {
	for _, a := range args {
		if strings.ContainsAny(a, cmdSpecials) {
			return true
		}
	}
	return false
}
