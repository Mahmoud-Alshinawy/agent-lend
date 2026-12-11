// Command agent-lendd is the lender daemon without a console window. On
// Windows it is linked with -H=windowsgui and started at logon by Task
// Scheduler; it logs to daemon.log in the data directory.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/service"
)

// Set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout))
}

func run(args []string, stdin io.Reader, stdout io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Claude may be configured to call these through this binary too.
	if len(args) > 0 {
		var err error
		switch args[0] {
		case "_mcp-bridge":
			err = lender.RunMCPBridge(ctx, stdin, stdout)
		case "_statusline":
			err = lender.HandleStatusLine(ctx, stdin, stdout)
		default:
			err = fmt.Errorf("unknown argument %q", args[0])
		}
		if err != nil {
			return 1
		}
		return 0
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

	opts := service.DaemonOptions{Paths: paths}
	if cli := siblingCLI(); cli != "" {
		opts.Lender.LauncherOpts = []lender.LauncherOption{lender.WithSelfExecutable(cli)}
	}
	d, err := service.StartDaemon(ctx, opts)
	if err != nil {
		logger.Printf("start: %v", err)
		return 1
	}
	logger.Printf("%s lending on %s", version, d.Addr())
	<-ctx.Done()
	if err := d.Stop(); err != nil {
		logger.Printf("stop: %v", err)
	}
	return 0
}

// siblingCLI finds agent-lend next to this binary. Claude runs it for the
// MCP bridge and status line, which need a console-subsystem program.
func siblingCLI() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	name := "agent-lend"
	if filepath.Ext(exe) == ".exe" {
		name += ".exe"
	}
	cli := filepath.Join(filepath.Dir(exe), name)
	if _, err := os.Stat(cli); err != nil {
		return ""
	}
	return cli
}
