package adapters

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const agyModelsOutput = "Fetching available models...\n" +
	"gemini-4-neon-high\tGemini 4 Neon (High)\n" +
	"gemini-4-neon-low\tGemini 4 Neon (Low)\n" +
	"gemini-pro-orchestrator\tOrchestrator (Carbon)\n" +
	"claude-opus-5-5-high\tClaude Opus 5.5 (High)\n"

func unix(t *testing.T, s string) *int64 {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return i64(ts.Unix())
}

// testdata/agy_usage.json is real `agy usage --json` output from agy 1.5.29:
// Gemini 5h 70.3% used, Gemini weekly 98.3% used, Claude/GPT weekly used up
// and its 5h bucket disabled.
func TestParseAgyUsageRealCapture(t *testing.T) {
	real := readTestdata(t, "agy_usage.json")
	tests := []struct {
		family               string
		want5h, wantWeekly   *float64
		want5hAt, wantWeekAt string
	}{
		{"Gemini 4 Neon", f64(70.25), f64(98.28), "2026-12-12T03:27:50Z", "2026-12-16T17:44:43Z"},
		{"orchestrator (carbon)", f64(70.25), f64(98.28), "2026-12-12T03:27:50Z", "2026-12-16T17:44:43Z"},
		// The disabled 5h bucket has no reading; it is not reported as 0%.
		{"Claude Opus 5.5", nil, f64(100), "", "2026-12-18T01:41:03Z"},
		// Unknown or unset model: the most-used window of each kind.
		{"", f64(70.25), f64(100), "2026-12-12T03:27:50Z", "2026-12-18T01:41:03Z"},
		{"Some Future Model", f64(70.25), f64(100), "2026-12-12T03:27:50Z", "2026-12-18T01:41:03Z"},
	}
	for _, tt := range tests {
		t.Run(tt.family, func(t *testing.T) {
			s, err := parseAgyUsage(real, tt.family)
			if err != nil {
				t.Fatal(err)
			}
			if !approx(s.FiveHourUsedPct, tt.want5h) || !approx(s.SevenDayUsedPct, tt.wantWeekly) {
				t.Fatalf("5h=%v weekly=%v", deref(s.FiveHourUsedPct), deref(s.SevenDayUsedPct))
			}
			if tt.want5hAt == "" {
				if s.FiveHourResetsAt != nil {
					t.Fatalf("5h reset = %d, want none", *s.FiveHourResetsAt)
				}
			} else if !eqI(s.FiveHourResetsAt, unix(t, tt.want5hAt)) {
				t.Fatalf("5h reset = %v", s.FiveHourResetsAt)
			}
			if !eqI(s.SevenDayResetsAt, unix(t, tt.wantWeekAt)) {
				t.Fatalf("weekly reset = %v", s.SevenDayResetsAt)
			}
			if s.TotalCostUSD != nil || s.Turns != 0 || s.InputTokens != 0 {
				t.Fatalf("usage polls must report only windows: %+v", s)
			}
		})
	}
}

func approx(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	d := *a - *b
	return d < 0.01 && d > -0.01
}

func TestParseAgyUsageShapes(t *testing.T) {
	doc := func(buckets string) string {
		return `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"G","description":"Models within this group: M1, M2","buckets":[` + buckets + `]}]}}}`
	}
	tests := []struct {
		name       string
		in         string
		want5h     *float64
		wantWeekly *float64
		wantErr    string
	}{
		{"fresh window", doc(`{"window":"5h","remaining_fraction":1,"reset_time":"2026-12-12T03:00:00Z"}`), f64(0), nil, ""},
		{"used up", doc(`{"window":"weekly","remaining_fraction":0}`), nil, f64(100), ""},
		{"out-of-range fraction is clamped", doc(`{"window":"5h","remaining_fraction":-0.5},{"window":"weekly","remaining_fraction":1.5}`), f64(100), f64(0), ""},
		{"other windows are not forced into 5h or weekly", doc(`{"window":"daily","remaining_fraction":0.1}`), nil, nil, "no 5h or weekly"},
		{"missing fraction", doc(`{"window":"5h"}`), nil, nil, "no 5h or weekly"},
		{"all disabled", doc(`{"window":"5h","disabled":true,"remaining_fraction":1}`), nil, nil, "no 5h or weekly"},
		{"no groups", `{"status":"SUCCESS","command":{"data":{"groups":[]}}}`, nil, nil, "no 5h or weekly"},
		{"failed status", `{"status":"ERROR","error":"signed out"}`, nil, nil, "status ERROR"},
		{"not JSON", `Authentication required.`, nil, nil, "parse agy usage"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := parseAgyUsage([]byte(tt.in), "")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !approx(s.FiveHourUsedPct, tt.want5h) || !approx(s.SevenDayUsedPct, tt.wantWeekly) {
				t.Fatalf("5h=%v weekly=%v", deref(s.FiveHourUsedPct), deref(s.SevenDayUsedPct))
			}
		})
	}
}

