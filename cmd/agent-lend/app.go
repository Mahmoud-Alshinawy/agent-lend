package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// Set at build time with -ldflags "-X main.version=...".
var (
	version = "dev"
	commit  = "none"
)

// Exit codes.
const (
	exitOK          = 0
	exitError       = 1
	exitUsage       = 2
	exitInterrupted = 130
)

type streams struct {
	in  io.Reader
	out io.Writer
	err io.Writer
}

// app carries the process environment; tests replace any of its hooks.
type app struct {
	streams
	paths     func() (config.Paths, error)
	terminal  func() borrower.Terminal
	findCLI   func(agent string) (string, error)
	dial      borrower.DialOptions
	approver  platform.Approver
	installer func() (*daemon.Installer, error)
	// daemon adjusts daemon options before start (tests inject mocks).
	daemon func(*daemon.DaemonOptions)
	// spawnDaemon starts a background daemon for `api service start`
	// (default: a detached `agent-lend daemon` process).
	spawnDaemon func(config.Paths) error

	// openTTY opens the controlling terminal. Questions go there when stdin is
	// a pipe or a file.
	openTTY func() (*borrower.OSTerminal, error)
	tty     *borrower.OSTerminal

	stdin *bufio.Reader
	ctx   context.Context
}

func newApp(s streams) *app {
	return &app{
		streams:   s,
		paths:     config.ResolvePaths,
		terminal:  func() borrower.Terminal { return borrower.StdTerminal() },
		installer: daemon.NewInstaller,
		findCLI:   borrower.FindAgentCLI,
		openTTY:   openTTY,
	}
}

type command struct {
	name    string
	aliases []string
	group   string
	args    string
	summary string
	hidden  bool
	run     func(ctx context.Context, a *app, args []string) error
}

func commands() []command {
	return []command{
		{name: "init", group: "Setup", summary: "Quick setup wizard for this machine", run: cmdInit},
		{name: "config", group: "Setup", args: "get|set <key> [value] | gemini [--status|--remove]", summary: "Read or change a setting", run: cmdConfig},
		{name: "doctor", group: "Setup", summary: "Check this machine for problems", run: cmdDoctor},
		{name: "service", group: "Setup", args: "install|restart|uninstall|status", summary: "Manage the auto-start lender daemon", run: cmdService},

		{name: "lend", group: "Lend", summary: "Start the lender daemon in the foreground", run: cmdLend},
		{name: "invite", aliases: []string{"pair"}, group: "Lend", summary: "Print a single-use join command for a borrower", run: cmdPair},
		{name: "watch", group: "Lend", summary: "Live dashboard of active leases and quota", run: cmdWatch},
		{name: "peers", group: "Lend", args: "[list|remove|trust|untrust]", summary: "Manage paired friends and auto-approve rules", run: cmdPeers},
		{name: "stop", group: "Lend", args: "[lease-id]", summary: "End a borrowed or lent lease", run: cmdStop},
		{name: "status", group: "Lend", summary: "Show leases you hold and lend", run: cmdStatus},

		{name: "join", group: "Borrow", args: "[alend1:invite]", summary: "Pair with a lender using its invite", run: cmdJoin},
		{name: "use", aliases: []string{"borrow"}, group: "Borrow", args: "[agent] [prompt] [-- agent args]", summary: "Run a borrowed agent: your CLI, the lender's account", run: cmdUse},
		{name: "history", aliases: []string{"sessions"}, group: "Borrow", summary: "Browse and continue past borrowed sessions", run: cmdHistory},

		// Backward-compatible aliases (hidden from grouped help, still runnable).
		{name: "daemon", hidden: true, summary: "Run the lender daemon in the foreground", run: cmdDaemon},
		{name: "request", hidden: true, summary: "Removed with chat mode", run: cmdChatRemoved("request")},
		{name: "open", hidden: true, summary: "Removed with chat mode", run: cmdChatRemoved("open")},
		{name: "release", hidden: true, args: "[lease-id]", summary: "Borrower: end a lease early", run: cmdRelease},
		{name: "revoke", hidden: true, args: "[lease-id]", summary: "Lender: end a borrower's lease now", run: cmdRevoke},

		{name: "version", summary: "Print the version", run: cmdVersion},
		{name: "_statusline", hidden: true, run: cmdStatusLine},
		// Machine-readable JSON/NDJSON bridge for apps that drive agent-lend.
		{name: "api", hidden: true, summary: "Machine-readable JSON interface", run: cmdAPI},
	}
}

func run(args []string, s streams) int {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	go func() {
		// The first signal decides. Later ones must not cut the cleanup short.
		select {
		case sig := <-signals:
			cancel(&borrower.SignalError{Signal: sig})
		case <-ctx.Done():
		}
	}()
	return newApp(s).run(ctx, args)
}

func (a *app) run(ctx context.Context, args []string) int {
	a.ctx = ctx
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		a.usage(a.out)
		return exitOK
	}
	if args[0] == "--version" {
		args[0] = "version"
	}
	for _, c := range commands() {
		matched := c.name == args[0]
		if !matched {
			for _, alias := range c.aliases {
				if alias == args[0] {
					matched = true
					break
				}
			}
		}
		if !matched {
			continue
		}
		err := c.run(ctx, a, args[1:])
		return a.exitCode(ctx, err)
	}
	fmt.Fprintf(a.err, "agent-lend: unknown command %q\n", sanitizeMenuText(args[0]))
	if sug := suggestCommand(args[0]); sug != "" {
		fmt.Fprintf(a.err, "\nDid you mean '%s'?\n", sug)
	}
	fmt.Fprintln(a.err)
	a.usage(a.err)
	return exitUsage
}

