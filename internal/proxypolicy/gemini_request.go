package proxypolicy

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

type geminiPayload struct {
	prefix []byte
	maxOut int64
}

func geminiBody(body []byte) (*geminiPayload, error) {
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
	maxOut := int64(65536)
	if v, ok := cfg["maxOutputTokens"]; ok {
		if string(v) == "null" || json.Unmarshal(v, &maxOut) != nil || maxOut < 1 || maxOut > 65536 {
			return nil, errGeminiFeature
		}
		delete(cfg, "maxOutputTokens")
	}
	cfg["candidateCount"] = json.RawMessage("1")
	delete(m, "generationConfig")
	base, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	gen, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	// Leave the nested output limit for atomic admission. Both objects
	// are nonempty (contents and candidateCount are required).
	prefix := append(base[:len(base)-1], `,"generationConfig":`...)
	prefix = append(prefix, gen[:len(gen)-1]...)
	prefix = append(prefix, `,"maxOutputTokens":`...)
	return &geminiPayload{prefix, maxOut}, nil
}
