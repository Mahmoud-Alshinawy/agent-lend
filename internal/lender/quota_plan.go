package lender

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif" // sizes of borrowed images
	_ "image/jpeg"
	_ "image/png"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// Plan-only protection keeps borrowers inside a plan's included usage while its
// paid credits are, or may be, on. Providers move the next request to credits
// once a limit is full, and offer no way to ask for included usage only. So a
// request may start only if the worst it can use still fits below 100%:
//
//	last reading + everything not in that reading yet + this request + the
//	lender's own use meanwhile <= 100%
//
// Providers publish neither a plan's size nor how they weigh tokens. The sizes
// below are estimates on the low side. The fixed stop lines are there because
// an estimate can be wrong.
const (
	// planFiveHourMargin is the smallest five-hour reserve. On the smallest
	// Claude plan a large request (100k tokens of context, a 128k token reply)
	// can need 11% of the window by itself.
	planFiveHourMargin = 20
	// planWeeklyStop is the weekly stop line. By planWeeklyShare, the 10% left
	// is worth half a five-hour window.
	planWeeklyStop = 90
	// planNearPct is how close to a stop line generations go one at a time.
	planNearPct = 10
	// planWatchPct is how close to a stop line a reading must be at most
	// planWatchAge old. That is the probe cooldown and some time to answer.
	planWatchPct = 20
	planWatchAge = usageProbeCooldown + 30*time.Second
	// planCalmPct is how far below a stop line one failed check is tolerated,
	// with a reading of up to creditsTrustAge.
	planCalmPct = 25
	// planLenderPct is what the lender's own work may use of the five-hour
	// window between a reading and the end of the request it admits.
	planLenderPct = 5
	// planSettle is how long after a request ends a reading might not include it.
	planSettle = 10 * time.Second
	// planReplySpeed is more tokens than any lent model writes in a second. It
	// bounds the reply of a request that was cut off or failed.
	planReplySpeed = 1_500

	// The smallest plan's five-hour window, in tokens of fresh input on the
	// largest standard model. A Claude Pro window measured in December 2026
	// held at least 17 million; less than half of that is assumed. Codex plans
	// have not been measured.
	planClaudeTokens = 8_000_000
	planCodexTokens  = 2_000_000
	// planClaudeMeasured is that measurement: what borrowers are charged by,
	// where planClaudeTokens is what they are stopped by.
	planClaudeMeasured = 17_000_000
	// A five-hour window is taken as a fifth of the weekly limit, and as two
	// fifths of a model's own weekly limit.
	planWeeklyShare = 1.0 / 5
	planModelShare  = 2.0 / 5

	planContext    = 1_000_000 // largest context of any lent model
	planMaxOutput  = 128_000   // largest reply, assumed when a request sets no limit
	planBytesToken = 2         // fewer bytes per token than code, JSON or prose need
	planImage      = 5_000     // tokens of one image on Claude
	planWebSearch  = 100_000   // what a provider-run web search may read
)

// planRequest is the most one generation can use.
type planRequest struct {
	model string
	need  float64 // percent of the five-hour window
	reply float64 // the part of need for the reply
	// weight turns tokens of fresh input into that percentage.
	weight float64
}

// newPlanRequest bounds a request's use from its body.
func newPlanRequest(agent, plan, model string, body []byte) planRequest {
	size := float64(planClaudeTokens)
	if agent == "codex" {
		size = planCodexTokens
	}
	switch strings.ToLower(plan) {
	case "max", "ultra":
		size *= 5
	case "pro", "prolite":
		if agent == "codex" { // ChatGPT Pro; Claude Pro is the smallest plan
			size *= 5
		}
	}
	r := planRequest{model: model, weight: 100 / size}
	context := int64(planContext)
	switch proxypolicy.ModelFamily(model) {
	case "fable":
		r.weight *= 2 // twice the largest standard model's price
	case "haiku":
		context = 200_000
	}
	input, output, write := context, int64(planMaxOutput), 2.0
	passes := 1.0
	var fields map[string]any
	if json.Unmarshal(body, &fields) == nil {
		in := planInput{tokens: int64(len(body)) / planBytesToken}
		in.add(fields)
		if in.web {
			in.tokens += planWebSearch
		}
		for _, key := range []string{"previous_response_id", "conversation", "prompt"} {
			in.remote = in.remote || fields[key] != nil
		}
		if servers, ok := fields["mcp_servers"].([]any); in.remote || len(servers) > 0 || !ok && fields["mcp_servers"] != nil {
			in.tokens = context
		}
		input = min(context, in.tokens)
		if !in.hour {
			write = 1.25
		}
		for _, key := range []string{"max_tokens", "max_output_tokens"} {
			if n, ok := fields[key].(float64); ok && n > 0 {
				output = int64(min(float64(output), n))
			}
		}
		if tier, _ := fields["service_tier"].(string); agent == "codex" && tier != "" && tier != "auto" && tier != "default" && tier != "flex" {
			r.weight *= 2.5
		}
		if in.again {
			passes = 2
		}
	}
	r.reply = r.weight * float64(output) * 5 * passes
	r.need = r.weight*float64(input)*write*passes + r.reply
	return r
}

