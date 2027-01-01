package lender

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// A token-limited lease admits one generation at a time. Save the outstanding
// attempt before dispatch so a crash can't silently grant the tokens again.
func (e *QuotaEngine) beginTokenRequest(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.leases[id]
	if r == nil || r.State != protocol.LeaseActive || r.MaxTokens <= 0 {
		return errors.New("token lease is no longer active")
	}
	if r.TokenUsage.Pending || r.TokenUsage.Incomplete > 0 {
		return errors.New("previous request has incomplete token usage; generation blocked. Request a new lease with --new for lender approval")
	}
	if r.UsedInputTokens+r.UsedOutputTokens >= r.MaxTokens {
		return errors.New("token limit reached")
	}
	before := r.TokenUsage
	r.TokenUsage.Sequence++
	r.TokenUsage.Pending, r.TokenUsage.InFlight = true, true
	if err := e.persistLocked(); err != nil {
		r.TokenUsage = before
		return errors.New("could not save token reservation")
	}
	return nil
}

// Release only a known rejection. Ambiguous transport errors keep the marker.
func (e *QuotaEngine) cancelTokenRequest(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.leases[id]; r != nil && r.TokenUsage.Pending {
		r.TokenUsage.Sequence++
		r.TokenUsage.Pending, r.TokenUsage.InFlight = false, false
		if err := e.persistLocked(); err != nil {
			r.TokenUsage.Pending = true
			return err
		}
	}
	return nil
}

// The pre-dispatch reservation remains durable on ambiguous outcomes.
// Keep any observed counters even when settlement could not be saved.
func (e *QuotaEngine) unconfirmedTokenRequest(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.leases[id]; r != nil && r.MaxTokens > 0 {
		r.TokenUsage.Sequence++
		r.TokenUsage.Pending, r.TokenUsage.InFlight = true, false
	}
}

// Codex's subscription endpoint doesn't promise a pre-dispatch token count.
// Reserve one token per encoded byte as a conservative text-input estimate.
// Always require an upstream output bound on explicit token leases. Never
// retry an unsupported bound as an unrestricted generation.
func limitTokenRequest(r LeaseRecord, body []byte) ([]byte, error) {
	left := r.MaxTokens - r.UsedInputTokens - r.UsedOutputTokens
	if left <= int64(len(body)) {
		return nil, fmt.Errorf("request may exceed the %d tokens remaining (conservative input estimate %d); try a shorter conversation", left, len(body))
	}
	req, err := proxypolicy.ParseBody(body)
	if err != nil {
		return nil, err
	}
	if !boundedTextRequest(req) {
		return nil, errors.New("cannot estimate expanded or non-text input on a token-limited lease. Start a fresh text conversation without images, references, hosted tools or compaction")
	}
	bound := left
	if raw, ok := req["max_output_tokens"]; ok {
		var n int64
		if json.Unmarshal(raw, &n) != nil || n < 1 {
			return nil, errors.New("invalid output limit")
		}
		bound = min(n, left)
	}
	// Include the limit field itself and JSON escaping in the reservation.
	// Tightening the positive integer cannot increase the encoded length.
	req["max_output_tokens"], _ = json.Marshal(bound)
	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	room := left - int64(max(len(body), len(encoded)))
	if room <= 0 {
		return nil, fmt.Errorf("insufficient room for a bounded response (%d tokens remaining)", left)
	}
	if bound <= room {
		return encoded, nil
	}
	req["max_output_tokens"], _ = json.Marshal(room)
	return json.Marshal(req)
}

// Older lease stores persisted input and output totals without cache details.
// Preserve them across upgrades without inventing a historical request count.
func (r *LeaseRecord) restoreTokenUsage() {
	if r.TokenUsage.InFlight {
		r.TokenUsage.InFlight = false
		r.TokenUsage.Sequence++
	}
	if r.Mode != protocol.ModeProxy || r.Balance.Version != 0 || r.TokenUsage.Requests != 0 || r.UsedInputTokens+r.UsedOutputTokens == 0 {
		return
	}
	r.TokenUsage.Legacy = true
	r.TokenUsage.Input, r.TokenUsage.Output = r.UsedInputTokens, r.UsedOutputTokens
}

// Only inline text and local function tools can be estimated from the
// encoded request. New provider features must be classified before use.
func boundedTextRequest(req map[string]json.RawMessage) bool {
	for key, raw := range req {
		switch key {
		case "model", "instructions", "stream", "stream_options", "store", "include", "reasoning", "text",
			"parallel_tool_calls", "tool_choice", "max_output_tokens", "temperature", "top_p", "top_logprobs",
			"truncation", "service_tier", "metadata", "client_metadata", "prompt_cache_key", "prompt_cache_retention", "safety_identifier":
		case "background":
			if string(raw) != "false" {
				return false
			}
		case "tools":
			if !localTokenTools(raw, 0) {
				return false
			}
		case "input":
			if !inlineTokenInput(raw) {
				return false
			}
		default:
			return false
		}
	}
	return req["input"] != nil
}

