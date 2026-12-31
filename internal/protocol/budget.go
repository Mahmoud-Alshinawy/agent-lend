package protocol

import (
	"errors"
	"strings"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const USDVersion = 1

// UsesUSD reports whether a lease of agent is budgeted in dollars. Mode
// matters only for records of leases from the time of chat mode.
func UsesUSD(agent, mode string) bool {
	return strings.EqualFold(strings.TrimSpace(agent), "opencode") || (mode == ModeProxy && strings.EqualFold(strings.TrimSpace(agent), "agy"))
}

func (r LeaseRequest) ValidateUSD() error {
	if strings.EqualFold(strings.TrimSpace(r.Agent), AgentOpenCodeGo) || strings.EqualFold(strings.TrimSpace(r.Provider), proxypolicy.OpenCodeGoProvider) {
		return errors.New("OpenCode Go uses subscription quota and does not accept a USD budget")
	}
	if r.USDVersion != USDVersion {
		return errors.New("USD enforcement requires updated lender and borrower versions")
	}
	if r.Budget < proxypolicy.Cent || r.Budget%proxypolicy.Cent != 0 || r.MaxUSD != r.Budget.Float64() {
		return errors.New("invalid USD budget: minimum $0.01, whole cents required")
	}
	if r.MaxTokens != 0 || r.MaxTurns != 0 || r.WeeklyPct != 0 || r.FiveHourPct != 0 || r.AllowRollover {
		return errors.New("USD leases cannot use percentage, token, turn or rollover caps")
	}
	if r.Mode != ModeProxy {
		return errors.New("unknown USD lease mode")
	}
	return nil
}

// Balance is also the durable snapshot. Reserved is backed by individual
// lender-side holds, which become uncertain on an unclean shutdown.
type Balance struct {
	Version    int             `json:"version"`
	Sequence   uint64          `json:"sequence"`
	Limit      proxypolicy.USD `json:"limit"`
	Confirmed  proxypolicy.USD `json:"confirmed"`
	Calculated proxypolicy.USD `json:"calculated"`
	Reserved   proxypolicy.USD `json:"reserved"`
	Uncertain  proxypolicy.USD `json:"uncertain"`
}

func (b Balance) Spent() proxypolicy.USD { return b.Confirmed + b.Calculated }
func (b Balance) Available() proxypolicy.USD {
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
