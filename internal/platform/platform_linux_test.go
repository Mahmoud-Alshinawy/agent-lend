//go:build linux

package platform

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLinuxPlatform_RequestApprovalFallbackAndThreeButtons(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		available   []string
		req         ApprovalRequest
		run         linuxCmdRunner
		wantOutcome ApprovalOutcome
		wantBackend string
		wantErr     error
	}{
		{
			name:      "notify-send approve once with leading dash title",
			available: []string{"notify-send"},
			req:       ApprovalRequest{Title: "-danger title", Body: "--body"},
			run: func(_ context.Context, name string, args ...string) linuxCmdResult {
				idx := slices.Index(args, "--")
				if idx < 0 || idx+2 >= len(args) || args[idx+1] != "-danger title" || args[idx+2] != "--body" {
					t.Errorf("expected -- separator before title/body in args: %v", args)
				}
				return linuxCmdResult{stdout: "approve", exitCode: 0}
			},
			wantOutcome: ApprovedOnce,
			wantBackend: "notify-send",
		},
		{
			name:      "notify-send allow always 3-button",
			available: []string{"notify-send"},
			req: ApprovalRequest{
				Title:            "Run command",
				Body:             "go test ./...",
				ApproveLabel:     "Allow Once",
				AllowAlwaysLabel: "Always Allow go test",
				DenyLabel:        "Deny",
			},
			run: func(_ context.Context, name string, args ...string) linuxCmdResult {
				if !slices.Contains(args, "--action=allow_always=Always Allow go test") {
					t.Errorf("missing allow_always action in args: %v", args)
				}
				return linuxCmdResult{stdout: "allow_always", exitCode: 0}
			},
			wantOutcome: ApprovedAlways,
			wantBackend: "notify-send",
		},
		{
			name:      "notify-send unsupported falls back to kdialog 2-button fail-closed",
			available: []string{"notify-send", "kdialog"},
			req: ApprovalRequest{
				Title:            "Run command",
				Body:             "<b>npm test</b>\nline2",
				AllowAlwaysLabel: "Always Allow npm",
			},
			run: func(_ context.Context, name string, args ...string) linuxCmdResult {
				if name == "/bin/notify-send" {
					return linuxCmdResult{exitCode: 1, err: errors.New("unknown option --action")}
				}
				if !slices.Contains(args, "--yesno") {
					t.Errorf("expected fail-closed --yesno for kdialog, got %v", args)
				}
				if !slices.Contains(args, "<qt>&lt;b&gt;npm test&lt;/b&gt;<br>line2</qt>") {
					t.Errorf("expected HTML-escaped Qt body in kdialog args, got %v", args)
				}
				return linuxCmdResult{exitCode: 1}
			},
			wantOutcome: Denied,
			wantBackend: "kdialog",
		},
		{
			name:      "kdialog 2-button deny",
			available: []string{"kdialog"},
			req:       ApprovalRequest{Title: "Approve lease", Body: "1h"},
			run: func(_ context.Context, name string, args ...string) linuxCmdResult {
				return linuxCmdResult{exitCode: 1}
			},
			wantOutcome: Denied,
			wantBackend: "kdialog",
		},
		{
			name:      "zenity 3-button extra button returns ApprovedAlways",
			available: []string{"zenity"},
			req: ApprovalRequest{
				Title:            "Run command",
				Body:             "<b>cargo test</b>",
				AllowAlwaysLabel: "Always Allow cargo",
			},
			run: func(_ context.Context, name string, args ...string) linuxCmdResult {
				if !slices.Contains(args, "--no-markup") || !slices.Contains(args, "--default-cancel") {
					t.Errorf("expected --no-markup and --default-cancel in zenity args: %v", args)
				}
				return linuxCmdResult{stdout: "Always Allow cargo", exitCode: 1}
			},
			wantOutcome: ApprovedAlways,
			wantBackend: "zenity",
		},
		{
			name:      "zenity exit code 5 returns TimedOut",
			available: []string{"zenity"},
			req:       ApprovalRequest{Title: "Approve lease", Body: "1h", Timeout: 5 * time.Second},
			run: func(_ context.Context, name string, args ...string) linuxCmdResult {
				return linuxCmdResult{exitCode: 5}
			},
			wantOutcome: TimedOut,
			wantBackend: "zenity",
		},
		{
			name:      "no backend returns ErrNoApprovalBackend",
			available: nil,
			req:       ApprovalRequest{Title: "Approve lease", Body: "1h"},
			run:       func(_ context.Context, _ string, _ ...string) linuxCmdResult { return linuxCmdResult{} },
			wantErr:   ErrNoApprovalBackend,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := &linuxPlatform{
				lookPath: func(bin string) (string, error) {
					if slices.Contains(tt.available, bin) {
						return "/bin/" + bin, nil
					}
					return "", errors.New("not found")
				},
				run:    tt.run,
				shmDir: t.TempDir(),
			}

			got, err := p.RequestApproval(context.Background(), tt.req)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("RequestApproval() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				return
			}
			if got.Outcome != tt.wantOutcome || got.Backend != tt.wantBackend {
				t.Errorf("got %+v, want {Outcome:%s Backend:%s}", got, tt.wantOutcome, tt.wantBackend)
			}
		})
	}
}

