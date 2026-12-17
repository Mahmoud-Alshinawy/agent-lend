//go:build !windows

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestAgentWrapperWithInjectedProfile(t *testing.T) {
	fresh := filepath.Join(t.TempDir(), "fresh profile")
	if err := os.Mkdir(fresh, 0700); err != nil {
		t.Fatal(err)
	}
	stale := t.TempDir()
	t.Setenv("PATH", stale)
	write := func(dir, name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write(stale, "helper", "echo old")
	write(fresh, "helper", "echo new")
	write(fresh, "freshonly", "echo installed")
	wrapper := write(fresh, "wrapper", "helper && freshonly")
	pin := write(stale, "wrapper", "echo pinned && helper")
	env := []string{"PATH=" + stale}
	if AgentEnv(nil) != nil || !reflect.DeepEqual(AgentEnv(env), env) {
		t.Fatal("Unix environment changed")
	}
	if got, err := AgentPath("wrapper"); got != pin || err != nil {
		t.Fatalf("Unix selection = %q, %v", got, err)
	}
	for path, want := range map[string]string{wrapper: "new\ninstalled\n", pin: "pinned\nnew\n"} {
		bin, err := AgentPath(path)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin)
		cmd.Env = childEnv(env, fresh, stale)
		if got, err := cmd.CombinedOutput(); err != nil || string(got) != want {
			t.Fatalf("wrapper %q = %q, %v", path, got, err)
		}
	}
}
