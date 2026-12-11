package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

func TestControlCodec_RoundTripAllMessageTypes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	resets := now.Add(5 * time.Hour)

	var buf bytes.Buffer
	codec := NewControlCodec(&buf)

	t.Run("lease request", func(t *testing.T) {
		in := LeaseRequest{
			RequestID:     "req-1",
			Agent:         "claude-code",
			WeeklyPct:     15.5,
			FiveHourPct:   40.0,
			MaxUSD:        12.5,
			MaxHours:      2.0,
			AllowRollover: true,
			Private:       true,
			Reason:        "refactor backend",
		}
		if err := codec.WriteMessage(MsgLeaseRequest, "id-1", in); err != nil {
			t.Fatalf("WriteMessage() error = %v", err)
		}
		env, err := codec.ReadEnvelope()
		if err != nil {
			t.Fatalf("ReadEnvelope() error = %v", err)
		}
		if env.Type != MsgLeaseRequest || env.ID != "id-1" {
			t.Fatalf("envelope header = %+v", env)
		}
		got, err := DecodePayload[LeaseRequest](env)
		if err != nil {
			t.Fatalf("DecodePayload() error = %v", err)
		}
		if got != in {
			t.Errorf("got %+v, want %+v", got, in)
		}
	})

	t.Run("session open", func(t *testing.T) {
		in := SessionOpen{
			LeaseID:             "lease-1",
			SessionID:           "sess-1",
			Workdir:             "/home/dev/project",
			Term:                "xterm-256color",
			ColorTerm:           "truecolor",
			Cols:                120,
			Rows:                40,
			SystemPromptContext: "repo context",
			ExecPrompt:          "run tests",
		}
		if err := codec.WriteMessage(MsgSessionOpen, "id-2", in); err != nil {
			t.Fatalf("WriteMessage() error = %v", err)
		}
		env, err := codec.ReadEnvelope()
		if err != nil {
			t.Fatalf("ReadEnvelope() error = %v", err)
		}
		got, err := DecodePayload[SessionOpen](env)
		if err != nil {
			t.Fatalf("DecodePayload() error = %v", err)
		}
		if got != in {
			t.Errorf("got %+v, want %+v", got, in)
		}
	})

	t.Run("lease status pause revoke", func(t *testing.T) {
		status := LeaseStatus{
			LeaseID:             "lease-1",
			State:               LeaseActive,
			ExpiresAt:           &now,
			ResetsAt:            &resets,
			Reason:              "healthy",
			UsedWeeklyPct:       10.2,
			FiveHourUtilization: 55.0,
			ReservePct:          25,
		}
		pause := LeasePause{
			LeaseID:             "lease-1",
			Paused:              true,
			ResetsAt:            &resets,
			Reason:              "reserve threshold reached",
			UsedWeeklyPct:       75.0,
			FiveHourUtilization: 80.0,
			ReservePct:          25,
		}
		revoke := LeaseRevoke{
			LeaseID:             "lease-1",
			ResetsAt:            &resets,
			Reason:              "revoked by lender",
			UsedWeeklyPct:       76.0,
			FiveHourUtilization: 81.0,
			ReservePct:          25,
		}

		if err := codec.WriteMessage(MsgLeaseStatus, "id-3", status); err != nil {
			t.Fatalf("WriteMessage(status) error = %v", err)
		}
		if err := codec.WriteMessage(MsgLeasePause, "id-4", pause); err != nil {
			t.Fatalf("WriteMessage(pause) error = %v", err)
		}
		if err := codec.WriteMessage(MsgLeaseRevoke, "id-5", revoke); err != nil {
			t.Fatalf("WriteMessage(revoke) error = %v", err)
		}

		env1, err := codec.ReadEnvelope()
		if err != nil {
			t.Fatalf("ReadEnvelope(status) error = %v", err)
		}
		gotStatus, err := DecodePayload[LeaseStatus](env1)
		if err != nil {
			t.Fatalf("DecodePayload(status) error = %v", err)
		}
		if gotStatus.ReservePct != 25 || gotStatus.FiveHourUtilization != 55.0 || gotStatus.ResetsAt == nil || !gotStatus.ResetsAt.Equal(resets) {
			t.Errorf("got status = %+v", gotStatus)
		}

		env2, err := codec.ReadEnvelope()
		if err != nil {
			t.Fatalf("ReadEnvelope(pause) error = %v", err)
		}
		gotPause, err := DecodePayload[LeasePause](env2)
		if err != nil {
			t.Fatalf("DecodePayload(pause) error = %v", err)
		}
		if !gotPause.Paused || gotPause.ReservePct != 25 || gotPause.UsedWeeklyPct != 75.0 {
			t.Errorf("got pause = %+v", gotPause)
		}

		env3, err := codec.ReadEnvelope()
		if err != nil {
			t.Fatalf("ReadEnvelope(revoke) error = %v", err)
		}
		gotRevoke, err := DecodePayload[LeaseRevoke](env3)
		if err != nil {
			t.Fatalf("DecodePayload(revoke) error = %v", err)
		}
		if gotRevoke.Reason != "revoked by lender" || gotRevoke.ReservePct != 25 {
			t.Errorf("got revoke = %+v", gotRevoke)
		}
	})
}

func TestControlCodec_FrameBounds(t *testing.T) {
	t.Parallel()

	t.Run("rejects empty frame", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.BigEndian, uint32(0))
		codec := NewControlCodec(&buf)
		if _, err := codec.ReadEnvelope(); !errors.Is(err, ErrEmptyFrame) {
			t.Errorf("ReadEnvelope(0) error = %v, want ErrEmptyFrame", err)
		}
	})

	t.Run("rejects oversized frame on read", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.BigEndian, uint32(MaxControlFrameBytes+1))
		codec := NewControlCodec(&buf)
		if _, err := codec.ReadEnvelope(); !errors.Is(err, ErrFrameTooLarge) {
			t.Errorf("ReadEnvelope(oversized) error = %v, want ErrFrameTooLarge", err)
		}
	})
}
