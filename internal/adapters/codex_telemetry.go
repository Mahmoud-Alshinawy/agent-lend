package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// Codex labels rate-limit slots by window length, not by meaning: on a
	// Plus plan "primary" can be the weekly window and "secondary" null.
	codexFiveHourMinutes = 300
	codexSevenDayMinutes = 10080
	// Rollout lines carry whole prompts; only lines this short are parsed.
	maxRolloutLine = 8 << 20
)

var (
	rolloutTokenCount  = []byte(`"token_count"`)
	rolloutTaskStarted = []byte(`"task_started"`)
)

// StartTelemetry tails $CODEX_HOME/sessions/**/rollout-*.jsonl for
// token_count and task_started events.
func (c *Codex) StartTelemetry(ctx context.Context, spec *LaunchSpec, onSample func(TelemetrySample)) (func(), error) {
	if spec == nil || spec.telemetryDir == "" {
		return nil, errors.New("launch spec was not prepared by the codex adapter")
	}
	if onSample == nil {
		return nil, errors.New("onSample must not be nil")
	}
	interval := c.PollInterval
	if interval <= 0 {
		interval = time.Second
	}
	tail := newRolloutTail(filepath.Join(spec.telemetryDir, "sessions"))
	var mu sync.Mutex
	var last TelemetrySample
	poll := func(context.Context) {
		mu.Lock()
		defer mu.Unlock()
		tail.poll()
		s := tail.sample()
		if sampleChanged(last, s) {
			last = s
			onSample(s)
		}
	}
	return pollLoop(ctx, interval, poll), nil
}

// rolloutTail reads new lines from every rollout file under root.
type rolloutTail struct {
	root  string
	files map[string]*rolloutFile
	state rolloutState
}

type rolloutFile struct {
	offset   int64
	partial  []byte
	skipping bool // inside an over-long line; drop bytes until its newline
	input    int64
	output   int64
}

// rolloutState holds the session totals parsed so far.
type rolloutState struct {
	turns    int64
	fiveHour *rateWindow
	sevenDay *rateWindow
}

type rateWindow struct {
	usedPct  float64
	resetsAt *int64
}

func newRolloutTail(root string) *rolloutTail {
	return &rolloutTail{root: root, files: make(map[string]*rolloutFile)}
}

func (t *rolloutTail) poll() {
	var paths []string
	_ = filepath.WalkDir(t.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.Type().IsRegular() && strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl") {
			paths = append(paths, path)
		}
		return nil
	})
	sort.Strings(paths) // names start with a timestamp, so this reads oldest first
	for _, p := range paths {
		f := t.files[p]
		if f == nil {
			f = &rolloutFile{}
			t.files[p] = f
		}
		t.readFile(p, f)
	}
}

