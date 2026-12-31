// Command agent-lendd is the lender daemon without a console window. On
// Windows it is linked with -H=windowsgui and started at logon by Task
// Scheduler; it logs to daemon.log in the data directory.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
)

// Set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(args) > 0 {
		return 1
	}

	paths, err := config.ResolvePaths()
	if err != nil {
		return 1
	}
	if err := paths.EnsureDirs(); err != nil {
		return 1
	}
	logFile, err := os.OpenFile(filepath.Join(paths.DataDir, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 1
	}
	defer func() { _ = logFile.Close() }()
	logger := log.New(logFile, "agent-lendd: ", log.LstdFlags)

	opts := daemon.DaemonOptions{Paths: paths}
	opts.Lender.Logger = logger
	d, err := daemon.StartDaemon(ctx, opts)
	if err != nil {
		logger.Printf("start: %v", err)
		return 1
	}
	logger.Printf("%s lending on %s", version, d.Addr())
	select {
	case <-ctx.Done():
	case <-d.ShutdownRequested():
	}
	if err := d.Stop(); err != nil {
		logger.Printf("stop: %v", err)
	}
	return 0
}