// planInput bounds a request's input tokens. Everything counts by its length,
// unless the provider reads something else in its place.
type planInput struct {
	tokens int64
	web    bool // has a web search or image tool that the provider runs
	remote bool // brings in content of any size that the request doesn't show
	hour   bool // caches for an hour, which costs more than five minutes
	again  bool // may be read a second time, to shorten the conversation
}

func (p *planInput) add(v any) {
	switch v := v.(type) {
	case []any:
		for _, x := range v {
			p.add(x)
		}
	case map[string]any:
		kind, _ := v["type"].(string)
		p.hour = p.hour || v["ttl"] == "1h"
		switch kind {
		case "image":
			src, _ := v["source"].(map[string]any)
			data, _ := src["data"].(string)
			p.image(data, planImage)
		case "input_image", "image_url", "computer_screenshot":
			data, _ := v["image_url"].(string)
			if nested, ok := v["image_url"].(map[string]any); ok {
				data, _ = nested["url"].(string)
			}
			p.image(data, openAIImage(data, v["detail"]))
		case "document":
			// A PDF can pack hundreds of pages into a few kilobytes.
			src, _ := v["source"].(map[string]any)
			p.remote = p.remote || src["type"] != "text" && src["type"] != "content"
		case "input_file", "container_upload", "item_reference":
			p.remote = true
		case "file":
			p.remote = p.remote || v["file"] != nil
		default:
			p.web = p.web || strings.HasPrefix(kind, "web_search") && !strings.HasSuffix(kind, "_result") || kind == "image_generation"
			p.again = p.again || strings.HasPrefix(kind, "compact_")
			for _, hosted := range []string{"web_fetch_2", "code_execution_2", "code_interpreter", "file_search", "advisor_2"} {
				p.remote = p.remote || strings.HasPrefix(kind, hosted) && !strings.HasSuffix(kind, "_call")
			}
			p.remote = p.remote || kind == "mcp" || kind == "mcp_toolset"
		}
		for key, x := range v {
			switch key {
			case "input_schema", "output_schema", "parameters", "schema", "input_examples", "arguments":
				continue // text to the model, whatever it looks like
			case "input":
				if strings.HasSuffix(kind, "tool_use") {
					continue
				}
			}
			p.add(x)
		}
	}
}

// image counts an image as tokens instead of the length of its data. Without
// data, it is one the provider fetches or keeps.
func (p *planInput) image(data string, tokens int64) {
	p.tokens += tokens
	if isBase64Image(data) {
		p.tokens -= int64(len(data)) / planBytesToken
	}
}

// openAIImage bounds the tokens of an image for OpenAI models: up to two for
// each patch of 32 by 32 pixels. Detail "high" shrinks an image to 2,500
// patches, and the rest may keep up to 30,000.
func openAIImage(data string, detail any) int64 {
	patches := int64(30_000)
	if detail == "high" {
		patches = 2_500
	}
	_, data, _ = strings.Cut(data, ";base64,")
	if c, _, err := image.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))); err == nil && c.Width > 0 && c.Height > 0 {
		wide, high := (int64(c.Width)+31)/32, (int64(c.Height)+31)/32
		if wide <= patches && high <= patches {
			patches = min(patches, wide*high)
		}
	}
	return 2 * patches
}

func isBase64Image(s string) bool {
	if strings.HasPrefix(s, "data:image/") {
		_, s, _ = strings.Cut(s, ";base64,")
	}
	known := false
	for _, magic := range []string{"iVBOR", "/9j/", "R0lGOD", "UklGR"} {
		known = known || strings.HasPrefix(s, magic)
	}
	return known && !strings.ContainsFunc(s, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=')
	})
}

// used is what a generation that took this long used, or its bound if the reply
// did not say.
func (r planRequest) used(status int, scan *proxypolicy.UsageScanner, took time.Duration) float64 {
	if status >= 300 && status < 500 {
		return 0 // rejected before it ran
	}
	if status >= 300 || !scan.CompleteUsage() {
		// The provider may notice a moment later that nobody is reading.
		written := (took + planSettle).Seconds() * planReplySpeed
		return r.need - r.reply + min(r.reply, r.weight*written*5)
	}
	return r.reported(scan)
}

