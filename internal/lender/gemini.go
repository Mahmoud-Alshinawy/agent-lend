package lender

import (
	"errors"
	"time"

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
	if _, err := proxypolicy.GeminiReserve(proxypolicy.GeminiLite, time.Now()); err != nil {
		return false
	}
	_, err := paths.GeminiKey()
	return err == nil
}

func withGemini(list []AgentAvailability, paths config.Paths, cfg config.LenderConfig) []AgentAvailability {
	if !geminiAvailable(paths, cfg) {
		return list
	}
	var a *AgentAvailability
	for i := range list {
		if list[i].Name == "agy" {
			a = &list[i]
			break
		}
	}
	if a == nil {
		list = append(list, AgentAvailability{})
		a = &list[len(list)-1]
		a.Name = "agy"
	}
	if !a.Available {
		a.Reason = ""
		a.Detail = ""
		a.Fixes = nil
		a.QuotaKind = protocol.QuotaUSDTokensTurns
	}
	a.Available = true
	a.Experimental = false
	a.Modes = append([]string{protocol.ModeProxy}, a.Modes...)
	a.ProxyVersion = protocol.ProxyProtocolVersion
	a.USDVersion = protocol.USDVersion
	a.ProxyProviders = []string{"gemini"}
	return list
}

func (d *Server) geminiLease(req protocol.LeaseRequest) error {
	if req.Provider != "gemini" || !geminiAvailable(d.paths, d.cfg) {
		return errors.New("Gemini Developer API lending unavailable or Flash Lite not permitted")
	}
	if !modelAllowed(d.cfg.AllowedModels, req.RequestedModel) {
		return errors.New("Gemini model not allowed by the lender")
	}
	return proxypolicy.CheckGeminiBudget(req.RequestedModel, req.Budget, time.Now())
}