func TestAgyFamilyOf(t *testing.T) {
	tests := map[string]string{
		"gemini-4-neon-low":       "Gemini 4 Neon",
		"GEMINI-4-NEON-HIGH":      "Gemini 4 Neon",
		"gemini-pro-orchestrator": "Orchestrator",
		"claude-opus-5-5-high":    "Claude Opus 5.5",
		"gemini-4-neon":           "",
		"":                        "",
	}
	for model, want := range tests {
		if got := agyFamilyOf([]byte(agyModelsOutput), model); got != want {
			t.Errorf("agyFamilyOf(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestAgyPrepareResolvesQuotaGroup(t *testing.T) {
	f := newAgyFixture(t, nil)
	next := f.runner.handle
	f.runner.handle = func(req runRequest) ([]byte, error) {
		if strings.Join(req.Args, " ") == "models" {
			return []byte(agyModelsOutput), nil
		}
		return next(req)
	}
	opts := f.opts()
	opts.Model = "gemini-4-neon-low"
	spec, err := f.agy.Prepare(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = spec.Cleanup() }()
	if spec.quotaModel != "Gemini 4 Neon" || spec.turns == nil {
		t.Fatalf("quotaModel = %q", spec.quotaModel)
	}
}

// usageRunner answers `agy usage --json` from a script of replies, one per
// call; the last reply repeats.
type usageRunner struct {
	mu      sync.Mutex
	replies []func() ([]byte, error)
	calls   atomic.Int64
	polled  chan struct{}
}

func newUsageRunner(replies ...func() ([]byte, error)) *usageRunner {
	return &usageRunner{replies: replies, polled: make(chan struct{}, 100)}
}

func (u *usageRunner) run(_ context.Context, req runRequest) ([]byte, error) {
	if strings.Join(req.Args, " ") != "usage --json" {
		return nil, fmt.Errorf("unexpected command %v", req.Args)
	}
	n := u.calls.Add(1)
	u.mu.Lock()
	reply := u.replies[min(int(n)-1, len(u.replies)-1)]
	u.mu.Unlock()
	defer func() { u.polled <- struct{}{} }()
	return reply()
}

func (u *usageRunner) waitPolls(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-u.polled:
		case <-time.After(5 * time.Second):
			t.Fatalf("waited for poll %d of %d", i+1, n)
		}
	}
}

func usageReply(fiveHourRemaining float64) func() ([]byte, error) {
	return func() ([]byte, error) {
		return []byte(fmt.Sprintf(`{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","description":"Models within this group: Gemini 4 Neon","buckets":[{"window":"5h","remaining_fraction":%g,"reset_time":"2026-12-12T03:27:50Z"},{"window":"weekly","remaining_fraction":0.5,"reset_time":"2026-12-16T17:44:43Z"}]}]}}}`, fiveHourRemaining)), nil
	}
}

func agyTelemetrySpec() *LaunchSpec {
	return &LaunchSpec{Command: "agy", turns: newTurnSignal(), quotaModel: "Gemini 4 Neon"}
}

func TestAgyTelemetryPollFailureKeepsLastValue(t *testing.T) {
	u := newUsageRunner(usageReply(0.8), func() ([]byte, error) { return nil, errors.New("network down") })
	var logs []string
	var logMu sync.Mutex
	a := &Antigravity{run: u.run, TurnPollInterval: 5 * time.Millisecond, IdlePollInterval: time.Hour,
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		}}
	spec := agyTelemetrySpec()
	samples := make(chan TelemetrySample, 100)
	stop, err := a.StartTelemetry(context.Background(), spec, func(s TelemetrySample) { samples <- s })
	if err != nil {
		t.Fatal(err)
	}
	u.waitPolls(t, 1)
	spec.turns.start() // a turn runs: poll every 5ms, and each poll fails
	u.waitPolls(t, 3)
	stop()

	if len(samples) != 1 {
		t.Fatalf("got %d samples; a failed poll must not emit one", len(samples))
	}
	if s := <-samples; !approx(s.FiveHourUsedPct, f64(20)) || !approx(s.SevenDayUsedPct, f64(50)) {
		t.Fatalf("sample = %+v", s)
	}
	logMu.Lock()
	defer logMu.Unlock()
	if len(logs) == 0 || !strings.Contains(logs[0], "keeping the last reading") || !strings.Contains(logs[0], "network down") {
		t.Fatalf("logs = %q", logs)
	}
}

