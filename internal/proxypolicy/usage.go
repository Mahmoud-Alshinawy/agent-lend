package proxypolicy

import (
	"bytes"
	"encoding/json"
	"math"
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

// UsedPercent checks a reported utilization in percent. A plan can report more
// than 100 once its limit is passed; that is a full window, not a bad reading.
func UsedPercent(p float64) (float64, bool) {
	if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 {
		return 0, false
	}
	return min(p, 100), true
}

// ParseClaudeHeaders reads Anthropic's unified rate-limit headers.
// Utilization is a 0-1 fraction; resets are Unix seconds.
func ParseClaudeHeaders(h http.Header) Windows {
	return Windows{
		FiveHour: claudeHeaderWindow(h, "Anthropic-Ratelimit-Unified-5h"),
		SevenDay: claudeHeaderWindow(h, "Anthropic-Ratelimit-Unified-7d"),
	}
}

func claudeHeaderWindow(h http.Header, prefix string) *Window {
	u, err := strconv.ParseFloat(strings.TrimSpace(h.Get(prefix+"-Utilization")), 64)
	used, ok := UsedPercent(u * 100)
	if err != nil || !ok {
		return nil
	}
	w := &Window{UsedPct: used}
	if s, err := strconv.ParseInt(strings.TrimSpace(h.Get(prefix+"-Reset")), 10, 64); err == nil && s > 0 {
		w.ResetsAt = time.Unix(s, 0).UTC()
	}
	return w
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
		used, ok := UsedPercent(used)
		if err != nil || !ok {
			continue
		}
		w := &Window{UsedPct: used}
		if s, err := strconv.ParseInt(strings.TrimSpace(h.Get(p+"Reset-At")), 10, 64); err == nil && s > 0 {
			w.ResetsAt = time.Unix(s, 0).UTC()
		} else if s, err := strconv.ParseInt(strings.TrimSpace(h.Get(p+"Reset-After-Seconds")), 10, 64); err == nil && s > 0 && s <= 7*24*3600 {
			w.ResetsAt = now.Add(time.Duration(s) * time.Second).Truncate(time.Second).UTC()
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

	CodexWindows                        Windows
	CodexCredits                        Credits
	InputTokens                         int64
	OutputTokens                        int64
	CachedInputTokens                   int64
	CacheWriteTokens                    int64
	ReasoningTokens                     int64
	OpenCodeBillingSource               string
	haveInput, haveFinalOutput, invalid bool
	terminal, hardTerminal              bool
	family                              uint8 // 0=unset, 1=input/output, 2=prompt/completion
}

// isJSONNull reports whether raw is empty or JSON null.
func isJSONNull(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) == 0 || bytes.Equal(b, []byte("null"))
}

// hasCaseVariantKey reports whether m contains a key that case-folds to one of
// canonical without matching it byte-for-byte.
func hasCaseVariantKey(m map[string]json.RawMessage, canonical ...string) bool {
	for k := range m {
		for _, want := range canonical {
			if k != want && strings.EqualFold(k, want) {
				return true
			}
		}
	}
	return false
}

// parseStrictUsage validates that raw is a JSON object without duplicate or
// case-variant keys for any known usage fields, and decodes it into usageFields.
func parseStrictUsage(raw json.RawMessage) (*usageFields, bool) {
	m, err := ParseBody(raw)
	if err != nil {
		return nil, false
	}
	if hasCaseVariantKey(m,
		"input_tokens", "output_tokens", "prompt_tokens", "completion_tokens",
		"cache_read_input_tokens", "cache_creation_input_tokens",
		"input_tokens_details", "output_tokens_details", "opencode",
	) {
		return nil, false
	}
	if sub, ok := m["input_tokens_details"]; ok && !isJSONNull(sub) {
		sm, err := ParseBody(sub)
		if err != nil || hasCaseVariantKey(sm, "cached_tokens") {
			return nil, false
		}
	}
	if sub, ok := m["output_tokens_details"]; ok && !isJSONNull(sub) {
		sm, err := ParseBody(sub)
		if err != nil || hasCaseVariantKey(sm, "reasoning_tokens") {
			return nil, false
		}
	}
	if sub, ok := m["opencode"]; ok && !isJSONNull(sub) {
		sm, err := ParseBody(sub)
		if err != nil || hasCaseVariantKey(sm, "billing_source") {
			return nil, false
		}
	}
	var u usageFields
	if json.Unmarshal(raw, &u) != nil {
		return nil, false
	}
	return &u, true
}

// CompleteUsage distinguishes a confirmed zero from a stream cut short
// before final usage. A Claude message_start alone is only a partial count.
func (s *UsageScanner) CompleteUsage() bool {
	return s != nil && s.haveInput && s.haveFinalOutput && !s.invalid && !s.dropped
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
	CacheRead    *int64 `json:"cache_read_input_tokens"`
	InputDetails struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputDetails struct {
		Reasoning *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	PromptTokens             *int64 `json:"prompt_tokens"`
	CompletionTokens         *int64 `json:"completion_tokens"`
	OpenCode                 struct {
		BillingSource string `json:"billing_source"`
	} `json:"opencode"`
}

type codexWindow struct {
	Used    *float64 `json:"used_percent"`
	Minutes int      `json:"window_minutes"`
	Reset   int64    `json:"reset_at"`
}

// Codex can report the account windows in an SSE event instead of headers.
// Do not mix a separate model-specific allowance into the account baseline.
func (s *UsageScanner) readWindow(w *codexWindow) {
	if w == nil || w.Used == nil {
		return
	}
	used, ok := UsedPercent(*w.Used)
	if !ok {
		return
	}
	v := &Window{UsedPct: used}
	if w.Reset > 0 {
		v.ResetsAt = time.Unix(w.Reset, 0).UTC()
	}
	switch w.Minutes {
	case 300:
		s.CodexWindows.FiveHour = v
	case 10080:
		s.CodexWindows.SevenDay = v
	}
}

func (s *UsageScanner) event(data []byte) {
	if s.onEvent != nil {
		s.onEvent(data)
		return
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		s.terminal = true
		s.hardTerminal = true
		return
	}
	if len(data) == 0 || data[0] != '{' {
		return
	}
	top, err := ParseBody(data)
	if err != nil || hasCaseVariantKey(top, "type", "metered_limit_name", "limit_name", "rate_limits", "usage", "message", "response", "error") {
		s.invalid = true
		return
	}
	if errRaw, ok := top["error"]; ok && !isJSONNull(errRaw) {
		s.invalid = true
		return
	}
	var ev struct {
		Type         string `json:"type"`
		MeteredLimit string `json:"metered_limit_name"`
		Limit        string `json:"limit_name"`
		RateLimits   *struct {
			Primary   *codexWindow `json:"primary"`
			Secondary *codexWindow `json:"secondary"`
		} `json:"rate_limits"`
		Credits json.RawMessage `json:"credits"`
	}
	if json.Unmarshal(data, &ev) != nil {
		s.invalid = true
		return
	}
	if ev.Type == "error" || ev.Type == "response.failed" {
		s.invalid = true
		return
	}
	if ev.Type == "message_stop" {
		if s.hardTerminal {
			s.invalid = true
			return
		}
		s.terminal = true
		s.hardTerminal = true
		return
	}
	if s.hardTerminal {
		s.invalid = true
		return
	}
	if ev.Type == "codex.rate_limits" && ev.RateLimits != nil {
		name := ev.MeteredLimit
		if name == "" {
			name = ev.Limit
		}
		if name == "" || strings.EqualFold(name, "codex") {
			s.readWindow(ev.RateLimits.Primary)
			s.readWindow(ev.RateLimits.Secondary)
			var c *struct {
				Has       bool `json:"has_credits"`
				Unlimited bool `json:"unlimited"`
			}
			if json.Unmarshal(ev.Credits, &c) == nil && c != nil {
				s.CodexCredits = codexCredits(c.Has, c.Unlimited)
			}
		}
		return
	}

	var msgUsage, respUsage, topUsage *usageFields
	if rawMsg, ok := top["message"]; ok && !isJSONNull(rawMsg) {
		mm, err := ParseBody(rawMsg)
		if err != nil || hasCaseVariantKey(mm, "usage", "error") {
			s.invalid = true
			return
		}
		if errRaw, ok := mm["error"]; ok && !isJSONNull(errRaw) {
			s.invalid = true
			return
		}
		if rawU, ok := mm["usage"]; ok && !isJSONNull(rawU) {
			u, ok := parseStrictUsage(rawU)
			if !ok {
				s.invalid = true
				return
			}
			msgUsage = u
		}
	}
	if rawResp, ok := top["response"]; ok && !isJSONNull(rawResp) {
		rm, err := ParseBody(rawResp)
		if err != nil || hasCaseVariantKey(rm, "usage", "error") {
			s.invalid = true
			return
		}
		if errRaw, ok := rm["error"]; ok && !isJSONNull(errRaw) {
			s.invalid = true
			return
		}
		if rawU, ok := rm["usage"]; ok && !isJSONNull(rawU) {
			u, ok := parseStrictUsage(rawU)
			if !ok {
				s.invalid = true
				return
			}
			respUsage = u
		}
	}
	if rawU, ok := top["usage"]; ok && !isJSONNull(rawU) {
		u, ok := parseStrictUsage(rawU)
		if !ok {
			s.invalid = true
			return
		}
		topUsage = u
	}

	switch {
	case msgUsage != nil: // anthropic message_start
		s.recordOpenCodeBillingSource(msgUsage)
		s.apply(msgUsage, false, false)
	case respUsage != nil: // responses completed
		// A preliminary count cannot fill in a missing final counter.
		if ev.Type == "response.completed" || ev.Type == "response.incomplete" {
			s.recordOpenCodeBillingSource(respUsage)
			// Responses reports both counters in the same final event.
			// Separate fragments cannot confirm a generation.
			s.apply(respUsage, true, respUsage.InputTokens != nil && respUsage.OutputTokens != nil)
			s.terminal = true
		}
	case topUsage != nil: // anthropic message_delta / plain body / chat chunk
		s.recordOpenCodeBillingSource(topUsage)
		final := !s.sse || ev.Type == "message_delta" ||
			topUsage.PromptTokens != nil && topUsage.CompletionTokens != nil
		s.apply(topUsage, ev.Type != "message_delta", final)
	}
}

func (s *UsageScanner) recordOpenCodeBillingSource(u *usageFields) {
	source := u.OpenCode.BillingSource
	if source == "" {
		return
	}
	if source != "go" && source != "go-plus" {
		// An explicit non-subscription source cannot be cleared by later usage.
		s.OpenCodeBillingSource = source
		return
	}
	hasCounts := (u.PromptTokens != nil && u.CompletionTokens != nil) ||
		(u.InputTokens != nil && u.OutputTokens != nil) ||
		u.OutputTokens != nil
	if hasCounts && (s.OpenCodeBillingSource == "" || s.OpenCodeBillingSource == "go" || s.OpenCodeBillingSource == "go-plus") {
		s.OpenCodeBillingSource = source
	}
}

// apply records usage. Anthropic's message_delta carries a cumulative
// output count and may omit input; other events report totals.
func (s *UsageScanner) apply(u *usageFields, setInput, final bool) {
	// Reject nonsensical counters before combining them. Even a billion
	// tokens is well above the context of a single supported response.
	for _, n := range []*int64{u.InputTokens, u.OutputTokens, u.CacheRead, u.CacheCreationInputTokens, u.InputDetails.Cached, u.OutputDetails.Reasoning, u.PromptTokens, u.CompletionTokens} {
		if n != nil && (*n < 0 || *n > 1_000_000_000) {
			s.invalid = true
			return
		}
	}
	// Reject mixed or switching counter families (input/output vs prompt/completion).
	hasIO := u.InputTokens != nil || u.OutputTokens != nil
	hasPC := u.PromptTokens != nil || u.CompletionTokens != nil
	if hasIO && hasPC {
		s.invalid = true
		return
	}
	if hasIO {
		if s.family == 2 {
			s.invalid = true
			return
		}
		s.family = 1
	} else if hasPC {
		if s.family == 1 || u.CacheRead != nil || u.CacheCreationInputTokens != nil || u.InputDetails.Cached != nil {
			s.invalid = true
			return
		}
		s.family = 2
	}

	nextIn, nextCached, nextWritten, nextHaveIn := s.InputTokens, s.CachedInputTokens, s.CacheWriteTokens, s.haveInput
	if u.InputTokens != nil && (setInput || !s.haveInput) {
		in := *u.InputTokens
		var cached, written int64
		// Responses includes cached input in the aggregate. Anthropic
		// exposes mutually exclusive fresh, cache-read and cache-write totals.
		if n := u.InputDetails.Cached; n != nil {
			if *n > in || u.CacheRead != nil || u.CacheCreationInputTokens != nil {
				s.invalid = true
				return
			}
			cached = *n
		}
		if u.CacheRead != nil {
			cached = *u.CacheRead
			in += cached
		}
		if u.CacheCreationInputTokens != nil {
			written = *u.CacheCreationInputTokens
			in += written
		}
		if s.haveInput && (s.InputTokens != in || s.CachedInputTokens != cached || s.CacheWriteTokens != written) {
			s.invalid = true
			return
		}
		nextIn, nextCached, nextWritten, nextHaveIn = in, cached, written, true
	} else if u.PromptTokens != nil {
		if s.haveInput && s.InputTokens != *u.PromptTokens {
			s.invalid = true
			return
		}
		nextIn, nextCached, nextWritten, nextHaveIn = *u.PromptTokens, 0, 0, true
	}

	out := u.OutputTokens
	if out == nil {
		out = u.CompletionTokens
	}
	nextOut, nextReasoning := s.OutputTokens, s.ReasoningTokens
	if out != nil {
		if s.terminal && *out != s.OutputTokens {
			s.invalid = true
			return
		}
		if n := u.OutputDetails.Reasoning; n != nil {
			if *n > *out || (s.terminal && *n != s.ReasoningTokens) {
				s.invalid = true
				return
			}
			nextReasoning = max(s.ReasoningTokens, *n)
		}
		nextOut = max(s.OutputTokens, *out)
	}
	if s.terminal {
		// After a terminal event, only an exact duplicate snapshot is allowed.
		if nextIn != s.InputTokens || nextCached != s.CachedInputTokens || nextWritten != s.CacheWriteTokens ||
			nextOut != s.OutputTokens || nextReasoning != s.ReasoningTokens || out == nil {
			s.invalid = true
			return
		}
	}
	s.InputTokens, s.CachedInputTokens, s.CacheWriteTokens, s.haveInput = nextIn, nextCached, nextWritten, nextHaveIn
	if out != nil {
		s.OutputTokens = nextOut
		s.ReasoningTokens = nextReasoning
		s.haveFinalOutput = s.haveFinalOutput || final
	}
}
