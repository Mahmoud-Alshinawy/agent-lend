//go:build linux

package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type linuxCmdResult struct {
	stdout   string
	stderr   string
	exitCode int
	err      error
}

type linuxCmdRunner func(ctx context.Context, name string, args ...string) linuxCmdResult

type linuxPlatform struct {
	lookPath func(string) (string, error)
	run      linuxCmdRunner
	shmDir   string
}

func newOSPlatform() Platform {
	return &linuxPlatform{
		lookPath: exec.LookPath,
		run:      defaultLinuxRun,
		shmDir:   "/dev/shm",
	}
}

func defaultLinuxRun(ctx context.Context, name string, args ...string) linuxCmdResult {
	cmd := exec.CommandContext(ctx, name, args...)
	// Only on an interrupt does notify-send take its notification off the screen.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 2 * time.Second
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return linuxCmdResult{
		stdout:   strings.TrimSpace(outBuf.String()),
		stderr:   strings.TrimSpace(errBuf.String()),
		exitCode: exitCode,
		err:      err,
	}
}

// literal keeps notify-send, zenity and kdialog from reading a backslash in s as
// an escape: they turn a typed \n into a line break.
func literal(s string) string { return strings.ReplaceAll(s, `\`, `\\`) }

// RequestApproval tries notify-send (--action --wait) -> kdialog -> zenity.
func (p *linuxPlatform) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalResult, error) {
	req = req.withDefaults()

	tctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	if bin, err := p.lookPath("notify-send"); err == nil {
		res, ok := p.approveNotifySend(tctx, bin, req)
		if ok {
			return res, nil
		}
	}

	if bin, err := p.lookPath("kdialog"); err == nil {
		res, ok := p.approveKDialog(tctx, bin, req)
		if ok {
			return res, nil
		}
	}

	if bin, err := p.lookPath("zenity"); err == nil {
		res, ok := p.approveZenity(tctx, bin, req)
		if ok {
			return res, nil
		}
	}

	return ApprovalResult{}, ErrNoApprovalBackend
}

func (p *linuxPlatform) approveNotifySend(ctx context.Context, bin string, req ApprovalRequest) (ApprovalResult, bool) {
	expireMs := strconv.FormatInt(req.Timeout.Milliseconds(), 10)
	args := []string{
		"--app-name=agent-lend",
		"--urgency=critical",
		"--wait",
		"--expire-time=" + expireMs,
		"--action=approve=" + req.ApproveLabel,
	}
	if req.AllowAlwaysLabel != "" {
		args = append(args, "--action=allow_always="+req.AllowAlwaysLabel)
	}
	args = append(args,
		"--action=deny="+req.DenyLabel,
		"--",
		req.Title,
		literal(html.EscapeString(req.Body)),
	)

	res := p.run(ctx, bin, args...)
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ApprovalResult{Outcome: TimedOut, Backend: "notify-send"}, true
		}
		return ApprovalResult{Outcome: Denied, Backend: "notify-send"}, true
	}
	// Non-zero exit typically indicates an older notify-send lacking --action/--wait or no notification daemon.
	if res.err != nil {
		return ApprovalResult{}, false
	}

	switch res.stdout {
	case "approve":
		return ApprovalResult{Outcome: ApprovedOnce, Backend: "notify-send"}, true
	case "allow_always":
		if req.AllowAlwaysLabel != "" {
			return ApprovalResult{Outcome: ApprovedAlways, Backend: "notify-send"}, true
		}
		return ApprovalResult{Outcome: Denied, Backend: "notify-send"}, true
	default:
		return ApprovalResult{Outcome: Denied, Backend: "notify-send"}, true
	}
}

func (p *linuxPlatform) approveKDialog(ctx context.Context, bin string, req ApprovalRequest) (ApprovalResult, bool) {
	// kdialog exits 1 both for the second button and for CLI/runtime failures,
	// so only offer two buttons (Approve / Deny) so exit 1 always fails closed.
	// Wrap the HTML-escaped body in <qt>...</qt> so Qt never interprets raw HTML
	// from untrusted commands or lease messages.
	safeBody := "<qt>" + strings.ReplaceAll(literal(html.EscapeString(req.Body)), "\n", "<br>") + "</qt>"
	args := []string{
		"--title", req.Title,
		"--yesno", safeBody,
		"--yes-label", req.ApproveLabel,
		"--no-label", req.DenyLabel,
	}

	res := p.run(ctx, bin, args...)
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ApprovalResult{Outcome: TimedOut, Backend: "kdialog"}, true
		}
		return ApprovalResult{Outcome: Denied, Backend: "kdialog"}, true
	}
	if res.exitCode == -1 {
		return ApprovalResult{}, false
	}
	switch res.exitCode {
	case 0:
		return ApprovalResult{Outcome: ApprovedOnce, Backend: "kdialog"}, true
	case 1, 2:
		return ApprovalResult{Outcome: Denied, Backend: "kdialog"}, true
	default:
		return ApprovalResult{}, false
	}
}

func (p *linuxPlatform) approveZenity(ctx context.Context, bin string, req ApprovalRequest) (ApprovalResult, bool) {
	timeoutSecs := int(math.Ceil(req.Timeout.Seconds()))
	if timeoutSecs < 1 {
		timeoutSecs = 1
	}
	args := []string{
		"--question",
		"--no-markup",
		"--default-cancel",
		"--title", req.Title,
		"--text", literal(req.Body),
		"--ok-label", req.ApproveLabel,
		"--cancel-label", req.DenyLabel,
		"--timeout", strconv.Itoa(timeoutSecs),
	}
	if req.AllowAlwaysLabel != "" {
		args = append(args, "--extra-button", req.AllowAlwaysLabel)
	}

	res := p.run(ctx, bin, args...)
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ApprovalResult{Outcome: TimedOut, Backend: "zenity"}, true
		}
		return ApprovalResult{Outcome: Denied, Backend: "zenity"}, true
	}
	if res.exitCode == -1 {
		return ApprovalResult{}, false
	}
	switch res.exitCode {
	case 0:
		return ApprovalResult{Outcome: ApprovedOnce, Backend: "zenity"}, true
	case 1:
		if req.AllowAlwaysLabel != "" && res.stdout == req.AllowAlwaysLabel {
			return ApprovalResult{Outcome: ApprovedAlways, Backend: "zenity"}, true
		}
		return ApprovalResult{Outcome: Denied, Backend: "zenity"}, true
	case 5:
		return ApprovalResult{Outcome: TimedOut, Backend: "zenity"}, true
	default:
		return ApprovalResult{}, false
	}
}

func (p *linuxPlatform) Notify(ctx context.Context, n Notification) error {
	n = n.withDefaults()
	bin, err := p.lookPath("notify-send")
	if err != nil {
		return ErrNoNotificationBackend
	}
	urgency := string(n.Urgency)
	res := p.run(ctx, bin, "--app-name=agent-lend", "--urgency="+urgency, "--", n.Title, literal(html.EscapeString(n.Body)))
	if res.err != nil {
		return fmt.Errorf("notify-send failed: %w", res.err)
	}
	return nil
}

func (p *linuxPlatform) EphemeralDirs() []string {
	return []string{p.shmDir, os.TempDir()}
}
