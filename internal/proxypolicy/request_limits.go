package proxypolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// RequestLimits is what one lease may ask for beyond its main model.
//
// Requests are blocked by known feature, not checked against a list of known
// fields: agent CLIs add harmless fields and betas in most releases, and an
// unknown one must not stop a borrower's work. The exception is a model name.
// Any unfamiliar field that names a model has to name an allowed one.
type RequestLimits struct {
	// Models checks every other model a request names. Nil allows all.
	Models func(model string) error
	// ListedModels means only named models may run, so a feature that lets
	// the provider pick another model is not available.
	ListedModels bool
	// ClaudePlan blocks what Anthropic bills outside a Claude plan.
	ClaudePlan bool
}

// ErrPaidFeature reports a feature billed outside the lender's plan.
var ErrPaidFeature = errors.New("code execution is billed separately from the lender's Claude plan, so it can't be used on this lease")

var errImageModel = errors.New("image generation runs a model the lender hasn't allowed")

// Apply returns body with optional extras removed, or an error for an extra
// that can't be removed without changing what the borrower asked for.
func (l RequestLimits) Apply(body []byte) ([]byte, error) {
	if l.Models == nil && !l.ListedModels && !l.ClaudePlan {
		return body, nil
	}
	fields, err := ParseBody(body)
	if err != nil {
		return nil, err
	}
	for key := range fields {
		raw := fields[key]
		switch strings.ToLower(key) {
		case "model", "system", "instructions", "metadata", "client_metadata":
			continue
		case "speed":
			// Fast mode draws on usage credits even while plan usage is left.
			// Without the field the same request runs at standard speed.
			if l.ClaudePlan {
				delete(fields, key)
			}
			continue
		case "fallbacks":
			if raw, err = l.fallbacks(raw); err != nil {
				return nil, err
			}
			if raw == nil {
				delete(fields, key)
			} else {
				fields[key] = raw
			}
			continue
		case "tools":
			if l.ListedModels {
				raw = dropHostedImages(raw)
				fields[key] = raw
			}
			err = l.check(raw, true)
		case "messages", "input":
			// Conversation text may mention models, but only a tool
			// defined inside it can run one.
			err = l.check(raw, false)
		default:
			// The key itself may be the model field, so scan it too.
			name, _ := json.Marshal(key)
			err = l.check(bytes.Join([][]byte{[]byte("{"), name, []byte(":"), raw, []byte("}")}, nil), true)
		}
		if err != nil {
			return nil, err
		}
	}
	return encodeFields(fields)
}

// fallbacks keeps the substitute models that may run. Leaving one out only
// means a refused request is not retried on it.
func (l RequestLimits) fallbacks(raw json.RawMessage) (json.RawMessage, error) {
	var entries []map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		if l.ListedModels {
			return nil, nil // "default": the provider picks the model
		}
		return raw, nil
	}
	kept := entries[:0]
	for _, e := range entries {
		var model string
		if json.Unmarshal(e["model"], &model) != nil || l.Models != nil && l.Models(model) != nil {
			continue
		}
		if l.ClaudePlan {
			delete(e, "speed")
		}
		kept = append(kept, e)
	}
	if len(kept) == 0 {
		return nil, nil
	}
	return json.Marshal(kept)
}

// dropHostedImages removes hosted image tools that name no model. Codex can
// add one by itself, so refusing it would break ordinary requests.
func dropHostedImages(raw json.RawMessage) json.RawMessage {
	var tools []json.RawMessage
	if json.Unmarshal(raw, &tools) != nil {
		return raw
	}
	kept := make([]json.RawMessage, 0, len(tools))
	for _, tool := range tools {
		var t map[string]json.RawMessage
		var kind string
		if json.Unmarshal(tool, &t) == nil && t["model"] == nil && json.Unmarshal(t["type"], &kind) == nil && kind == "image_generation" {
			continue
		}
		kept = append(kept, tool)
	}
	if len(kept) == len(tools) {
		return raw
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return raw
	}
	return out
}

