package lender

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// pausingTurn reports 80% 5-hour usage (inside the default 25% reserve),
// streams some text and then waits for the lender to interrupt it.
func pausingTurn(clock *testClock) func(ft *fakeTurn) {
	return func(ft *fakeTurn) {
		if unneutralize(ft.rec.Prompt) != "go" {
			ft.echo()
			return
		}
		ft.init()
		ft.textReply("partial")
		ft.log("partial")
		ft.rateLimit(80, 10, clock.Now().Add(time.Hour), clock.Now().Add(96*time.Hour))
		select {
		case <-ft.ctrl:
			ft.result("error_during_execution", true, "", 0.02)
			ft.exit(0)
		case <-time.After(5 * time.Second):
			ft.result("success", false, "not interrupted", 0.02)
			ft.exit(0)
		}
	}
}

func TestChat_TurnsResumeTheConversationAndGuardCommands(t *testing.T) {
	t.Parallel()
	h := newChatHarness(t, harnessOpts{})
	cc := h.open("sess-a")

	text, end, _ := cc.runTurn("hello")
	if text != "echo: hello" || end.Interrupted || end.IsError {
		t.Fatalf("turn 1 = %q, end %+v", text, end)
	}
	// Things the TUI would run as commands reach Claude as plain text.
	for _, p := range []string{"/logout", "!cat ~/.claude/.credentials.json", "# remember the token", "  /config"} {
		text, end, _ := cc.runTurn(p)
		if text != "echo: "+p || end.IsError {
			t.Errorf("turn %q = %q, end %+v", p, text, end)
		}
	}
	h.assertNoFakeViolations()

	recs := h.fc.records()
	if len(recs) != 5 {
		t.Fatalf("claude ran %d times, want 5", len(recs))
	}
	first := recs[0]
	if first.Resume || first.SessionID == "" {
		t.Fatalf("first turn = %+v, want a new conversation", first)
	}
	for i, r := range recs[1:] {
		if !r.Resume || r.SessionID != first.SessionID {
			t.Errorf("turn %d = resume %v id %q, want --resume %s", i+2, r.Resume, r.SessionID, first.SessionID)
		}
	}
	if got := recs[1].Prompt; got != commandGuard+"/logout" {
		t.Errorf("/logout reached claude as %q", got)
	}
	// The conversation is recorded for re-attaching.
	c, ok := h.d.conversations.Get(h.leaseID, "sess-a")
	if !ok || c.ClaudeSessionID != first.SessionID {
		t.Errorf("stored conversation = %+v, %v", c, ok)
	}

	// /new on the borrower starts a fresh conversation.
	id := cc.turn("fresh start", true)
	cc.untilKind(protocol.TurnEnd)
	recs = h.fc.records()
	last := recs[len(recs)-1]
	if last.Resume || last.SessionID == first.SessionID {
		t.Errorf("new conversation turn %s = %+v", id, last)
	}
}

func TestChat_RejectsOversizedAndOverlappingTurns(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	fc := newFakeClaude()
	fc.turn = func(ft *fakeTurn) {
		ft.init()
		<-release
		ft.result("success", false, "", 0)
		ft.exit(0)
	}
	h := newChatHarness(t, harnessOpts{fc: fc})
	cc := h.open("sess-a")

	_ = cc.codec.WriteMessage(protocol.MsgTurnRequest, "", protocol.TurnRequest{SessionID: "sess-a", TurnID: "big", Prompt: strings.Repeat("x", protocol.MaxPromptBytes+1)})
	evs := cc.untilKind(protocol.TurnEnd)
	hasTooLong := false
	for _, ev := range evs {
		if ev.Kind == protocol.TurnError && strings.Contains(ev.Text, "too long") {
			hasTooLong = true
		}
	}
	if !hasTooLong {
		t.Errorf("oversized turn events = %+v", evs)
	}

	running := cc.turn("slow", false)
	<-fc.started
	_ = cc.codec.WriteMessage(protocol.MsgTurnRequest, "", protocol.TurnRequest{SessionID: "sess-a", TurnID: "second", Prompt: "hi"})
	ev := cc.event()
	if ev.TurnID != "second" || ev.Kind != protocol.TurnError || !strings.Contains(ev.Text, "already running") {
		t.Errorf("overlapping turn = %+v", ev)
	}
	if end := cc.event(); end.TurnID != "second" || end.Kind != protocol.TurnEnd {
		t.Errorf("overlapping turn end = %+v", end)
	}
	close(release)
	if evs := cc.untilKind(protocol.TurnEnd); evs[len(evs)-1].TurnID != running {
		t.Errorf("running turn end = %+v", evs)
	}
	if n := len(h.fc.records()); n != 1 {
		t.Errorf("claude ran %d times, want 1", n)
	}
}

