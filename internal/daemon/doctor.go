package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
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

	checks = append(checks, checkPrices(time.Now()))

	installed := env.Installer != nil && env.Installer.Installed(ctx)
	st, err := env.Status(ctx)
	if err != nil || st == nil {
		c := Check{Name: "daemon", Severity: Warn, Detail: "daemon did not return a status"}
		if err != nil {
			c.Detail = err.Error()
		}
		if installed {
			c.Fix = "agent-lend service restart"
			if env.GOOS == "windows" {
				c.Detail += ". Check " + filepath.Join(env.Paths.DataDir, "daemon.log") + " if restart fails"
			}
		}
		checks = append(checks, c)
	} else {
		checks = append(checks, Check{Name: "daemon", Severity: OK,
			Detail: fmt.Sprintf("running on %s, %d lease(s)", st.Addr, len(st.Leases))})
	}

	if installed {
		checks = append(checks, Check{Name: "auto-start", Severity: OK, Detail: "installed"})
	} else {
		checks = append(checks, Check{Name: "auto-start", Severity: Warn,
			Detail: "not installed", Fix: "agent-lend service install"})
	}

	listen := cfg.ListenAddr
	if st != nil && st.Addr != "" {
		listen = st.Addr
	}
	if env.GOOS == "linux" {
		checks = append(checks, checkLinuxSession(ctx, env, installed)...)
	}
	if env.GOOS == "windows" || env.GOOS == "linux" {
		if c := checkFirewall(ctx, env, listen, st != nil && st.Foreground); c.Name != "" {
			checks = append(checks, c)
		}
	}
	return checks
}

// priceWarning is how long before the end of the price list doctor warns.
const priceWarning = 30 * 24 * time.Hour

// checkPrices says how long dollar budgets will keep working.
func checkPrices(now time.Time) Check {
	c := Check{Name: "model prices", Severity: OK}
	end, own, err := proxypolicy.PricesExpire(now)
	advice := "update agent-lend to keep lending with dollar budgets"
	if own {
		advice = "check the prices in your AGENT_LEND_USD_PRICING file and its dates"
	}
	day := end.UTC().Format(time.DateOnly)
	switch {
	case err != nil:
		c.Severity, c.Detail = Warn, "dollar budgets are off: "+err.Error()
	case !now.Before(end):
		c.Severity, c.Detail = Warn, "out of date since "+day+", so dollar budgets are off; "+advice
	case end.Sub(now) <= priceWarning:
		c.Severity, c.Detail = Warn, fmt.Sprintf("dollar budgets stop on %s, in %d days; %s", day, int(end.Sub(now).Hours()/24), advice)
	default:
		c.Detail = "valid until " + day
	}
	return c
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
	if env.GOOS == "windows" {
		for _, dir := range []string{env.Paths.ConfigDir, env.Paths.DataDir} {
			if private, err := config.DirIsPrivate(dir); err == nil && !private {
				return Check{Name: "config dir", Severity: Fail,
					Detail: dir + " is open to other accounts, which could read tokens",
					Fix:    "in the folder's Properties > Security > Advanced, disable inheritance and keep only your account, SYSTEM and Administrators"}
			}
		}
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

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Only suggest rules for a validated TCP port. Never run privileged commands
// or assume that a locally installed firewall actually blocks the borrower.
func checkFirewall(ctx context.Context, env DoctorEnv, listen string, foreground bool) Check {
	host, raw, err := net.SplitHostPort(listen)
	port, errPort := strconv.ParseUint(raw, 10, 16)
	if err != nil || errPort != nil || port == 0 {
		return Check{Name: "firewall", Severity: Warn, Detail: "cannot determine the listening TCP port"}
	}
	if host == "localhost" || net.ParseIP(host).IsLoopback() {
		return Check{Name: "firewall", Severity: Warn, Detail: "loopback-only listener; LAN connections will not reach this daemon"}
	}
	raw = strconv.Itoa(int(port))
	if env.GOOS == "windows" {
		if _, err := env.Run(ctx, "netsh", "advfirewall", "firewall", "show", "rule", "name=agent-lend"); err == nil {
			return Check{Name: "firewall", Severity: OK, Detail: "agent-lend rule found; verify the program and TCP port " + raw + " if LAN pairing fails"}
		}
		c := Check{Name: "firewall", Severity: Warn, Detail: "could not confirm an inbound rule for TCP " + raw}
		if env.Installer != nil {
			exe := env.Installer.Exe
			if foreground {
				exe = filepath.Join(filepath.Dir(exe), "agent-lend.exe")
			}
			c.Detail += ". To allow your trusted private LAN, run in Administrator PowerShell"
			c.Fix = FirewallRuleCommand(exe, uint16(port))
		}
		return c
	}
	if _, err := env.LookPath("firewall-cmd"); err == nil {
		if _, err := env.Run(ctx, "firewall-cmd", "--state"); err == nil {
			return Check{Name: "firewall", Severity: Warn, Detail: "firewalld is active. If pairing times out, allow TCP " + raw + " from the borrower IP in the trusted LAN interface's zone. Inspect zones with firewall-cmd --get-active-zones"}
		}
	}
	if _, err := env.LookPath("ufw"); err == nil {
		if out, err := env.Run(ctx, "ufw", "status"); err == nil && strings.TrimSpace(string(out)) == "Status: inactive" {
			return Check{Name: "firewall", Severity: OK, Detail: "UFW inactive"}
		}
		return Check{Name: "firewall", Severity: Warn, Detail: "UFW detected. Check sudo ufw status. If blocked, replace BORROWER_IP with the trusted borrower's address", Fix: "sudo ufw allow from BORROWER_IP to any port " + raw + " proto tcp"}
	}
	return Check{}
}