// measured estimates what a generation used for charging it to its lease, or 0
// if the reply did not say.
func (r planRequest) measured(agent string, scan *proxypolicy.UsageScanner) float64 {
	switch {
	case !scan.CompleteUsage():
		return 0
	case agent == "claude":
		return r.reported(scan) * planClaudeTokens / planClaudeMeasured
	}
	return r.reported(scan)
}

func (r planRequest) reported(scan *proxypolicy.UsageScanner) float64 {
	fresh := scan.InputTokens - scan.CachedInputTokens - scan.CacheWriteTokens
	return r.weight * (float64(fresh) + float64(scan.CachedInputTokens)*0.1 + float64(scan.CacheWriteTokens)*2 + float64(scan.OutputTokens)*5)
}

// planHold is a generation that the account's readings may not include yet.
type planHold struct {
	share   float64
	endedAt time.Time // zero while it runs
}

// modelLimit is a weekly limit that only one model family counts toward. It
// has no reading if the provider lists the limit in a way we can't read.
type modelLimit struct {
	known    bool
	used     float64
	resetsAt time.Time
	asOf     time.Time
}

// observeModelLimits records model limits from an answer to a request sent at
// started. A complete answer lists all there are.
func (e *QuotaEngine) observeModelLimits(agent string, limits []proxypolicy.ModelLimit, started time.Time, complete bool) {
	if len(limits) == 0 && !complete {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ws := e.windowsLocked(agent)
	next := map[string]modelLimit{}
	for family, l := range ws.models {
		if !complete || l.asOf.After(started) {
			next[family] = l
		}
	}
	for _, l := range limits {
		if next[l.Family].asOf.After(started) {
			continue
		}
		m := modelLimit{asOf: started}
		if l.Window != nil {
			m.known, m.used, m.resetsAt = true, l.Window.UsedPct, l.Window.ResetsAt
		}
		next[l.Family] = m
	}
	ws.models = next
}

// planLimit is one limit that a request could push over 100%.
type planLimit struct {
	name     string
	used     float64
	line     float64
	share    float64 // of a five-hour percentage point
	current  bool    // read, and not reset since
	asOf     time.Time
	resetsAt time.Time
	family   string
}

// planLimitsLocked lists the limits that cover model, or every model if "".
func (e *QuotaEngine) planLimitsLocked(agent, model string, now time.Time) []planLimit {
	ws := e.windowsLocked(agent)
	window := func(name string, w *accountWindow, line, share float64) planLimit {
		return planLimit{name: name, used: w.UsedPct, line: line, share: share, current: w.current(now), asOf: w.asOf, resetsAt: w.ResetsAt}
	}
	five := window("5-hour", &ws.fiveHour, e.fiveHourStopLocked(agent), 1)
	week := window(limitName(""), &ws.sevenDay, e.weeklyStopLocked(agent), planWeeklyShare)
	limits := []planLimit{five, week}
	if agent == "codex" { // some plans have only one of the two
		switch {
		case !five.current && week.current:
			limits = limits[1:]
		case five.current && !week.current:
			limits = limits[:1]
		}
	}
	family := proxypolicy.ModelFamily(model)
	m, listed := ws.models[family]
	// Every plan that includes Fable gives it a limit of its own.
	if family != "" && agent == "claude" && (listed || family == "fable") {
		limits = append(limits, planLimit{
			name: limitName(family), used: m.used, line: e.weeklyStopLocked(agent), share: planModelShare, family: family,
			current: m.known && (m.resetsAt.IsZero() || m.resetsAt.After(now)), asOf: m.asOf, resetsAt: m.resetsAt,
		})
	}
	return limits
}

// planState orders the answers to "may this generation start?" by weight.
type planState uint8

const (
	planOK     planState = iota
	planAging            // yes, but ask for a new reading first
	planUnread           // only after a new reading
	planBusy             // only after a running one ends
	planStop             // no
)

type planAnswer struct {
	state    planState
	kind     string // refusal kind
	message  string
	resetsAt time.Time
	// readAt is set if only usage of ended requests is in the way: a reading
	// from then on includes it.
	readAt time.Time
}

// checkPlanLocked decides whether r may start on included usage only.
func (e *QuotaEngine) checkPlanLocked(agent string, r planRequest, now time.Time) planAnswer {
	st := e.creditsLocked(agent)
	if e.creditsBlockLocked(agent) {
		return planAnswer{state: planStop, kind: proxypolicy.RefusalCredits, message: creditsInUseReason(agent) + "; resumes once its limits have reset"}
	}
	if until := st.charged[r.model]; until.After(now) {
		return planAnswer{state: planStop, kind: proxypolicy.RefusalCredits, resetsAt: until,
			message: "the provider charged this model to the lender's paid credits although the plan had usage left, so it can't be borrowed; choose another model"}
	}
	worst := planAnswer{}
	add := func(a planAnswer) {
		if a.state > worst.state {
			worst = a
		} else if a.state == planUnread && worst.state == planUnread {
			// Waiting helps only if it helps with every limit.
			if a.readAt.IsZero() || worst.readAt.IsZero() {
				worst.readAt = time.Time{}
			} else if a.readAt.After(worst.readAt) {
				worst.readAt = a.readAt
			}
		}
	}
	for _, l := range e.planLimitsLocked(agent, r.model, now) {
		unread := planAnswer{state: planUnread, kind: proxypolicy.RefusalCredits,
			message: "the lender's paid credits may be on, and the plan's current " + l.name + " usage could not be read; try again in a minute"}
		if l.family != "" {
			unread.message += " or choose another model"
		}
		undated := l.resetsAt.IsZero() && now.Sub(l.asOf) > freshReadingAge // may have reset
		if !l.current || undated || l.asOf.Before(e.startedAt) {
			add(unread)
			continue
		}
		if l.used >= l.line-1e-9 {
			stop := planAnswer{state: planStop, kind: proxypolicy.RefusalCredits, resetsAt: l.resetsAt,
				message: fmt.Sprintf("the lender's %s limit is almost used up, and lending stops at %g%%; wait for the reset", l.name, l.line)}
			switch {
			case l.family != "":
				stop.message += " or choose another model"
			case l.share == 1:
				stop.kind = proxypolicy.RefusalReserve
				stop.message = ""
			}
			add(stop)
			continue
		}
		// Usage that the reading does not include yet.
		var ended, running float64
		var settled time.Time
		alone := true
		for _, h := range e.holds[agent] {
			switch {
			case h.endedAt.IsZero():
				alone, running = false, running+h.share*l.share
			case l.asOf.Before(h.endedAt.Add(planSettle)):
				ended += h.share * l.share
				if at := h.endedAt.Add(planSettle); at.After(settled) {
					settled = at
				}
			}
		}
		used := l.used + ended + running
		own := (r.need + planLenderPct) * l.share
		switch {
		case !alone && (used >= l.line-planNearPct || used+own > 100):
			add(planAnswer{state: planBusy, kind: proxypolicy.RefusalBusy, message: "the lender's plan is close to its limit, so requests run one at a time; try again"})
		case l.used+own > 100:
			add(planAnswer{state: planStop, kind: proxypolicy.RefusalCredits, resetsAt: l.resetsAt,
				message: fmt.Sprintf("this request is too large for what is left of the lender's %s limit, and paid credits are not lent; start a new conversation or wait for the reset", l.name)})
		case used >= l.line || used+own > 100:
			wait := unread
			wait.readAt = settled
			add(wait)
			continue
		}
		switch age := now.Sub(l.asOf); {
		case age <= planWatchAge, age <= freshReadingAge && used < l.line-planWatchPct:
		case age <= creditsTrustAge && used <= l.line-planCalmPct:
			add(planAnswer{state: planAging})
		default:
			add(unread)
		}
	}
	return worst
}

// beginPlan admits a generation on the account and holds the usage it may
// have until a reading includes it. asked means the provider was just asked for
// a reading, and strict that a missing one stops the request. Without a hold,
// the answer says why.
func (e *QuotaEngine) beginPlan(agent string, r planRequest, asked, strict bool) (*planHold, planAnswer) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now().UTC()
	// No accepted reading is older than creditsTrustAge.
	kept := e.holds[agent][:0]
	running := 0
	for _, h := range e.holds[agent] {
		if h.endedAt.IsZero() {
			running++
		} else if now.Sub(h.endedAt) > 2*creditsTrustAge {
			continue
		}
		kept = append(kept, h)
	}
	if e.holds == nil {
		e.holds = map[string][]*planHold{}
	}
	e.holds[agent] = kept
	var a planAnswer
	if e.planGuardedLocked(agent, now) {
		a = e.checkPlanLocked(agent, r, now)
	} else if running > 0 && e.nearLimitLocked(agent, now) {
		a = planAnswer{state: planBusy, kind: proxypolicy.RefusalBusy, message: "the lender's plan is close to its limit, so requests run one at a time; try again"}
	}
	if a.state > planUnread || a.state == planUnread && strict || a.state == planAging && !asked {
		return nil, a
	}
	h := &planHold{share: r.need}
	e.holds[agent] = append(e.holds[agent], h)
	return h, a
}

// endPlan records what a generation used.
func (e *QuotaEngine) endPlan(h *planHold, used float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	h.share, h.endedAt = used, e.now().UTC()
}
