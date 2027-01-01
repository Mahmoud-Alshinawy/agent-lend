package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func doctorEnv(t *testing.T, goos string, env map[string]string, r *fakeRunner) DoctorEnv {
	t.Helper()
	dir := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(dir, "cfg"), DataDir: filepath.Join(dir, "data")}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	in := newTestInstaller(t, goos, r)
	return DoctorEnv{
		GOOS:      goos,
		Paths:     paths,
		Installer: in,
		Getenv:    func(k string) string { return env[k] },
		LookPath:  func(string) (string, error) { return "", errors.New("not found") },
		Stat:      os.Stat,
		Run:       r.run,
		Status: func(context.Context) (*DaemonStatus, error) {
			return nil, ErrDaemonNotRunning
		},
	}
}

func find(checks []Check, name string) Check {
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	return Check{}
}

func TestDoctor_LinuxMissingSessionEnv(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{}
	env := doctorEnv(t, "linux", map[string]string{"DISPLAY": ":0"}, r)
	if err := env.Installer.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	checks := Doctor(context.Background(), env)

	if c := find(checks, "desktop session"); c.Severity != Warn || !strings.Contains(c.Detail, "DBUS_SESSION_BUS_ADDRESS") {
		t.Errorf("desktop session = %+v", c)
	}
	c := find(checks, "service environment")
	if c.Severity != Fail || !strings.Contains(c.Fix, "systemctl --user import-environment WAYLAND_DISPLAY DISPLAY DBUS_SESSION_BUS_ADDRESS") {
		t.Errorf("service environment = %+v", c)
	}
	if c := find(checks, "config dir"); runtime.GOOS != "windows" && c.Severity != OK {
		t.Errorf("config dir = %+v", c)
	}
	if c := find(checks, "claude binary"); c.Severity != Warn {
		t.Errorf("claude binary = %+v", c)
	}
}

func TestDoctor_LinuxServiceSeesSession(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{}
	env := doctorEnv(t, "linux", map[string]string{"WAYLAND_DISPLAY": "wayland-0", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/bus"}, r)
	if err := env.Installer.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	env.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("HOME=/home/me\nWAYLAND_DISPLAY=wayland-0\nDBUS_SESSION_BUS_ADDRESS=unix:path=/run/bus\n"), nil
	}
	checks := Doctor(context.Background(), env)
	for _, name := range []string{"desktop session", "service environment", "auto-start"} {
		if c := find(checks, name); c.Severity != OK {
			t.Errorf("%s = %+v", name, c)
		}
	}
}

func TestDoctor_WindowsFirewallHint(t *testing.T) {
	t.Parallel()
	r := &fakeRunner{fail: map[string]bool{"netsh": true, "schtasks /Query": true}}
	env := doctorEnv(t, "windows", nil, r)
	env.Installer.Exe = `C:\Tools\agent-lendd.exe`
	c := find(Doctor(context.Background(), env), "firewall")
	if c.Severity != Warn || c.Fix != FirewallRuleCommand(`C:\Tools\agent-lendd.exe`, 7433) {
		t.Errorf("firewall = %+v", c)
	}
}

func TestDoctor_InsecureConfigDir(t *testing.T) {
	t.Parallel()
	env := doctorEnv(t, "linux", nil, &fakeRunner{})
	if err := os.Chmod(env.Paths.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if c := find(Doctor(context.Background(), env), "config dir"); c.Severity != Fail || !strings.HasPrefix(c.Fix, "chmod 700 ") {
		t.Errorf("config dir = %+v", c)
	}
}

func TestFirewallGuidance(t *testing.T) {
	t.Parallel()
	t.Run("ufw", func(t *testing.T) {
		r := &fakeRunner{fail: map[string]bool{"ufw": true}}
		env := doctorEnv(t, "linux", nil, r)
		env.LookPath = func(name string) (string, error) {
			if name == "ufw" {
				return "/usr/bin/ufw", nil
			}
			return "", os.ErrNotExist
		}
		c := checkFirewall(t.Context(), env, ":8123", false)
		if c.Fix != "sudo ufw allow from BORROWER_IP to any port 8123 proto tcp" || strings.Join(r.commands(), "|") != "ufw status" {
			t.Fatalf("unsafe UFW check: %+v, %q", c, r.commands())
		}
		if c := checkFirewall(t.Context(), env, ":8123; bad", false); c.Fix != "" {
			t.Fatalf("invalid port: %+v", c)
		}
	})
	t.Run("firewalld", func(t *testing.T) {
		r := &fakeRunner{}
		env := doctorEnv(t, "linux", nil, r)
		env.LookPath = func(name string) (string, error) { return name, nil }
		c := checkFirewall(t.Context(), env, ":8123", false)
		if !strings.Contains(c.Detail, "8123") || strings.Join(r.commands(), "|") != "firewall-cmd --state" {
			t.Fatalf("incorrect firewalld check: %+v, %q", c, r.commands())
		}
	})
	t.Run("foreground", func(t *testing.T) {
		env := doctorEnv(t, "windows", nil, &fakeRunner{fail: map[string]bool{"netsh": true}})
		env.Status = func(context.Context) (*DaemonStatus, error) {
			return &DaemonStatus{Addr: "[::]:8123", Foreground: true}, nil
		}
		c := find(Doctor(t.Context(), env), "firewall")
		for _, part := range []string{"-Profile Private", "-RemoteAddress LocalSubnet", "-Protocol TCP -LocalPort 8123", "agent-lend.exe'"} {
			if !strings.Contains(c.Fix, part) {
				t.Errorf("missing %q in %q", part, c.Fix)
			}
		}
	})
}

func TestDoctor_PriceListAge(t *testing.T) {
	t.Setenv("AGENT_LEND_USD_PRICING", "")
	end := proxypolicy.BuiltInPricesExpire()
	for _, tc := range []struct {
		left     time.Duration
		severity Severity
		want     string
	}{
		{31 * 24 * time.Hour, OK, "valid until"},
		{30 * 24 * time.Hour, Warn, "in 30 days; update agent-lend"},
		{0, Warn, "dollar budgets are off; update agent-lend"},
	} {
		if c := checkPrices(end.Add(-tc.left)); c.Severity != tc.severity || !strings.Contains(c.Detail, tc.want) {
			t.Errorf("%s left: %+v", tc.left, c)
		}
	}
	own := filepath.Join(t.TempDir(), "prices.json")
	if err := os.WriteFile(own, []byte(`{"reviewed":"2020-01-01","models":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_LEND_USD_PRICING", own)
	env := doctorEnv(t, "linux", nil, &fakeRunner{})
	if c := find(Doctor(context.Background(), env), "model prices"); c.Severity != Warn || !strings.Contains(c.Detail, "AGENT_LEND_USD_PRICING") {
		t.Errorf("own list: %+v", c)
	}
}
