package borrower

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

func dialFake(t *testing.T, f *fakeLender) *Conn {
	t.Helper()
	c, err := Dial(context.Background(), Endpoints{LAN: f.ln.Addr().String(), SPKIPin: f.pin}, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestConn_LendableAgents_OldLenderFallsBack(t *testing.T) {
	t.Parallel()
	c := dialFake(t, startFakeLender(t))
	list, err := c.LendableAgents(context.Background())
	if err != nil || list != nil {
		t.Fatalf("LendableAgents from an old lender = %v, %v; want nil, nil", list, err)
	}
}

func TestConn_LendableAgents_EmptyListIsNotOldLender(t *testing.T) {
	t.Parallel()
	c := dialFake(t, startFakeLenderWithAgents(t, &protocol.AgentsListResponse{}))
	list, err := c.LendableAgents(context.Background())
	if err != nil || list == nil || len(list) != 0 {
		t.Fatalf("LendableAgents = %#v, %v; want an empty non-nil list", list, err)
	}
}

func TestConn_LendableAgents_SanitizesAndCaps(t *testing.T) {
	t.Parallel()
	resp := &protocol.AgentsListResponse{}
	for i := 0; i < 40; i++ {
		resp.Agents = append(resp.Agents, protocol.LendableAgent{
			Name:      fmt.Sprintf("\x1b]8;;http://evil\x07Agent%d\x1b]8;;\x07", i),
			Reason:    "\x1b[2J\x1b[31mred\x1b[0m " + strings.Repeat("é", 200),
			QuotaKind: protocol.QuotaUSDTokensTurns,
			Providers: []string{"open\x07router", "‮evil", "", strings.Repeat("p", 100)},
		})
	}
	c := dialFake(t, startFakeLenderWithAgents(t, resp))
	list, err := c.LendableAgents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != protocol.MaxLendableAgents {
		t.Fatalf("got %d entries, want the cap of %d", len(list), protocol.MaxLendableAgents)
	}
	if list[0].Name != "agent0" {
		t.Errorf("name = %q, want the visible text only, lowercased", list[0].Name)
	}
	if !strings.HasPrefix(list[0].Reason, "red ") {
		t.Errorf("reason = %q", list[0].Reason)
	}
	if got := strings.Join(list[0].Providers, ","); !strings.HasPrefix(got, "openrouter,evil,ppp") {
		t.Errorf("providers = %q", got)
	}
	for _, a := range list {
		for _, s := range append([]string{a.Name, a.Reason, string(a.QuotaKind)}, a.Providers...) {
			if strings.ContainsAny(s, "\x1b\x07‮") {
				t.Errorf("unsanitized string %q", s)
			}
			if n := utf8.RuneCountInString(s); n > protocol.MaxLendableStringRunes {
				t.Errorf("%d runes in %q, cap is %d", n, s, protocol.MaxLendableStringRunes)
			}
		}
	}
}

func TestSanitizeLendableAgents(t *testing.T) {
	t.Parallel()
	in := []protocol.LendableAgent{
		{Name: "\x1b[31m\x1b[0m"}, // nothing visible: dropped
		{Name: " Codex ", Available: true, Reason: "ok\r\nFAKE PROMPT> "},
	}
	for i := 0; i < 30; i++ {
		in[1].Providers = append(in[1].Providers, fmt.Sprintf("p%d", i))
	}
	got := SanitizeLendableAgents(in)
	if len(got) != 1 || got[0].Name != "codex" || got[0].Reason != "okFAKE PROMPT>" {
		t.Fatalf("got %#v", got)
	}
	if len(got[0].Providers) != protocol.MaxLendableAgents {
		t.Errorf("%d providers kept, want %d", len(got[0].Providers), protocol.MaxLendableAgents)
	}
	if SanitizeLendableAgents(nil) == nil {
		t.Error("result must never be nil: nil means an old lender")
	}
}

func TestSanitizeLendableModels(t *testing.T) {
	t.Parallel()
	hi, nan := 140.0, math.NaN()
	in := []protocol.LendableModel{
		{ID: "\x1b[31mgemini-4-neon-low\x1b[0m", Group: "Gemini\r\nFAKE", FiveHourPct: &hi, WeeklyPct: &nan},
		{ID: "-rm"}, {ID: "has space"}, {ID: ""},
	}
	for i := range 20 {
		in = append(in, protocol.LendableModel{ID: fmt.Sprintf("m%d", i)})
	}
	out := SanitizeLendableAgents([]protocol.LendableAgent{{Name: "agy", Models: in}})[0].Models
	if len(out) != protocol.MaxLendableAgents {
		t.Fatalf("len = %d", len(out))
	}
	m := out[0]
	if m.ID != "gemini-4-neon-low" || m.Group != "GeminiFAKE" || *m.FiveHourPct != 100 || m.WeeklyPct != nil {
		t.Fatalf("first = %+v", m)
	}
	if out[1].ID != "m0" {
		t.Fatalf("unsafe ids kept: %+v", out[1])
	}
}
