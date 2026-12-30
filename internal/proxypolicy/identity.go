package proxypolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// Identity holds the lender's own stable identifiers. Borrower identifiers
// in a request (Claude Code's device and account IDs, Codex's installation
// ID, local workspace paths) are replaced with these, so the upstream never
// sees two accounts' identifiers on one credential.
type Identity struct {
	// ClaudeDeviceID replaces metadata.user_id.device_id (64 hex chars).
	ClaudeDeviceID string
	// ClaudeAccountUUID replaces metadata.user_id.account_uuid.
	ClaudeAccountUUID string
	// CodexInstallationID replaces Codex's installation_id (a UUID).
	CodexInstallationID string
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ParseBody parses a JSON request body's top level strictly: it must be an
// object, with no duplicate keys and no key that only case-folds to "model"
// (Go's decoder and the upstream's could otherwise read different models).
func ParseBody(body []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("request body is not valid JSON")
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("request body is not a JSON object")
	}
	m := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, errors.New("request body is not valid JSON")
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("request body is not valid JSON")
		}
		if _, dup := m[key]; dup {
			return nil, fmt.Errorf("request body repeats the key %q", truncKey(key))
		}
		if key != "model" && strings.EqualFold(key, "model") {
			return nil, fmt.Errorf("request body has a key %q; only \"model\" is accepted", truncKey(key))
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, errors.New("request body is not valid JSON")
		}
		m[key] = raw
	}
	if _, err := dec.Token(); err != nil {
		return nil, errors.New("request body is not valid JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("request body has data after the JSON object")
	}
	return m, nil
}

func truncKey(k string) string {
	if len(k) > 40 {
		k = k[:40]
	}
	return strings.ToValidUTF8(k, "?")
}

// PrepareBody parses body strictly, reads the model from the exact "model"
// key (required when needModel), replaces borrower identifiers, and returns
// the body re-encoded from what was checked. The upstream only ever sees
// the re-encoded body, so the check and the forwarded request can't differ.
func PrepareBody(w Wire, body []byte, id Identity, needModel bool) (model string, out []byte, err error) {
	m, err := ParseBody(body)
	if err != nil {
		return "", nil, err
	}
	if raw, ok := m["model"]; ok {
		if err := json.Unmarshal(raw, &model); err != nil {
			return "", nil, errors.New(`request body's "model" is not a string`)
		}
		// Normalise the encoding of the checked value.
		m["model"], _ = json.Marshal(model)
	}
	if needModel && strings.TrimSpace(model) == "" {
		return "", nil, errors.New(`request body has no "model"`)
	}
	rewriteIdentity(w, m, id)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return "", nil, err
	}
	return model, bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// RewriteBody is PrepareBody without a required model.
func RewriteBody(w Wire, body []byte, id Identity) ([]byte, error) {
	_, out, err := PrepareBody(w, body, id, false)
	return out, err
}

// rewriteIdentity replaces borrower identifiers in a parsed body.
func rewriteIdentity(w Wire, m map[string]json.RawMessage, id Identity) {
	switch w {
	case WireAnthropic:
		if raw, ok := m["metadata"]; ok {
			md := map[string]string{"user_id": claudeUserID(raw, id)}
			m["metadata"], _ = json.Marshal(md)
		}
	case WireCodex:
		if raw, ok := m["client_metadata"]; ok {
			m["client_metadata"] = codexClientMetadata(raw, id)
		}
	case WireOpenAI:
		for _, k := range []string{"user", "safety_identifier", "metadata"} {
			delete(m, k)
		}
	}
}

// claudeUserID rebuilds Claude Code's metadata.user_id, a JSON string of
// {"device_id","account_uuid","session_id"}. The session ID is random per
// session and kept only when it is UUID-shaped.
func claudeUserID(raw json.RawMessage, id Identity) string {
	var md struct {
		UserID string `json:"user_id"`
	}
	_ = json.Unmarshal(raw, &md)
	var in struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal([]byte(md.UserID), &in)
	out := struct {
		DeviceID    string `json:"device_id"`
		AccountUUID string `json:"account_uuid"`
		SessionID   string `json:"session_id"`
	}{DeviceID: id.ClaudeDeviceID, AccountUUID: id.ClaudeAccountUUID}
	if uuidRe.MatchString(in.SessionID) {
		out.SessionID = in.SessionID
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// codexClientMetadata keeps the per-session IDs Codex needs and replaces
// the installation ID, including inside the embedded turn metadata.
func codexClientMetadata(raw json.RawMessage, id Identity) json.RawMessage {
	var cm map[string]any
	if json.Unmarshal(raw, &cm) != nil {
		return json.RawMessage(`{}`)
	}
	if _, ok := cm["x-codex-installation-id"]; ok {
		cm["x-codex-installation-id"] = id.CodexInstallationID
	}
	if s, ok := cm["x-codex-turn-metadata"].(string); ok {
		if r, ok := rewriteTurnMetadata(s, id); ok {
			cm["x-codex-turn-metadata"] = r
		} else {
			delete(cm, "x-codex-turn-metadata")
		}
	}
	for k := range cm {
		if k != "x-codex-installation-id" && k != "x-codex-turn-metadata" && !isSessionKey(k) {
			delete(cm, k)
		}
	}
	b, _ := json.Marshal(cm)
	return b
}

func isSessionKey(k string) bool {
	switch k {
	case "session_id", "thread_id", "turn_id", "root_turn_id", "window_id", "parent_thread_id":
		return true
	}
	return false
}

// rewriteTurnMetadata replaces installation_id and drops local paths.
func rewriteTurnMetadata(s string, id Identity) (string, bool) {
	var tm map[string]any
	if json.Unmarshal([]byte(s), &tm) != nil {
		return "", false
	}
	if _, ok := tm["installation_id"]; ok {
		tm["installation_id"] = id.CodexInstallationID
	}
	for _, k := range []string{"workspaces", "cwd", "workspace_roots", "hostname", "git_origin_url"} {
		delete(tm, k)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(tm) != nil {
		return "", false
	}
	return string(bytes.TrimRight(buf.Bytes(), "\n")), true
}

// RewriteHeaders replaces borrower identifiers carried in headers.
func RewriteHeaders(w Wire, h http.Header, id Identity) {
	if w != WireCodex {
		return
	}
	if v := h.Get("X-Codex-Turn-Metadata"); v != "" {
		if r, ok := rewriteTurnMetadata(v, id); ok {
			h.Set("X-Codex-Turn-Metadata", r)
		} else {
			h.Del("X-Codex-Turn-Metadata")
		}
	}
}

// RewriteHeaders applies the upstream's identity and session header rules after
// RequestHeaders. OpenCode sends X-Session-Id for custom providers and
// X-OpenCode-Session for native OpenCode providers.
func (u Upstream) RewriteHeaders(h http.Header, id Identity) {
	RewriteHeaders(u.Wire, h, id)
	if u.Provider == OpenCodeGoProvider && h.Get("X-OpenCode-Session") == "" {
		if session := h.Get("X-Session-Id"); session != "" {
			h.Set("X-OpenCode-Session", session)
		}
	}
}
