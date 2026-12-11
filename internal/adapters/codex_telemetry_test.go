package adapters

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tokenCountLine(in, out int64, rateLimits string) string {
	return fmt.Sprintf(`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"output_tokens":%d}},"rate_limits":%s}}`, in, out, rateLimits)
}

const taskStartedLine = `{"type":"event_msg","payload":{"type":"task_started"}}`

func writeRollout(t *testing.T, root, name string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(root, "2026", "12", "11")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	data := strings.Join(lines, "\n")
	if len(lines) > 0 {
		data += "\n"
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendFile(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
}

func TestRolloutRateLimitWindows(t *testing.T) {
	reset := int64(1797253057)
	tests := []struct {
		name         string
		rateLimits   string
		wantFiveHour *float64
		wantSevenDay *float64
	}{
		{"primary 5h, secondary weekly", `{"limit_id":"codex","primary":{"used_percent":12.5,"window_minutes":300,"resets_at":1797253057},"secondary":{"used_percent":40,"window_minutes":10080}}`, f64(12.5), f64(40)},
		{"swapped order", `{"primary":{"used_percent":40,"window_minutes":10080},"secondary":{"used_percent":12.5,"window_minutes":300}}`, f64(12.5), f64(40)},
		{"weekly only (Plus)", `{"limit_id":"codex","primary":{"used_percent":96,"window_minutes":10080},"secondary":null}`, nil, f64(96)},
		{"unknown window is dropped", `{"primary":{"used_percent":5,"window_minutes":60}}`, nil, nil},
		{"null rate limits (API key)", `null`, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeRollout(t, root, "rollout-a.jsonl", taskStartedLine, tokenCountLine(10, 2, tt.rateLimits))
			tail := newRolloutTail(root)
			tail.poll()
			s := tail.sample()
			if !eqF(s.FiveHourUsedPct, tt.wantFiveHour) || !eqF(s.SevenDayUsedPct, tt.wantSevenDay) {
				t.Fatalf("5h=%v 7d=%v", deref(s.FiveHourUsedPct), deref(s.SevenDayUsedPct))
			}
			if s.InputTokens != 10 || s.OutputTokens != 2 || s.Turns != 1 {
				t.Fatalf("sample = %+v", s)
			}
		})
	}
	t.Run("reset time kept", func(t *testing.T) {
		root := t.TempDir()
		writeRollout(t, root, "rollout-a.jsonl", tokenCountLine(1, 1, `{"primary":{"used_percent":1,"window_minutes":300,"resets_at":1797253057}}`))
		tail := newRolloutTail(root)
		tail.poll()
		if s := tail.sample(); !eqI(s.FiveHourResetsAt, &reset) {
			t.Fatalf("resets_at = %v", s.FiveHourResetsAt)
		}
	})
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestRolloutForeignBucketIgnored(t *testing.T) {
	root := t.TempDir()
	writeRollout(t, root, "rollout-a.jsonl",
		tokenCountLine(1, 1, `{"limit_id":"codex","primary":{"used_percent":30,"window_minutes":300}}`),
		tokenCountLine(2, 1, `{"limit_id":"codex_other_model","primary":{"used_percent":99,"window_minutes":300}}`),
	)
	tail := newRolloutTail(root)
	tail.poll()
	if s := tail.sample(); !eqF(s.FiveHourUsedPct, f64(30)) || s.InputTokens != 2 {
		t.Fatalf("sample = %+v (5h %v)", s, deref(s.FiveHourUsedPct))
	}
}

func TestRolloutWindowRollover(t *testing.T) {
	root := t.TempDir()
	path := writeRollout(t, root, "rollout-a.jsonl", tokenCountLine(1, 1, `{"primary":{"used_percent":90,"window_minutes":300}}`))
	tail := newRolloutTail(root)
	tail.poll()
	appendFile(t, path, tokenCountLine(2, 1, `{"primary":{"used_percent":3,"window_minutes":300}}`)+"\n")
	tail.poll()
	if s := tail.sample(); !eqF(s.FiveHourUsedPct, f64(3)) {
		t.Fatalf("after reset 5h = %v, want the latest reading", deref(s.FiveHourUsedPct))
	}
}

func TestRolloutPartialLinesAndNewFiles(t *testing.T) {
	root := t.TempDir()
	path := writeRollout(t, root, "rollout-2026-12-11T10-00-00-a.jsonl", taskStartedLine)
	tail := newRolloutTail(root)
	tail.poll()

	full := tokenCountLine(100, 10, "null") + "\n"
	appendFile(t, path, full[:20])
	tail.poll()
	if s := tail.sample(); s.InputTokens != 0 {
		t.Fatalf("half a line must not be parsed: %+v", s)
	}
	appendFile(t, path, full[20:])
	tail.poll()
	if s := tail.sample(); s.InputTokens != 100 || s.Turns != 1 {
		t.Fatalf("joined line: %+v", s)
	}

	// A resumed thread appends cumulative totals to the same file.
	appendFile(t, path, taskStartedLine+"\n"+tokenCountLine(250, 20, "null")+"\n")
	// A second thread in the same session gets its own file.
	writeRollout(t, root, "rollout-2026-12-11T11-00-00-b.jsonl", taskStartedLine, tokenCountLine(7, 1, "null"))
	tail.poll()
	if s := tail.sample(); s.InputTokens != 257 || s.OutputTokens != 21 || s.Turns != 3 {
		t.Fatalf("totals = %+v", s)
	}
}

func TestRolloutOversizedLineSkipped(t *testing.T) {
	root := t.TempDir()
	path := writeRollout(t, root, "rollout-a.jsonl")
	tail := newRolloutTail(root)
	huge := `{"type":"event_msg","payload":{"type":"token_count","pad":"` + strings.Repeat("x", maxRolloutLine) + `"}}` + "\n"
	appendFile(t, path, huge[:maxRolloutLine/2])
	tail.poll()
	appendFile(t, path, huge[maxRolloutLine/2:])
	appendFile(t, path, tokenCountLine(5, 1, "null")+"\n")
	tail.poll()
	f := tail.files[path]
	if s := tail.sample(); s.InputTokens != 5 || len(f.partial) != 0 || f.skipping {
		t.Fatalf("sample = %+v, partial %d, skipping %v", s, len(f.partial), f.skipping)
	}
}

func TestRolloutRealFixture(t *testing.T) {
	root := t.TempDir()
	writeRollout(t, root, "rollout-real.jsonl", strings.TrimRight(string(readTestdata(t, "codex_rollout_real.jsonl")), "\n"))
	tail := newRolloutTail(root)
	tail.poll()
	s := tail.sample()
	if s.InputTokens != 30878 || s.OutputTokens != 11 || s.Turns != 2 {
		t.Fatalf("sample = %+v", s)
	}
	if s.FiveHourUsedPct != nil || s.SevenDayUsedPct == nil || s.TotalCostUSD != nil {
		t.Fatalf("windows = 5h %v 7d %v cost %v", deref(s.FiveHourUsedPct), deref(s.SevenDayUsedPct), deref(s.TotalCostUSD))
	}
}

func TestCodexStartTelemetry(t *testing.T) {
	dir := t.TempDir()
	c := &Codex{PollInterval: 10 * time.Millisecond}
	spec := &LaunchSpec{telemetryDir: dir}
	got := make(chan TelemetrySample, 16)
	stop, err := c.StartTelemetry(context.Background(), spec, func(s TelemetrySample) { got <- s })
	if err != nil {
		t.Fatal(err)
	}
	writeRollout(t, filepath.Join(dir, "sessions"), "rollout-a.jsonl", taskStartedLine, tokenCountLine(42, 3, "null"))
	select {
	case s := <-got:
		if s.InputTokens != 42 || s.Turns != 1 {
			t.Fatalf("sample = %+v", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no sample")
	}
	stop()
	if _, err := c.StartTelemetry(context.Background(), &LaunchSpec{}, func(TelemetrySample) {}); err == nil {
		t.Fatal("a foreign spec must be rejected")
	}
	if _, err := c.StartTelemetry(context.Background(), spec, nil); err == nil {
		t.Fatal("nil onSample must be rejected")
	}
}

func TestCodexParserFixtures(t *testing.T) {
	p := &codexParser{}
	events := parseAll(p, readTestdata(t, "codex_exec_tool.jsonl"))
	events = append(events, p.Finish()...)
	var call, result, text, usage, end int
	for _, e := range events {
		switch e.Kind {
		case EventToolCall:
			call++
			if !strings.HasPrefix(e.ToolName, "remote.") {
				t.Errorf("tool = %q", e.ToolName)
			}
		case EventToolResult:
			result++
			if e.IsError || !strings.HasPrefix(e.ToolBrief, "ok") {
				t.Errorf("result = %+v", e)
			}
		case EventTextDelta:
			text++
		case EventUsage:
			usage++
			if e.Sample.Turns != 1 || e.Sample.InputTokens == 0 {
				t.Errorf("usage = %+v", e.Sample)
			}
		case EventTurnEnd:
			end++
			if e.SessionID == "" {
				t.Error("turn_end needs the thread id")
			}
		}
	}
	if call != 1 || result != 1 || text == 0 || usage != 1 || end != 1 {
		t.Fatalf("calls %d results %d text %d usage %d end %d", call, result, text, usage, end)
	}

	// The resume fixture keeps the thread id and counts a second turn.
	resume := parseAll(p, readTestdata(t, "codex_exec_resume.jsonl"))
	resume = append(resume, p.Finish()...)
	var last *TelemetrySample
	for _, e := range resume {
		if e.Kind == EventUsage {
			last = e.Sample
		}
	}
	if last == nil || last.Turns != 2 {
		t.Fatalf("resume usage = %+v", last)
	}
}

func TestCodexParserErrors(t *testing.T) {
	p := &codexParser{}
	tests := []struct {
		line string
		want ExecEvent
	}{
		{`{"type":"turn.failed","error":{"message":"usage limit reached"}}`, ExecEvent{Kind: EventError, Text: "usage limit reached"}},
		{`{"type":"error","message":"stream disconnected"}`, ExecEvent{Kind: EventError, Text: "stream disconnected"}},
		{`{"type":"item.completed","item":{"type":"mcp_tool_call","server":"remote","tool":"run_command","status":"failed","error":{"message":"denied\nline2"}}}`,
			ExecEvent{Kind: EventToolResult, ToolName: "remote.run_command", IsError: true, ToolBrief: "denied…"}},
	}
	for _, tt := range tests {
		got := p.Parse([]byte(tt.line))
		if len(got) != 1 || got[0].Kind != tt.want.Kind || got[0].Text != tt.want.Text || got[0].IsError != tt.want.IsError || got[0].ToolName != tt.want.ToolName {
			t.Errorf("Parse(%s) = %+v", tt.line, got)
		}
	}
	if got := p.Parse([]byte("not json")); got != nil {
		t.Errorf("garbage = %+v", got)
	}
}
