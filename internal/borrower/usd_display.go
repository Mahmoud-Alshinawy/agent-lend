package borrower

import (
	"fmt"
	"unicode/utf8"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func USDStatus(provider string, b protocol.Balance) string {
	label := CleanText(proxypolicy.ProviderLabel(provider), 40)
	left := b.Available().String() + " remaining"
	if b.Exhausted() {
		left = "BUDGET EXHAUSTED"
	}
	if b.Reserved > 0 {
		left += fmt.Sprintf(" · %s pending", b.Reserved)
	}
	if b.Uncertain > 0 {
		left += fmt.Sprintf(" · %s uncertain", b.Uncertain)
	}
	return fmt.Sprintf("%s · %s / %s · %s", label, b.Spent(), b.Limit, left)
}

func usdBar(st ProxyStatus, cols int) string {
	if label := st.geminiState(); label != "" {
		return barText(label, cols)
	}
	b := st.Balance
	text := Badge + " · " + st.connection() + USDStatus(st.Provider, b)
	if utf8.RuneCountInString(text) >= cols {
		left := b.Available().String() + " left"
		if b.Exhausted() {
			left = "BUDGET EXHAUSTED"
		}
		left = st.connection() + left
		text = "◈ " + CleanText(proxypolicy.ProviderLabel(st.Provider), 40) + " · " + left
		if st.Agent == "agy" {
			text = Badge + " · Gemini · " + left
		}
		if utf8.RuneCountInString(text) >= cols {
			text = left
			if st.Agent == "agy" {
				text = Badge + " · " + left
			}
		}
	}
	// Approved budgets are whole cents, so dividing before multiplying is exact.
	color := ""
	switch {
	case b.Spent() >= b.Limit/100*95:
		color = "\x1b[31m"
	case b.Spent() >= b.Limit/100*80:
		color = "\x1b[33m"
	}
	return color + barText(text, cols)
}

func USDReport(st ProxyStatus, fresh bool) string {
	b := st.Balance
	text := fmt.Sprintf("\nBorrowed session ended\n\nLender       %s\nProvider     %s\nBudget       %s\nSpent        %s\nRemaining    %s\nAccounting   %s\n", CleanText(st.Lender, 40), CleanText(proxypolicy.ProviderLabel(st.Provider), 40), b.Limit, b.Spent(), b.Available(), b.Source())
	if b.Reserved > 0 || b.Uncertain > 0 {
		text += fmt.Sprintf("Withheld     %s pending, %s uncertain\n", b.Reserved, b.Uncertain)
	}
	switch {
	case !fresh:
		text += "Last known balance. Could not refresh lease status.\n"
	case b.Exhausted():
		text += fmt.Sprintf("Borrowing budget exhausted (%s / %s).\nRequest a new lease to continue.\n", b.Spent(), b.Limit)
	}
	return text
}
