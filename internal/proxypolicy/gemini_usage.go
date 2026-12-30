package proxypolicy

import (
	"encoding/json"
	"net/http"
)

type geminiMetadata struct {
	Prompt     int64 `json:"promptTokenCount"`
	Cached     int64 `json:"cachedContentTokenCount"`
	Candidates int64 `json:"candidatesTokenCount"`
	Thinking   int64 `json:"thoughtsTokenCount"`
	Tools      int64 `json:"toolUsePromptTokenCount"`
	Total      int64 `json:"totalTokenCount"`
}

type geminiScanner struct {
	*UsageScanner
	plan      *geminiPlan
	last      geminiMetadata
	bad, done bool
}

func (GeminiBiller) NewScanner(plan USDPlan, status int, h http.Header) USDScanner {
	s := &geminiScanner{UsageScanner: NewUsageScanner(h.Get("Content-Type")), plan: plan.(*geminiPlan), bad: status != 200}
	s.onEvent = s.consume
	return s
}

func (s *geminiScanner) consume(data []byte) {
	if s.bad {
		return
	}
	top, err := ParseBody(data)
	if err != nil || hasCaseVariantKey(top, "candidates", "usageMetadata", "modelVersion", "error") {
		s.bad = true
		return
	}
	if errRaw, ok := top["error"]; ok && !isJSONNull(errRaw) {
		s.bad = true
		return
	}
	var ev struct {
		Candidates []struct {
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		Usage json.RawMessage `json:"usageMetadata"`
		Model string          `json:"modelVersion"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &ev) != nil || len(ev.Candidates) > 1 || ev.Model != "" && ev.Model != s.plan.model {
		s.bad = true
		return
	}
	terminal := false
	if len(ev.Candidates) == 1 {
		switch ev.Candidates[0].FinishReason {
		case "STOP", "MAX_TOKENS":
			terminal = true
		case "":
		default:
			s.bad = true
			return
		}
	}
	if len(ev.Usage) == 0 || isJSONNull(ev.Usage) {
		if terminal || s.done {
			s.bad = true
		}
		return
	}
	usageMap, err := ParseBody(ev.Usage)
	if err != nil || hasCaseVariantKey(usageMap, "promptTokenCount", "cachedContentTokenCount", "candidatesTokenCount", "thoughtsTokenCount", "toolUsePromptTokenCount", "totalTokenCount") {
		s.bad = true
		return
	}
	var u geminiMetadata
	if json.Unmarshal(ev.Usage, &u) != nil ||
		u.Prompt < 0 || u.Prompt > 1048576 || u.Cached < 0 || u.Cached > u.Prompt || u.Candidates < 0 || u.Candidates > 65536 ||
		u.Thinking < 0 || u.Thinking > 65536-u.Candidates || u.Tools != 0 ||
		u.Prompt < s.last.Prompt || u.Candidates < s.last.Candidates || u.Thinking < s.last.Thinking || u.Total < s.last.Total || s.done && u != s.last {
		s.bad = true
		return
	}
	s.last = u
	s.done = s.done || terminal
}

func (s *geminiScanner) Finish() (USDUsage, error) {
	s.Close()
	u := s.last
	output := u.Candidates + u.Thinking
	if s.bad || s.dropped || !s.done || u.Prompt <= 0 || u.Total != u.Prompt+output {
		return USDUsage{}, errUncertain
	}
	r, err := geminiPrice(s.plan.model, u.Prompt, s.plan.start)
	if err != nil {
		return USDUsage{}, err
	}
	// Never release the difference when the applicable tariff is ambiguous.
	if s.plan.model == GeminiFlash && s.plan.start.Before(flashChange) && !s.plan.now().Before(flashChange) {
		return USDUsage{}, errUncertain
	}
	cost := USD(u.Prompt-u.Cached)*r.input + USD(u.Cached)*r.cached + USD(output)*r.output
	return USDUsage{Input: u.Prompt, Output: output, Charge: cost}, nil
}
