package protocol

import (
	"errors"
	"strings"

	"github.com/agent-lend/agent-lend/internal/apiproxy"
)

const USDVersion = 1

// UsesUSD selects financial admission independently of the agent's other modes.
func UsesUSD(agent, mode string) bool {
	return strings.EqualFold(strings.TrimSpace(agent), "opencode") || (mode == ModeProxy && strings.EqualFold(strings.TrimSpace(agent), "agy"))
}

func (r LeaseRequest) ValidateUSD() error {
	if strings.EqualFold(strings.TrimSpace(r.Agent), AgentOpenCodeGo) || strings.EqualFold(strings.TrimSpace(r.Provider), apiproxy.OpenCodeGoProvider) {
		return errors.New("OpenCode Go uses subscription quota and does not accept a USD budget")
	}
	if r.USDVersion != USDVersion {
		return errors.New("USD enforcement requires updated lender and borrower versions")
	}
	if r.Budget < apiproxy.Cent || r.Budget%apiproxy.Cent != 0 || r.MaxUSD != r.Budget.Float64() {
		return errors.New("invalid USD budget: minimum $0.01, whole cents required")
	}
	if r.MaxTokens != 0 || r.MaxTurns != 0 || r.WeeklyPct != 0 || r.FiveHourPct != 0 || r.AllowRollover {
		return errors.New("USD leases cannot use percentage, token, turn or rollover caps")
	}
	if r.Mode != "" && r.Mode != ModeChat && r.Mode != ModeProxy {
		return errors.New("unknown USD lease mode")
	}
	return nil
}

// Balance is also the durable snapshot. Reserved is backed by individual
// lender-side holds, which become uncertain on an unclean shutdown.
type Balance struct {
	Version    int          `json:"version"`
	Sequence   uint64       `json:"sequence"`
	Limit      apiproxy.USD `json:"limit"`
	Confirmed  apiproxy.USD `json:"confirmed"`
	Calculated apiproxy.USD `json:"calculated"`
	Reserved   apiproxy.USD `json:"reserved"`
	Uncertain  apiproxy.USD `json:"uncertain"`
}

func (b Balance) Spent() apiproxy.USD { return b.Confirmed + b.Calculated }
func (b Balance) Available() apiproxy.USD {
	if b.Spent() >= b.Limit {
		return 0
	}
	return max(0, b.Limit-b.Spent()-b.Reserved-b.Uncertain)
}

func (b Balance) Exhausted() bool { return b.Limit > 0 && b.Spent() >= b.Limit }
func (b Balance) Source() string {
	if b.Confirmed > 0 && b.Calculated > 0 {
		return "provider-confirmed and calculated"
	}
	if b.Confirmed > 0 {
		return "provider-confirmed"
	}
	if b.Calculated > 0 {
		return "calculated"
	}
	return "no settled charges"
}
