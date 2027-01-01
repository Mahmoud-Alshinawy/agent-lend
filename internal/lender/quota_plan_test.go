package lender

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestPlanRequestBound(t *testing.T) {
	t.Parallel()
	image := "iVBOR" + strings.Repeat("A", 2_000_000)
	message := func(block string) string {
		return `{"max_tokens":1000,"messages":[{"role":"user","content":[` + block + `]}]}`
	}
	for _, tc := range []struct {
		name, agent, plan, model, body string
		min, max                       float64
	}{
		{"small", "claude", "pro", "claude-opus-4-8", message(`{"type":"text","text":"hi"}`), 0.0625, 0.075},
		{"unknown reply length", "claude", "pro", "claude-opus-4-8", `{}`, 8, 8.025},
		{"larger plan", "claude", "max", "claude-opus-4-8", `{}`, 1.6, 1.625},
		{"Fable counts double", "claude", "max", "claude-fable-5", `{}`, 3.2, 3.225},
		{"ChatGPT Pro", "codex", "pro", "gpt-5.5", `{}`, 6.4, 6.5},
		{"Codex Fast", "codex", "plus", "gpt-5.5", `{"service_tier":"priority"}`, 80, 80.1},
		{"200 KB of text", "claude", "pro", "claude-opus-4-8", message(`{"type":"text","text":"` + strings.Repeat("a", 200_000) + `"}`), 1.6, 1.65},
		{"cached for an hour", "claude", "pro", "claude-opus-4-8", message(`{"type":"text","cache_control":{"type":"ephemeral","ttl":"1h"},"text":"` + strings.Repeat("a", 200_000) + `"}`), 2.55, 2.6},
		{"image", "claude", "pro", "claude-opus-4-8", message(`{"type":"image","source":{"type":"base64","data":"` + image + `"}}`), 0.125, 0.175},
		{"image in Codex", "codex", "plus", "gpt-5.5", `{"max_output_tokens":1000,"input":[{"type":"message","content":[{"type":"input_image","detail":"high","image_url":"data:image/png;base64,` + image + `"}]}]}`, 0.5, 0.7},
		{"text dressed as an image", "claude", "pro", "claude-opus-4-8", message(`{"type":"text","text":"` + image + ` x"}`), 15.5, 16},
		{"text starting like an image", "claude", "pro", "claude-opus-4-8", message(`{"type":"text","text":"` + image + `"}`), 15.5, 16},
		{"tool arguments like an image", "claude", "pro", "claude-opus-4-8", message(`{"type":"tool_use","input":{"type":"image","source":{"type":"base64","data":"` + image + `"}}}`), 15.5, 16},
		{"Codex text starting like an image", "codex", "plus", "gpt-5.5", `{"max_output_tokens":1000,"input":[{"type":"message","content":[{"type":"input_text","text":"data:image/png;base64,` + image + `"}]}]}`, 62.5, 63},
		{"100 images by URL", "claude", "pro", "claude-opus-4-8", message(strings.Repeat(`{"type":"image","source":{"type":"url","url":"https://x"}},`, 99) + `{"type":"image","source":{"type":"file","file_id":"x"}}`), 7.8, 8},
		{"images in a tool result", "claude", "pro", "claude-opus-4-8", message(`{"type":"tool_result","content":[{"type":"image","source":{"type":"base64","data":"` + image + `"}},{"type":"image","source":{"type":"url","url":"https://x"}}]}`), 0.2, 0.25},
		{"Codex image by URL", "codex", "plus", "gpt-5.5", `{"max_output_tokens":1000,"input":[{"type":"message","content":[{"type":"input_image","image_url":"https://x"}]}]}`, 3.9, 4.1},
		{"Codex image by file", "codex", "plus", "gpt-5.5", `{"max_output_tokens":1000,"input":[{"type":"function_call_output","output":[{"type":"input_image","file_id":"x","detail":"high"}]}]}`, 0.5, 0.7},
		{"small PDF", "claude", "pro", "claude-opus-4-8", message(`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0x"}}`), 15.5, 16},
		{"text document", "claude", "pro", "claude-opus-4-8", message(`{"type":"document","source":{"type":"text","data":"` + strings.Repeat("a", 200_000) + `"}}`), 1.6, 1.65},
		{"Codex file", "codex", "plus", "gpt-5.5", `{"max_output_tokens":1000,"input":[{"type":"message","content":[{"type":"input_file","file_data":"data:application/pdf;base64,JVBERi0x"}]}]}`, 62.5, 63},
		{"MCP servers", "claude", "pro", "claude-opus-4-8", `{"max_tokens":1000,"mcp_servers":[{"type":"url","url":"https://x","name":"x"}]}`, 15.5, 16},
		{"shortens the conversation", "claude", "pro", "claude-opus-4-8", `{"max_tokens":8000,"context_management":{"edits":[{"type":"compact_20260112"}]}}`, 1, 1.05},
		{"web fetch", "claude", "pro", "claude-opus-4-8", `{"max_tokens":1000,"tools":[{"type":"web_fetch_20250910"}]}`, 15.5, 16},
		{"Codex hosted tool in a namespace", "codex", "plus", "gpt-5.5", `{"max_output_tokens":1000,"input":[{"type":"additional_tools","tools":[{"type":"namespace","tools":[{"type":"file_search"}]}]}]}`, 62.5, 63},
		{"Codex stored prompt", "codex", "plus", "gpt-5.5", `{"max_output_tokens":1000,"prompt":{"id":"x"}}`, 62.5, 63},
		{"document by URL", "claude", "pro", "claude-opus-4-8", message(`{"type":"document","source":{"type":"url","url":"https://x"}}`), 15.5, 16},
		{"web search", "claude", "pro", "claude-opus-4-8", `{"max_tokens":1000,"tools":[{"type":"web_search_20250305"}]}`, 1.6, 1.65},
		{"unreadable", "claude", "pro", "claude-opus-4-8", `[]`, 33, 33},
	} {
		if got := newPlanRequest(tc.agent, tc.plan, tc.model, []byte(tc.body)).need; got < tc.min || got > tc.max {
			t.Errorf("%s: %.2f%%, want %g to %g", tc.name, got, tc.min, tc.max)
		}
	}
}

