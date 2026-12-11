package client

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

func envelope(t *testing.T, typ protocol.MessageType, payload any) protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(typ, "", payload)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestApplyEvent(t *testing.T) {
	t.Parallel()
	resets := time.Date(2026, 1, 1, 15, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		env        protocol.Envelope
		wantDone   bool
		wantCode   int
		wantReason string
	}{
		{
			name:       "close for this session",
			env:        envelope(t, protocol.MsgSessionClose, protocol.SessionClose{SessionID: "s1", ExitCode: 3, Reason: "bye"}),
			wantDone:   true,
			wantCode:   3,
			wantReason: "bye",
		},
		{
			name: "close for another session",
			env:  envelope(t, protocol.MsgSessionClose, protocol.SessionClose{SessionID: "s2", ExitCode: 3}),
		},
		{
			name:       "pause of this lease",
			env:        envelope(t, protocol.MsgLeasePause, protocol.LeasePause{LeaseID: "l1", Paused: true, Reason: "reserve", ResetsAt: &resets}),
			wantReason: "lease paused: reserve (resumes around " + resets.Local().Format("15:04") + ")",
		},
		{
			name: "resume is not a reason",
			env:  envelope(t, protocol.MsgLeasePause, protocol.LeasePause{LeaseID: "l1", Paused: false}),
		},
		{
			name:       "revoke of this lease",
			env:        envelope(t, protocol.MsgLeaseRevoke, protocol.LeaseRevoke{LeaseID: "l1", Reason: "revoked by lender"}),
			wantReason: "lease ended: revoked by lender",
		},
		{
			name: "revoke of another lease",
			env:  envelope(t, protocol.MsgLeaseRevoke, protocol.LeaseRevoke{LeaseID: "l2", Reason: "x"}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var res SessionResult
			done := applyEvent(&res, tt.env, "l1", "s1")
			if done != tt.wantDone || res.ExitCode != tt.wantCode || res.Reason != tt.wantReason {
				t.Errorf("got done=%v %+v, want done=%v code=%d reason=%q", done, res, tt.wantDone, tt.wantCode, tt.wantReason)
			}
		})
	}
}

func TestApplyEvent_KeepsPauseReasonOverExit(t *testing.T) {
	t.Parallel()
	var res SessionResult
	applyEvent(&res, envelope(t, protocol.MsgLeasePause, protocol.LeasePause{LeaseID: "l1", Paused: true, Reason: "reserve"}), "l1", "s1")
	applyEvent(&res, envelope(t, protocol.MsgSessionClose, protocol.SessionClose{SessionID: "s1", Reason: "terminated"}), "l1", "s1")
	if res.Reason != "lease paused: reserve" {
		t.Errorf("reason = %q", res.Reason)
	}
}

func TestPumpInput(t *testing.T) {
	t.Parallel()
	in, inW := io.Pipe()
	var out bytes.Buffer
	disconnect := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		pumpInput(in, &out, disconnect)
	}()
	// io.Pipe writes block until read, so each write completes only once
	// pumpInput has consumed it; nothing is written after the chord.
	for _, chunk := range []string{"hi\x03", "\r", "~", ".ignored"} {
		if _, err := inW.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-disconnect:
	case <-time.After(5 * time.Second):
		t.Fatal("chord did not disconnect")
	}
	<-done
	_ = inW.Close()
	if got := out.String(); got != "hi\x03\r" {
		t.Errorf("forwarded %q", got)
	}
}

func TestSessionTitle(t *testing.T) {
	t.Parallel()
	got := sessionTitle("box\x1b]52;c;?\x07", "/home/me/proj")
	want := "\x1b]2;[BORROWED: box]52;c;?/claude] /home/me/proj\x07"
	if got != want {
		t.Errorf("sessionTitle = %q, want %q", got, want)
	}
}
