package lender

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// Older borrowers show this text as it is.
const chatRemovedText = "chat mode was removed; update agent-lend"

func TestChatRemoved_LeaseRequestsAreRefusedWithoutADialog(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true, adapters: contractRegistry(t)})
	for _, req := range []protocol.LeaseRequest{
		{}, // the oldest borrowers name neither an agent nor a mode
		{Agent: "claude", Mode: protocol.ModeChat},
		{Agent: "codex", WeeklyPct: 5},
		{Agent: "agy"},
		{Agent: "antigravity", Mode: protocol.ModeChat},
		{Agent: "bogus", Mode: protocol.ModeChat},
		{Agent: "opencode-go", Provider: "opencode-go"},
		{Agent: "opencode", Provider: "openrouter", Mode: protocol.ModeChat, USDVersion: 1, Budget: proxypolicy.Dollar, MaxUSD: 1},
	} {
		req.RequestID = "r"
		got := h.conn.requestLease(req)
		if got.Approved || got.LeaseID != "" || got.RequestID != "r" || got.Reason != chatRemovedText {
			t.Errorf("%+v: approval = %+v", req, got)
		}
	}
	if got := h.conn.requestLease(protocol.LeaseRequest{Mode: "hologram"}); got.Approved || !strings.Contains(got.Reason, `unknown lease mode "hologram"`) {
		t.Errorf("unknown mode: approval = %+v", got)
	}
	if title := h.popupTitle(); title != "" {
		t.Errorf("a chat request opened the dialog %q", title)
	}
	if n := len(h.d.quota.ListLeases()); n != 0 {
		t.Errorf("refusals left %d leases", n)
	}
}

func TestChatRemoved_SessionsTurnsAndToolStreamsAreRefused(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{lease: protocol.LeaseRequest{Mode: protocol.ModeProxy}})
	send := func(typ protocol.MessageType, payload any) {
		t.Helper()
		if err := h.conn.ctrl.WriteMessage(typ, "x", payload); err != nil {
			t.Fatal(err)
		}
	}
	for _, chat := range []bool{true, false} {
		send(protocol.MsgSessionOpen, map[string]any{"lease_id": h.leaseID, "session_id": "s", "chat": chat})
		ack, err := protocol.DecodePayload[protocol.SessionOpenAck](h.conn.next(protocol.MsgSessionOpenAck))
		if err != nil || ack.Accepted || ack.SessionID != "s" || ack.Reason != chatRemovedText {
			t.Errorf("session.open with chat=%v: ack = %+v, %v", chat, ack, err)
		}
	}
	for _, typ := range []protocol.MessageType{"turn.request", "turn.interrupt", "session.close"} {
		send(typ, map[string]any{"session_id": "s", "turn_id": "t", "prompt": "run this"})
		e, err := protocol.DecodePayload[protocol.ErrorMessage](h.conn.next(protocol.MsgError))
		if err != nil || e.Code != "chat_removed" || e.Message != chatRemovedText || e.RefID != "x" {
			t.Errorf("%s: error = %+v, %v", typ, e, err)
		}
	}
	for _, typ := range []protocol.StreamType{protocol.StreamChat, protocol.StreamMCP} {
		s, err := protocol.OpenTypedStream(h.conn.mux, protocol.StreamHeader{Type: typ, SessionID: "s/t"})
		if err != nil {
			t.Fatal(err)
		}
		_ = s.SetDeadline(time.Now().Add(10 * time.Second))
		codec := protocol.NewControlCodec(s)
		if typ == protocol.StreamChat {
			env, err := codec.ReadEnvelope()
			if e, _ := protocol.DecodePayload[protocol.ErrorMessage](env); err != nil || env.Type != protocol.MsgError || e.Message != chatRemovedText {
				t.Errorf("chat stream answered %+v, %v", env, err)
			}
		}
		if _, err := codec.ReadEnvelope(); !errors.Is(err, io.EOF) {
			t.Errorf("%s stream stayed open: %v", typ, err)
		}
	}
	// The connection and its lease carry on.
	send(protocol.MsgLeaseStatus, protocol.LeaseStatus{LeaseID: h.leaseID})
	if st, _ := protocol.DecodePayload[protocol.LeaseStatus](h.conn.next(protocol.MsgLeaseStatus)); st.State != protocol.LeaseActive {
		t.Errorf("lease status = %+v", st)
	}
}

