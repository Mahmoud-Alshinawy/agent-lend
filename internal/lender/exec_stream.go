package lender

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// maxExecLineBytes caps one stream-json line. Longer lines are dropped so a
// runaway tool result cannot grow lender memory without bound.
const maxExecLineBytes = 4 * 1024 * 1024

// execStreamHandlers receives what pumpExecStream finds in `claude -p
// --output-format stream-json --verbose` output.
type execStreamHandlers struct {
	// telemetry gets rate-limit windows and run cost, shaped like a statusLine payload.
	telemetry func(StatusLinePayload)
	// auth401 gets the actionable message when the run fails authentication.
	auth401 func(string)
}

type execEvent struct {
	Type          string           `json:"type"`
	RateLimitInfo *execRateLimits  `json:"rate_limit_info"`
	Message       *execMessage     `json:"message"`
	TotalCostUSD  *float64         `json:"total_cost_usd"`
	IsError       bool             `json:"is_error"`
	Result        *json.RawMessage `json:"result"`
}

type execRateLimits struct {
	UnifiedWindows struct {
		FiveHour *execWindow `json:"five_hour"`
		SevenDay *execWindow `json:"seven_day"`
	} `json:"unifiedWindows"`
}

type execWindow struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    *int64   `json:"resetsAt"`
}

type execMessage struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// pumpExecStream reads stream-json lines from r until EOF. Assistant text and
// non-JSON lines (CLI errors) go to w as plain text; rate_limit_event and
// result lines go to h.telemetry. Write errors to w do not stop the pump, so
// usage is still recorded when the borrower goes away mid-run.
func pumpExecStream(r io.Reader, w io.Writer, h execStreamHandlers) {
	br := bufio.NewReaderSize(r, 64*1024)
	var pending []byte // a JSON line that a terminal wrapped across several lines
	for {
		line, err := readExecLine(br)
		if len(line) > 0 || err == nil {
			if msg, ok := DetectAuth401(line); ok && h.auth401 != nil {
				h.auth401(msg)
			}
			pending = handleExecLine(pending, line, w, h)
		}
		if err != nil {
			return
		}
	}
}

// handleExecLine processes one cleaned line and returns the new partial-JSON buffer.
func handleExecLine(pending, line []byte, w io.Writer, h execStreamHandlers) []byte {
	if len(pending) > 0 {
		joined := append(pending, line...)
		if json.Valid(joined) {
			dispatchExecEvent(joined, w, h)
			return nil
		}
		if len(joined) > maxExecLineBytes {
			return nil
		}
		return joined
	}
	if len(line) == 0 {
		return nil
	}
	if line[0] != '{' {
		_, _ = w.Write(append(line, '\n'))
		return nil
	}
	if !json.Valid(line) {
		// Windows ConPTY wraps long lines at the terminal width; wait for the rest.
		return append([]byte(nil), line...)
	}
	dispatchExecEvent(line, w, h)
	return nil
}

func dispatchExecEvent(raw []byte, w io.Writer, h execStreamHandlers) {
	var ev execEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return
	}
	switch ev.Type {
	case "rate_limit_event":
		if p, ok := rateLimitPayload(ev.RateLimitInfo); ok && h.telemetry != nil {
			h.telemetry(p)
		}
	case "result":
		if ev.TotalCostUSD != nil && h.telemetry != nil {
			h.telemetry(StatusLinePayload{Cost: &StatusLineCost{TotalCostUSD: *ev.TotalCostUSD}})
		}
		if ev.IsError && ev.Result != nil {
			var text string
			if json.Unmarshal(*ev.Result, &text) == nil && text != "" {
				if msg, ok := DetectAuth401([]byte(text)); ok && h.auth401 != nil {
					h.auth401(msg)
				}
				writeExecText(w, text)
			}
		}
	case "assistant":
		if ev.Message == nil {
			return
		}
		for _, block := range ev.Message.Content {
			if block.Type == "text" && block.Text != "" {
				writeExecText(w, block.Text)
			}
		}
	}
}

func writeExecText(w io.Writer, text string) {
	if text[len(text)-1] != '\n' {
		text += "\n"
	}
	_, _ = io.WriteString(w, text)
}

// rateLimitPayload converts a rate_limit_event into the statusLine shape the
// quota engine already understands. A window that is absent stays nil (unknown).
func rateLimitPayload(info *execRateLimits) (StatusLinePayload, bool) {
	if info == nil {
		return StatusLinePayload{}, false
	}
	rl := &RateLimits{
		FiveHour: execWindowToRateLimit(info.UnifiedWindows.FiveHour),
		SevenDay: execWindowToRateLimit(info.UnifiedWindows.SevenDay),
	}
	if rl.FiveHour == nil && rl.SevenDay == nil {
		return StatusLinePayload{}, false
	}
	return StatusLinePayload{RateLimits: rl}, true
}

func execWindowToRateLimit(w *execWindow) *RateLimitWindow {
	if w == nil || w.Utilization == nil {
		return nil
	}
	out := &RateLimitWindow{Utilization: *w.Utilization * 100}
	if w.ResetsAt != nil && *w.ResetsAt > 0 {
		out.ResetsAt = FlexibleTime{time.Unix(*w.ResetsAt, 0).UTC()}
	}
	return out
}

// readExecLine returns the next line with the trailing newline, carriage
// returns and terminal escape sequences removed. A line longer than
// maxExecLineBytes is returned empty.
func readExecLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	overflow := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !overflow {
			if len(line)+len(chunk) > maxExecLineBytes {
				overflow, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return stripTerminalNoise(line), err
	}
}

// stripTerminalNoise drops CSI/OSC escape sequences and CR/LF bytes that a
// PTY (notably Windows ConPTY) adds around child output.
func stripTerminalNoise(b []byte) []byte {
	if bytes.IndexByte(b, 0x1b) < 0 {
		return bytes.TrimRight(bytes.ReplaceAll(b, []byte{'\r'}, nil), "\n")
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case c == 0x1b && i+1 < len(b) && b[i+1] == '[':
			i += 2
			for i < len(b) && (b[i] < 0x40 || b[i] > 0x7e) {
				i++
			}
		case c == 0x1b && i+1 < len(b) && b[i+1] == ']':
			i += 2
			for i < len(b) && b[i] != 0x07 && (b[i] != 0x1b || i+1 >= len(b) || b[i+1] != '\\') {
				i++
			}
			if i < len(b) && b[i] == 0x1b {
				i++
			}
		case c == 0x1b:
			i++ // two-byte escape such as ESC 7
		case c == '\r' || c == '\n':
		default:
			out = append(out, c)
		}
	}
	return out
}
