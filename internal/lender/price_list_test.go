package lender

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// An outdated price list names itself instead of a missing provider.
func TestExpiredPricesSayToUpdate(t *testing.T) {
	cfg := config.DefaultLenderConfig()
	cfg.AllowedOpenCodeProviders = []string{"anthropic"}
	req := protocol.LeaseRequest{Provider: "anthropic", Mode: protocol.ModeProxy, MaxUSD: 2, Budget: 2 * proxypolicy.Dollar, USDVersion: protocol.USDVersion, MaxHours: 1}
	entry := func() protocol.LendableAgent {
		a := protocol.LendableAgent{Name: "opencode", Available: true, Providers: []string{"anthropic"}}
		setLendModes(&a, cfg)
		return a
	}
	if p := financialProblem("opencode", req, cfg); p != "" || !entry().Available {
		t.Fatalf("current prices: %q %+v", p, entry())
	}
	file := filepath.Join(t.TempDir(), "prices.json")
	if err := os.WriteFile(file, []byte(`{"reviewed":"2020-01-01","models":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_LEND_USD_PRICING", file)
	for _, got := range []string{financialProblem("opencode", req, cfg), entry().Reason} {
		if !strings.Contains(got, "update agent-lend on the lender") {
			t.Errorf("reason %q", got)
		}
	}
}
