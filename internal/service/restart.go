package service

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Restart leaves the installed task or unit intact.
func (in *Installer) Restart(ctx context.Context) error {
	if !in.Installed(ctx) {
		return errors.New("auto-start is not installed; run agent-lend service install")
	}
	switch in.GOOS {
	case "linux":
		return in.run(ctx, "systemctl", "--user", "restart", SystemdUnitName)
	case "darwin":
		return in.run(ctx, "launchctl", "kickstart", "-k", in.domain()+"/"+LaunchdLabel)
	case "windows":
		if err := in.stopTask(ctx); err != nil {
			return err
		}
		return in.startTask(ctx)
	}
	return fmt.Errorf("service restart is not supported on %s", in.GOOS)
}

// Start starts the installed task or unit now.
func (in *Installer) Start(ctx context.Context) error {
	if !in.Installed(ctx) {
		return errors.New("auto-start is not installed; run agent-lend service install")
	}
	switch in.GOOS {
	case "linux":
		return in.run(ctx, "systemctl", "--user", "start", SystemdUnitName)
	case "darwin":
		return in.run(ctx, "launchctl", "kickstart", in.domain()+"/"+LaunchdLabel)
	case "windows":
		return in.startTask(ctx)
	}
	return fmt.Errorf("service start is not supported on %s", in.GOOS)
}

// Wait for the old instance to release its control channel before starting
// another one. The scheduler can silently ignore a run during shutdown.
func (in *Installer) stopTask(ctx context.Context) error {
	// /End can fail when the task isn't installed yet or is already stopped.
	_, _ = in.Run(ctx, "schtasks", "/End", "/TN", TaskName)
	if !in.waitTask(ctx, false, 5*time.Second) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("lender is still running; close any foreground agent-lend lend session and retry")
	}
	return nil
}

func (in *Installer) startTask(ctx context.Context) error {
	// IgnoreNew prevents duplicates if the first request is still starting.
	for _, timeout := range []time.Duration{2 * time.Second, 8 * time.Second} {
		if err := in.run(ctx, "schtasks", "/Run", "/TN", TaskName); err != nil {
			return err
		}
		if in.waitTask(ctx, true, timeout) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return fmt.Errorf("Windows scheduled the lender but the daemon did not respond; check %s and run agent-lend doctor", in.daemonLog)
}

func (in *Installer) waitTask(ctx context.Context, running bool, timeout time.Duration) bool {
	if in.ready == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		probe, done := context.WithTimeout(ctx, time.Second)
		ok := in.ready(probe)
		done()
		if ok == running && ctx.Err() == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}