func TestLinuxPlatform_NotifyAndEphemeralFallback(t *testing.T) {
	t.Parallel()

	var gotArgs []string
	p := &linuxPlatform{
		lookPath: func(bin string) (string, error) {
			if bin == "notify-send" {
				return "/usr/bin/notify-send", nil
			}
			return "", errors.New("not found")
		},
		run: func(_ context.Context, _ string, args ...string) linuxCmdResult {
			gotArgs = args
			return linuxCmdResult{exitCode: 0}
		},
		shmDir: "/nonexistent-shm-dir-for-test",
	}

	if err := p.Notify(context.Background(), Notification{
		Title:   "-Lease paused",
		Body:    "--Reserve limit reached",
		Urgency: UrgencyCritical,
	}); err != nil {
		t.Fatalf("Notify() error = %v", err)
	}
	if !slices.Contains(gotArgs, "--urgency=critical") {
		t.Errorf("Notify args = %v, expected --urgency=critical", gotArgs)
	}
	idx := slices.Index(gotArgs, "--")
	if idx < 0 || idx+2 >= len(gotArgs) || gotArgs[idx+1] != "-Lease paused" || gotArgs[idx+2] != "--Reserve limit reached" {
		t.Errorf("Notify args = %v, expected -- before title and body", gotArgs)
	}
}

// notify-send, kdialog and zenity expand backslash escapes in their body text,
// so a device named `bob\nDuration: 5m` could add a line to the dialog.
func TestLinuxPlatform_BodyBackslashesStayText(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"notify-send", "kdialog", "zenity"} {
		var got []string
		p := &linuxPlatform{
			lookPath: func(name string) (string, error) {
				if name != backend {
					return "", errors.New("missing")
				}
				return name, nil
			},
			run: func(_ context.Context, _ string, args ...string) linuxCmdResult {
				got = args
				return linuxCmdResult{}
			},
		}
		if _, err := p.RequestApproval(t.Context(), ApprovalRequest{Title: "t", Body: `bob\nDuration: 5m`}); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(got, func(a string) bool { return strings.Contains(a, `bob\\nDuration: 5m`) }) {
			t.Errorf("%s body is not escaped: %q", backend, got)
		}
	}
}

// Killing notify-send leaves its notification on the screen; it removes the
// notification only when it is interrupted.
func TestLinuxRun_CancelInterrupts(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	started := filepath.Join(t.TempDir(), "started")
	done := make(chan linuxCmdResult, 1)
	go func() {
		done <- defaultLinuxRun(ctx, "sh", "-c", `trap 'echo withdrawn; exit 0' INT; : >"$1"; while :; do sleep 0.02; done`, "sh", started)
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the program did not start")
		}
	}
	cancel()
	if res := <-done; res.stdout != "withdrawn" {
		t.Errorf("a cancelled dialog program was not interrupted: %+v", res)
	}
}