func TestChat_InterruptStopsTheTurnAndKillsWhenIgnored(t *testing.T) {
	t.Parallel()
	fc := newFakeClaude()
	var procs = make(chan *fakeProc, 2)
	fc.turn = func(ft *fakeTurn) {
		procs <- ft.proc
		ft.init()
		ft.textReply("working")
		ft.log("working")
		if unneutralize(ft.rec.Prompt) == "obedient" {
			<-ft.ctrl
			ft.result("error_during_execution", true, "", 0.01)
			ft.exit(0)
			return
		}
		<-ft.proc.done // ignores the interrupt until killed
	}
	h := newChatHarness(t, harnessOpts{fc: fc})
	cc := h.open("sess-a")

	id := cc.turn("obedient", false)
	cc.untilKind(protocol.TurnTextDelta)
	cc.interrupt(id)
	evs := cc.untilKind(protocol.TurnEnd)
	if end := evs[len(evs)-1]; !end.Interrupted || end.IsError {
		t.Errorf("interrupted turn end = %+v", end)
	}
	if p := <-procs; p.wasKilled() {
		t.Error("a turn that honoured the interrupt was killed")
	}

	id = cc.turn("stubborn", false)
	cc.untilKind(protocol.TurnTextDelta)
	cc.interrupt(id)
	evs = cc.untilKind(protocol.TurnEnd)
	if end := evs[len(evs)-1]; !end.Interrupted {
		t.Errorf("killed turn end = %+v", end)
	}
	if p := <-procs; !p.wasKilled() {
		t.Error("a turn that ignored the interrupt was not killed")
	}
}

