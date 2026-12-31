package proxypolicy

import (
	"net/http"
	"strings"
)

// Credits says whether a subscription can spend paid credits once its plan
// limit is reached.
type Credits uint8

const (
	CreditsUnknown Credits = iota
	CreditsOff
	CreditsOn
	// CreditsInUse means the provider is charging credits right now.
	CreditsInUse
)

// ParseClaudeCredits reads Anthropic's overage headers. They are undocumented.
// Claude Code treats a rejected plan status with an allowed overage status as
// running on credits, and calls an allowed overage status paid usage that
// covers the overflow. That overage-in-use "true" means charged now, and that
// a rejected overage status means credits can't be charged, is inferred from
// their names and Claude Code's list of disabled reasons.
func ParseClaudeCredits(h http.Header) Credits {
	get := func(name string) string {
		return strings.ToLower(strings.TrimSpace(h.Get("Anthropic-Ratelimit-Unified-" + name)))
	}
	if headerTrue(get("Overage-In-Use")) {
		return CreditsInUse
	}
	switch get("Overage-Status") {
	case "allowed", "allowed_warning":
		if get("Status") == "rejected" {
			return CreditsInUse
		}
		return CreditsOn
	case "rejected":
		switch get("Overage-Disabled-Reason") {
		case "fetch_error", "unknown":
			return CreditsUnknown // the provider could not tell either
		}
		return CreditsOff
	}
	return CreditsUnknown
}

// ParseCodexCredits reads the credit headers of a Codex response. ChatGPT
// plans spend credits by themselves once a window is full, so having any is
// the same as having them on.
func ParseCodexCredits(h http.Header) Credits {
	has, unlimited := h.Get("X-Codex-Credits-Has-Credits"), h.Get("X-Codex-Credits-Unlimited")
	if strings.TrimSpace(has) == "" && strings.TrimSpace(unlimited) == "" {
		return CreditsUnknown
	}
	return codexCredits(headerTrue(has), headerTrue(unlimited))
}

func codexCredits(has, unlimited bool) Credits {
	if has || unlimited {
		return CreditsOn
	}
	return CreditsOff
}

// CodexCreditsCharged infers a charge, which Codex does not report: a request
// was served although a window is full and there are credits to pay for it.
func CodexCreditsCharged(c Credits, w Windows, served bool) Credits {
	full := func(w *Window) bool { return w != nil && w.UsedPct >= 100 }
	if c == CreditsOn && served && (full(w.FiveHour) || full(w.SevenDay)) {
		return CreditsInUse
	}
	return c
}

func headerTrue(v string) bool {
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true")
}
