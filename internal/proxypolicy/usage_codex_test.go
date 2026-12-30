package proxypolicy

import (
	"net/http"
	"testing"
	"time"
)

func TestCodexRateLimitsSSE(t *testing.T) {
	s := NewUsageScanner("text/event-stream")
	stream := `data: {"type":"codex.rate_limits","rate_limits":{"primary":{"window_minutes":10080,"used_percent":35,"reset_at":1893456000},"secondary":{"window_minutes":300,"used_percent":0,"reset_at":1893440000}}}
data: {"type":"codex.rate_limits","metered_limit_name":"another_model","rate_limits":{"primary":{"window_minutes":300,"used_percent":100}}}
data: {"type":"codex.rate_limits","rate_limits":{"secondary":{"window_minutes":300,"used_percent":-1}}}
data: {"type":"response.completed","response":{"usage":{"input_tokens":7,"output_tokens":9}}}
`
	for i := range len(stream) {
		s.Write([]byte(stream[i : i+1]))
	}
	s.Close()
	five, week := s.CodexWindows.FiveHour, s.CodexWindows.SevenDay
	if five == nil || five.UsedPct != 0 || five.ResetsAt.Unix() != 1893440000 || week == nil || week.UsedPct != 35 || week.ResetsAt.Unix() != 1893456000 || s.OutputTokens != 9 {
		t.Fatalf("bad windows: %+v %+v", five, week)
	}
	for _, v := range []string{"NaN", "Inf", "-1", "101"} {
		h := http.Header{}
		h.Set("X-Codex-Primary-Used-Percent", v)
		h.Set("X-Codex-Primary-Window-Minutes", "300")
		h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", v)
		if !ParseClaudeHeaders(h).Empty() || !ParseCodexHeaders(h, time.Now()).Empty() {
			t.Errorf("accepted %s", v)
		}
	}
}