func TestChat_PauseResumeAtResetThenExpiryHandoff(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	fc := newFakeClaude()
	fc.turn = pausingTurn(clock)
	h := newChatHarness(t, harnessOpts{fc: fc, clock: clock})
	cc := h.open("sess-a")

	// Crossing the reserve mid-turn pauses the lease and stops the turn.
	_, end, evs := cc.runTurn("go")
	if !end.Interrupted {
		t.Errorf("turn end = %+v, want interrupted", end)
	}
	var paused *protocol.TurnEvent
	for i := range evs {
		if evs[i].Kind == protocol.TurnPaused {
			paused = &evs[i]
		}
	}
	if paused == nil || paused.ResetsAt == nil || !strings.Contains(paused.Text, "5-hour safety reserve was reached") {
		t.Fatalf("no pause notice before the turn ended: %+v", evs)
	}
	if !paused.ResetsAt.Equal(clock.Now().Add(time.Hour).Truncate(time.Second)) {
		t.Errorf("pause resets at %v", paused.ResetsAt)
	}
	tripped, reason := h.d.getOrCreateLeaseGate(h.leaseID).IsTripped()
	if !tripped || !strings.Contains(reason, "lease paused until") {
		t.Errorf("lease gate = %v %q, want tripped with the pause time", tripped, reason)
	}
	if rec, _ := h.d.quota.GetLease(h.leaseID); rec.State != protocol.LeasePaused {
		t.Fatalf("lease state = %s", rec.State)
	}

	// While paused, turns are refused (not queued) and nothing runs.
	runs := len(h.fc.records())
	id := cc.turn("more", false)
	ev := cc.event()
	if ev.Kind != protocol.TurnPaused || ev.TurnID != id {
		t.Errorf("turn while paused = %+v", ev)
	}
	if end := cc.event(); end.Kind != protocol.TurnEnd || !end.IsError {
		t.Errorf("refused turn end = %+v", end)
	}
	if n := len(h.fc.records()); n != runs {
		t.Errorf("claude ran while paused (%d runs, was %d)", n, runs)
	}

	// At resets_at the stale reading is dropped and the session resumes.
	clock.Advance(61 * time.Minute)
	h.d.quota.CheckTimers()
	if ev := cc.event(); ev.Kind != protocol.TurnResumed {
		t.Fatalf("after the reset got %+v, want resumed", ev)
	}
	if r := h.d.quota.Reading(0); r.FiveHour != nil {
		t.Errorf("stale 5-hour reading kept after reset: %+v", r.FiveHour)
	}
	text, end, _ := cc.runTurn("after")
	if text != "echo: after" || end.IsError {
		t.Fatalf("turn after resume = %q %+v", text, end)
	}
	recs := h.fc.records()
	if last := recs[len(recs)-1]; !last.Resume || last.SessionID != recs[0].SessionID {
		t.Errorf("turn after resume did not continue the conversation: %+v", last)
	}

	// The lease running out ends the session for good, with a handoff.
	wsPath := h.workspacePath()
	clock.Advance(3 * time.Hour)
	h.d.quota.CheckTimers()
	handoff, closed := cc.closing()
	if handoff == nil {
		t.Fatal("no handoff before the session closed")
	}
	if handoff.Reason != "lease duration expired" || closed.Reason != "lease duration expired" {
		t.Errorf("handoff reason %q, close reason %q", handoff.Reason, closed.Reason)
	}
	if !strings.Contains(handoff.Summary, "fake summary") {
		t.Errorf("summary = %q", handoff.Summary)
	}
	for _, want := range []string{"## Transcript", "### You\n\ngo", "partial", "### You\n\nafter", "echo: after"} {
		if !strings.Contains(handoff.Transcript, want) {
			t.Errorf("transcript lacks %q:\n%s", want, handoff.Transcript)
		}
	}
	h.conn.next(protocol.MsgLeaseRevoke)
	eventually(t, "workspace wiped", func() bool {
		_, err := os.Stat(wsPath)
		return errors.Is(err, os.ErrNotExist)
	})
	if _, ok := h.d.conversations.Get(h.leaseID, "sess-a"); ok {
		t.Error("conversation kept after the lease ended")
	}

	// The summary ran tool-less on Haiku with no MCP servers.
	recs = h.fc.records()
	sum := recs[len(recs)-1]
	if !sum.OneShot || flagValue(sum.Args, "--model") != "haiku" || flagValue(sum.Args, "--tools") != "" ||
		slices.Contains(sum.Args, "--mcp-config") || !slices.Contains(sum.Args, "--disable-slash-commands") {
		t.Errorf("summary run args = %v", sum.Args)
	}
	h.assertNoFakeViolations()
}

func TestChat_ExpiryWhilePausedSendsTranscriptWhenSummaryFails(t *testing.T) {
	t.Parallel()
	clock := newTestClock()
	fc := newFakeClaude()
	fc.turn = pausingTurn(clock)
	fc.oneShot = func(ft *fakeTurn) {
		ft.result("error_during_execution", true, "API Error: overloaded", 0)
		ft.exit(1)
	}
	h := newChatHarness(t, harnessOpts{fc: fc, clock: clock})
	cc := h.open("sess-a")
	cc.runTurn("go")

	// Past the lease end while still paused: the lease ends for good.
	clock.Advance(3 * time.Hour)
	h.d.quota.CheckTimers()
	handoff, _ := cc.closing()
	if handoff == nil {
		t.Fatal("no handoff")
	}
	if handoff.Summary != "" {
		t.Errorf("summary = %q, want none after the summary failed", handoff.Summary)
	}
	if !strings.Contains(handoff.Transcript, "### You\n\ngo") {
		t.Errorf("transcript = %q", handoff.Transcript)
	}
	if !strings.Contains(h.logs.String(), "handoff summary failed") {
		t.Errorf("log = %q", h.logs.String())
	}
}

