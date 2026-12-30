package borrower

import (
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestUSDBarAndTitle(t *testing.T) {
	board := NewStatusBoard("friend", "opencode")
	for i, tc := range []struct {
		spent       proxypolicy.USD
		color, left string
	}{{127, "", "$3.73 remaining"}, {400, "\x1b[33m", "$1.00 remaining"}, {475, "\x1b[31m", "$0.25 remaining"}, {500, "\x1b[31m", "BUDGET EXHAUSTED"}} {
		st := protocol.LeaseStatus{Provider: "deepseek", Mode: "proxy",
			Balance: protocol.Balance{Version: 1, Sequence: uint64(i + 1), Limit: 5 * proxypolicy.Dollar, Calculated: tc.spent * proxypolicy.Cent}}
		board.ApplyLeaseStatus(st)
		got := board.Get()
		if !strings.Contains(FormatStatusLine(got, time.Now()), tc.left) || !strings.Contains(FormatTitle(got, ""), tc.left) || !strings.HasPrefix(usdBar(got, 90), tc.color) || !strings.Contains(usdBar(got, 34), "DeepSeek") {
			t.Fatal(usdBar(got, 90))
		}
	}
	if !strings.Contains(USDReport(board.Get(), true), "Request a new lease") {
		t.Fatal("missing exhaustion")
	}
}

func TestUSDStandaloneOnly(t *testing.T) {
	for _, args := range [][]string{{"--server", "http://localhost"}, {"run", "--server=x"}, {"--attach=http://server"}, {"attach", "x"}, {"--no-standalone"}, {"--standalone=false"}, {"--standalone", "false"}, {"--standalone=0"}, {"-server=x"}} {
		if ValidateOpenCodeArgs(args) == nil {
			t.Error(args)
		}
	}
	for _, args := range [][]string{{"run", "--standalone", "hello"}, {"--standalone=true"}, {"run", "--", "--server"}} {
		if err := ValidateOpenCodeArgs(args); err != nil {
			t.Error(args, err)
		}
	}
	for _, raw := range []string{"null", `{"enabled_providers":["openai","anthropic"]}`} {
		got, err := mergeOpenCodeConfig(raw, map[string]any{"enabled_providers": []string{"deepseek"}})
		if err != nil || got != `{"enabled_providers":["deepseek"]}` {
			t.Fatal(got, err)
		}
	}
}
