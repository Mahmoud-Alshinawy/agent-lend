package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// AgentPath resolves lender tools. A long-lived Windows task still has the
// PATH from logon even after installers change the user's environment.
// Resolve against the current profile first, without changing global PATH
// while other leases are running. Explicit paths always take precedence.
func AgentPath(name string) (string, error) {
	if runtime.GOOS == "windows" && filepath.Base(name) == name {
		if found := findAgents(name, profilePath(), true); len(found) > 0 {
			return found[0], nil
		}
	}
	return exec.LookPath(name)
}

// AgentInstallations lists distinct binaries for local diagnostics. Never
// execute alternate candidates or send local paths to the borrower.
func AgentInstallations(name string) []string {
	path := os.Getenv("PATH")
	if profile := profilePath(); profile != "" {
		path = profile + string(os.PathListSeparator) + path
	}
	if runtime.GOOS == "windows" {
		return findWindowsAgents(name, path, os.Getenv("PATHEXT"))
	}
	return findAgents(name, path, false)
}

func findAgents(name, path string, first bool) []string {
	return findCandidates([]string{name}, path, first)
}

// Match Go's Windows LookPath order, but enumerate all adjacent wrappers
// for doctor. Shell aliases, functions and PowerShell scripts can differ.
func findWindowsAgents(name, path, ext string) []string {
	if filepath.Ext(name) != "" {
		return findAgents(name, path, false)
	}
	if ext == "" {
		ext = ".com;.exe;.bat;.cmd"
	}
	var names []string
	for e := range strings.SplitSeq(strings.ToLower(ext), ";") {
		if e != "" && !strings.ContainsAny(e, `/\:`) {
			names = append(names, name+"."+strings.TrimPrefix(e, "."))
		}
	}
	return findCandidates(names, path, false)
}

func localAgentDir(dir string) bool {
	return filepath.IsAbs(dir) && !strings.HasPrefix(dir, `\\`)
}

func findCandidates(names []string, path string, first bool) []string {
	var paths []string
	var files []os.FileInfo
	for _, dir := range filepath.SplitList(path) {
		if !localAgentDir(dir) {
			continue
		}
		for _, name := range names {
			p, err := exec.LookPath(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			if first {
				return []string{p}
			}
			info, err := os.Stat(p)
			if err != nil {
				continue
			}
			duplicate := false
			for _, other := range files {
				if os.SameFile(info, other) {
					duplicate = true
					break
				}
			}
			if !duplicate {
				files = append(files, info)
				paths = append(paths, p)
			}
		}
	}
	return paths
}

// AgentEnv refreshes only inherited PATH entries. Preserve an isolated
// environment that deliberately omits PATH or supplies its own override.
func AgentEnv(env []string) []string {
	if runtime.GOOS != "windows" {
		return env
	}
	return childEnv(env, profilePath(), os.Getenv("PATH"))
}

func childEnv(env []string, profile, process string) []string {
	if profile == "" || strings.EqualFold(profile, process) {
		return env
	}
	// Never introduce a search relative to a lease working directory.
	var dirs []string
	for _, dir := range filepath.SplitList(profile) {
		if localAgentDir(dir) {
			if strings.ContainsRune(dir, os.PathListSeparator) {
				dir = `"` + dir + `"`
			}
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		return env
	}
	updated := strings.Join(dirs, string(os.PathListSeparator))
	if process != "" {
		updated += string(os.PathListSeparator) + process
	}
	inherited := env == nil
	if inherited {
		env = os.Environ()
	}
	// os/exec retains the last entry for duplicate keys.
	for i := len(env) - 1; i >= 0; i-- {
		key, value, ok := strings.Cut(env[i], "=")
		if ok && strings.EqualFold(key, "PATH") {
			if !strings.EqualFold(value, process) {
				return env
			}
			out := append([]string(nil), env...)
			out[i] = key + "=" + updated
			return out
		}
	}
	if inherited {
		return append(env, "PATH="+updated)
	}
	return env
}
