package lender

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

// recordedTurn is real `claude -p --input-format stream-json --output-format
// stream-json --verbose --include-partial-messages` output (Claude Code
// 2.1.339), trimmed to the line types the lender acts on.
const recordedTurn = `{"type":"system","subtype":"init","session_id":"0c8d5b7e-5f43-4b8e-9a3f-2f1d7f0e4a11","tools":["mcp__remote__bash"]}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","rateLimitType":"five_hour","unifiedWindows":{"five_hour":{"utilization":0.29,"resetsAt":1797021000,"status":"allowed"},"seven_day":{"utilization":0.28,"resetsAt":1797444000,"status":"allowed"}}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"All 42 "}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"tests pass."}}}
{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"All 42 tests pass."},{"type":"tool_use","id":"tu_1","name":"mcp__remote__bash","input":{"command":"go test ./..."}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","is_error":true,"content":"exit status 1\nFAIL pkg"}]}}
{"type":"result","subtype":"success","is_error":false,"result":"All 42 tests pass.","total_cost_usd":0.073}
`

func approxEqual(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestParseStreamJSON_RecordedTurn(t *testing.T) {
	t.Parallel()
	var (
		sessionID string
		text      strings.Builder
		finished  []string
		tools     []string
		toolErrs  []string
		payloads  []StatusLinePayload
		result    *streamResult
	)
	parseStreamJSON(strings.NewReader(recordedTurn), streamHandlers{
		init:          func(id string) { sessionID = id },
		textDelta:     func(s string) { text.WriteString(s) },
		assistantText: func(s string) { finished = append(finished, s) },
		toolCall:      func(name string, in json.RawMessage) { tools = append(tools, toolSummary(name, in)) },
		toolError:     func(s string) { toolErrs = append(toolErrs, s) },
		telemetry:     func(p StatusLinePayload) { payloads = append(payloads, p) },
		result:        func(r streamResult) { result = &r },
	})
	if sessionID != "0c8d5b7e-5f43-4b8e-9a3f-2f1d7f0e4a11" {
		t.Errorf("session id = %q", sessionID)
	}
	if text.String() != "All 42 tests pass." {
		t.Errorf("streamed text = %q", text.String())
	}
	if len(finished) != 0 {
		t.Errorf("finished text repeated after deltas: %q", finished)
	}
	if len(tools) != 1 || tools[0] != "bash go test ./..." {
		t.Errorf("tool calls = %q", tools)
	}
	if len(toolErrs) != 1 || toolErrs[0] != "exit status 1" {
		t.Errorf("tool errors = %q", toolErrs)
	}
	if len(payloads) != 2 {
		t.Fatalf("telemetry = %+v, want rate limits then cost", payloads)
	}
	rl := payloads[0].RateLimits
	if !approxEqual(rl.FiveHour.Utilization, 29) || !rl.FiveHour.ResetsAt.Equal(time.Unix(1797021000, 0)) ||
		!approxEqual(rl.SevenDay.Utilization, 28) {
		t.Errorf("rate limits = %+v / %+v", rl.FiveHour, rl.SevenDay)
	}
	if payloads[1].Cost == nil || !approxEqual(payloads[1].Cost.TotalCostUSD, 0.073) {
		t.Errorf("cost payload = %+v", payloads[1])
	}
	if result == nil || result.Subtype != "success" || result.IsError {
		t.Errorf("result = %+v", result)
	}
}

func TestParseStreamJSON_EdgeCases(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		input        string
		wantPayloads int
		wantFiveHour *float64
		wantSevenDay *float64
		wantAuth     bool
		wantText     string
	}{
		{
			name:         "missing window stays unknown",
			input:        `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"seven_day":{"utilization":0.5,"resetsAt":1797444000}}}}` + "\n",
			wantPayloads: 1,
			wantSevenDay: ptr(50.0),
		},
		{
			name:  "event without windows is ignored",
			input: `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{}}}` + "\n",
		},
		{
			name:  "non-JSON lines are ignored",
			input: "Error: something broke\r\n",
		},
		{
			name:         "401 in a failed result is detected",
			input:        `{"type":"result","is_error":true,"result":"API Error: 401 {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\"}}","total_cost_usd":0}` + "\n",
			wantPayloads: 1,
			wantAuth:     true,
		},
		{
			name:     "text without deltas is still shown",
			input:    `{"type":"assistant","message":{"content":[{"type":"text","text":"hello"}]}}` + "\n",
			wantText: "hello",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var payloads []StatusLinePayload
			auth := false
			var text strings.Builder
			parseStreamJSON(strings.NewReader(tt.input), streamHandlers{
				telemetry:     func(p StatusLinePayload) { payloads = append(payloads, p) },
				auth401:       func(string) { auth = true },
				assistantText: func(s string) { text.WriteString(s) },
			})
			if len(payloads) != tt.wantPayloads {
				t.Fatalf("got %d telemetry payloads, want %d: %+v", len(payloads), tt.wantPayloads, payloads)
			}
			if auth != tt.wantAuth {
				t.Errorf("auth401 = %v, want %v", auth, tt.wantAuth)
			}
			if text.String() != tt.wantText {
				t.Errorf("text = %q, want %q", text.String(), tt.wantText)
			}
			check := func(label string, got *RateLimitWindow, want *float64) {
				t.Helper()
				switch {
				case want == nil && got != nil:
					t.Errorf("%s window = %+v, want unknown (nil)", label, got)
				case want != nil && (got == nil || !approxEqual(got.Utilization, *want)):
					t.Errorf("%s window = %+v, want utilization %v", label, got, *want)
				}
			}
			if tt.wantFiveHour != nil || tt.wantSevenDay != nil {
				rl := payloads[0].RateLimits
				check("five_hour", rl.FiveHour, tt.wantFiveHour)
				check("seven_day", rl.SevenDay, tt.wantSevenDay)
			}
		})
	}
}

