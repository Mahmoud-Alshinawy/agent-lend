package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// Severity grades a doctor finding.
type Severity string

const (
	OK   Severity = "ok"
	Warn Severity = "warn"
	Fail Severity = "fail"
)

// Check is one doctor finding. Fix, when set, is a command that resolves it.
type Check struct {
	Name     string
	Severity Severity
	Detail   string
	Fix      string
}

// DoctorEnv is what the doctor inspects; tests substitute every field.
type DoctorEnv struct {
	GOOS      string
	Paths     config.Paths
	Installer *Installer
	Getenv    func(string) string
	LookPath  func(string) (string, error)
	Stat      func(string) (os.FileInfo, error)
	Run       Runner
	// Status asks the running daemon for its status.
	Status func(context.Context) (*DaemonStatus, error)
}

// sessionVars are what approval dialogs and notifications need on Linux.
var sessionVars = []string{"WAYLAND_DISPLAY", "DISPLAY", "DBUS_SESSION_BUS_ADDRESS"}

// Doctor runs every check that applies to env.GOOS.
func Doctor(ctx context.Context, env DoctorEnv) []Check {
	checks := []Check{checkConfigDir(env)}

	cfg, err := config.LoadLenderConfig(env.Paths.LenderConfigPath())
	switch {
	case errors.Is(err, os.ErrNotExist):
		cfg = config.DefaultLenderConfig()
		checks = append(checks, Check{Name: "lender config", Severity: Warn,
			Detail: "lender.json not found; using defaults", Fix: "agent-lend init"})
	case err != nil:
		cfg = config.DefaultLenderConfig()
		checks = append(checks, Check{Name: "lender config", Severity: Fail, Detail: err.Error()})
	default:
		checks = append(checks, Check{Name: "lender config", Severity: OK,
			Detail: fmt.Sprintf("listen %s, reserve %d%%", cfg.ListenAddr, cfg.ReservePct)})
	}

	if p, err := env.LookPath(cfg.ClaudeBinary); err != nil {
		checks = append(checks, Check{Name: "claude binary", Severity: Warn,
			Detail: fmt.Sprintf("%q not found on PATH; lending will fail", cfg.ClaudeBinary),
			Fix:    "agent-lend config set lender.claude_binary /path/to/claude"})
	} else {
		checks = append(checks, Check{Name: "claude binary", Severity: OK, Detail: p})
	}

	if p, ok := protocol.FindTailscaleBinary(env.GOOS, env.LookPath, env.Stat, env.Getenv); ok {
		checks = append(checks, Check{Name: "tailscale", Severity: OK, Detail: p})
	} else {
		checks = append(checks, Check{Name: "tailscale", Severity: Warn,
			Detail: "not installed; borrowers can only reach this machine on the LAN"})
	}

	if st, err := env.Status(ctx); err != nil {
		checks = append(checks, Check{Name: "daemon", Severity: Warn, Detail: err.Error()})
	} else {
		checks = append(checks, Check{Name: "daemon", Severity: OK,
			Detail: fmt.Sprintf("running on %s, %d lease(s)", st.Addr, len(st.Leases))})
	}

	installed := env.Installer != nil && env.Installer.Installed(ctx)
	if installed {
		checks = append(checks, Check{Name: "auto-start", Severity: OK, Detail: "installed"})
	} else {
		checks = append(checks, Check{Name: "auto-start", Severity: Warn,
			Detail: "not installed", Fix: "agent-lend service install"})
	}

	switch env.GOOS {
	case "linux":
		checks = append(checks, checkLinuxSession(ctx, env, installed)...)
	case "windows":
		checks = append(checks, checkWindowsFirewall(ctx, env))
	}
	return checks
}

func checkConfigDir(env DoctorEnv) Check {
	info, err := env.Stat(env.Paths.ConfigDir)
	if err != nil {
		return Check{Name: "config dir", Severity: Warn, Detail: env.Paths.ConfigDir + " does not exist", Fix: "agent-lend init"}
	}
	if env.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return Check{Name: "config dir", Severity: Fail,
			Detail: fmt.Sprintf("%s is %v; other users could read tokens", env.Paths.ConfigDir, info.Mode().Perm()),
			Fix:    "chmod 700 " + shellQuote(env.Paths.ConfigDir)}
	}
	return Check{Name: "config dir", Severity: OK, Detail: env.Paths.ConfigDir}
}

func checkLinuxSession(ctx context.Context, env DoctorEnv, installed bool) []Check {
	missing := missingSessionVars(env.Getenv)
	var checks []Check
	if len(missing) > 0 {
		checks = append(checks, Check{Name: "desktop session", Severity: Warn,
			Detail: "not set in this shell: " + strings.Join(missing, ", ") + "; approval dialogs need a graphical session"})
	} else {
		checks = append(checks, Check{Name: "desktop session", Severity: OK, Detail: "display and D-Bus available"})
	}
	if !installed {
		return checks
	}

	out, err := env.Run(ctx, "systemctl", "--user", "show-environment")
	if err != nil {
		return append(checks, Check{Name: "service environment", Severity: Warn,
			Detail: "could not read the systemd --user environment: " + err.Error()})
	}
	have := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, _, ok := strings.Cut(line, "="); ok {
			have[k] = true
		}
	}
	var absent []string
	display := have["WAYLAND_DISPLAY"] || have["DISPLAY"]
	if !display {
		absent = append(absent, "WAYLAND_DISPLAY/DISPLAY")
	}
	if !have["DBUS_SESSION_BUS_ADDRESS"] {
		absent = append(absent, "DBUS_SESSION_BUS_ADDRESS")
	}
	if len(absent) == 0 {
		return append(checks, Check{Name: "service environment", Severity: OK, Detail: "systemd --user sees the desktop session"})
	}
	return append(checks, Check{Name: "service environment", Severity: Fail,
		Detail: "systemd --user is missing " + strings.Join(absent, ", ") + "; the daemon cannot show approval dialogs",
		Fix:    "systemctl --user import-environment " + strings.Join(sessionVars, " ") + " && systemctl --user restart " + SystemdUnitName})
}

func missingSessionVars(getenv func(string) string) []string {
	var missing []string
	if getenv("WAYLAND_DISPLAY") == "" && getenv("DISPLAY") == "" {
		missing = append(missing, "WAYLAND_DISPLAY or DISPLAY")
	}
	if getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		missing = append(missing, "DBUS_SESSION_BUS_ADDRESS")
	}
	return missing
}

func checkWindowsFirewall(ctx context.Context, env DoctorEnv) Check {
	if _, err := env.Run(ctx, "netsh", "advfirewall", "firewall", "show", "rule", "name=agent-lend"); err == nil {
		return Check{Name: "firewall", Severity: OK, Detail: "inbound rule present"}
	}
	exe := "agent-lendd.exe"
	if env.Installer != nil {
		exe = env.Installer.Exe
	}
	return Check{Name: "firewall", Severity: Warn,
		Detail: "no inbound rule; LAN borrowers may be blocked. Run once in an Administrator PowerShell:",
		Fix:    FirewallRuleCommand(exe)}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