// check reads raw once, visiting repeated keys too, so a duplicate can't hide
// a value from it. active means raw configures the request.
func (l RequestLimits) check(raw json.RawMessage, active bool) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return l.value(dec, "", active)
}

func (l RequestLimits) value(dec *json.Decoder, key string, active bool) error {
	tok, err := dec.Token()
	if err != nil {
		return errors.New("request body is not valid JSON")
	}
	switch t := tok.(type) {
	case string:
		if active {
			return l.str(key, t)
		}
	case json.Delim:
		if t == '[' {
			for dec.More() {
				if err := l.value(dec, key, active); err != nil {
					return err
				}
			}
		} else {
			image, model := false, false
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return errors.New("request body is not valid JSON")
				}
				name, _ := k.(string)
				name = strings.ToLower(name)
				if opaqueField(name) {
					var skip json.RawMessage
					if err := dec.Decode(&skip); err != nil {
						return errors.New("request body is not valid JSON")
					}
					continue
				}
				if name == "type" && active {
					var v any
					if err := dec.Decode(&v); err != nil {
						return errors.New("request body is not valid JSON")
					}
					kind, _ := v.(string)
					if l.ClaudePlan && strings.HasPrefix(kind, "code_execution_") {
						return ErrPaidFeature
					}
					image = image || kind == "image_generation"
					continue
				}
				model = model || name == "model"
				if err := l.value(dec, name, active || name == "tools" || name == "definition"); err != nil {
					return err
				}
			}
			if image && !model && l.ListedModels {
				return errImageModel
			}
		}
		if _, err := dec.Token(); err != nil {
			return errors.New("request body is not valid JSON")
		}
	}
	return nil
}

func (l RequestLimits) str(key, value string) error {
	if l.Models != nil && (key == "model" || key == "models" || strings.HasSuffix(key, "_model") || strings.HasSuffix(key, "_models")) {
		return l.Models(value)
	}
	return nil
}

// opaqueField reports fields holding a function's schema or arguments. They
// are the borrower's own data and may use any names.
func opaqueField(name string) bool {
	switch name {
	case "input_schema", "output_schema", "parameters", "schema", "json_schema", "input", "arguments", "input_examples":
		return true
	}
	return false
}

func encodeFields(fields map[string]json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// ClaudePlanModel reports a model that the lender's Claude plan bills to paid
// usage credits. Fable is part of Max and Ultra. On Pro it always uses
// credits. On other plans it depends on the seat, which the login doesn't
// show, so the lender has to name it in allowed_models (listed).
func ClaudePlanModel(plan, model string, listed bool) error {
	if !strings.Contains(strings.ToLower(model), "fable") {
		return nil
	}
	switch strings.ToLower(plan) {
	case "max", "ultra":
		return nil
	case "pro":
		return fmt.Errorf("the lender's Claude Pro plan bills %s to paid usage credits, so it can't be borrowed. Choose another model", truncKey(model))
	}
	if listed {
		return nil
	}
	return fmt.Errorf("%s may be billed to the lender's paid usage credits. Choose another model, or ask the lender to add it to allowed_models", truncKey(model))
}

// ClaudePlanBetas removes betas that switch a Claude plan request to paid
// usage credits. The rest pass through, including ones not known here.
func ClaudePlanBetas(betas []string, plan, model string) string {
	model = strings.ToLower(model)
	var kept []string
	for _, b := range strings.Split(strings.Join(betas, ","), ",") {
		b = strings.TrimSpace(b)
		name := strings.ToLower(b)
		if b == "" || strings.HasPrefix(name, "fast-mode-") {
			continue
		}
		if strings.HasPrefix(name, "context-1m-") && paidLongContext(plan, model) {
			continue
		}
		kept = append(kept, b)
	}
	return strings.Join(kept, ",")
}

// paidLongContext covers the models that need a beta for 1M context. Later
// models have it built in, at no extra charge.
func paidLongContext(plan, model string) bool {
	if strings.Contains(model, "sonnet-4") {
		return true
	}
	if !strings.Contains(model, "opus-4-6") {
		return false
	}
	switch strings.ToLower(plan) {
	case "max", "ultra", "team", "enterprise":
		return false
	}
	return true
}
