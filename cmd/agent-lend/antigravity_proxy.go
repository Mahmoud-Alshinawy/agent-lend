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

// requireGeminiKey hides agy on lenders that can't meter it. An older lender
// lists it for the subscription chat that was removed.
func requireGeminiKey(list lendableAgents) {
	for i := range list {
		ag := &list[i]
		if ag.Name != "agy" {
			continue
		}
		ag.QuotaKind = protocol.QuotaUSDTokensTurns
		if ag.Available && (!containsFold(ag.Modes, protocol.ModeProxy) || ag.USDVersion != protocol.USDVersion || !containsFold(ag.ProxyProviders, "gemini")) {
			ag.Available = false
			ag.Reason = "lender hasn't shared a Gemini API key"
		}
	}
}

// Keep older lenders' menu order. When agy can be lent, put the two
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
