package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
)

// `agent-lend api service stop` asks over the control channel, so the
// background daemon must exit on that request and not only on a signal.
func TestShutdownRequestStopsDaemon(t *testing.T) {
	dir := t.TempDir()
	for _, env := range []string{"XDG_CONFIG_HOME", "APPDATA"} {
		t.Setenv(env, filepath.Join(dir, "config"))
	}
	for _, env := range []string{"XDG_DATA_HOME", "LOCALAPPDATA"} {
		t.Setenv(env, filepath.Join(dir, "data"))
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(paths.DataDir, dir) || !strings.HasPrefix(paths.ConfigDir, dir) {
		t.Fatalf("test would use real folders: %+v", paths)
	}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	if err := config.WriteJSONAtomic(paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}

	exit := make(chan int, 1)
	go func() { exit <- run(nil, strings.NewReader(""), &strings.Builder{}) }()

	deadline := time.Now().Add(20 * time.Second)
	for {
		_, err := daemon.Call(context.Background(), paths, daemon.ControlRequest{Op: daemon.OpShutdown})
		if err == nil {
			break
		}
		select {
		case code := <-exit:
			t.Fatalf("daemon exited early with %d", code)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon never answered: %v", err)
		}
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("exit code %d, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon ignored the shutdown request")
	}
}
