package apiproxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Window is one rate-limit window reading, in percent (0-100).
type Window struct {
	UsedPct  float64
	ResetsAt time.Time
}

// Windows are the lender's account windows read from a response.
type Windows struct {
	FiveHour *Window
	SevenDay *Window
}

// Empty reports whether no window was read.
func (w Windows) Empty() bool { return w.FiveHour == nil && w.SevenDay == nil }

// ParseClaudeHeaders reads Anthropic's unified rate-limit headers.
// Utilization is a 0-1 fraction; resets are Unix seconds.
func ParseClaudeHeaders(h http.Header) Windows {
	var out Windows
	read := func(prefix string) *Window {
		u, err := strconv.ParseFloat(strings.TrimSpace(h.Get(prefix+"-Utilization")), 64)
		if err != nil || u < 0 {
			return nil
		}
		w := &Window{UsedPct: u * 100}
		if s, err := strconv.ParseInt(strings.TrimSpace(h.Get(prefix+"-Reset")), 10, 64); err == nil && s > 0 {
			w.ResetsAt = time.Unix(s, 0).UTC()
		}
		return w
	}
	out.FiveHour = read("Anthropic-Ratelimit-Unified-5h")
	out.SevenDay = read("Anthropic-Ratelimit-Unified-7d")
	return out
}

// ParseCodexHeaders reads x-codex-{primary,secondary}-* headers. Windows are
// mapped by their length, not their name: on some plans "primary" is weekly.
func ParseCodexHeaders(h http.Header, now time.Time) Windows {
	var out Windows
	for _, slot := range []string{"Primary", "Secondary"} {
		p := "X-Codex-" + slot + "-"
		mins, err := strconv.ParseInt(strings.TrimSpace(h.Get(p+"Window-Minutes")), 10, 64)
		if err != nil || mins <= 0 {
			continue
		}
		used, err := strconv.ParseFloat(strings.TrimSpace(h.Get(p+"Used-Percent")), 64)
		if err != nil || used < 0 {
			continue
		}
		w := &Window{UsedPct: used}
		if s, err := strconv.ParseInt(strings.TrimSpace(h.Get(p+"Reset-At")), 10, 64); err == nil && s > 0 {
			w.ResetsAt = time.Unix(s, 0).UTC()
		} else if s, err := strconv.ParseInt(strings.TrimSpace(h.Get(p+"Reset-After-Seconds")), 10, 64); err == nil && s > 0 {
			w.ResetsAt = now.Add(time.Duration(s) * time.Second).UTC()
		}
		switch mins {
		case 300:
			out.FiveHour = w
		case 10080:
			out.SevenDay = w
		}
	}
	return out
}

// maxEventBytes bounds one buffered SSE line or non-streamed JSON body.
const maxEventBytes = 4 << 20

// UsageScanner is an io.Writer fed with a response body as it streams. It
// reads token usage from SSE "data:" lines (Anthropic message_start and
// message_delta, Responses response.completed, Chat Completions' final
// chunk) or from a plain JSON body. It never alters or holds back the stream.
type UsageScanner struct {
	onEvent  func([]byte)
	dropped  bool
	line     []byte
	overflow bool
	whole    []byte
	sse      bool
	sawData  bool

	InputTokens  int64
	OutputTokens int64
}

// NewUsageScanner returns a scanner; sse selects line-by-line parsing.
func NewUsageScanner(contentType string) *UsageScanner {
	return &UsageScanner{sse: strings.Contains(strings.ToLower(contentType), "text/event-stream")}
}

// Write implements io.Writer.
func (s *UsageScanner) Write(p []byte) (int, error) {
	n := len(p)
	if !s.sse {
		if len(s.whole)+len(p) <= maxEventBytes {
			s.whole = append(s.whole, p...)
		} else {
			s.dropped = true
		}
		return len(p), nil
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.appendLine(p)
			break
		}
		s.appendLine(p[:i])
		s.endLine()
		p = p[i+1:]
	}
	return n, nil
}

func (s *UsageScanner) appendLine(p []byte) {
	if s.overflow {
		return
	}
	if len(s.line)+len(p) > maxEventBytes {
		s.overflow = true
		s.dropped = true
		s.line = s.line[:0]
		return
	}
	s.line = append(s.line, p...)
}

func (s *UsageScanner) endLine() {
	line := bytes.TrimRight(s.line, "\r")
	over := s.overflow
	s.line, s.overflow = s.line[:0], false
	if over || !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	s.sawData = true
	s.event(bytes.TrimSpace(line[5:]))
}

// Close flushes a final unterminated line or parses a JSON body.
func (s *UsageScanner) Close() {
	if s.sse {
		if len(s.line) > 0 {
			s.endLine()
		}
		return
	}
	whole := bytes.TrimSpace(s.whole)
	s.whole = nil
	if len(whole) > 0 && whole[0] != '{' {
		// An event stream sent without a text/event-stream content type.
		s.sse = true
		_, _ = s.Write(whole)
		s.Close()
		return
	}
	s.event(whole)
}

type usageFields struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	PromptTokens             *int64 `json:"prompt_tokens"`
	CompletionTokens         *int64 `json:"completion_tokens"`
}

func (s *UsageScanner) event(data []byte) {
	if s.onEvent != nil {
		s.onEvent(data)
		return
	}
	if len(data) == 0 || data[0] != '{' {
		return
	}
	var ev struct {
		Type    string       `json:"type"`
		Usage   *usageFields `json:"usage"`
		Message *struct {
			Usage *usageFields `json:"usage"`
		} `json:"message"`
		Response *struct {
			Usage *usageFields `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return
	}
	switch {
	case ev.Message != nil && ev.Message.Usage != nil: // anthropic message_start
		s.apply(ev.Message.Usage, false)
	case ev.Response != nil && ev.Response.Usage != nil: // responses completed
		s.apply(ev.Response.Usage, true)
	case ev.Usage != nil: // anthropic message_delta / plain body / chat chunk
		s.apply(ev.Usage, ev.Type != "message_delta")
	}
}

// apply records usage. Anthropic's message_delta carries a cumulative
// output count and may omit input; other events report totals.
func (s *UsageScanner) apply(u *usageFields, setInput bool) {
	in := int64(-1)
	switch {
	case u.InputTokens != nil:
		in = *u.InputTokens
		if u.CacheCreationInputTokens != nil {
			in += *u.CacheCreationInputTokens
		}
	case u.PromptTokens != nil:
		in = *u.PromptTokens
	}
	if in >= 0 && (setInput || s.InputTokens == 0) {
		s.InputTokens = in
	}
	switch {
	case u.OutputTokens != nil && *u.OutputTokens > s.OutputTokens:
		s.OutputTokens = *u.OutputTokens
	case u.CompletionTokens != nil && *u.CompletionTokens > s.OutputTokens:
		s.OutputTokens = *u.CompletionTokens
	}
}
