//go:build darwin

package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
)

const darwinTwoButtonScript = `on run argv
	set dlgTitle to item 1 of argv
	set dlgBody to item 2 of argv
	set approveBtn to item 3 of argv
	set denyBtn to item 4 of argv
	set timeoutSecs to (item 5 of argv) as integer
	display dialog dlgBody with title dlgTitle buttons {denyBtn, approveBtn} default button denyBtn cancel button denyBtn giving up after timeoutSecs
end run`

const darwinThreeButtonScript = `on run argv
	set dlgTitle to item 1 of argv
	set dlgBody to item 2 of argv
	set approveBtn to item 3 of argv
	set alwaysBtn to item 4 of argv
	set denyBtn to item 5 of argv
	set timeoutSecs to (item 6 of argv) as integer
	display dialog dlgBody with title dlgTitle buttons {denyBtn, alwaysBtn, approveBtn} default button denyBtn cancel button denyBtn giving up after timeoutSecs
end run`

const darwinNotifyScript = `on run argv
	set nTitle to item 1 of argv
	set nBody to item 2 of argv
	display notification nBody with title nTitle
end run`

type darwinPlatform struct {
	lookPath func(string) (string, error)
}

func newOSPlatform() Platform {
	return &darwinPlatform{
		lookPath: exec.LookPath,
	}
}

func (p *darwinPlatform) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalResult, error) {
	req = req.withDefaults()
	bin, err := p.lookPath("osascript")
	if err != nil {
		return ApprovalResult{}, ErrNoApprovalBackend
	}

	timeoutSecs := int(math.Ceil(req.Timeout.Seconds()))
	if timeoutSecs < 1 {
		timeoutSecs = 1
	}

	tctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	var args []string
	if req.AllowAlwaysLabel != "" {
		args = []string{
			"-e", darwinThreeButtonScript,
			"--",
			req.Title,
			req.Body,
			req.ApproveLabel,
			req.AllowAlwaysLabel,
			req.DenyLabel,
			strconv.Itoa(timeoutSecs),
		}
	} else {
		args = []string{
			"-e", darwinTwoButtonScript,
			"--",
			req.Title,
			req.Body,
			req.ApproveLabel,
			req.DenyLabel,
			strconv.Itoa(timeoutSecs),
		}
	}

	cmd := exec.CommandContext(tctx, bin, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()

	if tctx.Err() != nil {
		if errors.Is(tctx.Err(), context.DeadlineExceeded) {
			return ApprovalResult{Outcome: TimedOut, Backend: "osascript"}, nil
		}
		return ApprovalResult{Outcome: Denied, Backend: "osascript"}, nil
	}

	if err != nil {
		// AppleScript returns exit code 1 with error -128 when user clicks cancel/deny.
		if strings.Contains(errBuf.String(), "-128") {
			return ApprovalResult{Outcome: Denied, Backend: "osascript"}, nil
		}
		return ApprovalResult{}, fmt.Errorf("osascript dialog failed: %w (%s)", err, strings.TrimSpace(errBuf.String()))
	}

	return parseDarwinDialogOutput(outBuf.String(), req), nil
}

func parseDarwinDialogOutput(stdout string, req ApprovalRequest) ApprovalResult {
	out := strings.TrimSpace(stdout)
	if strings.Contains(out, "gave up:true") {
		return ApprovalResult{Outcome: TimedOut, Backend: "osascript"}
	}
	const prefix = "button returned:"
	if idx := strings.Index(out, prefix); idx >= 0 {
		rest := out[idx+len(prefix):]
		if comma := strings.Index(rest, ", gave up:"); comma >= 0 {
			rest = rest[:comma]
		}
		btn := strings.TrimSpace(rest)
		switch btn {
		case req.ApproveLabel:
			return ApprovalResult{Outcome: ApprovedOnce, Backend: "osascript"}
		case req.AllowAlwaysLabel:
			if req.AllowAlwaysLabel != "" {
				return ApprovalResult{Outcome: ApprovedAlways, Backend: "osascript"}
			}
		}
	}
	return ApprovalResult{Outcome: Denied, Backend: "osascript"}
}

func (p *darwinPlatform) Notify(ctx context.Context, n Notification) error {
	n = n.withDefaults()
	bin, err := p.lookPath("osascript")
	if err != nil {
		return ErrNoNotificationBackend
	}
	cmd := exec.CommandContext(ctx, bin, "-e", darwinNotifyScript, "--", n.Title, n.Body)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("osascript notification failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (p *darwinPlatform) CreateEphemeralDir(prefix string) (*EphemeralDir, error) {
	return createTempEphemeralDir("", prefix, false)
}
