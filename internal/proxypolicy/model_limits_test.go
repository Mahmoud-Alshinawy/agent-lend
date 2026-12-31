package proxypolicy

import (
	"net/http"
	"testing"
	"time"
)

func TestParseClaudeModelHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "0.88")
	h.Set("Anthropic-Ratelimit-Unified-7d_sonnet-Utilization", "soon")
	if got := ParseClaudeModelHeaders(h); len(got) != 1 || got[0].Family != "fable" || got[0].Window.UsedPct != 88 {
		t.Errorf("limits = %+v", got)
	}
}

func TestParseClaudeUsage(t *testing.T) {
	now := time.Now()
	w, models := ParseClaudeUsage([]byte(`{
		"five_hour":{"utilization":"new shape"},"seven_day":{"utilization":30},"seven_day_opus":null,"seven_day_sonnet":{"utilization":12},"seven_day_oauth_apps":{"utilization":99},
		"limits":[null,"x",{"kind":"session","percent":41},{"kind":"weekly_all","percent":31},
			{"kind":"weekly_scoped","percent":55,"scope":{"model":{"id":null,"display_name":"Sonnet"}}},
			{"kind":"weekly_scoped","percent":"high","scope":{"model":"claude-fable-5"}},
			{"kind":"weekly_scoped","percent":99,"scope":{"surface":"cowork"}}]}`), now)
	if w.FiveHour == nil || w.FiveHour.UsedPct != 41 || w.SevenDay == nil || w.SevenDay.UsedPct != 30 {
		t.Errorf("windows = %+v", w)
	}
	got := map[string]*Window{}
	for _, m := range models {
		got[m.Family] = m.Window
	}
	fable, listed := got["fable"]
	if len(got) != 2 || got["sonnet"] == nil || got["sonnet"].UsedPct != 55 || !listed || fable != nil {
		t.Errorf("models = %+v", got)
	}
}
