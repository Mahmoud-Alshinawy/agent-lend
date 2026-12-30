package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func (a *app) prepareAgyProxy(ctx context.Context, req *protocol.LeaseRequest, args []string) error {
	if err := borrower.CheckAgy(ctx); err != nil {
		return err
	}
	native, _, err := borrower.AgyArgs(req.RequestedModel, args)
	if err != nil {
		return err
	}
	model, _, err := borrower.AgyModel(native)
	if err != nil {
		return err
	}
	req.RequestedModel = model
	if err := proxypolicy.CheckGeminiBudget(model, req.Budget, time.Now()); err != nil {
		return err
	}
	fmt.Fprintf(a.err, "Model %s · %s budget including background calls\n", model, req.Budget)
	return nil
}

// Never use the subscription catalog to select a model for a paid lease,
// or offer chat just because the lender has a Gemini key.
func agyMode(list lendableAgents, mode string) {
	for i := range list {
		ag := &list[i]
		if ag.Name != "agy" {
			continue
		}
		if mode == protocol.ModeProxy {
			ag.Models = nil
			ag.QuotaKind = protocol.QuotaUSDTokensTurns
			if !containsFold(ag.Modes, protocol.ModeProxy) || ag.USDVersion != protocol.USDVersion || !containsFold(ag.ProxyProviders, "gemini") {
				ag.Available = false
				ag.Reason = "native Gemini API lending unavailable; update the lender or use explicit --chat"
			}
		} else {
			ag.Experimental = true
			if len(ag.Modes) > 0 && !containsFold(ag.Modes, protocol.ModeChat) {
				ag.Available = false
				ag.Reason = "experimental Antigravity chat unavailable"
			}
		}
	}
}

// Keep older lenders' menu order. In native Gemini mode put the two
// dollar-billed agents after the subscription agents.
func orderGeminiPicker(list lendableAgents) {
	if ag, ok := list.find("agy"); !ok || !ag.Available || ag.USDVersion != protocol.USDVersion {
		return
	}
	rank := map[string]int{"claude": 1, "codex": 2, "agy": 3, "opencode": 4}
	slices.SortStableFunc(list, func(a, b protocol.LendableAgent) int { return rank[a.Name] - rank[b.Name] })
}

func prepareGeminiProvider(req *protocol.LeaseRequest) error {
	if req.Provider != "" && req.Provider != "gemini" {
		return errors.New("native Antigravity requires the Gemini Developer API")
	}
	req.Provider = "gemini"
	return nil
}
