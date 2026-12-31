package proxypolicy

import (
	"errors"
	"strings"
	"testing"
)

func onlyModel(name string) func(string) error {
	return func(m string) error {
		if m != name {
			return errors.New("not allowed: " + m)
		}
		return nil
	}
}

func TestRequestLimitsOtherModels(t *testing.T) {
	limits := RequestLimits{Models: onlyModel("ok"), ListedModels: true}
	for _, tt := range []struct{ name, body, want string }{ // want "" means refused
		{"advisor", `{"model":"ok","tools":[{"type":"advisor_20260301","name":"advisor","model":"big"}]}`, ""},
		{"allowed advisor", `{"model":"ok","tools":[{"type":"advisor_20260301","model":"ok"}]}`, `{"model":"ok","tools":[{"type":"advisor_20260301","model":"ok"}]}`},
		{"repeated key", `{"model":"ok","tools":[{"type":"advisor_20260301","model":"big","model":"ok"}]}`, ""},
		{"other case", `{"model":"ok","tools":[{"type":"advisor_20260301","Model":"big"}]}`, ""},
		{"escaped key", `{"model":"ok","tools":[{"\u006dodel":"big"}]}`, ""},
		{"tool added in a message", `{"model":"ok","messages":[{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"type":"advisor_20260301","model":"big"}}}]}]}`, ""},
		{"Codex tools in input", `{"model":"ok","input":[{"type":"additional_tools","tools":[{"type":"namespace","tools":[{"type":"image_generation","model":"big"}]}]}]}`, ""},
		{"hosted image model", `{"model":"ok","tools":[{"type":"image_generation","model":"big"}]}`, ""},
		{"hosted image default", `{"model":"ok","tools":[{"type":"image_generation"},{"type":"function","name":"f"}]}`, `{"model":"ok","tools":[{"type":"function","name":"f"}]}`},
		{"nested image default", `{"model":"ok","input":[{"tools":[{"type":"image_generation"}]}]}`, ""},
		{"unknown field", `{"model":"ok","next_thing":{"judge":{"model":"big"}}}`, ""},
		{"unknown model field", `{"model":"ok","fallback_model":"big"}`, ""},
		{"model list", `{"model":"ok","models":["ok","big"]}`, ""},
		{"fallbacks", `{"model":"ok","fallbacks":[{"model":"big"},{"model":"ok","max_tokens":5}]}`, `{"fallbacks":[{"max_tokens":5,"model":"ok"}],"model":"ok"}`},
		{"fallbacks repeated key", `{"model":"ok","fallbacks":[{"model":"big","model":"ok"}]}`, `{"fallbacks":[{"model":"ok"}],"model":"ok"}`},
		{"no fallback left", `{"model":"ok","fallbacks":[{"model":"big"}]}`, `{"model":"ok"}`},
		{"provider's fallbacks", `{"model":"ok","fallbacks":"default"}`, `{"model":"ok"}`},
		{"names in data", `{"messages":[{"content":[{"type":"tool_use","input":{"tools":[{"model":"big"}]}},{"type":"fallback","from":{"model":"big"}}]}],"metadata":{"model":"big"},"model":"ok"}`, "same"},
		{"names in schemas", `{"model":"ok","tools":[{"input_schema":{"properties":{"model":{"enum":["big"]}},"required":["model"]},"name":"f"}]}`, "same"},
		{"unknown harmless field", `{"model":"ok","new_feature":{"level":"<b>"},"tools":[]}`, "same"},
	} {
		got, err := limits.Apply([]byte(tt.body))
		want := tt.want
		if want == "same" {
			want = tt.body
		}
		if want == "" {
			if err == nil {
				t.Errorf("%s: accepted as %s", tt.name, got)
			}
		} else if err != nil || string(got) != want {
			t.Errorf("%s: got %s, %v\nwant %s", tt.name, got, err, want)
		}
	}
}

func TestRequestLimitsClaudePlan(t *testing.T) {
	limits := RequestLimits{ClaudePlan: true}
	got, err := limits.Apply([]byte(`{"model":"m","speed":"fast","fallbacks":[{"model":"n","speed":"fast"}]}`))
	if want := `{"fallbacks":[{"model":"n"}],"model":"m"}`; err != nil || string(got) != want {
		t.Errorf("fast mode: got %s, %v", got, err)
	}
	for _, body := range []string{
		`{"model":"m","tools":[{"type":"code_execution_20260521","name":"code_execution"}]}`,
		`{"model":"m","messages":[{"content":[{"tool":{"definition":{"type":"code_execution_20260521"}}}]}]}`,
	} {
		if _, err := limits.Apply([]byte(body)); !errors.Is(err, ErrPaidFeature) {
			t.Errorf("%s: %v", body, err)
		}
	}
	// Web search is part of a plan, and Claude Code offers it by default.
	if _, err := limits.Apply([]byte(`{"model":"m","fallbacks":"default","tools":[{"type":"web_search_20250305","name":"web_search"}]}`)); err != nil {
		t.Errorf("web search: %v", err)
	}
}

func TestClaudePlanModel(t *testing.T) {
	for _, tt := range []struct {
		plan   string
		listed bool
		ok     bool
	}{{"max", false, true}, {"ultra", false, true}, {"pro", false, false}, {"pro", true, false}, {"team", false, false}, {"team", true, true}, {"", false, false}} {
		if err := ClaudePlanModel(tt.plan, "claude-fable-5-2", tt.listed); (err == nil) != tt.ok {
			t.Errorf("Fable on %q (listed %v): %v", tt.plan, tt.listed, err)
		}
		if err := ClaudePlanModel(tt.plan, "claude-opus-5-6", false); err != nil {
			t.Errorf("Opus on %q: %v", tt.plan, err)
		}
	}
}

func TestClaudePlanBetas(t *testing.T) {
	const long = "context-1m-2025-08-07"
	for _, tt := range []struct {
		plan, model string
		keep        bool
	}{
		{"max", "claude-sonnet-4-6", false},
		{"pro", "claude-opus-4-6", false},
		{"", "claude-opus-4-6", false},
		{"max", "claude-opus-4-6", true},
		{"pro", "claude-opus-5-6", true},
	} {
		got := ClaudePlanBetas([]string{"claude-code-20250219, Fast-Mode-2026-02-01," + long, "brand-new-2027-01-01"}, tt.plan, tt.model)
		want := "claude-code-20250219," + long + ",brand-new-2027-01-01"
		if !tt.keep {
			want = strings.Replace(want, long+",", "", 1)
		}
		if got != want {
			t.Errorf("%s on %q: %q, want %q", tt.model, tt.plan, got, want)
		}
	}
}
