package protocol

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
	Name      string    `json:"name"`
	Available bool      `json:"available"`
	Reason    string    `json:"reason,omitempty"`
	QuotaKind QuotaKind `json:"quota_kind,omitempty"`
	// Experimental marks agents that need allow_experimental_agents.
	Experimental bool `json:"experimental,omitempty"`
	// Providers lists, for OpenCode, the integrations the lender both allows
	// and holds an API key for. Names only, never credentials.
	Providers []string `json:"providers,omitempty"`
}

// AgentsListResponse answers AgentsListRequest.
type AgentsListResponse struct {
	Agents []LendableAgent `json:"agents"`
}
