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
