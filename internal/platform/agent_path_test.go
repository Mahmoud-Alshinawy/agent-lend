package platform

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAgentPathSearchOrder(t *testing.T) {
	newDir, oldDir := t.TempDir(), t.TempDir()
	name := "example-agent.exe"
	latest, stale := filepath.Join(newDir, name), filepath.Join(oldDir, name)
	for _, file := range []string{latest, stale} {
		if err := os.WriteFile(file, []byte("fake"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", oldDir)
	t.Chdir(oldDir)
	path := strings.Join([]string{".", "", newDir, newDir, oldDir}, string(os.PathListSeparator))
	if got := findAgents(name, path, true); !reflect.DeepEqual(got, []string{latest}) {
		t.Fatalf("first match = %q, want new installation", got)
	}
	if got := findAgents(name, path, false); !reflect.DeepEqual(got, []string{latest, stale}) {
		t.Fatalf("diagnostic matches = %q", got)
	}
	if got, err := AgentPath(stale); err != nil || got != stale {
		t.Fatalf("explicit installation = %q, %v", got, err)
	}
	if got := os.Getenv("PATH"); got != oldDir {
		t.Fatalf("mutated global PATH to %q", got)
	}
}

func TestAgentHelperPath(t *testing.T) {
	fresh, stale := filepath.Join(t.TempDir(), "new tools"), t.TempDir()
	if err := os.Mkdir(fresh, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stale)
	for _, f := range []string{filepath.Join(fresh, "helper.exe"), filepath.Join(stale, "helper.exe"), filepath.Join(fresh, "new.exe")} {
		if err := os.WriteFile(f, []byte(filepath.Dir(f)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	base := []string{"HOME=isolated", "Path=" + stale, "CUSTOM=keep"}
	got := childEnv(base, fresh, stale)
	wantPath := fresh + string(os.PathListSeparator) + stale
	if !reflect.DeepEqual(got, []string{"HOME=isolated", "Path=" + wantPath, "CUSTOM=keep"}) {
		t.Errorf("child environment = %q", got)
	}
	for _, name := range []string{"helper.exe", "new.exe"} {
		paths := findAgents(name, strings.TrimPrefix(got[1], "Path="), true)
		if len(paths) != 1 || filepath.Dir(paths[0]) != fresh {
			t.Errorf("helper %s = %q", name, paths)
		}
	}
	if base[1] != "Path="+stale || os.Getenv("PATH") != stale {
		t.Fatal("mutated daemon environment")
	}
	for _, env := range [][]string{{"HOME=isolated"}, {"pAtH=override"}, {"Path=" + stale, "PATH=override"}, {"PATH="}} {
		if !reflect.DeepEqual(childEnv(env, fresh, stale), env) {
			t.Fatalf("changed explicit environment %q", env)
		}
	}
	if !reflect.DeepEqual(childEnv(base, "", stale), base) || childEnv(nil, "", stale) != nil {
		t.Fatal("missing profile changed environment")
	}
}

func TestAgentExtensions(t *testing.T) {
	dir := t.TempDir()
	exe, cmd := filepath.Join(dir, "tool.exe"), filepath.Join(dir, "tool.cmd")
	for _, file := range []string{exe, cmd} {
		if err := os.WriteFile(file, []byte("fake"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(exe, filepath.Join(dir, "tool.bat")); err != nil {
		t.Fatal(err)
	}
	if got := findWindowsAgents("tool", dir, "CMD;.EXE;.cmd;.BAT"); !reflect.DeepEqual(got, []string{cmd, exe}) {
		t.Fatalf("installations = %q", got)
	}
}

func TestAgentHelperSkipsRelativeProfileEntries(t *testing.T) {
	dir := t.TempDir()
	path := strings.Join([]string{"", ".", dir, "relative"}, string(os.PathListSeparator))
	got := childEnv([]string{"PATH=old"}, path, "old")
	if want := "PATH=" + dir + string(os.PathListSeparator) + "old"; got[0] != want {
		t.Fatalf("child PATH = %q, want %q", got[0], want)
	}
}