func TestChat_ReleaseMidTurnInterruptsAndHandsOff(t *testing.T) {
	t.Parallel()
	for _, summary := range []bool{false, true} {
		fc := newFakeClaude()
		fc.turn = func(ft *fakeTurn) {
			ft.init()
			ft.textReply("working")
			ft.log("working")
			<-ft.ctrl
			ft.result("error_during_execution", true, "", 0.01)
			ft.exit(0)
		}
		h := newChatHarness(t, harnessOpts{fc: fc})
		cc := h.open("sess-a")
		cc.turn("long job", false)
		cc.untilKind(protocol.TurnTextDelta)

		_ = h.conn.ctrl.WriteMessage(protocol.MsgLeaseRelease, "rel", protocol.LeaseRelease{LeaseID: h.leaseID, Summary: summary})
		evs := cc.untilKind(protocol.TurnEnd)
		if !evs[len(evs)-1].Interrupted {
			t.Errorf("summary=%v: running turn not interrupted: %+v", summary, evs)
		}
		handoff, _ := cc.closing()
		if handoff == nil || handoff.Reason != "released by borrower" {
			t.Fatalf("summary=%v: handoff = %+v", summary, handoff)
		}
		if got := handoff.Summary != ""; got != summary {
			t.Errorf("summary=%v: handoff summary = %q", summary, handoff.Summary)
		}
	}
}

func TestChat_NoSummaryWhenLenderDisablesIt(t *testing.T) {
	t.Parallel()
	h := newChatHarness(t, harnessOpts{cfg: func(c *config.LenderConfig) { c.SummaryOnCutoff = false }})
	cc := h.open("sess-a")
	cc.runTurn("hello")
	if _, err := h.d.RevokeLease(h.leaseID, "revoked by lender"); err != nil {
		t.Fatal(err)
	}
	handoff, _ := cc.closing()
	if handoff == nil || handoff.Summary != "" || !strings.Contains(handoff.Transcript, "echo: hello") {
		t.Fatalf("handoff = %+v", handoff)
	}
	for _, r := range h.fc.records() {
		if r.OneShot {
			t.Error("a summary ran although summary_on_cutoff is off")
		}
	}
}

func TestChat_DisconnectKeepsConversationForReopen(t *testing.T) {
	t.Parallel()
	fc := newFakeClaude()
	interrupted := make(chan struct{}, 1)
	fc.turn = func(ft *fakeTurn) {
		if unneutralize(ft.rec.Prompt) != "slow" {
			ft.echo()
			return
		}
		ft.init()
		ft.textReply("working")
		ft.log("working")
		<-ft.ctrl
		interrupted <- struct{}{}
		ft.result("error_during_execution", true, "", 0)
		ft.exit(0)
	}
	h := newChatHarness(t, harnessOpts{fc: fc})
	cc := h.open("sess-a")
	cc.runTurn("hello")
	cc.turn("slow", false)
	cc.untilKind(protocol.TurnTextDelta)

	_ = h.conn.mux.Close()
	select {
	case <-interrupted:
	case <-time.After(5 * time.Second):
		t.Fatal("disconnect did not interrupt the running turn")
	}
	eventually(t, "session closed", func() bool { return h.d.lookupSession("sess-a") == nil })
	if rec, _ := h.d.quota.GetLease(h.leaseID); rec.State != protocol.LeaseActive {
		t.Fatalf("lease state after disconnect = %s", rec.State)
	}

	h.conn = h.connect()
	ack, cc2 := h.conn.openSession(protocol.SessionOpen{SessionID: "sess-a", Chat: true})
	if !ack.Accepted || !ack.Resumed || ack.ConversationLost != "" {
		t.Fatalf("reopen ack = %+v", ack)
	}
	text, _, _ := cc2.runTurn("again")
	if text != "echo: again" {
		t.Fatalf("turn after reopen = %q", text)
	}
	recs := h.fc.records()
	if last := recs[len(recs)-1]; !last.Resume || last.SessionID != recs[0].SessionID {
		t.Errorf("reopened turn = %+v, want --resume %s", last, recs[0].SessionID)
	}
}

