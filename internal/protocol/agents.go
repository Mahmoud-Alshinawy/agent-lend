package protocol

import "time"

// AgentOpenCodeGo is the wire agent for OpenCode Go subscription leases.
const AgentOpenCodeGo = "opencode-go"

// Lendable-agent discovery. A borrower asks which agents the lender can lend
// before it shows its picker, so it never offers something the lender will
// refuse. Lenders that predate this answer agents.list with an
// "unsupported_message" error; borrowers then fall back to the full list.
const (
	MsgAgentsList         MessageType = "agents.list"
	MsgAgentsListResponse MessageType = "agents.list.response"
)

// QuotaKind names how an agent's lease caps are expressed.
type QuotaKind string

const (
	// QuotaPercentWindows: caps are percentages of 5-hour and weekly windows.
	QuotaPercentWindows QuotaKind = "percent_windows"
	// QuotaUSDTokensTurns: caps are a dollar budget, tokens or turns.
	QuotaUSDTokensTurns QuotaKind = "usd_tokens_turns"
)

// Limits a borrower applies to an agents.list reply. The lender is a paired
// peer but its strings are still untrusted terminal input.
const (
	MaxLendableAgents      = 16
	MaxLendableStringRunes = 64
)

// AgentsListRequest asks which agents the lender can lend right now.
type AgentsListRequest struct{}

// LendableAgent describes one agent the lender knows about. New per-agent
// capabilities (such as the modes an agent can be lent in) go here as
// optional fields, so older borrowers keep working.
type LendableAgent struct {
	USDVersion int       `json:"usd_version,omitempty"`
	Name       string    `json:"name"`
	Available  bool      `json:"available"`
	Reason     string    `json:"reason,omitempty"`
	QuotaKind  QuotaKind `json:"quota_kind,omitempty"`
	// CodexFiveHour means the lender recently observed a Codex 5h window.
	// A false value includes older lenders and accounts without readings.
	CodexFiveHour bool `json:"codex_five_hour,omitempty"`
	// Experimental marks agents that need allow_experimental_agents.
	Experimental bool `json:"experimental,omitempty"`
	// Providers lists, for OpenCode, the integrations the lender both allows
	// and holds an API key for. Names only, never credentials.
	Providers []string `json:"providers,omitempty"`
	// Modes lists how the agent can be lent (ModeProxy, ModeChat). Empty
	// means chat only: the lender predates proxy mode.
	Modes []string `json:"modes,omitempty"`
	// ProxyVersion is the lender's StreamAPI contract version when Modes
	// includes ModeProxy.
	ProxyVersion int `json:"proxy_version,omitempty"`
	// ProxyProviders lists, for OpenCode, the Providers that also have a
	// proxy endpoint (built in or in opencode_provider_endpoints).
	ProxyProviders []string `json:"proxy_providers,omitempty"`
	// Models lists, for agents whose quota depends on the model (agy), the
	// models whose quota group still has room, most headroom first. The first
	// entry is the default. Absent when the lender can't tell.
	Models []LendableModel `json:"models,omitempty"`
	// Usage is the lender account's live subscription window usage for this
	// agent. Absent when the lender turned share_usage_summary off, the agent
	// is unavailable, or the lender predates usage sharing.
	Usage *AgentUsageSummary `json:"usage,omitempty"`
}

// AgentUsageSummary is a lender's latest known subscription usage for one
// agent. A nil percentage means that window has no fresh reading.
type AgentUsageSummary struct {
	FiveHourPct      *float64   `json:"five_hour_pct,omitempty"`
	FiveHourResetsAt *time.Time `json:"five_hour_resets_at,omitempty"`
	WeeklyPct        *float64   `json:"weekly_pct,omitempty"`
	WeeklyResetsAt   *time.Time `json:"weekly_resets_at,omitempty"`
	ReservePct       int        `json:"reserve_pct,omitempty"`
	ObservedAt       *time.Time `json:"observed_at,omitempty"`
}

// LendableModel is one model an agent can be lent with, and the current
// usage of the quota group it draws on.
type LendableModel struct {
	ID    string `json:"id"`
	Group string `json:"group,omitempty"`
	// FiveHourPct and WeeklyPct are the group's used percentages; nil when
	// the window has no reading.
	FiveHourPct *float64 `json:"five_hour_pct,omitempty"`
	WeeklyPct   *float64 `json:"weekly_pct,omitempty"`
}

// AgentsListResponse answers AgentsListRequest.
type AgentsListResponse struct {
	Agents []LendableAgent `json:"agents"`
}
