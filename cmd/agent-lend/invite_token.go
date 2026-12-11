package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/agent-lend/agent-lend/internal/service"
)

const inviteTokenPrefix = "alend1:"

type invitePayload struct {
	Name      string `json:"n,omitempty"`
	LAN       string `json:"l,omitempty"`
	Tailscale string `json:"t,omitempty"`
	Pin       string `json:"p"`
}

// encodeInviteToken encodes non-secret lender connection details (name, LAN,
// Tailscale, SPKI pin) into a single compact copy-pasteable string. It never
// contains the single-use pairing code.
func encodeInviteToken(p *service.PairInfo) string {
	if p == nil {
		return ""
	}
	raw, err := json.Marshal(invitePayload{
		Name:      p.Name,
		LAN:       p.LAN,
		Tailscale: p.Tailscale,
		Pin:       p.SPKIPin,
	})
	if err != nil {
		return ""
	}
	return inviteTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

func isInviteToken(s string) bool {
	return extractInviteToken(s) != ""
}

// extractInviteToken pulls an alend1:... token from either a bare token or a
// pasted command like "agent-lend join alend1:...".
func extractInviteToken(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, inviteTokenPrefix) {
		return s
	}
	for _, field := range strings.Fields(s) {
		cleaned := strings.Trim(field, `"'`)
		if strings.HasPrefix(cleaned, inviteTokenPrefix) {
			return cleaned
		}
	}
	return ""
}

func decodeInviteToken(s string) (invitePayload, error) {
	tok := extractInviteToken(s)
	if tok == "" {
		return invitePayload{}, errors.New("invite token must start with " + inviteTokenPrefix)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, inviteTokenPrefix))
	if err != nil {
		return invitePayload{}, fmt.Errorf("invalid invite token: %w", err)
	}
	var payload invitePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return invitePayload{}, fmt.Errorf("invalid invite token payload: %w", err)
	}
	if strings.TrimSpace(payload.Pin) == "" {
		return invitePayload{}, errors.New("invite token is missing lender pin")
	}
	if strings.TrimSpace(payload.LAN) == "" && strings.TrimSpace(payload.Tailscale) == "" {
		return invitePayload{}, errors.New("invite token has no LAN or Tailscale address")
	}
	return payload, nil
}