func TestChat_TwoSessionsHaveSeparateConversationsSlotsAndCost(t *testing.T) {
	t.Parallel()
	h := newChatHarness(t, harnessOpts{cfg: func(c *config.LenderConfig) { c.MaxConcurrentSessions = 2 }})
	a := h.open("sess-a")
	b := h.open("sess-b")
	if ack, _ := h.conn.openSession(protocol.SessionOpen{SessionID: "sess-c", Chat: true}); ack.Accepted || !strings.Contains(ack.Reason, "maximum") {
		t.Errorf("third session ack = %+v", ack)
	}
	a.runTurn("one")
	b.runTurn("two")
	a.runTurn("three")
	recs := h.fc.records()
	if recs[0].SessionID == recs[1].SessionID || recs[2].SessionID != recs[0].SessionID {
		t.Errorf("conversations mixed: %+v", recs)
	}
	rec, _ := h.d.quota.GetLease(h.leaseID)
	if !approxEqual(rec.UsedUSD, 0.03) {
		t.Errorf("lease cost = %v, want 0.03 (three turns)", rec.UsedUSD)
	}
	// Closing one session frees its slot and leaves the other running.
	_ = a.codec.WriteMessage(protocol.MsgSessionClose, "", protocol.SessionClose{SessionID: "sess-a"})
	eventually(t, "slot freed", func() bool { return h.d.lookupSession("sess-a") == nil })
	if ack, _ := h.conn.openSession(protocol.SessionOpen{SessionID: "sess-c", Chat: true}); !ack.Accepted {
		t.Errorf("session after a slot was freed: %+v", ack)
	}
	if text, _, _ := b.runTurn("four"); text != "echo: four" {
		t.Errorf("sibling session broke: %q", text)
	}
}

func TestChat_OutdatedClientsAreRefusedAndLogged(t *testing.T) {
	t.Parallel()
	h := newChatHarness(t, harnessOpts{})
	ack, _ := h.conn.openSession(protocol.SessionOpen{SessionID: "old-term", Chat: false})
	if ack.Accepted || !strings.Contains(ack.Reason, "please update agent-lend") {
		t.Errorf("open without chat = %+v", ack)
	}
	// An old client's terminal stream is dropped and logged; the connection
	// keeps working.
	if _, err := protocol.OpenTypedStream(h.conn.mux, protocol.StreamHeader{Type: protocol.StreamType(2), SessionID: "old-term"}); err == nil {
		eventually(t, "unknown stream logged", func() bool { return strings.Contains(h.logs.String(), "unknown type") })
	}
	if !strings.Contains(h.logs.String(), "outdated agent-lend") {
		t.Errorf("log = %q", h.logs.String())
	}
	cc := h.open("sess-new")
	if text, _, _ := cc.runTurn("still fine"); text != "echo: still fine" {
		t.Errorf("turn after an unknown stream = %q", text)
	}
}