// A provider that moves to paid credits at 100%, and borrowers and a lender
// using it at random. Requests are up to the bound of newPlanRequest, on a plan
// of the size it assumes, and the lender's own use stays within planLenderPct.
func TestPlanOnlyNeverCharged(t *testing.T) {
	t.Parallel()
	for seed := range uint64(8) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			simulatePlan(t, rand.New(rand.NewPCG(seed, 1)), []int{1, 25}[seed%2])
		})
	}
}

func simulatePlan(t *testing.T, rng *rand.Rand, reserve int) {
	type running struct {
		hold       *planHold
		r          planRequest
		start, end time.Time
		seen       proxypolicy.Windows
		scan       *proxypolicy.UsageScanner
	}
	clock := newTestClock()
	q, err := NewQuotaEngine(nil, reserve, WithQuotaClock(clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	q.ObserveCredits("claude", proxypolicy.CreditsOn, time.Time{})
	type sized struct {
		planRequest
		input, output int
	}
	// From 2 KB to the largest context, mostly small.
	var pool []sized
	for range 60 {
		size := int(2000 * math.Pow(1000, rng.Float64()))
		limit := []int{1000, 32_000, 64_000, 128_000}[rng.IntN(4)]
		body := fmt.Appendf(nil, `{"max_tokens":%d,"messages":[{"content":[{"type":"text","cache_control":{"ttl":"1h"},"text":"%s"}]}]}`, limit, strings.Repeat("a", size))
		pool = append(pool, sized{newPlanRequest("claude", "pro", "claude-opus-4-8", body), min(len(body)/planBytesToken, planContext), limit})
	}
	// Bodies that hold more than their size says, with what they really cost.
	message := func(block string) []byte {
		return fmt.Appendf(nil, `{"max_tokens":1000,"messages":[{"role":"user","content":[{"type":"text","cache_control":{"ttl":"1h"},"text":"x"},%s]}]}`, block)
	}
	picture := "iVBOR" + strings.Repeat("A", 1_700_000)
	for _, b := range []struct {
		body  []byte
		input int
	}{
		{message(`{"type":"text","text":"` + picture + `"}`), len(picture) / planBytesToken},
		{message(`{"type":"image","source":{"type":"base64","data":"` + picture + `"}}`), 4784},
		{message(strings.Repeat(`{"type":"image","source":{"type":"url","url":"https://x"}},`, 99) + `{"type":"image","source":{"type":"file","file_id":"x"}}`), 100 * 4784},
		{message(`{"type":"tool_result","content":[{"type":"document","source":{"type":"base64","data":"JVBERi0x"}}]}`), planContext},
	} {
		for range 4 {
			pool = append(pool, sized{newPlanRequest("claude", "pro", "claude-opus-4-8", b.body), b.input, 1000})
		}
	}
	// Percent of each limit.
	var five, week float64
	fiveEnd, weekEnd := clock.Now().Add(5*time.Hour), clock.Now().Add(7*24*time.Hour)
	usage := func() proxypolicy.Windows { // whole percent, as the provider rounds
		return proxypolicy.Windows{
			FiveHour: &proxypolicy.Window{UsedPct: math.Floor(min(five, 100)), ResetsAt: fiveEnd},
			SevenDay: &proxypolicy.Window{UsedPct: math.Floor(min(week, 100)), ResetsAt: weekEnd},
		}
	}
	var active []running
	var nextProbe time.Time
	served, refused, peakFive, peakWeek := 0, 0, 0.0, 0.0
	spend := func(pct float64) {
		five, week = five+pct, week+pct*planWeeklyShare
		peakFive, peakWeek = max(peakFive, five), max(peakWeek, week)
	}
	for range 40_000 {
		step := time.Duration(1+rng.IntN(40)) * time.Second
		if len(active) == 0 && rng.IntN(3) == 0 {
			step = time.Duration(rng.IntN(120)) * time.Minute
		}
		clock.Advance(step)
		now := clock.Now()
		if !now.Before(fiveEnd) {
			five, fiveEnd = 0, now.Add(5*time.Hour)
		}
		if !now.Before(weekEnd) {
			week, weekEnd = 0, now.Add(7*24*time.Hour)
		}
		q.CheckTimers()
		// The lender: at most planLenderPct in the 25 minutes that a reading
		// (15) and a request (10) can take.
		if rng.IntN(4) == 0 && five < 100-planLenderPct && week < 100-planLenderPct {
			spend(rng.Float64() * planLenderPct * min(1, step.Minutes()/25))
		}
		active = slices.DeleteFunc(active, func(a running) bool {
			if now.Before(a.end) {
				return false
			}
			fresh := a.scan.InputTokens
			spend(a.r.weight * (float64(fresh)*2 + float64(a.scan.OutputTokens)*5))
			if five > 100 || week > 100 {
				t.Fatalf("charged to credits: 5h %.1f%%, weekly %.1f%%, request of up to %.1f%%", five, week, a.r.need)
			}
			scan := a.scan
			if rng.IntN(10) == 0 {
				scan = nil // cut off
			}
			q.endPlan(a.hold, a.r.used(200, scan, a.end.Sub(a.start)))
			q.observeUsage("claude", a.seen, a.start)
			return true
		})
		if len(active) == 8 {
			continue
		}
		r := pool[rng.IntN(len(pool))]
		hold, a := q.beginPlan("claude", r.planRequest, false, true)
		if hold == nil && (a.state == planUnread || a.state == planAging) {
			if !now.Before(nextProbe) && rng.IntN(5) != 0 {
				q.observeUsage("claude", usage(), now)
				nextProbe = now.Add(usageProbeCooldown)
			}
			hold, _ = q.beginPlan("claude", r.planRequest, true, true)
		}
		if hold == nil {
			refused++
			continue
		}
		served++
		part := func(n int) int { return int(float64(n) * math.Sqrt(rng.Float64())) }
		took := time.Duration(2+rng.IntN(598)) * time.Second
		scan := proxypolicy.NewUsageScanner("application/json")
		reply, _ := json.Marshal(map[string]any{"type": "message", "usage": map[string]int{
			"input_tokens": 0, "cache_creation_input_tokens": part(r.input), "output_tokens": min(part(r.output), int(took.Seconds())*planReplySpeed),
		}})
		_, _ = scan.Write(reply)
		scan.Close()
		if !scan.CompleteUsage() {
			t.Fatal("unreadable reply")
		}
		active = append(active, running{hold, r.planRequest, now, now.Add(took), usage(), scan})
	}
	t.Logf("served %d, refused %d, highest 5h %.1f%%, weekly %.1f%%", served, refused, peakFive, peakWeek)
	if served < 200 || refused == 0 || peakFive < 60 || peakWeek < 60 {
		t.Error("the simulation did not come near the limits")
	}
}
