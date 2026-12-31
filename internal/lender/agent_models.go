package lender

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

// isSafeModelName rejects leading dashes, whitespace, control characters and
// unexpected punctuation: model names come from borrowers and end up in
// upstream requests, dialogs and logs.
func isSafeModelName(model string) bool {
	if model == "" || len(model) > 128 || strings.HasPrefix(model, "-") {
		return false
	}
	for _, r := range model {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-', r == ':', r == '/', r == '@':
		default:
			return false
		}
	}
	return true
}

// modelAllowed reports whether model is a safe name the allow-list (empty
// means any) permits.
func modelAllowed(allowed []string, model string) bool {
	model = strings.TrimSpace(model)
	if !isSafeModelName(model) {
		return false
	}
	if len(allowed) == 0 {
		return true
	}
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimSpace(a), model) {
			return true
		}
	}
	return false
}

// oneLine drops everything from s that is not visible text.
func oneLine(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		if unicode.IsSpace(r) {
			return ' '
		}
		return -1
	}, s))
}

// cleanLabel keeps a lender-side label printable and short.
func cleanLabel(s string) string {
	s = oneLine(s)
	if utf8.RuneCountInString(s) > protocol.MaxLendableStringRunes {
		s = string([]rune(s)[:protocol.MaxLendableStringRunes])
	}
	return s
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Back off to a valid UTF-8 rune boundary.
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}