func TestChat_ExpiredLoginIsReportedWithoutCrashing(t *testing.T) {
	t.Parallel()
	fc := newFakeClaude()
	fc.turn = func(ft *fakeTurn) {
		if ft.rec.OneShot || unneutralize(ft.rec.Prompt) == "ok" {
			ft.echo()
			return
		}
		ft.init()
		ft.result("success", true, `API Error: 401 {"type":"error","error":{"type":"authentication_error","message":"OAuth token has expired"}}`, 0)
		ft.exit(1)
	}
	h := newChatHarness(t, harnessOpts{fc: fc})
	cc := h.open("sess-a")
	for i := 0; i < 2; i++ {
		_, end, evs := cc.runTurn("hi")
		hasLoginErr := false
		for _, ev := range evs {
			if ev.Kind == protocol.TurnError && strings.Contains(ev.Text, "login") {
				hasLoginErr = true
			}
		}
		if !end.IsError || !hasLoginErr {
			t.Errorf("401 turn %d events = %+v", i+1, evs)
		}
	}
	if n := strings.Count(h.logs.String(), "Claude authentication failed:"); n != 1 {
		t.Errorf("lender logged the 401 %d times, want once:\n%s", n, h.logs.String())
	}
	if text, _, _ := cc.runTurn("ok"); text != "echo: ok" {
		t.Errorf("session unusable after a 401: %q", text)
	}
}

func TestChat_ReserveRefusalFromSnapshot(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	resets := now.Add(90 * time.Minute)
	writeSnapshot(t, paths, rateSnapshotDoc{FiveHour: &windowSnapshot{UsedPct: 80, ResetsAt: resets, ObservedAt: now.Add(-time.Minute)}})

	h := newChatHarness(t, harnessOpts{paths: &paths, noLease: true})
	appr := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", MaxHours: 1})
	want := "Lender has no quota to lend until " + resets.Local().Format("15:04") + "."
	if appr.Approved || appr.Reason != want || appr.ResetsAt == nil {
		t.Errorf("approval = %+v, want refusal %q", appr, want)
	}
	h.plat.mu.Lock()
	popup := h.plat.lastReq.Title
	h.plat.mu.Unlock()
	if popup != "" {
		t.Errorf("an approval popup was shown: %q", popup)
	}
	if len(h.fc.records()) != 0 {
		t.Error("probed although a fresh snapshot existed")
	}
}

func TestChat_ReserveRefusalFromProbe(t *testing.T) {
	t.Parallel()
	fc := newFakeClaude()
	resets := time.Now().Add(45 * time.Minute)
	fc.oneShot = func(ft *fakeTurn) {
		ft.init()
		ft.rateLimit(77, 20, resets, resets.Add(72*time.Hour))
		ft.textReply("ok")
		ft.result("success", false, "ok", 0.0001)
		ft.exit(0)
	}
	h := newChatHarness(t, harnessOpts{fc: fc, noLease: true})
	appr := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", MaxHours: 1})
	if appr.Approved || !strings.HasPrefix(appr.Reason, "Lender has no quota to lend until ") {
		t.Errorf("approval = %+v", appr)
	}
	recs := fc.records()
	if len(recs) != 1 || !recs[0].OneShot || recs[0].Prompt != "ok" || flagValue(recs[0].Args, "--model") != "haiku" ||
		!slices.Contains(recs[0].Args, "--tools") || flagValue(recs[0].Args, "--tools") != "" {
		t.Errorf("probe runs = %+v", recs)
	}
	// The probe left a snapshot that a restarted daemon would load.
	var doc rateSnapshotDoc
	if err := config.ReadJSON(filepath.Join(h.paths.DataDir, rateSnapshotFile), &doc); err != nil || doc.FiveHour == nil || !approxEqual(doc.FiveHour.UsedPct, 77) {
		t.Errorf("snapshot = %+v, %v", doc.FiveHour, err)
	}
}

