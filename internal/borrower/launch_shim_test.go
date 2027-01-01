package borrower

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

const (
	npmNodeShim = "@ECHO off\r\nSETLOCAL\r\nCALL :find_dp0\r\n\r\nIF EXIST \"%dp0%\\node.exe\" (\r\n  SET \"_prog=%dp0%\\node.exe\"\r\n) ELSE (\r\n  SET \"_prog=node\"\r\n)\r\n\r\nendLocal & goto #_undefined_# 2>NUL || title %COMSPEC% & \"%_prog%\"  \"%dp0%\\pkg\\tool.js\" %*\r\n"
	npmExeShim  = "@ECHO off\r\nSETLOCAL\r\nCALL :find_dp0\r\n\"%dp0%\\pkg\\tool.exe\"   %*\r\n"
)

func TestWithoutShim(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	node, js, exe := write("node.exe", ""), write("pkg/tool.js", ""), write("pkg/tool.exe", "")
	args := []string{"exec", "--", "a \"b\" & calc %PATH%\nc"}
	for _, tc := range []struct {
		name, path, want string
		args             []string
	}{
		{"node shim", write("a.cmd", npmNodeShim), node, append([]string{js}, args...)},
		{"exe shim", write("b.cmd", npmExeShim), exe, args},
		{"no shim", exe, exe, args},
		{"unknown script", write("c.bat", "@echo off\r\nwsl tool %*\r\n"), "", nil},
		{"node options", write("d.cmd", "\"%_prog%\" --flag \"%dp0%\\pkg\\tool.js\" %*\r\n"), "", nil},
		{"missing target", write("e.cmd", "\"%dp0%\\gone.exe\" %*\r\n"), "", nil},
	} {
		got, err := WithoutShim(LaunchSpec{Path: tc.path, Args: args})
		if tc.want == "" {
			if err == nil || !strings.Contains(err.Error(), "prompt") {
				t.Errorf("%s: started %q, %v", tc.name, got.Path, err)
			}
			continue
		}
		if err != nil || got.Path != tc.want || !reflect.DeepEqual(got.Args, tc.args) {
			t.Errorf("%s: %q %q, %v", tc.name, got.Path, got.Args, err)
		}
	}
}