func TestAgyTelemetryPollsAroundTurns(t *testing.T) {
	u := newUsageRunner(usageReply(0.9), usageReply(0.85), usageReply(0.8), usageReply(0.7))
	a := &Antigravity{run: u.run, TurnPollInterval: time.Hour, IdlePollInterval: time.Hour}
	spec := agyTelemetrySpec()
	samples := make(chan TelemetrySample, 100)
	stop, err := a.StartTelemetry(context.Background(), spec, func(s TelemetrySample) { samples <- s })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	u.waitPolls(t, 1) // the baseline poll at start

	// The turn's start and end each poll at once, whatever the interval.
	p := &agyParser{turns: spec.turns}
	p.Parse([]byte(`{"event":"init","conversation_id":"c1"}`))
	u.waitPolls(t, 1)
	p.Parse([]byte(`{"event":"step_update","step_update":{"step_index":1}}`))
	time.Sleep(50 * time.Millisecond)
	if n := u.calls.Load(); n != 2 {
		t.Fatalf("polls after turn start = %d, want 2", n)
	}
	p.Finish()
	u.waitPolls(t, 1)
	for _, want := range []float64{10, 15, 20} {
		if got := <-samples; !approx(got.FiveHourUsedPct, f64(want)) {
			t.Fatalf("sample = %v, want %v", deref(got.FiveHourUsedPct), want)
		}
	}
}

// agy updates its counters seconds after a turn, so a second poll follows.
func TestAgyTelemetryFollowUpPollAfterTurn(t *testing.T) {
	u := newUsageRunner(usageReply(0.9), usageReply(0.9), usageReply(0.9), usageReply(0.8))
	a := &Antigravity{run: u.run, TurnPollInterval: time.Hour, IdlePollInterval: time.Hour, followUpDelay: 20 * time.Millisecond}
	spec := agyTelemetrySpec()
	samples := make(chan TelemetrySample, 100)
	stop, err := a.StartTelemetry(context.Background(), spec, func(s TelemetrySample) { samples <- s })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	u.waitPolls(t, 1)
	spec.turns.start()
	u.waitPolls(t, 1)
	spec.turns.end()
	u.waitPolls(t, 2) // right after the turn, then the follow-up
	<-samples         // baseline
	if got := <-samples; !approx(got.FiveHourUsedPct, f64(20)) {
		t.Fatalf("follow-up = %v", deref(got.FiveHourUsedPct))
	}
	time.Sleep(60 * time.Millisecond)
	if n := u.calls.Load(); n != 4 {
		t.Fatalf("polls = %d; only one follow-up per turn", n)
	}
}

func TestAgyTelemetryPollsDuringTurn(t *testing.T) {
	u := newUsageRunner(usageReply(0.9))
	a := &Antigravity{run: u.run, TurnPollInterval: 5 * time.Millisecond, IdlePollInterval: time.Hour}
	spec := agyTelemetrySpec()
	stop, err := a.StartTelemetry(context.Background(), spec, func(TelemetrySample) {})
	if err != nil {
		t.Fatal(err)
	}
	u.waitPolls(t, 1)
	spec.turns.start()
	u.waitPolls(t, 3)
	spec.turns.end()
	u.waitPolls(t, 1)
	stop()
	settled := u.calls.Load()
	time.Sleep(30 * time.Millisecond)
	if n := u.calls.Load(); n != settled {
		t.Fatalf("polls continued after stop: %d -> %d", settled, n)
	}
}

