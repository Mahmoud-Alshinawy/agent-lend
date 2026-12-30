package borrower

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

// LenderError is an error reply the lender sent on the control stream.
type LenderError struct {
	Code    string
	Message string
}

func (e *LenderError) Error() string {
	return fmt.Sprintf("lender error %s: %s", e.Code, e.Message)
}

// LendableAgents asks which agents the lender can lend right now. The list is
// sanitized and capped (see SanitizeLendableAgents). It returns nil and no
// error when the lender is too old to answer; callers then offer every agent
// as before. A lender that can lend nothing returns an empty, non-nil list.
func (c *Conn) LendableAgents(ctx context.Context) ([]protocol.LendableAgent, error) {
	env, err := c.call(ctx, protocol.MsgAgentsList, protocol.AgentsListRequest{})
	var lerr *LenderError
	if errors.As(err, &lerr) && lerr.Code == "unsupported_message" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	resp, err := protocol.DecodePayload[protocol.AgentsListResponse](env)
	if err != nil {
		return nil, err
	}
	return SanitizeLendableAgents(resp.Agents), nil
}

// SanitizeLendableAgents makes a lender-supplied list safe to display: it
// keeps at most protocol.MaxLendableAgents entries (and as many providers per
// entry), strips terminal escapes and control characters from every string,
// caps each at protocol.MaxLendableStringRunes runes and drops unnamed
// entries. The result is never nil.
func SanitizeLendableAgents(in []protocol.LendableAgent) []protocol.LendableAgent {
	out := make([]protocol.LendableAgent, 0, min(len(in), protocol.MaxLendableAgents))
	for _, a := range in {
		if len(out) == protocol.MaxLendableAgents {
			break
		}
		a.Name = strings.ToLower(cleanField(a.Name))
		if a.Name == "" {
			continue
		}
		a.Reason = cleanField(a.Reason)
		a.QuotaKind = protocol.QuotaKind(cleanField(string(a.QuotaKind)))
		var providers []string
		for _, p := range a.Providers {
			if len(providers) == protocol.MaxLendableAgents {
				break
			}
			if p = cleanField(p); p != "" {
				providers = append(providers, p)
			}
		}
		a.Providers = providers
		a.Models = sanitizeLendableModels(a.Models)
		a.Modes = cleanList(a.Modes)
		a.ProxyProviders = cleanList(a.ProxyProviders)
		a.Usage = sanitizeUsageSummary(a.Usage)
		out = append(out, a)
	}
	return out
}

// sanitizeUsageSummary clamps a lender-supplied usage summary to sane values.
func sanitizeUsageSummary(in *protocol.AgentUsageSummary) *protocol.AgentUsageSummary {
	if in == nil {
		return nil
	}
	u := *in
	u.FiveHourPct, u.WeeklyPct = clampPct(u.FiveHourPct), clampPct(u.WeeklyPct)
	u.ReservePct = min(max(u.ReservePct, 0), 100)
	return &u
}

func clampPct(p *float64) *float64 {
	if p == nil || math.IsNaN(*p) {
		return nil
	}
	v := min(max(*p, 0), 100)
	return &v
}

// sanitizeLendableModels keeps at most protocol.MaxLendableAgents models with
// a usable id, cleans their strings and clamps percentages to 0..100.
func sanitizeLendableModels(in []protocol.LendableModel) []protocol.LendableModel {
	var out []protocol.LendableModel
	pct := clampPct
	for _, m := range in {
		if len(out) == protocol.MaxLendableAgents {
			break
		}
		m.ID = cleanField(m.ID)
		if m.ID == "" || strings.HasPrefix(m.ID, "-") || strings.ContainsAny(m.ID, " \t") {
			continue
		}
		m.Group = cleanField(m.Group)
		m.FiveHourPct, m.WeeklyPct = pct(m.FiveHourPct), pct(m.WeeklyPct)
		out = append(out, m)
	}
	return out
}

// cleanList cleans a short list of lender-supplied names.
func cleanList(in []string) []string {
	var out []string
	for _, p := range in {
		if len(out) == protocol.MaxLendableAgents {
			break
		}
		if p = cleanField(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func cleanField(s string) string {
	s = strings.TrimSpace(PlainText(s))
	if utf8.RuneCountInString(s) <= protocol.MaxLendableStringRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:protocol.MaxLendableStringRunes-1]) + "…"
}

// PlainText strips ANSI escape sequences (CSI, OSC and two-byte escapes),
// control characters and bidirectional overrides from untrusted text, leaving
// only printable characters.
func PlainText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	const (
		stNormal = iota
		stEsc
		stCSI
		stOSC
		stOSCEsc
	)
	state := stNormal
	for _, r := range s {
		switch state {
		case stEsc:
			switch r {
			case '[':
				state = stCSI
			case ']':
				state = stOSC
			default:
				state = stNormal
			}
			continue
		case stCSI:
			if r >= 0x40 && r <= 0x7e {
				state = stNormal
			}
			continue
		case stOSC:
			switch r {
			case 0x07:
				state = stNormal
			case 0x1b:
				state = stOSCEsc
			}
			continue
		case stOSCEsc:
			if r == '\\' {
				state = stNormal
			} else {
				state = stOSC
			}
			continue
		}
		if r == 0x1b {
			state = stEsc
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
