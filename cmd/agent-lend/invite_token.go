package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/agent-lend/agent-lend/internal/service"
)

const inviteTokenPrefix = "alend1:"

// maxInviteTokenLen bounds what join will try to decode.
const maxInviteTokenLen = 4096

// invitePayload is everything a borrower needs to pair in one paste: where
// to dial, which SPKI to pin, and the single-use pairing code. The code makes
// the token a secret until it is used or expires.
type invitePayload struct {
	Name      string `json:"n,omitempty"`
	LAN       string `json:"l,omitempty"`
	Tailscale string `json:"t,omitempty"`
	Pin       string `json:"p"`
	// Code is the single-use pairing code. The lender enforces its expiry,
	// so the borrower's clock never matters.
	Code string `json:"c"`
}

// errBadInvite never quotes the input: an invite carries a pairing code.
var errBadInvite = errors.New("that isn't a valid agent-lend invite; copy the whole `agent-lend join alend1:...` command the lender printed")

// encodeInviteToken packs the lender's connection details and the pairing
// code into one copy-pasteable string.
func encodeInviteToken(p *service.PairInfo) string {
	if p == nil {
		return ""
	}
	raw, err := json.Marshal(invitePayload{
		Name:      p.Name,
		LAN:       p.LAN,
		Tailscale: p.Tailscale,
		Pin:       p.SPKIPin,
		Code:      p.Code,
	})
	if err != nil {
		return ""
	}
	return inviteTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

// inviteCommand is the one line a lender shares. Without a detected address
// the borrower has to add one, so the line says where.
func inviteCommand(p *service.PairInfo) (cmd string, hasAddress bool) {
	cmd = "agent-lend join " + encodeInviteToken(p)
	if p.LAN == "" && p.Tailscale == "" {
		return cmd + " --lan <lender-host:port>", false
	}
	return cmd, true
}

func isInviteToken(s string) bool {
	return extractInviteToken(s) != ""
}

// extractInviteToken pulls an alend1:... token from either a bare token or a
// pasted command like "agent-lend join alend1:...".
func extractInviteToken(s string) string {
	for _, field := range strings.Fields(strings.TrimSpace(s)) {
		cleaned := strings.Trim(field, `"'`)
		if strings.HasPrefix(cleaned, inviteTokenPrefix) {
			return cleaned
		}
	}
	return ""
}

// decodeInviteToken decodes a token or a pasted join command. Errors never
// include the input.
func decodeInviteToken(s string) (invitePayload, error) {
	tok := extractInviteToken(s)
	if tok == "" || len(tok) > maxInviteTokenLen {
		return invitePayload{}, errBadInvite
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, inviteTokenPrefix))
	if err != nil {
		return invitePayload{}, errBadInvite
	}
	var payload invitePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return invitePayload{}, errBadInvite
	}
	if strings.TrimSpace(payload.Pin) == "" {
		return invitePayload{}, errors.New("the invite is missing the lender's certificate pin; ask the lender for a new one")
	}
	if strings.TrimSpace(payload.Code) == "" {
		return invitePayload{}, errors.New("the invite has no pairing code; ask the lender to run `agent-lend invite` again")
	}
	return payload, nil
}
