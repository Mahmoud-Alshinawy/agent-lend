package borrower

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestLeaseTokenDisplay(t *testing.T) {
	t.Parallel()
	b := NewStatusBoard("alice", "codex")
	st := protocol.LeaseStatus{State: protocol.LeaseActive, TokenUsage: protocol.TokenUsage{Requests: 2, Input: 1000, Cached: 900, CacheWrite: 20, Output: 30, Reasoning: 15}, WeeklyKnown: true, WeeklyCapPct: 80}
	b.ApplyLeaseStatus(st)
	b.ApplyLeaseStatus(st)
	if line := FormatStatusLine(b.Get(), time.Now()); !strings.Contains(line, "1.0k tok") || !strings.Contains(line, "wk no change/80%") {
		t.Fatal(line)
	}
	report := TokenReport(b.Get())
	for _, s := range []string{"80 fresh", "900 cached", "20 cache writes", "30 output", "15 reasoning", "full account quota"} {
		if !strings.Contains(report, s) {
			t.Fatal(report)
		}
	}
	st.TokenUsage.Incomplete = 1
	st.State = protocol.LeasePaused
	st.Reason = "lender reserve"
	b.ApplyLeaseStatus(st)
	if line := FormatStatusLine(b.Get(), time.Now()); !strings.Contains(line, "PAUSED · lender reserve") || strings.Count(line, "PAUSED") != 1 || !strings.Contains(line, "partial") {
		t.Fatal(line)
	}
}

func TestLegacyProxyAggregate(t *testing.T) {
	b := NewStatusBoard("alice", "codex")
	apply := func(payload string) {
		var s protocol.LeaseStatus
		if err := json.Unmarshal([]byte(payload), &s); err != nil {
			t.Fatal(err)
		}
		b.ApplyLeaseStatus(s)
	}
	const legacy = `{"lease_id":"old","used_tokens":700,"max_tokens":1000}`
	for i := 0; i < 2; i++ {
		apply(legacy)
		apply(legacy)
		apply(`{"lease_id":"old","used_tokens":300,"max_tokens":1000}`)
		apply(`{"lease_id":"old"}`)
		raw, err := json.Marshal(b.Get())
		if err != nil {
			t.Fatal(err)
		}
		var st ProxyStatus
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		u := st.TokenUsage
		if u.Requests != 0 || u.Input != 0 || u.Output != 0 || !strings.Contains(FormatStatusLine(st, time.Now()), "700/1.0k tok") || !strings.Contains(TokenReport(st), "700 tokens") {
			t.Fatalf("legacy status %s report %s", raw, TokenReport(st))
		}
		if i == 0 {
			b = NewStatusBoard("alice", "codex")
		}
	}
	apply(`{"lease_id":"old","used_tokens":700,"max_tokens":1000,"token_usage":{"legacy":true,"input":600,"output":100}}`)
	apply(legacy)
	if !strings.Contains(TokenReport(b.Get()), "600 input") {
		t.Fatal(TokenReport(b.Get()))
	}
}

func TestBlockedTokenReport(t *testing.T) {
	for _, st := range []ProxyStatus{
		{TokenUsage: protocol.TokenUsage{Pending: true}, MaxTokens: 1000},
		{TokenUsage: protocol.TokenUsage{Requests: 1, Incomplete: 1}, WeeklyCapPct: 50},
	} {
		for _, s := range []string{FormatStatusLine(st, time.Now()), TokenReport(st)} {
			if !strings.Contains(s, "new lease") {
				t.Error(s)
			}
		}
	}
}

func TestStaleTokenReservation(t *testing.T) {
	b := NewStatusBoard("alice", "codex")
	in := protocol.LeaseStatus{MaxTokens: 1000, TokenUsage: protocol.TokenUsage{Sequence: 1, Pending: true, InFlight: true}}
	b.ApplyLeaseStatus(in)
	if b.Get().GenerationBlocked() || !strings.Contains(TokenReport(b.Get()), "in flight") {
		t.Fatal(TokenReport(b.Get()))
	}
	end := in
	end.TokenUsage = protocol.TokenUsage{Sequence: 2, Pending: true}
	b.ApplyLeaseStatus(end)
	b.ApplyLeaseStatus(in)
	if !b.Get().GenerationBlocked() {
		t.Fatal(TokenReport(b.Get()))
	}
}

func TestIncompleteTokenWindow(t *testing.T) {
	st := ProxyStatus{HaveWeekly: true, TokenUsage: protocol.TokenUsage{Requests: 1, Incomplete: 1}}
	if line := FormatStatusLine(st, time.Now()); strings.Contains(line, "no change") || st.GenerationBlocked() {
		t.Fatal(line)
	}
}

func TestStaleIncompleteCap(t *testing.T) {
	for _, current := range []protocol.LeaseStatus{{FiveHourCapPct: 20}, {WeeklyCapPct: 30}, {MaxTokens: 1000}} {
		b := NewStatusBoard("alice", "codex")
		current.TokenUsage = protocol.TokenUsage{Sequence: 2, Requests: 1, Incomplete: 1}
		b.ApplyLeaseStatus(current)
		b.ApplyLeaseStatus(protocol.LeaseStatus{TokenUsage: protocol.TokenUsage{Sequence: 1}})
		if !b.Get().GenerationBlocked() {
			t.Errorf("old status cleared incomplete cap %+v", current)
		}
	}
}
