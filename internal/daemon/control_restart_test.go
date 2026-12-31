package daemon

import (
	"context"
	"net"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
)

// A daemon that is still shutting down must not remove the control channel
// of the one that replaced it.
func TestControl_CloseKeepsSuccessor(t *testing.T) {
	t.Parallel()
	paths := testPaths(t)
	entered, release := make(chan struct{}), make(chan struct{})
	old, err := startControlServer(paths, func(context.Context, ControlRequest) ControlResponse {
		close(entered)
		<-release
		return ControlResponse{}
	})
	if err != nil {
		t.Fatal(err)
	}
	// The unfinished request keeps old.Close waiting after it stops listening.
	called := make(chan struct{})
	go func() {
		defer close(called)
		_, _ = Call(context.Background(), paths, ControlRequest{Op: OpStatus})
	}()
	<-entered
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = old.Close()
	}()
	for deadline := time.Now().Add(5 * time.Second); daemonAnswers(paths); {
		if time.Now().After(deadline) {
			t.Fatal("old control server still answers")
		}
		time.Sleep(time.Millisecond)
	}

	next, err := startControlServer(paths, func(context.Context, ControlRequest) ControlResponse { return ControlResponse{} })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	close(release)
	<-closed
	<-called
	if _, err := Call(context.Background(), paths, ControlRequest{Op: OpStatus}); err != nil {
		t.Fatalf("new daemon unreachable after the old one finished closing: %v", err)
	}
}

// Once the daemon stops answering, its port must be free for the next one.
func TestDaemon_StopFreesPortBeforeControl(t *testing.T) {
	t.Parallel()
	for range 10 {
		paths := testPaths(t)
		cfg := config.DefaultLenderConfig()
		cfg.ListenAddr = "127.0.0.1:0"
		d, err := StartDaemon(t.Context(), DaemonOptions{Paths: paths, Config: &cfg})
		if err != nil {
			t.Fatal(err)
		}
		addr := d.Addr()
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			_ = d.Stop()
		}()
		for daemonAnswers(paths) {
			time.Sleep(100 * time.Microsecond)
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Errorf("port still taken after the daemon stopped answering: %v", err)
		} else {
			_ = ln.Close()
		}
		<-stopped
	}
}

// A process that is just being started holds copies of this one's sockets until
// its program is loaded. The daemon starts agent CLIs at any time, so stopping
// has to outlast that, or its successor finds the port or the channel in use.
//
// Not parallel: other tests check that ports are free too.
func TestDaemon_StopWhileStartingPrograms(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for ctx.Err() == nil {
				_ = exec.CommandContext(ctx, self, "-test.run=^$").Run()
			}
		})
	}
	defer wg.Wait()
	defer cancel()

	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	paths := testPaths(t)
	for i := range 100 {
		d, err := StartDaemon(ctx, DaemonOptions{Paths: paths, Config: &cfg})
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		addr := d.Addr()
		if err := d.Stop(); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("stop %d left the port in use: %v", i, err)
		}
		_ = ln.Close()
	}
}