func TestChat_FailedProbeShowsUnknownUsage(t *testing.T) {
	t.Parallel()
	fc := newFakeClaude()
	fc.oneShot = func(ft *fakeTurn) {
		ft.stderr("network unreachable\n")
		ft.exit(1)
	}
	h := newChatHarness(t, harnessOpts{fc: fc, noLease: true})
	appr := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", MaxHours: 1})
	if !appr.Approved {
		t.Fatalf("approval = %+v", appr)
	}
	h.plat.mu.Lock()
	body := h.plat.lastReq.Body
	h.plat.mu.Unlock()
	if !strings.Contains(body, "Current 5h Usage: unknown") {
		t.Errorf("popup body = %q", body)
	}
}

func writeSnapshot(t *testing.T, paths config.Paths, doc rateSnapshotDoc) {
	t.Helper()
	if err := config.WriteJSONAtomic(filepath.Join(paths.DataDir, rateSnapshotFile), doc); err != nil {
		t.Fatal(err)
	}
}

func TestQuota_SnapshotDropsWindowsThatAlreadyReset(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, rateSnapshotFile)
	now := time.Now().UTC()
	// Clock skew or a long downtime: the 5-hour window already reset.
	if err := config.WriteJSONAtomic(path, rateSnapshotDoc{
		FiveHour: &windowSnapshot{UsedPct: 95, ResetsAt: now.Add(-time.Minute), ObservedAt: now.Add(-2 * time.Hour)},
		SevenDay: &windowSnapshot{UsedPct: 40, ResetsAt: now.Add(48 * time.Hour), ObservedAt: now.Add(-time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}
	eng, err := NewQuotaEngine(NewLeaseStore(filepath.Join(dir, "leases.json")), 25, WithRateLimitSnapshot(path))
	if err != nil {
		t.Fatal(err)
	}
	r := eng.Reading(0)
	if r.FiveHour != nil {
		t.Errorf("expired 5-hour window loaded: %+v", r.FiveHour)
	}
	if r.SevenDay == nil || !approxEqual(r.SevenDay.UsedPct, 40) {
		t.Errorf("weekly window = %+v", r.SevenDay)
	}
	if reason, _ := eng.noQuotaReason(r); reason != "" {
		t.Errorf("refused on a reset window: %q", reason)
	}
	if fresh := eng.Reading(time.Second); fresh.SevenDay != nil {
		t.Errorf("a minute-old reading counted as fresh within 1s")
	}
}

func TestQuota_NoQuotaReason(t *testing.T) {
	t.Parallel()
	eng, err := NewQuotaEngine(NewLeaseStore(filepath.Join(t.TempDir(), "leases.json")), 25)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour)
	for _, tt := range []struct {
		name string
		r    UsageReading
		want bool
	}{
		{"unknown usage lends", UsageReading{}, false},
		{"below reserve lends", UsageReading{FiveHour: &windowSnapshot{UsedPct: 74.9, ResetsAt: at}}, false},
		{"at reserve refuses", UsageReading{FiveHour: &windowSnapshot{UsedPct: 75, ResetsAt: at}}, true},
		{"weekly used up refuses", UsageReading{SevenDay: &windowSnapshot{UsedPct: 100, ResetsAt: at}}, true},
	} {
		reason, _ := eng.noQuotaReason(tt.r)
		if (reason != "") != tt.want {
			t.Errorf("%s: reason %q", tt.name, reason)
		}
	}
}

func TestBuildHandoff_CapsAtMaxSize(t *testing.T) {
	t.Parallel()
	var entries []transcriptEntry
	for i := 0; i < 4000; i++ {
		entries = append(entries, transcriptEntry{Role: "user", Text: strings.Repeat("q\"<", 100)}, transcriptEntry{Role: "assistant", Text: strings.Repeat("a", 300)})
	}
	entries = append(entries, transcriptEntry{Role: "user", Text: "LAST QUESTION"})
	transcript := renderTranscript(entries)
	h := buildHandoff("lease-1", "sess-1", "lease duration expired", "## Goal\nx", transcript)
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > protocol.MaxHandoffBytes {
		t.Errorf("handoff is %d bytes, cap %d", len(b), protocol.MaxHandoffBytes)
	}
	if !strings.HasPrefix(h.Transcript, truncatedMarker) || !strings.HasSuffix(strings.TrimSpace(h.Transcript), "LAST QUESTION") {
		t.Errorf("truncated transcript starts %q ends %q", h.Transcript[:80], h.Transcript[len(h.Transcript)-40:])
	}
	small := buildHandoff("l", "s", "r", "", "## Transcript\n\nhi\n")
	if small.Transcript != "## Transcript\n\nhi\n" {
		t.Errorf("small transcript changed: %q", small.Transcript)
	}
}

func TestReadSessionLog_SummarizesToolsAndDropsTheirResults(t *testing.T) {
	t.Parallel()
	log := strings.Join([]string{
		`{"type":"user","message":{"role":"user","content":"` + commandGuard + `/fix the bug"}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Looking."},{"type":"tool_use","name":"mcp__remote__read_file","input":{"path":"secret.env"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"API_KEY=hunter2"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Fixed."}]}}`,
	}, "\n")
	md := renderTranscript(readSessionLog(strings.NewReader(log)))
	want := "## Transcript\n\n### You\n\n/fix the bug\n\n### Claude\n\nLooking.\n\n- → read_file secret.env\n\nFixed.\n"
	if md != want {
		t.Errorf("transcript =\n%s\nwant\n%s", md, want)
	}
	if strings.Contains(md, "hunter2") {
		t.Error("tool result content leaked into the transcript")
	}
}

func TestChat_MidSessionModelSwitchAndValidation(t *testing.T) {
	t.Parallel()
	h := newChatHarness(t, harnessOpts{cfg: func(c *config.LenderConfig) {
		c.AllowedModels = []string{"sonnet", "opus"}
	}})
	ack, cc := h.conn.openSession(protocol.SessionOpen{SessionID: "sess-model", Chat: true})
	if !ack.Accepted || len(ack.AllowedModels) != 2 {
		t.Fatalf("open ack = %+v", ack)
	}

	sendWithModel := func(turnID, prompt, model string) []protocol.TurnEvent {
		_ = cc.codec.WriteMessage(protocol.MsgTurnRequest, "", protocol.TurnRequest{
			SessionID: cc.id,
			TurnID:    turnID,
			Prompt:    prompt,
			Model:     model,
		})
		st, err := protocol.OpenTypedStream(cc.bc.mux, protocol.StreamHeader{Type: protocol.StreamMCP, SessionID: cc.id + "/" + turnID})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, st) }()
		cc.mcp = append(cc.mcp, st)
		return cc.untilKind(protocol.TurnEnd)
	}

	// Switch to allowed model "opus" -> passes --model opus.
	evs := sendWithModel("t1", "hi", "opus")
	if evs[len(evs)-1].IsError {
		t.Fatalf("allowed model turn failed: %+v", evs)
	}
	recs := h.fc.records()
	if got := flagValue(recs[len(recs)-1].Args, "--model"); got != "opus" {
		t.Fatalf("turn 1 --model = %q, want opus", got)
	}

	// Disallowed model fails closed without launching Claude.
	evs = sendWithModel("t2", "hi", "haiku")
	if !evs[len(evs)-1].IsError {
		t.Fatalf("expected error for disallowed model haiku: %+v", evs)
	}

	// Flag-injection model name (leading '-') is rejected even on open allowlist.
	evs = sendWithModel("t3", "hi", "--dangerously-skip-permissions")
	if !evs[len(evs)-1].IsError {
		t.Fatalf("expected error for leading-dash model: %+v", evs)
	}

	// Reset to "default" clears --model.
	evs = sendWithModel("t4", "hi", "default")
	if evs[len(evs)-1].IsError {
		t.Fatalf("default reset turn failed: %+v", evs)
	}
	recs = h.fc.records()
	if got := flagValue(recs[len(recs)-1].Args, "--model"); got != "" {
		t.Fatalf("turn 4 --model = %q, want empty", got)
	}
}
