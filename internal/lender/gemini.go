package lender

import (
	"errors"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// Agy's native provider uses Flash Lite for background work regardless of
// the primary selection. Require a priced, permitted route for both.
func geminiAvailable(paths config.Paths, cfg config.LenderConfig) bool {
	if !modelAllowed(cfg.AllowedModels, proxypolicy.GeminiLite) {
		return false
	}
	if _, err := proxypolicy.GeminiReserve(proxypolicy.GeminiLite, proxypolicy.PriceClock()); err != nil {
		return false
	}
	_, err := paths.GeminiKey()
	return err == nil
}

// antigravityAvailability describes agy, which is lent only through the
// lender's own Gemini API key. Its subscription login was lendable in chat
// mode, so borrowers are told what replaced it.
func antigravityAvailability(paths config.Paths, cfg config.LenderConfig) AgentAvailability {
	a := AgentAvailability{LendableAgent: protocol.LendableAgent{Name: "agy", QuotaKind: protocol.QuotaUSDTokensTurns}}
	if geminiAvailable(paths, cfg) {
		a.Available = true
		a.Modes = []string{protocol.ModeProxy}
		a.ProxyVersion = protocol.ProxyProtocolVersion
		a.USDVersion = protocol.USDVersion
		a.ProxyProviders = []string{"gemini"}
		return a
	}
	if _, err := paths.GeminiKey(); err == nil {
		if problem := proxypolicy.PriceListProblem("gemini"); problem != "" {
			a.Reason = problem
			return a
		}
		a.Reason = "lender doesn't allow " + proxypolicy.GeminiLite
		a.Detail = "Antigravity also calls " + proxypolicy.GeminiLite + " in the background, so allowed_models must permit it"
		return a
	}
	a.Reason = reasonNoGeminiKey
	a.Detail = "Antigravity subscriptions can't be lent since chat mode was removed; a Gemini API key can"
	a.Fixes = []string{"agent-lend config gemini"}
	return a
}

func (d *Server) geminiLease(req protocol.LeaseRequest) error {
	if req.Provider != "gemini" || !geminiAvailable(d.paths, d.cfg) {
		return errors.New("Gemini Developer API lending unavailable or Flash Lite not permitted")
	}
	if !modelAllowed(d.cfg.AllowedModels, req.RequestedModel) {
		return errors.New("Gemini model not allowed by the lender")
	}
	return proxypolicy.CheckGeminiBudget(req.RequestedModel, req.Budget, proxypolicy.PriceClock())
}
