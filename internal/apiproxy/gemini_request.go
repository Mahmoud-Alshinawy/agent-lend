package apiproxy

import (
	"encoding/json"
	"errors"
	"slices"
)

var errGeminiFeature = errors.New("Gemini borrowing supports only one text candidate and local function tools")

type geminiObject = map[string]json.RawMessage

// Each billing-sensitive object has a closed set of exact field names.
// Free-form function arguments and schemas are inert text to the model.
func geminiFields(raw []byte, allowed ...string) (geminiObject, error) {
	o, err := ParseBody(raw)
	if err != nil {
		return nil, errGeminiFeature
	}
	for k := range o {
		if !slices.Contains(allowed, k) {
			return nil, errGeminiFeature
		}
	}
	return o, nil
}

func geminiContent(raw []byte) bool {
	c, err := geminiFields(raw, "role", "parts")
	if err != nil {
		return false
	}
	var parts []json.RawMessage
	if json.Unmarshal(c["parts"], &parts) != nil || len(parts) == 0 {
		return false
	}
	for _, raw := range parts {
		p, err := geminiFields(raw, "text", "thought", "thoughtSignature", "functionCall", "functionResponse")
		if err != nil {
			return false
		}
		if v, ok := p["functionResponse"]; ok {
			if _, err := geminiFields(v, "id", "name", "response", "scheduling", "willContinue"); err != nil {
				return false
			}
		}
		if v, ok := p["functionCall"]; ok {
			if _, err := geminiFields(v, "id", "name", "args"); err != nil {
				return false
			}
		}
	}
	return true
}

func geminiBody(body []byte) ([]byte, error) {
	m, err := geminiFields(body, "contents", "generationConfig", "systemInstruction", "tools")
	if err != nil {
		return nil, err
	}
	var contents []json.RawMessage
	if json.Unmarshal(m["contents"], &contents) != nil || len(contents) == 0 {
		return nil, errGeminiFeature
	}
	if sys, ok := m["systemInstruction"]; ok {
		contents = append(contents, sys)
	}
	for _, c := range contents {
		if !geminiContent(c) {
			return nil, errGeminiFeature
		}
	}
	if raw, ok := m["tools"]; ok {
		var tools []json.RawMessage
		if json.Unmarshal(raw, &tools) != nil {
			return nil, errGeminiFeature
		}
		for _, t := range tools {
			if _, err := geminiFields(t, "functionDeclarations"); err != nil {
				return nil, err
			}
		}
	}
	cfg := geminiObject{}
	if raw, ok := m["generationConfig"]; ok {
		cfg, err = geminiFields(raw, "maxOutputTokens", "candidateCount", "temperature", "topP", "topK", "stopSequences", "thinkingConfig", "responseMimeType", "responseSchema", "responseJsonSchema", "seed")
		if err != nil {
			return nil, err
		}
		if v, ok := cfg["thinkingConfig"]; ok {
			if _, err := geminiFields(v, "includeThoughts", "thinkingBudget", "thinkingLevel"); err != nil {
				return nil, err
			}
		}
	}
	if n, ok := cfg["candidateCount"]; ok && string(n) != "1" {
		return nil, errGeminiFeature
	}
	if v, ok := cfg["maxOutputTokens"]; ok {
		var n int
		if json.Unmarshal(v, &n) != nil || n < 1 || n > 65536 {
			return nil, errGeminiFeature
		}
	} else {
		cfg["maxOutputTokens"] = json.RawMessage("65536")
	}
	cfg["candidateCount"] = json.RawMessage("1")
	m["generationConfig"], err = json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return json.Marshal(m)
}
