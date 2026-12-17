//go:build windows

package platform

import (
	"context"
	"testing"
	"time"
)

func TestWindowsApprovalTaskDialogRequestsAttentionOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state := taskDialogState{ctx: ctx}
	const hwnd = 32
	var attention []uintptr
	var denied []uintptr
	requestAttention := func(window uintptr) { attention = append(attention, window) }
	deny := func(window uintptr) { denied = append(denied, window) }

	state.onTimer(hwnd, requestAttention, deny)
	state.onTimer(hwnd, requestAttention, deny)
	if len(attention) != 1 || attention[0] != hwnd || len(denied) != 0 {
		t.Fatalf("active timer calls: attention = %v, deny = %v", attention, denied)
	}

	cancel()
	state.onTimer(hwnd, requestAttention, deny)
	if len(attention) != 1 || len(denied) != 1 || denied[0] != hwnd {
		t.Fatalf("timer calls after cancellation: attention = %v, deny = %v", attention, denied)
	}
}

func TestWindowsApprovalInactiveRequest(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()

	for _, test := range []struct {
		name string
		ctx  context.Context
		want ApprovalOutcome
	}{
		{name: "canceled", ctx: canceled, want: Denied},
		{name: "expired", ctx: expired, want: TimedOut},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := newOSPlatform().RequestApproval(test.ctx, ApprovalRequest{})
			if err != nil || got.Outcome != test.want || got.Backend != "" {
				t.Fatalf("RequestApproval() = (%+v, %v), want %s without opening a backend", got, err, test.want)
			}

			state := taskDialogState{ctx: test.ctx}
			const hwnd = 32
			var denied uintptr
			state.onTimer(hwnd, func(uintptr) {
				t.Error("inactive dialog requested foreground")
			}, func(window uintptr) {
				denied = window
			})
			if denied != hwnd {
				t.Errorf("denied dialog handle = %d, want %d", denied, hwnd)
			}
		})
	}
}

func TestWindowsApprovalMessageBoxFiniteTimeout(t *testing.T) {
	for _, test := range []struct {
		remaining time.Duration
		want      uintptr
	}{
		{remaining: time.Nanosecond, want: 1},
		{remaining: 60*time.Second + 5*time.Millisecond, want: 60005},
		{remaining: 60 * 24 * time.Hour, want: 0xfffffffe},
	} {
		if got := messageBoxTimeoutMillis(test.remaining); got != test.want {
			t.Errorf("timeout for %s = %d ms, want %d ms", test.remaining, got, test.want)
		}
	}
}

func TestWindowsApprovalComCtlV6ActCtx(t *testing.T) {
	var proc uintptr
	if err := withComCtlV6(func(addr uintptr) error {
		proc = addr
		return nil
	}); err != nil {
		t.Fatalf("withComCtlV6() error = %v", err)
	}
	if proc == 0 {
		t.Fatal("withComCtlV6() resolved zero TaskDialogIndirect address")
	}
}
