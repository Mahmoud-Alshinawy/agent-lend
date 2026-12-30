package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/service"
)

func cmdService(ctx context.Context, a *app, args []string) error {
	pos, err := parse(a.flags("service", "install|restart|uninstall|status"), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("service needs install, restart, uninstall or status")
	}
	in, err := a.installer()
	if err != nil {
		return err
	}
	switch pos[0] {
	case "install":
		if err := in.Install(ctx); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "Lender daemon installed; it starts at login and is running now.")
		if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
			fmt.Fprintln(a.out, "Run `agent-lend doctor` to check the daemon and LAN firewall settings.")
		}
	case "restart":
		if err := in.Restart(ctx); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "Lender service restarted.")
	case "uninstall":
		if err := in.Uninstall(ctx); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "Lender daemon removed from auto-start.")
	case "status":
		if in.Installed(ctx) {
			paths, err := a.paths()
			if err != nil {
				return err
			}
			resp, err := service.Call(ctx, paths, service.ControlRequest{Op: service.OpStatus})
			if err != nil {
				return fmt.Errorf("auto-start installed, but the daemon did not respond; run agent-lend service restart: %w", err)
			}
			if resp.Status == nil {
				return errors.New("daemon did not return a status")
			}
			fmt.Fprintf(a.out, "installed, running on %s\n", resp.Status.Addr)
		} else {
			fmt.Fprintln(a.out, "not installed")
		}
	default:
		return usagef("service needs install, restart, uninstall or status, not %q", pos[0])
	}
	return nil
}

func cmdDoctor(ctx context.Context, a *app, args []string) error {
	if err := parseNoArgs(a.flags("doctor", ""), args); err != nil {
		return err
	}
	paths, err := a.paths()
	if err != nil {
		return err
	}
	in, err := a.installer()
	if err != nil {
		fmt.Fprintf(a.err, "auto-start check skipped: %v\n", err)
		in = nil
	}
	checks := service.Doctor(ctx, service.DoctorEnv{
		GOOS:      runtime.GOOS,
		Paths:     paths,
		Installer: in,
		Getenv:    os.Getenv,
		LookPath:  exec.LookPath,
		Stat:      os.Stat,
		Run:       service.ExecRunner,
		Status: func(ctx context.Context) (*service.DaemonStatus, error) {
			resp, err := service.Call(ctx, paths, service.ControlRequest{Op: service.OpStatus})
			return resp.Status, err
		},
	})
	failed := false
	for _, c := range checks {
		fmt.Fprintf(a.out, "[%-4s] %-19s %s\n", c.Severity, c.Name, c.Detail)
		if c.Fix != "" {
			fmt.Fprintf(a.out, "       fix: %s\n", c.Fix)
		}
		failed = failed || c.Severity == service.Fail
	}
	a.printAgentChecks(ctx, paths)
	if failed {
		return errors.New("doctor found problems")
	}
	return nil
}

func cmdDaemon(ctx context.Context, a *app, args []string) error {
	if err := parseNoArgs(a.flags("daemon", ""), args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	logger := log.New(a.err, "agent-lend: ", log.LstdFlags)
	opts := service.DaemonOptions{Paths: paths, Foreground: true}
	opts.Lender.Logger = logger
	if a.daemon != nil {
		a.daemon(&opts)
	}
	d, err := service.StartDaemon(ctx, opts)
	if err != nil {
		return err
	}
	logger.Printf("lending on %s (SPKI %s)", d.Addr(), d.SPKIPin())
	select {
	case <-ctx.Done():
	case <-d.ShutdownRequested():
	}
	logger.Printf("shutting down")
	return d.Stop()
}

// printAgentChecks reports, for each agent, whether borrowers can lease it
// and the exact commands that fix it. The running daemon's view is used when
// there is one (it re-detects, and sees its own PATH and config); otherwise
// detection runs here.
func (a *app) printAgentChecks(ctx context.Context, paths config.Paths) {
	var list []lender.AgentAvailability
	source := "daemon"
	resp, err := service.Call(ctx, paths, service.ControlRequest{Op: service.OpAgents})
	if err == nil && resp.Error == "" {
		list = resp.Agents
	} else {
		source = "local"
		cfg, cerr := loadLender(paths)
		if cerr != nil {
			cfg = config.DefaultLenderConfig()
		}
		list = lender.DetectLendableAgents(ctx, cfg)
	}
	for _, ag := range list {
		if ag.Binary != "" || ag.Reason == "not installed on the lender" {
			if note := agentPathNote(ag.Name, ag.Binary, platform.AgentInstallations(ag.Name)); note != "" {
				fmt.Fprintln(a.out, note)
			}
		}
		label := "agent:" + ag.Name
		if ag.Experimental {
			label += " (exp)"
		}
		if ag.Available {
			detail := ag.Binary
			if ag.Version != "" {
				detail += " (" + ag.Version + ")"
			}
			if ag.Detail != "" {
				detail += " (" + ag.Detail + ")"
			}
			if len(ag.Providers) > 0 {
				detail += "; providers: " + strings.Join(ag.Providers, ", ")
			}
			fmt.Fprintf(a.out, "[ok  ] %-19s lendable: %s\n", label, detail)
			continue
		}
		detail := ag.Reason
		if ag.Detail != "" {
			detail += " (" + ag.Detail + ")"
		}
		fmt.Fprintf(a.out, "[info] %-19s not lendable: %s\n", label, detail)
		for _, fix := range ag.Fixes {
			fmt.Fprintf(a.out, "       fix: %s\n", fix)
		}
	}
	if source == "local" && len(list) > 0 {
		fmt.Fprintln(a.out, "       (agent checks ran locally because the daemon did not return its agent list)")
	}
}

// Compare the actual lender executable to the CLI's local PATH without
// executing other installations. Keep these paths confined to local doctor.
func agentPathNote(agent, selected string, installations []string) string {
	if len(installations) == 0 {
		return ""
	}
	var alternatives []string
	lenderInfo, _ := os.Stat(selected)
	for _, path := range installations {
		info, _ := os.Stat(path)
		if path == selected || (info != nil && lenderInfo != nil && os.SameFile(info, lenderInfo)) {
			continue
		}
		alternatives = append(alternatives, borrower.CleanText(path, 512))
	}
	if len(alternatives) == 0 {
		return ""
	}
	if selected == "" {
		selected = "no executable found"
	}
	key := agent
	if key == "agy" {
		key = "antigravity"
	}
	return fmt.Sprintf("[warn] %-19s lender selected %s. Other PATH matches: %s\n       To pin a version, run agent-lend config set lender.%s_binary \"<absolute path>\" then agent-lend service restart", agent+" paths", borrower.CleanText(selected, 512), strings.Join(alternatives, ", "), key)
}