// dropWebSearch removes the provider's web search from a request that may do
// without it. What a search reads can't be bounded, and Codex offers it with
// every request.
func dropWebSearch(body []byte) []byte {
	req, err := proxypolicy.ParseBody(body)
	var tools []json.RawMessage
	if err != nil || json.Unmarshal(req["tools"], &tools) != nil {
		return body
	}
	if choice := string(req["tool_choice"]); choice != "" && choice != `"auto"` && choice != `"none"` {
		return body
	}
	kept := make([]json.RawMessage, 0, len(tools))
	for _, tool := range tools {
		var t struct{ Type string }
		if json.Unmarshal(tool, &t) != nil || !strings.HasPrefix(t.Type, "web_search") {
			kept = append(kept, tool)
		}
	}
	if len(kept) == len(tools) {
		return body
	}
	req["tools"], _ = json.Marshal(kept)
	out, err := json.Marshal(req)
	if err != nil {
		return body
	}
	return out
}

// localTokenTools validates that raw is a JSON array of local client-executed
// tool schemas (function, custom, or namespace grouping them) so no hosted
// server-side tool can trigger unbounded expansion on a token-limited lease.
func localTokenTools(raw json.RawMessage, depth int) bool {
	if depth > 2 {
		return false
	}
	var tools []json.RawMessage
	if json.Unmarshal(raw, &tools) != nil || tools == nil {
		return false
	}
	for _, tool := range tools {
		if !isLocalTokenTool(tool, depth) {
			return false
		}
	}
	return true
}

func isLocalTokenTool(raw json.RawMessage, depth int) bool {
	if depth > 2 {
		return false
	}
	m, err := proxypolicy.ParseBody(raw)
	if err != nil {
		return false
	}
	switch string(m["type"]) {
	case `"function"`, `"custom"`:
		return true
	case `"tool_search"`:
		return string(m["execution"]) == `"client"`
	case `"namespace"`:
		return localTokenTools(m["tools"], depth+1)
	default:
		return false
	}
}

func inlineTextContent(content json.RawMessage, allowSummary bool) bool {
	if len(content) == 0 || string(content) == "null" {
		return false
	}
	if content[0] == '"' {
		return true
	}
	var parts []json.RawMessage
	if json.Unmarshal(content, &parts) != nil || parts == nil {
		return false
	}
	for _, part := range parts {
		p, err := proxypolicy.ParseBody(part)
		if err != nil {
			return false
		}
		kind := string(p["type"])
		validKind := kind == `"input_text"` || kind == `"output_text"` ||
			(allowSummary && (kind == `"summary_text"` || kind == `"reasoning_text"`))
		if !validKind || len(p["text"]) == 0 || p["text"][0] != '"' {
			return false
		}
	}
	return true
}

func inlineTokenInput(raw json.RawMessage) bool {
	if len(raw) > 0 && raw[0] == '"' {
		return true
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || items == nil {
		return false
	}
	for _, item := range items {
		m, err := proxypolicy.ParseBody(item)
		if err != nil {
			return false
		}
		switch string(m["type"]) {
		case "", `"message"`:
			if !inlineTextContent(m["content"], false) {
				return false
			}
		case `"function_call_output"`:
			if !inlineTextContent(m["output"], false) {
				return false
			}
		case `"function_call"`:
			if !inlineTextContent(m["arguments"], false) {
				return false
			}
		case `"custom_tool_call"`:
			if !inlineTextContent(m["input"], false) {
				return false
			}
		case `"custom_tool_call_output"`:
			if !inlineTextContent(m["output"], false) {
				return false
			}
		case `"tool_search_call"`: // its arguments are in the request
		case `"tool_search_output"`:
			if !localTokenTools(m["tools"], 0) {
				return false
			}
		case `"additional_tools"`:
			if !localTokenTools(m["tools"], 0) {
				return false
			}
			if c, ok := m["content"]; ok && len(c) > 0 && string(c) != "null" {
				if !inlineTextContent(c, false) {
					return false
				}
			}
		case `"reasoning"`:
			// The model reads earlier reasoning again. Encrypted, it is longer
			// than the text, so its bytes bound it like other text.
			if enc, ok := m["encrypted_content"]; ok && len(enc) > 0 && string(enc) != "null" && enc[0] != '"' {
				return false
			}
			if sum, ok := m["summary"]; ok && len(sum) > 0 && string(sum) != "null" {
				if !inlineTextContent(sum, true) {
					return false
				}
			}
			if c, ok := m["content"]; ok && len(c) > 0 && string(c) != "null" {
				if !inlineTextContent(c, true) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}
