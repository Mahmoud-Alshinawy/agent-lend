package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// `agy usage --json` (agy 1.5.22+) groups models that share quota. Each
// group has a "5h" and a "weekly" bucket reporting the fraction remaining:
//
//	{"command":{"data":{"groups":[{"name":"Gemini Models",
//	  "description":"Models within this group: Gemini 4 Neon, Gemini 4 Carbon, ...",
//	  "buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.297,
//	              "reset_time":"2026-12-12T03:27:50Z"}, ...]}]}}}
//
// A bucket can be "disabled" (the 5h limit doesn't apply once the weekly
// limit is hit); it then carries no usable reading.
type agyUsageDoc struct {
	Status  string `json:"status"`
	Command struct {
		Data struct {
			Groups []agyUsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type agyUsageGroup struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Buckets     []agyUsageBucket `json:"buckets"`
}

type agyUsageBucket struct {
	ID                string   `json:"id"`
	Window            string   `json:"window"`
	Disabled          bool     `json:"disabled"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

const agyGroupModelsPrefix = "Models within this group:"

// models lists the display families a group's description names.
func (g agyUsageGroup) models() []string {
	_, list, ok := strings.Cut(g.Description, agyGroupModelsPrefix)
	if !ok {
		return nil
	}
	var out []string
	for _, m := range strings.Split(list, ",") {
		if m = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m), ".")); m != "" {
			out = append(out, m)
		}
	}
	return out
}

// parseAgyUsage maps `agy usage --json` onto a sample. When family names a
// model group, only that group's windows count; otherwise each window is the
// most-used one across groups, so the reserve errs on the safe side.
// Windows other than 5h and weekly are ignored. It fails when no window has
// a reading, so a caller never reports a value agy didn't give.
func parseAgyUsage(out []byte, family string) (TelemetrySample, error) {
	var doc agyUsageDoc
	if err := json.Unmarshal(bytes.TrimSpace(out), &doc); err != nil {
		return TelemetrySample{}, fmt.Errorf("parse agy usage: %w", err)
	}
	if doc.Status != "" && doc.Status != "SUCCESS" {
		return TelemetrySample{}, fmt.Errorf("agy usage returned status %s", doc.Status)
	}
	groups := doc.Command.Data.Groups
	if family != "" {
		var matched []agyUsageGroup
		for _, g := range groups {
			for _, m := range g.models() {
				if strings.EqualFold(m, family) {
					matched = append(matched, g)
					break
				}
			}
		}
		if len(matched) > 0 {
			groups = matched
		}
	}
	var s TelemetrySample
	for _, g := range groups {
		for _, b := range g.Buckets {
			if b.Disabled || b.RemainingFraction == nil {
				continue
			}
			used := (1 - *b.RemainingFraction) * 100
			used = min(max(used, 0), 100)
			var reset *int64
			if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil {
				reset = i64(t.Unix())
			}
			switch b.Window {
			case "5h":
				if s.FiveHourUsedPct == nil || used > *s.FiveHourUsedPct {
					s.FiveHourUsedPct, s.FiveHourResetsAt = f64(used), reset
				}
			case "weekly":
				if s.SevenDayUsedPct == nil || used > *s.SevenDayUsedPct {
					s.SevenDayUsedPct, s.SevenDayResetsAt = f64(used), reset
				}
			}
		}
	}
	if s.FiveHourUsedPct == nil && s.SevenDayUsedPct == nil {
		return TelemetrySample{}, errors.New("agy usage reported no 5h or weekly quota window")
	}
	return s, nil
}

// modelFamily turns a model id such as "gemini-4-neon-low" into the family
// `agy usage` groups by ("Gemini 4 Neon"), using `agy models`. It returns ""
// when the model is empty or unknown.
func (a *Antigravity) modelFamily(ctx context.Context, bin string, env []string, dir, model string) string {
	if model == "" {
		return ""
	}
	out, err := a.run(ctx, runRequest{Name: bin, Args: []string{"models"}, Env: env, Dir: dir, Timeout: agyProbeTimeout})
	if err != nil {
		a.logf("agy: list models to find the quota group of %q: %v", model, err)
		return ""
	}
	return agyFamilyOf(out, model)
}

// agyFamilyOf finds model in `agy models` output and returns its family.
func agyFamilyOf(out []byte, model string) string {
	for _, m := range parseAgyModels(out) {
		if strings.EqualFold(m.ID, model) {
			return m.Family
		}
	}
	return ""
}

func (a *Antigravity) logf(format string, args ...any) {
	if a.Logf != nil {
		a.Logf(format, args...)
	}
}

// ProbeUsage reads the current quota windows for model with HOME pointed at
// an empty directory, as during a lease.
func (a *Antigravity) ProbeUsage(ctx context.Context, model string) (TelemetrySample, error) {
	bin, err := resolveBinary(a.Binary)
	if err != nil {
		return TelemetrySample{}, fmt.Errorf("agy is not installed: %w", err)
	}
	home, err := os.MkdirTemp("", leaseDirPrefix+"agy-usage-*")
	if err != nil {
		return TelemetrySample{}, err
	}
	defer func() { _ = os.RemoveAll(home) }()
	env := a.isolatedEnv(nil, home, nil)
	out, err := a.run(ctx, runRequest{Name: bin, Args: []string{"usage", "--json"}, Env: env, Dir: home, Timeout: agyProbeTimeout})
	if err != nil {
		return TelemetrySample{}, fmt.Errorf("read agy quota: %w", err)
	}
	return parseAgyUsage(out, a.modelFamily(ctx, bin, env, home, model))
}

// followUpDelay is when StartTelemetry polls again after a turn ends: agy
// was seen updating its counters about 8 s after a turn.
const followUpDelay = 15 * time.Second

// StartTelemetry polls `agy usage --json`: once at start, as each turn
// starts, every TurnPollInterval while it runs, right after it ends and
// again followUpDelay later, and every IdlePollInterval otherwise. A failed poll is logged and emits nothing, so
// the lender keeps the last reading. Token counts come from the turn output
// parser and turns from the hook, not from here.
func (a *Antigravity) StartTelemetry(ctx context.Context, spec *LaunchSpec, onSample func(TelemetrySample)) (func(), error) {
	if spec == nil || spec.turns == nil {
		return nil, errors.New("launch spec was not prepared by the agy adapter")
	}
	if onSample == nil {
		return nil, errors.New("onSample must not be nil")
	}
	turnEvery, idleEvery := a.TurnPollInterval, a.IdlePollInterval
	if turnEvery <= 0 {
		turnEvery = 30 * time.Second
	}
	if idleEvery <= 0 {
		idleEvery = 5 * time.Minute
	}
	followUpEvery := a.followUpDelay
	if followUpEvery <= 0 {
		followUpEvery = followUpDelay
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var last TelemetrySample
	poll := func() {
		out, err := a.run(ctx, runRequest{Name: spec.Command, Args: []string{"usage", "--json"}, Env: spec.Env, Dir: spec.Dir, Timeout: agyProbeTimeout})
		if err == nil {
			var s TelemetrySample
			if s, err = parseAgyUsage(out, spec.quotaModel); err == nil {
				if sampleChanged(last, s) {
					last = s
					onSample(s)
				}
				return
			}
		}
		if ctx.Err() == nil {
			a.logf("agy quota poll failed; keeping the last reading: %v", err)
		}
	}
	go func() {
		defer close(done)
		poll()
		followUp := false
		for {
			wait := idleEvery
			switch {
			case spec.turns.running():
				wait = turnEvery
			case followUp:
				wait = min(followUpEvery, idleEvery)
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-spec.turns.kick:
				timer.Stop()
				// agy's windows are rolling and their usage decays all the
				// time; the lender counts only increases. A fresh reading
				// as the turn starts keeps decay from hiding its cost.
				poll()
				// When the turn has ended, agy updates its counters a few
				// seconds later, so poll once more shortly.
				followUp = !spec.turns.running()
			case <-timer.C:
				poll()
				followUp = false
			}
		}
	}()
	timeout := stopTimeout
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			waitAtMost(done, timeout)
		})
	}, nil
}

// turnSignal lets a parser tell a quota poller when turns start and end.
// Its methods are safe on a nil receiver.
type turnSignal struct {
	mu     sync.Mutex
	active bool
	kick   chan struct{}
}

func newTurnSignal() *turnSignal { return &turnSignal{kick: make(chan struct{}, 1)} }

func (t *turnSignal) start() { t.set(true) }
func (t *turnSignal) end()   { t.set(false) }

func (t *turnSignal) set(active bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	changed := t.active != active
	t.active = active
	t.mu.Unlock()
	if changed {
		select {
		case t.kick <- struct{}{}:
		default:
		}
	}
}

func (t *turnSignal) running() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

// agyModel is one line of `agy models`.
type agyModel struct {
	ID     string
	Name   string // display name, e.g. "Gemini 4 Neon (Low)"
	Family string // display name without the effort suffix
}

// parseAgyModels reads `agy models` output ("id\tDisplay Name (Effort)").
func parseAgyModels(out []byte) []agyModel {
	var models []agyModel
	for _, line := range strings.Split(string(out), "\n") {
		id, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		id, name = strings.TrimSpace(id), strings.TrimSpace(name)
		if !ok || id == "" || name == "" {
			continue
		}
		family := name
		if i := strings.LastIndex(name, " ("); i > 0 && strings.HasSuffix(name, ")") {
			family = name[:i]
		}
		models = append(models, agyModel{ID: id, Name: name, Family: family})
	}
	return models
}

// agyModelGroups joins `agy usage --json` and `agy models`: each quota group
// with its windows and the model ids that draw on it, in `agy models` order.
// A disabled bucket has no reading and is left nil.
func agyModelGroups(usageOut, modelsOut []byte) ([]ModelGroup, error) {
	var doc agyUsageDoc
	if err := json.Unmarshal(bytes.TrimSpace(usageOut), &doc); err != nil {
		return nil, fmt.Errorf("parse agy usage: %w", err)
	}
	if doc.Status != "" && doc.Status != "SUCCESS" {
		return nil, fmt.Errorf("agy usage returned status %s", doc.Status)
	}
	models := parseAgyModels(modelsOut)
	groups := make([]ModelGroup, 0, len(doc.Command.Data.Groups))
	for _, g := range doc.Command.Data.Groups {
		mg := ModelGroup{Name: g.Name}
		for _, b := range g.Buckets {
			if b.Disabled || b.RemainingFraction == nil {
				continue
			}
			used := min(max((1-*b.RemainingFraction)*100, 0), 100)
			var reset *int64
			if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil {
				reset = i64(t.Unix())
			}
			switch b.Window {
			case "5h":
				mg.FiveHourUsedPct, mg.FiveHourResetsAt = f64(used), reset
			case "weekly":
				mg.SevenDayUsedPct, mg.SevenDayResetsAt = f64(used), reset
			}
		}
		families := g.models()
		for _, m := range models {
			for _, f := range families {
				// Groups list families ("Gemini 4 Neon") or, where the
				// parenthesis is part of the name, full names
				// ("Orchestrator (Carbon)").
				if strings.EqualFold(f, m.Family) || strings.EqualFold(f, m.Name) {
					mg.Models = append(mg.Models, m.ID)
					break
				}
			}
		}
		groups = append(groups, mg)
	}
	return groups, nil
}

// ModelGroups lists agy's quota groups with their current windows and
// models, reading `agy usage` and `agy models` with HOME pointed at an empty
// directory, as during a lease.
func (a *Antigravity) ModelGroups(ctx context.Context) ([]ModelGroup, error) {
	bin, err := resolveBinary(a.Binary)
	if err != nil {
		return nil, fmt.Errorf("agy is not installed: %w", err)
	}
	home, err := os.MkdirTemp("", leaseDirPrefix+"agy-models-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(home) }()
	env := a.isolatedEnv(nil, home, nil)
	usage, err := a.run(ctx, runRequest{Name: bin, Args: []string{"usage", "--json"}, Env: env, Dir: home, Timeout: agyProbeTimeout})
	if err != nil {
		return nil, fmt.Errorf("read agy quota: %w", err)
	}
	models, err := a.run(ctx, runRequest{Name: bin, Args: []string{"models"}, Env: env, Dir: home, Timeout: agyProbeTimeout})
	if err != nil {
		return nil, fmt.Errorf("list agy models: %w", err)
	}
	return agyModelGroups(usage, models)
}
