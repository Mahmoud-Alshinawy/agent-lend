package borrower

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestFormatUsageBar_AgentsAndTruncation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	exp := now.Add(48 * time.Minute)
	f := func(v float64) *float64 { return &v }

	tests := []struct {
		name  string
		agent string
		peer  string
		ev    *protocol.TurnEvent
		cols  int
		wants []string
	}{
		{
			name:  "claude with caps and time left",
			agent: "claude",
			peer:  "mahmoud",
			ev: &protocol.TurnEvent{
				UsedFiveHourPct: f(2.4),
				FiveHourCapPct:  f(10),
				UsedWeeklyPct:   f(0.8),
				UsedUSD:         f(0.14),
				UsedTurns:       3,
				ExpiresAt:       &exp,
			},
			cols:  120,
			wants: []string{"◈ BORROWED", "claude @ mahmoud", "5h 2.4%/10%", "wk 0.8%", "$0.14", "3 turns", "48m left"},
		},
		{
			name:  "codex with tokens and weekly cap",
			agent: "codex",
			peer:  "workstation",
			ev: &protocol.TurnEvent{
				UsedWeeklyPct: f(4.5),
				WeeklyCapPct:  f(20),
				UsedTokens:    12400,
				MaxTokens:     50000,
				UsedTurns:     1,
			},
			cols:  120,
			wants: []string{"codex @ workstation", "wk 4.5%/20%", "12.4k/50.0k tok", "1 turn"},
		},
		{
			name:  "opencode with USD cap",
			agent: "opencode",
			peer:  "host",
			ev: &protocol.TurnEvent{
				UsedUSD:    f(1.25),
				MaxUSD:     f(5.00),
				UsedTokens: 1500000,
			},
			cols:  120,
			wants: []string{"opencode @ host", "$1.25/$5.00", "1.5M tok"},
		},
		{
			name:  "antigravity with its 5h and weekly windows",
			agent: "agy",
			peer:  "host",
			ev: &protocol.TurnEvent{
				UsedFiveHourPct: f(0.8),
				FiveHourCapPct:  f(10),
				UsedWeeklyPct:   f(0.3),
				UsedTokens:      10515,
				UsedTurns:       2,
			},
			cols:  120,
			wants: []string{"agy @ host", "5h 0.8%/10%", "wk 0.3%", "10.5k tok", "2 turns"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := formatUsageBar(tt.agent, tt.peer, tt.ev, now, tt.cols)
			for _, w := range tt.wants {
				if !strings.Contains(got, w) {
					t.Errorf("formatUsageBar = %q, missing %q", got, w)
				}
			}
			if utf8.RuneCountInString(got) >= tt.cols {
				t.Errorf("formatUsageBar length %d >= cols %d", utf8.RuneCountInString(got), tt.cols)
			}
		})
	}

	// Narrow terminal truncation must clamp strictly to cols-1 runes.
	narrow := formatUsageBar("claude", "mahmoud", &protocol.TurnEvent{
		UsedFiveHourPct: f(2.4),
		FiveHourCapPct:  f(10),
		UsedWeeklyPct:   f(0.8),
		UsedUSD:         f(0.14),
		UsedTurns:       3,
		ExpiresAt:       &exp,
	}, now, 30)
	if n := utf8.RuneCountInString(narrow); n > 29 {
		t.Fatalf("narrow bar rune count = %d, want <= 29 (%q)", n, narrow)
	}
	if !strings.HasSuffix(narrow, "…") {
		t.Fatalf("narrow bar %q should end with ellipsis", narrow)
	}

	// Control characters / ANSI sequences in agent or peerName must be stripped.
	sanitized := formatUsageBar("claude\x1b[31m", "peer\x1b[2Jname", nil, now, 80)
	if strings.Contains(sanitized, "\x1b") {
		t.Fatalf("usage bar leaked ANSI escape: %q", sanitized)
	}
}

func TestLeaseBook_LatestForAgent(t *testing.T) {
	t.Parallel()

	book := NewLeaseBook(t.TempDir())
	now := time.Now().UTC()
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)

	_ = book.Add(BorrowedLease{LeaseID: "l-claude", PeerID: "p1", Agent: "claude", GrantedAt: now.Add(-2 * time.Minute), ExpiresAt: &future})
	_ = book.Add(BorrowedLease{LeaseID: "l-codex", PeerID: "p1", Agent: "codex", GrantedAt: now.Add(-time.Minute), ExpiresAt: &future})
	_ = book.Add(BorrowedLease{LeaseID: "l-expired", PeerID: "p1", Agent: "opencode", GrantedAt: now, ExpiresAt: &past})

	got, ok, err := book.LatestForAgent("p1", "claude")
	if err != nil || !ok || got.LeaseID != "l-claude" {
		t.Fatalf("LatestForAgent(claude) = (%+v, %v, %v)", got, ok, err)
	}
	got, ok, err = book.LatestForAgent("p1", "codex")
	if err != nil || !ok || got.LeaseID != "l-codex" {
		t.Fatalf("LatestForAgent(codex) = (%+v, %v, %v)", got, ok, err)
	}
	if _, ok, _ := book.LatestForAgent("p1", "opencode"); ok {
		t.Fatal("expired opencode lease should not be returned")
	}
}