func TestLeaseRequest_RefusesLimitsItCannotEnforce(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true, adapters: contractRegistry(t)})
	for _, tt := range []struct {
		name   string
		req    protocol.LeaseRequest
		reason string
	}{
		{"turns on Claude", protocol.LeaseRequest{MaxTurns: 3}, "turn caps"},
		{"turns on Codex", protocol.LeaseRequest{Agent: "codex", MaxTurns: 3}, "turn caps"},
		{"negative turns", protocol.LeaseRequest{Agent: "codex", MaxTurns: -1}, "turn caps"},
		{"turns on a USD lease", protocol.LeaseRequest{Agent: "opencode", Provider: "openrouter", USDVersion: 1, Budget: proxypolicy.Dollar, MaxUSD: 1, MaxTurns: 1}, "turn"},
		{"dollars on Claude", protocol.LeaseRequest{MaxUSD: 1}, "--usd caps"},
		{"dollars on Codex", protocol.LeaseRequest{Agent: "codex", MaxUSD: 1}, "--usd caps"},
		{"negative dollars", protocol.LeaseRequest{Agent: "codex", MaxUSD: -1}, "--usd caps"},
		{"tokens on Claude", protocol.LeaseRequest{MaxTokens: 10}, "--tokens caps"},
		{"negative tokens", protocol.LeaseRequest{Agent: "codex", MaxTokens: -5}, "--tokens"},
		{"negative weekly", protocol.LeaseRequest{WeeklyPct: -5}, "percentages from 0 to 100"},
		{"5h above 100", protocol.LeaseRequest{Agent: "codex", FiveHourPct: 120}, "percentages from 0 to 100"},
		{"negative hours", protocol.LeaseRequest{MaxHours: -1}, "--hours"},
		{"hours below a nanosecond", protocol.LeaseRequest{MaxHours: 1e-20}, "--hours"},
	} {
		tt.req.Mode = protocol.ModeProxy
		if got := h.conn.requestLease(tt.req); got.Approved || !strings.Contains(got.Reason, tt.reason) {
			t.Errorf("%s: approval = %+v, want a reason with %q", tt.name, got, tt.reason)
		}
	}
	if title := h.popupTitle(); title != "" {
		t.Errorf("a refused limit opened the dialog %q", title)
	}
}

func TestSavedChatLeasesEndOnStart(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "leases.json")
	now := time.Now().UTC().Truncate(time.Second)
	later := now.Add(time.Hour)
	lease := func(id, mode string, state protocol.LeaseState) LeaseRecord {
		return LeaseRecord{ID: id, PeerID: "p", Agent: "claude", Mode: mode, State: state, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour), ExpiresAt: &later, WeeklyCapPct: 5}
	}
	ended := lease("chat-ended", "", protocol.LeaseReleased)
	before := now.Add(-time.Minute)
	ended.EndedAt = &before
	// OpenCode chat leases kept a dollar ledger.
	paid := lease("chat-paid", "", protocol.LeaseActive)
	paid.Agent, paid.Provider, paid.WeeklyCapPct, paid.MaxUSD = "opencode", "openrouter", 0, 1
	paid.Balance = protocol.Balance{Version: 1, Limit: proxypolicy.Dollar}
	if err := NewLeaseStore(path).Save([]LeaseRecord{
		lease("chat-active", "", protocol.LeaseActive), lease("chat-paused", "chat", protocol.LeasePaused), paid, ended,
		lease("proxy", protocol.ModeProxy, protocol.LeaseActive),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewQuotaEngine(NewLeaseStore(path), 25); err != nil {
		t.Fatal(err)
	}
	// Read the file again: the end is saved, not only remembered.
	saved, err := NewLeaseStore(path).Load()
	if err != nil || len(saved) != 5 {
		t.Fatalf("saved leases = %+v, %v", saved, err)
	}
	for _, r := range saved {
		switch r.ID {
		case "proxy":
			if r.State != protocol.LeaseActive || r.EndedAt != nil || r.WeeklyCapPct != 5 {
				t.Errorf("proxy lease changed: %+v", r)
			}
		case "chat-ended":
			if r.State != protocol.LeaseReleased || !r.EndedAt.Equal(before) {
				t.Errorf("finished chat lease changed: %+v", r)
			}
		default:
			if r.State != protocol.LeaseRevoked || r.EndedAt == nil || r.PauseCause != PauseNone {
				t.Errorf("chat lease %s was not ended: %+v", r.ID, r)
			}
		}
	}
}

// Conversations quoted the borrower's prompts, so none may stay behind.
func TestStartRemovesSavedConversations(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	if err := h.d.Stop(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.paths.DataDir, "conversations.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"conversations":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	newServerHarness(t, harnessOpts{noLease: true, paths: &h.paths})
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("conversations.json is still there: %v", err)
	}
}