func (a *app) usage(w io.Writer) {
	fmt.Fprintln(w, "Usage: agent-lend <command> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Setup:")
	fmt.Fprintln(w, "  init       Quick setup wizard for this machine")
	fmt.Fprintln(w, "  config     Read or change a setting")
	fmt.Fprintln(w, "  doctor     Check this machine for problems")
	fmt.Fprintln(w, "  service    Manage the auto-start lender daemon")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Lend:")
	fmt.Fprintln(w, "  lend       Start the lender daemon in the foreground")
	fmt.Fprintln(w, "  invite     Print a single-use join command for a borrower")
	fmt.Fprintln(w, "  watch      Live dashboard of active leases and quota")
	fmt.Fprintln(w, "  peers      Manage paired friends and auto-approve rules")
	fmt.Fprintln(w, "  stop       End a borrowed or lent lease")
	fmt.Fprintln(w, "  status     Show leases you hold and lend")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Borrow:")
	fmt.Fprintln(w, "  join       Pair with a lender (run or paste the invite command)")
	fmt.Fprintln(w, "  use        Start or resume a lease. Use <agent> --continue for the latest local conversation")
	fmt.Fprintln(w, "  history    Browse and continue past borrowed sessions")
	fmt.Fprintln(w, "  stop       End a borrowed or lent lease")
	fmt.Fprintln(w, "  status     Show leases you hold and lend")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Run `agent-lend <command> -h` for a command's flags.")
}

// usageError marks bad flags or arguments (exit 2).
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error { return usageError{fmt.Sprintf(format, args...)} }

// exitStatus passes a remote process's exit code through.
type exitStatus struct{ code int }

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", e.code) }

func (a *app) exitCode(ctx context.Context, err error) int {
	var ue usageError
	var es exitStatus
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, flag.ErrHelp):
		return exitOK
	case errors.Is(err, errPickCancelled):
		fmt.Fprintln(a.err, "Cancelled.")
		return exitOK
	case errors.As(err, &es):
		return es.code
	case errors.As(err, &ue):
		fmt.Fprintf(a.err, "agent-lend: %s\n", sanitizeMenuText(err.Error()))
		return exitUsage
	case ctx.Err() != nil:
		var se *borrower.SignalError
		if errors.As(context.Cause(ctx), &se) {
			return borrower.SignalExitCode(se.Signal)
		}
		return exitInterrupted
	}
	fmt.Fprintf(a.err, "agent-lend: %s\n", sanitizeMenuText(err.Error()))
	return exitError
}

// flags returns a FlagSet whose usage names the command.
func (a *app) flags(name, args string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.err)
	fs.Usage = func() {
		fmt.Fprintf(a.err, "Usage: agent-lend %s [flags] %s\n", name, args)
		fs.PrintDefaults()
	}
	return fs
}

// chatRemoved tells users of old commands and flags what to do instead.
const chatRemoved = "chat mode was removed. `agent-lend use` runs your own agent CLI on the lender's account"

// chatOnlyFlags existed for chat mode alone. Scripts that still pass them get
// a reason instead of an unknown-flag error.
var chatOnlyFlags = []string{"chat", "mode", "allow", "turns", "private", "summary"}

func cmdChatRemoved(name string) func(context.Context, *app, []string) error {
	return func(context.Context, *app, []string) error {
		return usagef("%q is gone: %s", name, chatRemoved)
	}
}

// parse accepts flags before and after positional arguments, which the
// standard library alone does not, while honoring POSIX "--" termination.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			return append(positional, args[1:]...), nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			args = args[1:]
			continue
		}
		name := strings.TrimPrefix(arg, "-")
		name = strings.TrimPrefix(name, "-")
		hasEq := strings.Contains(name, "=")
		if hasEq {
			name, _, _ = strings.Cut(name, "=")
		}
		if fs.Lookup(name) == nil && slices.Contains(chatOnlyFlags, name) {
			return nil, usagef("--%s is gone: %s", name, chatRemoved)
		}
		take := 1
		if !hasEq {
			if f := fs.Lookup(name); f != nil {
				if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
					if len(args) >= 2 {
						take = 2
					}
				}
			}
		}
		if err := fs.Parse(args[:take]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usageError{err.Error()}
		}
		args = args[take:]
	}
	return positional, nil
}

// parseNoArgs parses flags and rejects any unexpected positional arguments.
func parseNoArgs(fs *flag.FlagSet, args []string) error {
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("unexpected argument %q", pos[0])
	}
	return nil
}

func (a *app) resolvePaths() (config.Paths, error) {
	p, err := a.paths()
	if err != nil {
		return p, err
	}
	return p, p.EnsureDirs()
}

// prompt asks a question on the terminal, returning def for an empty answer.
func (a *app) prompt(question, def string) (string, error) {
	answers, show, err := a.questions()
	if err != nil {
		return "", err
	}
	if def != "" {
		fmt.Fprintf(show, "%s [%s]: ", question, def)
	} else {
		fmt.Fprintf(show, "%s: ", question)
	}
	line, err := answers.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if answer := strings.TrimSpace(line); answer != "" {
		return answer, nil
	}
	if err != nil && def == "" {
		return "", errors.New("no answer on stdin")
	}
	return def, nil
}

// listFlag collects a repeatable, comma-separable flag.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }

func (l *listFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			*l = append(*l, part)
		}
	}
	return nil
}

func cmdVersion(_ context.Context, a *app, args []string) error {
	if err := parseNoArgs(a.flags("version", ""), args); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "agent-lend %s (%s)\n", version, commit)
	return nil
}
