// Package daemon runs the lender daemon in the background: it installs
// per-user auto-start entries (systemd --user, a LaunchAgent, or a Task
// Scheduler logon task, none needing admin rights), hosts the daemon with a
// local control channel for the CLI, and diagnoses the environment.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// Runner executes an external command and returns its combined output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner runs commands with os/exec.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	platform.BackgroundCommand(cmd)
	return cmd.CombinedOutput()
}

// Installer installs and removes the auto-start entry for the current user.
type Installer struct {
	GOOS string
	Home string
	// ConfigHome is $XDG_CONFIG_HOME on Linux (defaults to ~/.config).
	ConfigHome string
	// Exe is the program started at login: agent-lend on Linux and macOS,
	// agent-lendd.exe on Windows.
	Exe string
	// UID is the numeric user id (macOS launchctl domain).
	UID int
	// User is DOMAIN\name (Windows task principal).
	User string
	// TempDir holds the transient task XML on Windows.
	TempDir string
	Run     Runner
	// Windows scheduler commands return before the daemon has stopped or started.
	ready     func(context.Context) bool
	daemonLog string
}

// NewInstaller describes the current user and executable. On Windows it
// expects agent-lendd.exe next to agent-lend.exe.
func NewInstaller() (*Installer, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	in := &Installer{
		GOOS:       runtime.GOOS,
		Home:       home,
		ConfigHome: os.Getenv("XDG_CONFIG_HOME"),
		Exe:        exe,
		UID:        os.Getuid(),
		TempDir:    os.TempDir(),
		Run:        ExecRunner,
	}
	if runtime.GOOS == "windows" {
		paths, err := config.ResolvePaths()
		if err != nil {
			return nil, err
		}
		in.ready = func(ctx context.Context) bool {
			resp, err := Call(ctx, paths, ControlRequest{Op: OpStatus})
			return err == nil && resp.Status != nil
		}
		in.daemonLog = filepath.Join(paths.DataDir, "daemon.log")
		in.Exe = filepath.Join(filepath.Dir(exe), "agent-lendd.exe")
		if _, err := os.Stat(in.Exe); err != nil {
			return nil, fmt.Errorf("agent-lendd.exe must sit next to agent-lend.exe: %w", err)
		}
		if u, err := user.Current(); err == nil {
			in.User = u.Username
		}
	}
	return in, nil
}

// Path is the auto-start file this installer manages ("" on Windows, where
// the entry lives in Task Scheduler).
func (in *Installer) Path() string {
	switch in.GOOS {
	case "linux":
		base := in.ConfigHome
		if base == "" {
			base = filepath.Join(in.Home, ".config")
		}
		return filepath.Join(base, "systemd", "user", SystemdUnitName)
	case "darwin":
		return filepath.Join(in.Home, "Library", "LaunchAgents", LaunchdLabel+".plist")
	}
	return ""
}

func (in *Installer) logPath() string {
	return filepath.Join(in.Home, "Library", "Logs", "agent-lend", "daemon.log")
}

func (in *Installer) domain() string { return "gui/" + strconv.Itoa(in.UID) }

// Install writes and activates the auto-start entry and starts the daemon.
// Running it again replaces the entry and restarts the daemon.
func (in *Installer) Install(ctx context.Context) error {
	if isEphemeralRunnerPath(in.Exe) {
		return fmt.Errorf("cannot install auto-start from a temporary package-runner cache (%s); install globally with `npm install -g agent-lend` and re-run `agent-lend init`", in.Exe)
	}
	switch in.GOOS {
	case "linux":
		unit, err := SystemdUnit(in.Exe)
		if err != nil {
			return err
		}
		if err := writeFile(in.Path(), []byte(unit)); err != nil {
			return err
		}
		if err := in.run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		if err := in.run(ctx, "systemctl", "--user", "enable", SystemdUnitName); err != nil {
			return err
		}
		return in.run(ctx, "systemctl", "--user", "restart", SystemdUnitName)
	case "darwin":
		data, err := LaunchdPlist(in.Exe, in.logPath())
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(in.logPath()), 0o700); err != nil {
			return err
		}
		if err := writeFile(in.Path(), data); err != nil {
			return err
		}
		// Unload any previous copy; failure just means it was not loaded.
		_, _ = in.Run(ctx, "launchctl", "bootout", in.domain()+"/"+LaunchdLabel)
		return in.run(ctx, "launchctl", "bootstrap", in.domain(), in.Path())
	case "windows":
		data, err := TaskSchedulerXML(in.Exe, in.User)
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(in.TempDir, "agent-lend-task-*.xml")
		if err != nil {
			return err
		}
		tmp := f.Name()
		defer func() { _ = os.Remove(tmp) }()
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if err := in.stopTask(ctx); err != nil {
			return err
		}
		if err := in.run(ctx, "schtasks", "/Create", "/TN", TaskName, "/XML", tmp, "/F"); err != nil {
			return err
		}
		return in.startTask(ctx)
	}
	return fmt.Errorf("auto-start is not supported on %s", in.GOOS)
}

// Uninstall stops the daemon and removes the auto-start entry. Removing an
// entry that does not exist succeeds.
func (in *Installer) Uninstall(ctx context.Context) error {
	switch in.GOOS {
	case "linux":
		_, _ = in.Run(ctx, "systemctl", "--user", "disable", "--now", SystemdUnitName)
		if err := removeFile(in.Path()); err != nil {
			return err
		}
		_, _ = in.Run(ctx, "systemctl", "--user", "daemon-reload")
		return nil
	case "darwin":
		_, _ = in.Run(ctx, "launchctl", "bootout", in.domain()+"/"+LaunchdLabel)
		return removeFile(in.Path())
	case "windows":
		if !in.taskExists(ctx) {
			return nil
		}
		_, _ = in.Run(ctx, "schtasks", "/End", "/TN", TaskName)
		return in.run(ctx, "schtasks", "/Delete", "/TN", TaskName, "/F")
	}
	return fmt.Errorf("auto-start is not supported on %s", in.GOOS)
}

// Installed reports whether the auto-start entry exists.
func (in *Installer) Installed(ctx context.Context) bool {
	if in.GOOS == "windows" {
		return in.taskExists(ctx)
	}
	_, err := os.Stat(in.Path())
	return err == nil
}

func (in *Installer) taskExists(ctx context.Context) bool {
	_, err := in.Run(ctx, "schtasks", "/Query", "/TN", TaskName)
	return err == nil
}

func (in *Installer) run(ctx context.Context, name string, args ...string) error {
	out, err := in.Run(ctx, name, args...)
	if err != nil {
		return fmt.Errorf("%s %v: %w: %s", name, args, err, bytesTrim(out))
	}
	return nil
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func bytesTrim(b []byte) string {
	const maxLen = 512
	s := string(b)
	if len(s) > maxLen {
		s = s[:maxLen] + "..."
	}
	return s
}

// isEphemeralRunnerPath reports whether exe lives inside a transient JS
// package-runner cache (npx, pnpm dlx, bunx, yarn dlx) that may be pruned.
func isEphemeralRunnerPath(exe string) bool {
	parts := strings.FieldsFunc(exe, func(r rune) bool { return r == '/' || r == '\\' })
	for i, part := range parts {
		lower := strings.ToLower(part)
		switch {
		case lower == "_npx":
			return true
		case strings.HasPrefix(lower, "bunx-"):
			return true
		case strings.HasPrefix(lower, "dlx-"):
			return true
		case lower == "dlx" && i > 0 && strings.Contains(strings.ToLower(parts[i-1]), "pnpm"):
			return true
		}
	}
	return false
}
