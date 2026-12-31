package proxypolicy

import (
	"net/http"
	"testing"
	"time"
)

func headers(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func TestParseClaudeCredits(t *testing.T) {
	const p = "anthropic-ratelimit-unified-"
	for name, tc := range map[string]struct {
		h    http.Header
		want Credits
	}{
		"no headers":            {headers(p+"status", "allowed"), CreditsUnknown},
		"allowed":               {headers(p+"status", "allowed", p+"overage-status", "allowed"), CreditsOn},
		"allowed with warning":  {headers(p+"status", "allowed", p+"overage-status", "allowed_warning"), CreditsOn},
		"plan rejected":         {headers(p+"status", "rejected", p+"overage-status", "allowed"), CreditsInUse},
		"in use":                {headers(p+"status", "allowed", p+"overage-in-use", "true"), CreditsInUse},
		"in use false":          {headers(p+"overage-in-use", "false", p+"overage-status", "allowed"), CreditsOn},
		"turned off":            {headers(p+"overage-status", "rejected", p+"overage-disabled-reason", "org_level_disabled"), CreditsOff},
		"provider can't tell":   {headers(p+"overage-status", "rejected", p+"overage-disabled-reason", "fetch_error"), CreditsUnknown},
		"unknown overage state": {headers(p+"overage-status", "new_value"), CreditsUnknown},
	} {
		if got := ParseClaudeCredits(tc.h); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

func TestParseCodexCredits(t *testing.T) {
	for name, tc := range map[string]struct {
		h    http.Header
		want Credits
	}{
		"no headers": {headers(), CreditsUnknown},
		"none":       {headers("x-codex-credits-has-credits", "False", "x-codex-credits-unlimited", "False"), CreditsOff},
		"some":       {headers("x-codex-credits-has-credits", "True"), CreditsOn},
		"unlimited":  {headers("x-codex-credits-has-credits", "false", "x-codex-credits-unlimited", "true"), CreditsOn},
	} {
		if got := ParseCodexCredits(tc.h); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
	full, room := Windows{SevenDay: &Window{UsedPct: 100}}, Windows{SevenDay: &Window{UsedPct: 99}}
	if CodexCreditsCharged(CreditsOn, full, true) != CreditsInUse || CodexCreditsCharged(CreditsOn, full, false) != CreditsOn ||
		CodexCreditsCharged(CreditsOn, room, true) != CreditsOn || CodexCreditsCharged(CreditsOff, full, true) != CreditsOff {
		t.Error("a charge is a served request past a full window with credits")
	}
	s := NewUsageScanner("text/event-stream")
	_, _ = s.Write([]byte(`data: {"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":104,"window_minutes":300}},"credits":{"has_credits":true,"unlimited":false,"balance":"5"}}` + "\n\n"))
	if s.CodexCredits != CreditsOn || s.CodexWindows.FiveHour == nil || s.CodexWindows.FiveHour.UsedPct != 100 {
		t.Errorf("event: credits %d, window %+v", s.CodexCredits, s.CodexWindows.FiveHour)
	}
}

func TestUtilizationAboveLimitIsFull(t *testing.T) {
	c := ParseClaudeHeaders(headers("Anthropic-Ratelimit-Unified-5h-Utilization", "1.07", "Anthropic-Ratelimit-Unified-7d-Utilization", "1.5"))
	if c.FiveHour == nil || c.FiveHour.UsedPct != 100 || c.SevenDay == nil || c.SevenDay.UsedPct != 100 {
		t.Errorf("Claude: %+v", c)
	}
	x := ParseCodexHeaders(headers("X-Codex-Primary-Window-Minutes", "10080", "X-Codex-Primary-Used-Percent", "130"), time.Now())
	if x.SevenDay == nil || x.SevenDay.UsedPct != 100 {
		t.Errorf("Codex: %+v", x)
	}
	for _, bad := range []string{"NaN", "Inf", "-0.1", "1e999", "x"} {
		if w := ParseClaudeHeaders(headers("Anthropic-Ratelimit-Unified-5h-Utilization", bad)); w.FiveHour != nil {
			t.Errorf("%s accepted: %+v", bad, w.FiveHour)
		}
	}
}

func TestUsageLimitExtensionIsNotForwarded(t *testing.T) {
	if h := RequestHeaders(headers("anthropic-usage-limit", "extended")); len(h) != 0 {
		t.Errorf("forwarded %v", h)
	}
}
