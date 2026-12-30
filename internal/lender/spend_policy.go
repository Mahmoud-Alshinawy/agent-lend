package lender

import (
	"fmt"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func verifiedProvider(cfg config.LenderConfig, provider string) bool {
	p := strings.ToLower(provider)
	if p == proxypolicy.OpenCodeConsoleProvider && !isOpenCodeProviderAllowed(cfg.AllowedOpenCodeProviders, p) {
		return false
	}
	_, ok := proxypolicy.DefaultOpenCodeEndpoints[p]
	for name := range cfg.OpenCodeProviderEndpoints {
		if strings.EqualFold(name, p) {
			return false
		}
	}
	return ok && proxypolicy.DefaultUSDModel(p) != ""
}

func financialProblem(agent string, req protocol.LeaseRequest, cfg config.LenderConfig) string {
	if !protocol.UsesUSD(agent, req.Mode) {
		if req.USDVersion != 0 || req.Budget != 0 {
			return "unsupported USD lease mode"
		}
		return ""
	}
	if err := req.ValidateUSD(); err != nil {
		return err.Error()
	}
	if agent == "opencode" && !verifiedProvider(cfg, req.Provider) {
		return "unverified endpoint or unavailable USD pricing"
	}
	if agent == "opencode" && req.Provider == proxypolicy.OpenCodeConsoleProvider && req.Mode != protocol.ModeProxy {
		return "OpenCode Console paid API lending requires proxy mode"
	}
	return ""
}

// Neither global trust nor a per-request cap limits cumulative exposure.
// Every financial request needs a distinct manual decision.
func manualUSD(agent string, req protocol.LeaseRequest) bool {
	return protocol.UsesUSD(agent, req.Mode) || req.MaxUSD > 0
}

func financialPopup(peer, agent string, req protocol.LeaseRequest, dur, timeout time.Duration) platform.ApprovalRequest {
	if agent == "agy" {
		agent = "Antigravity (Gemini Developer API billing)"
	}
	if agent == "opencode" {
		agent = "OpenCode (paid API credits)"
		if req.Mode == protocol.ModeProxy {
			switch req.Provider {
			case proxypolicy.OpenCodeConsoleProvider:
				agent = "OpenCode Console (paid API credits)"
			case "anthropic":
				agent = "OpenCode or Claude Code (paid API credits)"
			case "openai":
				agent = "OpenCode or Codex (paid API credits)"
			}
		}
	}
	mode := "Chat"
	if req.Mode == protocol.ModeProxy {
		mode = "Native proxy"
	}
	text := fmt.Sprintf("Borrower: %s\nAgent: %s\nProvider: %s\nBudget: %s\nDuration: %s\nMode: %s", cleanLabel(peer), agent, proxypolicy.ProviderLabel(req.Provider), req.Budget, dur, mode)
	if req.Provider == "openrouter" {
		text += "\nApprove only for an account without BYOK or paid routing extras."
	}
	if req.Private {
		text += "\nPrivate session"
	}
	return platform.ApprovalRequest{Title: "Incoming borrowing request", Body: text + "\n\nApprove this request?", ApproveLabel: "Approve " + req.Budget.String(), DenyLabel: "Deny", Timeout: timeout}
}

// Select only a priced default that the lender permits. The proxy validates
// every subsequent model independently, including auxiliary calls.
func selectUSDModel(cfg config.LenderConfig, req protocol.LeaseRequest) (string, string) {
	provider := req.Provider
	requested := strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), provider+"/")
	if requested != "" {
		if modelAllowed(cfg.AllowedModels, requested) && proxypolicy.HasUSDModel(provider, requested) {
			return requested, ""
		}
		return "", "requested model is unpriced or disallowed"
	}
	if len(cfg.AllowedModels) > 0 {
		for _, m := range cfg.AllowedModels {
			if isSafeModelName(m) && proxypolicy.HasUSDModel(provider, m) {
				return m, ""
			}
		}
		return "", "no permitted model with verified pricing"
	}
	if m := proxypolicy.DefaultUSDModel(provider); m != "" {
		return m, ""
	}
	return "", proxypolicy.ErrPricing.Error()
}