func TestAgyStartTelemetryRejectsForeignSpec(t *testing.T) {
	a := NewAntigravity()
	if _, err := a.StartTelemetry(context.Background(), &LaunchSpec{}, func(TelemetrySample) {}); err == nil {
		t.Fatal("a spec from another adapter must be rejected")
	}
	if _, err := a.StartTelemetry(context.Background(), agyTelemetrySpec(), nil); err == nil {
		t.Fatal("nil onSample must be rejected")
	}
}

func TestAgyProbeUsage(t *testing.T) {
	r := &fakeRunner{handle: func(req runRequest) ([]byte, error) {
		switch strings.Join(req.Args, " ") {
		case "models":
			return []byte(agyModelsOutput), nil
		case "usage --json":
			if home, _ := envValue(req.Env, "HOME"); !strings.Contains(home, leaseDirPrefix) {
				return nil, fmt.Errorf("probe must run with a redirected HOME, got %q", home)
			}
			return readTestdataNoT("agy_usage.json")
		}
		return nil, errors.New("unexpected")
	}}
	a := &Antigravity{Binary: testBinary(t), goos: "linux", run: r.run}
	s, err := a.ProbeUsage(context.Background(), "gemini-4-neon-low")
	if err != nil {
		t.Fatal(err)
	}
	if !approx(s.SevenDayUsedPct, f64(98.28)) {
		t.Fatalf("weekly = %v, want the Gemini group's", deref(s.SevenDayUsedPct))
	}
	var _ UsageProber = a
}

func readTestdataNoT(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("testdata", name))
}

// agyModelGroups joins real `agy usage --json` output with `agy models`:
// each group gets its windows and the model ids whose family it lists.
func TestAgyModelGroupsFromFixtures(t *testing.T) {
	groups, err := agyModelGroups(readTestdata(t, "agy_usage.json"), readTestdata(t, "agy_models.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 {
		t.Fatalf("groups = %+v", groups)
	}
	g, c := groups[0], groups[1]
	if g.Name != "Gemini Models" || strings.Join(g.Models, ",") != "gemini-4-neon-high,gemini-4-neon-low,gemini-4-carbon-medium,gemini-pro-orchestrator" {
		t.Errorf("gemini group = %q %v", g.Name, g.Models)
	}
	if !approx(g.FiveHourUsedPct, f64(70.25)) || !approx(g.SevenDayUsedPct, f64(98.28)) {
		t.Errorf("gemini windows = %v / %v", deref(g.FiveHourUsedPct), deref(g.SevenDayUsedPct))
	}
	if *g.FiveHourResetsAt != *unix(t, "2026-12-12T03:27:50Z") || *g.SevenDayResetsAt != *unix(t, "2026-12-16T17:44:43Z") {
		t.Errorf("gemini resets = %d / %d", *g.FiveHourResetsAt, *g.SevenDayResetsAt)
	}
	if strings.Join(c.Models, ",") != "claude-opus-5-5-high,claude-sonnet-5-5" {
		t.Errorf("claude group models = %v", c.Models)
	}
	// The 5h bucket is disabled once the weekly limit is hit: no reading.
	if c.FiveHourUsedPct != nil || !approx(c.SevenDayUsedPct, f64(100)) {
		t.Errorf("claude windows = %v / %v", c.FiveHourUsedPct, deref(c.SevenDayUsedPct))
	}

	if _, err := agyModelGroups([]byte(`{"status":"ERROR"}`), nil); err == nil {
		t.Error("a failed usage call must be an error")
	}
}

func TestAgyModelGroupsRunsIsolated(t *testing.T) {
	r := &fakeRunner{handle: func(req runRequest) ([]byte, error) {
		if home, _ := envValue(req.Env, "HOME"); !strings.Contains(home, leaseDirPrefix) {
			return nil, fmt.Errorf("must run with a redirected HOME, got %q", home)
		}
		switch strings.Join(req.Args, " ") {
		case "models":
			return readTestdataNoT("agy_models.txt")
		case "usage --json":
			return readTestdataNoT("agy_usage.json")
		}
		return nil, errors.New("unexpected")
	}}
	a := &Antigravity{Binary: testBinary(t), goos: "linux", run: r.run}
	var _ ModelLister = a
	groups, err := a.ModelGroups(context.Background())
	if err != nil || len(groups) != 2 || len(groups[0].Models) != 4 {
		t.Fatalf("ModelGroups = %+v, %v", groups, err)
	}
}
