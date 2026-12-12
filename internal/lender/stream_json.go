package lender

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

// maxStreamLineBytes caps one stream-json line. Longer lines are dropped so a
// runaway tool result cannot grow lender memory without bound.
const maxStreamLineBytes = 8 * 1024 * 1024

// streamHandlers receives what parseStreamJSON finds in the output of
// `claude -p --output-format stream-json --verbose [--include-partial-messages]`.
// Every field is optional.
type streamHandlers struct {
	// init reports the conversation's session_id.
	init func(sessionID string)
	// textDelta streams assistant text (needs --include-partial-messages).
	textDelta func(text string)
	// assistantText reports a finished assistant text block that arrived
	// without deltas, so callers can still show it.
	assistantText func(text string)
	// toolCall reports a tool_use block: the tool name and its raw input.
	toolCall func(name string, input json.RawMessage)
	// toolError reports a failed tool_result with its first line.
	toolError func(text string)
	// telemetry gets rate-limit windows and run cost, shaped like the
	// statusLine payload the quota engine already understands.
	telemetry func(StatusLinePayload)
	// result reports the end of the run.
	result func(r streamResult)
	// auth401 gets an actionable message when the run fails authentication.
	auth401 func(msg string)
}

type streamResult struct {
	Subtype string
	IsError bool
	Text    string
}

type streamEvent struct {
	Type          string           `json:"type"`
	Subtype       string           `json:"subtype"`
	SessionID     string           `json:"session_id"`
	Event         *rawStreamEvent  `json:"event"`
	RateLimitInfo *streamRateLimit `json:"rate_limit_info"`
	Message       *streamMessage   `json:"message"`
	TotalCostUSD  *float64         `json:"total_cost_usd"`
	IsError       bool             `json:"is_error"`
	Result        json.RawMessage  `json:"result"`
}

type rawStreamEvent struct {
	Type  string `json:"type"`
	Delta *struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"delta"`
}

type streamRateLimit struct {
	UnifiedWindows struct {
		FiveHour *streamWindow `json:"five_hour"`
		SevenDay *streamWindow `json:"seven_day"`
	} `json:"unifiedWindows"`
}

type streamWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    *int64   `json:"resetsAt"`
}

type streamMessage struct {
	Content json.RawMessage `json:"content"`
}

type contentBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	IsError bool            `json:"is_error"`
	Content json.RawMessage `json:"content"`
}

// parseStreamJSON reads stream-json lines from r until EOF and dispatches
// them to h. Non-JSON lines are inspected for 401 auth errors; valid JSON lines
// only trigger auth401 via error `result` events so normal assistant/tool text
// mentioning "401" cannot spoof an auth failure or bypass turn accounting.
func parseStreamJSON(r io.Reader, h streamHandlers) {
	br := bufio.NewReaderSize(r, 64*1024)
	sawDelta := false
	for {
		line, err := readStreamLine(br)
		if len(line) > 0 {
			sawDelta = dispatchStreamEvent(line, h, sawDelta)
		}
		if err != nil {
			return
		}
	}
}

// dispatchStreamEvent handles one line and returns whether text deltas
// arrived for the assistant message in progress.
func dispatchStreamEvent(raw []byte, h streamHandlers, sawDelta bool) bool {
	var ev streamEvent
	if json.Unmarshal(raw, &ev) != nil {
		if msg, ok := DetectAuth401(raw); ok && h.auth401 != nil {
			h.auth401(msg)
		}
		return sawDelta
	}
	switch ev.Type {
	case "system":
		if ev.Subtype == "init" && ev.SessionID != "" && h.init != nil {
			h.init(ev.SessionID)
		}
	case "stream_event":
		if ev.Event != nil && ev.Event.Delta != nil && ev.Event.Delta.Type == "text_delta" && ev.Event.Delta.Text != "" {
			if h.textDelta != nil {
				h.textDelta(ev.Event.Delta.Text)
			}
			return true
		}
	case "rate_limit_event":
		if p, ok := rateLimitPayload(ev.RateLimitInfo); ok && h.telemetry != nil {
			h.telemetry(p)
		}
	case "assistant":
		for _, b := range messageBlocks(ev.Message) {
			switch b.Type {
			case "text":
				if !sawDelta && b.Text != "" && h.assistantText != nil {
					h.assistantText(b.Text)
				}
			case "tool_use":
				if h.toolCall != nil {
					h.toolCall(b.Name, b.Input)
				}
			}
		}
		return false
	case "user":
		for _, b := range messageBlocks(ev.Message) {
			if b.Type == "tool_result" && b.IsError && h.toolError != nil {
				h.toolError(firstLine(blockText(b.Content), 160))
			}
		}
	case "result":
		if ev.TotalCostUSD != nil && h.telemetry != nil {
			h.telemetry(StatusLinePayload{Cost: &StatusLineCost{TotalCostUSD: *ev.TotalCostUSD}})
		}
		var text string
		_ = json.Unmarshal(ev.Result, &text)
		if ev.IsError {
			if msg, ok := DetectAuth401([]byte(text)); ok && h.auth401 != nil {
				h.auth401(msg)
			}
		}
		if h.result != nil {
			h.result(streamResult{Subtype: ev.Subtype, IsError: ev.IsError, Text: text})
		}
	}
	return sawDelta
}

func messageBlocks(m *streamMessage) []contentBlock {
	if m == nil {
		return nil
	}
	var blocks []contentBlock
	if json.Unmarshal(m.Content, &blocks) == nil {
		return blocks
	}
	var text string
	if json.Unmarshal(m.Content, &text) == nil && text != "" {
		return []contentBlock{{Type: "text", Text: text}}
	}
	return nil
}

// blockText flattens a tool_result content field (a string or text blocks).
func blockText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []contentBlock
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return ""
}

func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return truncateRunes(s, max)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// rateLimitPayload converts a rate_limit_event into the statusLine shape the
// quota engine understands. A window that is absent stays nil (unknown).
func rateLimitPayload(info *streamRateLimit) (StatusLinePayload, bool) {
	if info == nil {
		return StatusLinePayload{}, false
	}
	rl := &RateLimits{
		FiveHour: streamWindowToRateLimit(info.UnifiedWindows.FiveHour),
		SevenDay: streamWindowToRateLimit(info.UnifiedWindows.SevenDay),
	}
	if rl.FiveHour == nil && rl.SevenDay == nil {
		return StatusLinePayload{}, false
	}
	return StatusLinePayload{RateLimits: rl}, true
}

func streamWindowToRateLimit(w *streamWindow) *RateLimitWindow {
	if w == nil || w.Utilization == nil {
		return nil
	}
	out := &RateLimitWindow{Utilization: *w.Utilization * 100}
	if w.ResetsAt != nil && *w.ResetsAt > 0 {
		out.ResetsAt = FlexibleTime{time.Unix(*w.ResetsAt, 0).UTC()}
	}
	return out
}

// readStreamLine returns the next line without its line ending. A line
// longer than maxStreamLineBytes is returned empty.
func readStreamLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	overflow := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !overflow {
			if len(line)+len(chunk) > maxStreamLineBytes {
				overflow, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return bytes.TrimRight(line, "\r\n"), err
	}
}
