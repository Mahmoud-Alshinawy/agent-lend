package proxypolicy

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// ModelLimit is a weekly limit of one model family. Window is nil if the
// provider lists the limit in a way we can't read.
type ModelLimit struct {
	Family string
	Window *Window
}

// ModelFamily names the Claude family of a model name or label, or "".
func ModelFamily(model string) string {
	model = strings.ToLower(model)
	for _, f := range []string{"fable", "opus", "sonnet", "haiku"} {
		if strings.Contains(model, f) {
			return f
		}
	}
	return ""
}

// limitFamily reads the family from a limit's own name. Claude Code calls the
// weekly limit that credits extend "overage included"; that it is Fable's is
// inferred from Anthropic's help pages.
func limitFamily(name string) string {
	switch strings.ToLower(name) {
	case "seven_day_overage_included", "7d_oi":
		return "fable"
	}
	return ModelFamily(name)
}

// ParseClaudeModelHeaders reads the weekly model limits in a response.
func ParseClaudeModelHeaders(h http.Header) []ModelLimit {
	var out []ModelLimit
	for _, claim := range []string{"7d_oi", "7d_opus", "7d_sonnet"} {
		if w := claudeHeaderWindow(h, "Anthropic-Ratelimit-Unified-"+claim); w != nil {
			out = append(out, ModelLimit{Family: limitFamily(claim), Window: w})
		}
	}
	return out
}

type oauthRow struct {
	Kind        string
	Utilization *float64
	Percent     *float64
	ResetsAt    string
	names       string // everything its scope and model say
}

func parseOAuthRow(raw json.RawMessage) (oauthRow, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return oauthRow{}, false
	}
	var r oauthRow
	_ = json.Unmarshal(fields["kind"], &r.Kind)
	// A failed Unmarshal leaves a pointer to 0, which would read as unused.
	if json.Unmarshal(fields["utilization"], &r.Utilization) != nil {
		r.Utilization = nil
	}
	if json.Unmarshal(fields["percent"], &r.Percent) != nil {
		r.Percent = nil
	}
	_ = json.Unmarshal(fields["resets_at"], &r.ResetsAt)
	r.names = string(fields["scope"]) + string(fields["model"])
	return r, true
}

func (r oauthRow) window(now time.Time) *Window {
	pct := r.Utilization
	if pct == nil {
		pct = r.Percent
	}
	if pct == nil {
		return nil
	}
	used, ok := UsedPercent(*pct)
	if !ok {
		return nil
	}
	w := &Window{UsedPct: used}
	if t, err := time.Parse(time.RFC3339Nano, r.ResetsAt); err == nil && t.After(now) {
		w.ResetsAt = t.UTC()
	}
	return w
}

// ParseClaudeUsage reads the reply of Anthropic's usage endpoint, which is
// undocumented. Every entry is read by itself, so a new or changed one costs
// only its own reading.
func ParseClaudeUsage(body []byte, now time.Time) (Windows, []ModelLimit) {
	var out Windows
	var models []ModelLimit
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return out, nil
	}
	model := func(family string, w *Window) {
		if family == "" {
			return // some other scope, such as an app
		}
		for i := range models {
			if m := &models[i]; m.Family == family {
				if m.Window == nil || w != nil && w.UsedPct > m.Window.UsedPct {
					m.Window = w
				}
				return
			}
		}
		models = append(models, ModelLimit{Family: family, Window: w})
	}
	for key, raw := range doc {
		if isJSONNull(raw) {
			continue
		}
		r, _ := parseOAuthRow(raw)
		switch {
		case key == "five_hour":
			out.FiveHour = r.window(now)
		case key == "seven_day":
			out.SevenDay = r.window(now)
		case strings.HasPrefix(key, "seven_day_"):
			model(limitFamily(key), r.window(now))
		}
	}
	var rows []json.RawMessage
	_ = json.Unmarshal(doc["limits"], &rows)
	for _, raw := range rows {
		r, ok := parseOAuthRow(raw)
		if !ok {
			continue
		}
		family := ModelFamily(r.names)
		switch {
		case family != "":
			model(family, r.window(now))
		case r.Kind == "session" && out.FiveHour == nil:
			out.FiveHour = r.window(now)
		case r.Kind == "weekly_all" && out.SevenDay == nil:
			out.SevenDay = r.window(now)
		}
	}
	return out, models
}