func (t *rolloutTail) readFile(path string, f *rolloutFile) {
	fh, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = fh.Close() }()
	if _, err := fh.Seek(f.offset, io.SeekStart); err != nil {
		return
	}
	buf := make([]byte, 64<<10)
	for {
		n, err := fh.Read(buf)
		if n > 0 {
			f.offset += int64(n)
			t.consume(f, buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// consume splits chunk into lines, holding back an unfinished last line.
func (t *rolloutTail) consume(f *rolloutFile, chunk []byte) {
	for len(chunk) > 0 {
		i := bytes.IndexByte(chunk, '\n')
		if i < 0 {
			if !f.skipping {
				f.partial = append(f.partial, chunk...)
				if len(f.partial) > maxRolloutLine {
					f.partial, f.skipping = nil, true
				}
			}
			return
		}
		if f.skipping {
			f.skipping = false
		} else {
			line := chunk[:i]
			if len(f.partial) > 0 {
				line = append(f.partial, line...)
			}
			if len(line) <= maxRolloutLine {
				t.state.apply(f, line)
			}
		}
		f.partial = f.partial[:0]
		chunk = chunk[i+1:]
	}
}

func (t *rolloutTail) sample() TelemetrySample {
	s := TelemetrySample{Turns: t.state.turns}
	for _, f := range t.files {
		s.InputTokens += f.input
		s.OutputTokens += f.output
	}
	if w := t.state.fiveHour; w != nil {
		s.FiveHourUsedPct, s.FiveHourResetsAt = f64(w.usedPct), w.resetsAt
	}
	if w := t.state.sevenDay; w != nil {
		s.SevenDayUsedPct, s.SevenDayResetsAt = f64(w.usedPct), w.resetsAt
	}
	return s
}

type rolloutLine struct {
	Type    string `json:"type"`
	Payload struct {
		Type string `json:"type"`
		Info *struct {
			Total *struct {
				Input  int64 `json:"input_tokens"`
				Output int64 `json:"output_tokens"`
			} `json:"total_token_usage"`
		} `json:"info"`
		RateLimits *codexRateLimits `json:"rate_limits"`
	} `json:"payload"`
}

type codexRateLimits struct {
	LimitID   string           `json:"limit_id"`
	Primary   *codexRateWindow `json:"primary"`
	Secondary *codexRateWindow `json:"secondary"`
}

type codexRateWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int64   `json:"window_minutes"`
	ResetsAt      *int64  `json:"resets_at"`
}

// apply folds one rollout line into the state and the file's token totals.
func (st *rolloutState) apply(f *rolloutFile, line []byte) {
	if !bytes.Contains(line, rolloutTokenCount) && !bytes.Contains(line, rolloutTaskStarted) {
		return
	}
	var ev rolloutLine
	if json.Unmarshal(line, &ev) != nil || ev.Type != "event_msg" {
		return
	}
	switch ev.Payload.Type {
	case "task_started":
		st.turns++
	case "token_count":
		// total_token_usage is cumulative for the thread, and a resumed
		// thread appends to the same file, so the latest value wins.
		if info := ev.Payload.Info; info != nil && info.Total != nil {
			f.input, f.output = info.Total.Input, info.Total.Output
		}
		st.applyRateLimits(ev.Payload.RateLimits)
	}
}

// applyRateLimits stores the windows in rl. Null rate_limits (API-key login)
// clear both windows; buckets other than Codex's own are ignored.
func (st *rolloutState) applyRateLimits(rl *codexRateLimits) {
	if rl == nil {
		st.fiveHour, st.sevenDay = nil, nil
		return
	}
	if rl.LimitID != "" && rl.LimitID != "codex" {
		return
	}
	st.fiveHour, st.sevenDay = nil, nil
	for _, w := range []*codexRateWindow{rl.Primary, rl.Secondary} {
		if w == nil {
			continue
		}
		win := &rateWindow{usedPct: w.UsedPercent, resetsAt: w.ResetsAt}
		switch w.WindowMinutes {
		case codexFiveHourMinutes:
			st.fiveHour = win
		case codexSevenDayMinutes:
			st.sevenDay = win
		}
	}
}

// codexParser turns `codex exec --json` output into ExecEvents.
type codexParser struct {
	threadID string
	turns    int64
}

type codexExecLine struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Error    *struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage *struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
	} `json:"usage"`
	Item *struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Message   string          `json:"message"`
		Server    string          `json:"server"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
		Result    *struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Status string `json:"status"`
	} `json:"item"`
}

func (p *codexParser) Parse(line []byte) []ExecEvent {
	var ev codexExecLine
	if json.Unmarshal(bytes.TrimSpace(line), &ev) != nil {
		return nil
	}
	switch ev.Type {
	case "thread.started":
		p.threadID = ev.ThreadID
	case "turn.started":
		p.turns++
	case "turn.completed":
		if ev.Usage == nil {
			return nil
		}
		// turn.completed usage is the thread's running total.
		s := TelemetrySample{InputTokens: ev.Usage.Input, OutputTokens: ev.Usage.Output, Turns: p.turns}
		return []ExecEvent{{Kind: EventUsage, Sample: &s}}
	case "turn.failed", "error":
		msg := ev.Message
		if ev.Error != nil && ev.Error.Message != "" {
			msg = ev.Error.Message
		}
		return []ExecEvent{{Kind: EventError, Text: msg}}
	case "item.started", "item.completed":
		return p.item(ev)
	}
	return nil
}

func (p *codexParser) item(ev codexExecLine) []ExecEvent {
	it := ev.Item
	if it == nil {
		return nil
	}
	switch it.Type {
	case "agent_message":
		if ev.Type == "item.completed" && it.Text != "" {
			return []ExecEvent{{Kind: EventTextDelta, Text: it.Text}}
		}
	case "error":
		if ev.Type == "item.completed" {
			return []ExecEvent{{Kind: EventError, Text: it.Message}}
		}
	case "mcp_tool_call":
		name := it.Server + "." + it.Tool
		if ev.Type == "item.started" {
			return []ExecEvent{{Kind: EventToolCall, ToolName: name, ToolBrief: briefArgs(it.Arguments)}}
		}
		if it.Error != nil || it.Status == "failed" {
			msg := "failed"
			if it.Error != nil && it.Error.Message != "" {
				msg = it.Error.Message
			}
			return []ExecEvent{{Kind: EventToolResult, ToolName: name, IsError: true, ToolBrief: briefText(msg)}}
		}
		var out strings.Builder
		if it.Result != nil {
			for _, c := range it.Result.Content {
				out.WriteString(c.Text)
			}
		}
		return []ExecEvent{{Kind: EventToolResult, ToolName: name, ToolBrief: briefResult(out.String())}}
	}
	return nil
}

func (p *codexParser) Finish() []ExecEvent {
	return []ExecEvent{{Kind: EventTurnEnd, SessionID: p.threadID}}
}