// The files in testdata/shims were written by the real tools, told that they
// run on Windows, for a command in JavaScript and one that is an .exe:
// pnpm 10.x and Yarn 1.22.22 by a global install, npm-*.cmd by cmd-shim 9.0.2
// (npm's library) and pnpm-pinned-node.cmd by @zkochan/cmd-shim 9.0.8 (pnpm's)
// for a Node.js that pnpm manages. Only the folder they ran in was renamed.
func TestWithoutShim_GeneratedFiles(t *testing.T) {
	const nodeTool, exeTool = `global/5/.pnpm/tool-node@file+..+..+..+..+tool-node-1.0.0.tgz/node_modules/tool-node/bin/tool.js`,
		`global/5/.pnpm/tool-exe@file+..+..+..+..+tool-exe-1.0.0.tgz/node_modules/tool-exe/bin/claude.exe`
	args := []string{"--print", "--", "a \"b\" & calc %PATH%\nc"}
	old := lookPath
	t.Cleanup(func() { lookPath = old })
	lookPath = func(string) (string, error) { return "/path/node", nil }
	for _, tc := range []struct {
		file, at, target string
		node             bool
		nodePath         string
	}{
		{"npm-node.cmd", "a/bin/tool.cmd", "tool-node/bin/tool.js", true, ""},
		{"npm-exe.cmd", "a/bin/tool.cmd", "tool-exe/bin/claude.exe", false, ""},
		{"pnpm10-node.cmd", "tool.cmd", nodeTool, true, `C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\node_modules;mine`},
		{"pnpm10-exe.cmd", "tool.cmd", exeTool, false, `C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\node_modules;mine`},
		{"pnpm-pinned-node.cmd", "a/bin/tool.cmd", "tool-node/bin/tool.js", true, ""},
		{"yarn1-node.cmd", "node_modules/.bin/tool.cmd", "node_modules/tool-node/bin/tool.js", true, ""},
		{"yarn1-exe.cmd", "node_modules/.bin/tool.cmd", "node_modules/tool-exe/bin/claude.exe", false, ""},
		{"yarn1-global.cmd", "b/bin/tool.cmd", "g/node_modules/tool-node/bin/tool.js", true, ""},
	} {
		t.Run(tc.file, func(t *testing.T) {
			root := t.TempDir()
			put := func(name string, body []byte) string {
				p := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, body, 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			}
			fixture := func(name string) []byte {
				b, err := os.ReadFile(filepath.Join("testdata", "shims", name))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			shim, target := put(tc.at, fixture(tc.file)), put(tc.target, nil)
			if tc.file == "yarn1-global.cmd" {
				put("g/node_modules/.bin/toolnode.cmd", fixture("yarn1-node.cmd"))
			}
			check := func(node string) {
				t.Helper()
				got, err := WithoutShim(LaunchSpec{Path: shim, Args: args, Env: []string{"A=b", "Node_Path=mine"}})
				if err != nil {
					t.Fatal(err)
				}
				wantPath, wantArgs := target, args
				if tc.node {
					wantPath, wantArgs = node, append([]string{target}, args...)
				}
				if got.Path != wantPath || !reflect.DeepEqual(got.Args, wantArgs) {
					t.Errorf("starts %q %q", got.Path, got.Args)
				}
				env := strings.Join(got.Env, "\n")
				if tc.nodePath == "" && env != "A=b\nNode_Path=mine" || !strings.HasSuffix(env, tc.nodePath) {
					t.Errorf("env = %q", got.Env)
				}
			}
			check("/path/node")
			if tc.node && tc.file != "pnpm-pinned-node.cmd" && tc.file != "yarn1-global.cmd" {
				check(put(filepath.Dir(tc.at)+"/node.exe", nil))
			}
			// Anything added to the file may matter, so it is refused.
			put(tc.at, append([]byte("@set X=1\r\n@wsl tool %*\r\n"), fixture(tc.file)...))
			if got, err := WithoutShim(LaunchSpec{Path: shim}); err == nil && !strings.HasPrefix(tc.file, "npm-") {
				t.Errorf("a changed file started %q", got.Path)
			}
		})
	}
}

// pnpm 12 can add a header that lets pnpm choose the version. The header is
// copied from the text in pnpm.exe, since that version is a Windows program.
func TestWithoutShim_PnpmVersionPicker(t *testing.T) {
	dir := t.TempDir()
	body := "@IF DEFINED PNPM_SHIM_BYPASS GOTO :pnpm_shim_fallback\r\n@IF NOT EXIST \"%~dp0\\pnpm.exe\" GOTO :pnpm_shim_fallback\r\n" +
		"@\"%~dp0\\pnpm.exe\" --shim \"tool\" \"%~f0\" -- %*\r\n@EXIT /B\r\n:pnpm_shim_fallback\r\n@\"%~dp0\\tool.exe\"  %*\r\n"
	for name, text := range map[string]string{"tool.cmd": body, "tool.exe": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := WithoutShim(LaunchSpec{Path: filepath.Join(dir, "tool.cmd")})
	if err != nil || got.Path != filepath.Join(dir, "tool.exe") {
		t.Errorf("starts %q, %v", got.Path, err)
	}
}

// TestWithoutShim_PromptSurvives runs a real shim, which only cmd.exe can.
func TestWithoutShim_PromptSurvives(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("cmd.exe only")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("needs Node.js")
	}
	dir := t.TempDir()
	shim := filepath.Join(dir, "tool.cmd")
	if err := os.Mkdir(filepath.Join(dir, "pkg"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "tool.js"), []byte("process.stdout.write(process.argv.slice(2).join('|'))"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shim, []byte(npmNodeShim), 0o700); err != nil {
		t.Fatal(err)
	}
	prompt := "say \"hi\" & echo INJECTED> pwned.txt %OS%\nsecond line"
	spec, err := WithoutShim(LaunchSpec{Path: shim, Args: []string{"--", prompt}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "--|"+prompt {
		t.Errorf("tool got %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned.txt")); err == nil {
		t.Error("the prompt ran a command")
	}
}