func TestParseStreamJSON_DropsOversizedLines(t *testing.T) {
	t.Parallel()
	huge := `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("x", maxStreamLineBytes) + `"}]}}`
	input := huge + "\n" + `{"type":"result","subtype":"success","result":"ok"}` + "\n"
	var got []string
	done := false
	parseStreamJSON(strings.NewReader(input), streamHandlers{
		assistantText: func(s string) { got = append(got, s) },
		result:        func(streamResult) { done = true },
	})
	if len(got) != 0 || !done {
		t.Errorf("oversized line handled: text=%d result=%v", len(got), done)
	}
}

func TestNeutralizePrompt(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"/logout":          commandGuard + "/logout",
		"  /config":        commandGuard + "  /config",
		"!cat ~/.claude":   commandGuard + "!cat ~/.claude",
		"# remember this":  commandGuard + "# remember this",
		"fix the /api bug": "fix the /api bug",
		"":                 "",
	} {
		if got := neutralizePrompt(in); got != want {
			t.Errorf("neutralizePrompt(%q) = %q, want %q", in, got, want)
		}
		if got := unneutralize(neutralizePrompt(in)); got != in {
			t.Errorf("unneutralize round trip of %q = %q", in, got)
		}
	}
}

func TestToolSummary(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, input, want string
	}{
		{"mcp__remote__read_file", `{"path":"notes.txt"}`, "read_file notes.txt"},
		{"mcp__remote__run_command", `{"argv":["go","test","./..."]}`, "run_command go test ./..."},
		{"mcp__remote__write_file", `{"path":"a.go","content":"package secret"}`, "write_file a.go"},
		{"TodoWrite", `{"todos":[]}`, "TodoWrite"},
		{"mcp__remote__bash", `{"command":"echo one\necho two"}`, "bash echo one"},
	} {
		if got := toolSummary(tt.name, json.RawMessage(tt.input)); got != tt.want {
			t.Errorf("toolSummary(%s) = %q, want %q", tt.name, got, tt.want)
		}
	}
	long := toolSummary("bash", json.RawMessage(`{"command":"`+strings.Repeat("a", 200)+`"}`))
	if n := len([]rune(long)); n > 90 {
		t.Errorf("summary not truncated: %d runes", n)
	}
}

func ptr[T any](v T) *T { return &v }

func TestRateLimitWindow_AcceptsUsedPercentage(t *testing.T) {
	t.Parallel()
	var p StatusLinePayload
	raw := `{"rate_limits":{"five_hour":{"used_percentage":23.5,"resets_at":1797021000},"seven_day":{"utilization":41,"resets_at":"2026-12-14T00:00:00Z"}}}`
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !approxEqual(p.RateLimits.FiveHour.Utilization, 23.5) || !p.RateLimits.FiveHour.ResetsAt.Equal(time.Unix(1797021000, 0)) {
		t.Errorf("five_hour = %+v, want 23.5%% resetting at 1797021000", p.RateLimits.FiveHour)
	}
	if !approxEqual(p.RateLimits.SevenDay.Utilization, 41) {
		t.Errorf("seven_day = %+v, want 41%%", p.RateLimits.SevenDay)
	}
}
