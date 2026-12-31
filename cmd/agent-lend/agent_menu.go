package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/protocol"
)

// lendableTimeout bounds the agents.list call. The lender's first answer
// after it starts waits for agent detection (up to 20s).
const lendableTimeout = 30 * time.Second

// lendableAgents is the lender's sanitized answer to agents.list. nil means
// the lender is too old to say: every agent is offered and the lender
// decides at approval time, as before.
type lendableAgents []protocol.LendableAgent

// knownAgents is what the picker offers when the lender can't say.
var knownAgents = []string{"claude", "codex", "opencode", "agy"}

type lendableSource interface {
	LendableAgents(ctx context.Context) ([]protocol.LendableAgent, error)
}

// fetchLendable asks the lender what it can lend. If the lender can't answer
// it warns and returns nil, falling back to offering every agent.
func (a *app) fetchLendable(ctx context.Context, src lendableSource, lenderName string) (lendableAgents, error) {
	cctx, cancel := context.WithTimeout(ctx, lendableTimeout)
	defer cancel()
	list, err := src.LendableAgents(cctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		fmt.Fprintf(a.err, "Couldn't get %s's list of lendable agents (%v); offering every agent.\n", sanitizeMenuText(lenderName), err)
		return nil, nil
	}
	if list == nil {
		return nil, nil
	}
	return lendableAgents(list), nil
}

func (l lendableAgents) find(name string) (protocol.LendableAgent, bool) {
	name = canonicalAgent(name)
	for _, ag := range l {
		if canonicalAgent(ag.Name) == name {
			return ag, true
		}
	}
	return protocol.LendableAgent{}, false
}

func (l lendableAgents) anyAvailable() bool {
	for _, ag := range l {
		if ag.Available {
			return true
		}
	}
	return false
}

// nothingToLend is the one-line error for a lender that can lend nothing.
func (l lendableAgents) nothingToLend(lenderName string) error {
	parts := make([]string, 0, len(l))
	for _, ag := range l {
		parts = append(parts, ag.Name+": "+ag.Reason)
	}
	msg := fmt.Sprintf("%s has no agents to lend right now", sanitizeMenuText(lenderName))
	if len(parts) > 0 {
		msg += " (" + strings.Join(parts, "; ") + ")"
	}
	return errors.New(msg)
}

// check reports why agent (and, for OpenCode, provider) can't be borrowed,
// with the same wording the picker shows. A nil list accepts anything.
func (l lendableAgents) check(agent, provider string) error {
	if l == nil {
		return nil
	}
	name := canonicalAgent(agent)
	ag, ok := l.find(name)
	if !ok {
		return fmt.Errorf("%s: lender doesn't offer this agent", sanitizeMenuText(name))
	}
	if !ag.Available {
		return fmt.Errorf("%s: %s", ag.Name, ag.Reason)
	}
	provider = canonicalProvider(provider)
	if ag.Name == "opencode" && provider != "" && matchProvider(ag.Providers, provider) == "" {
		return fmt.Errorf("opencode: lender hasn't shared provider %q (shared: %s)", sanitizeMenuText(provider), strings.Join(ag.Providers, ", "))
	}
	return nil
}

func matchProvider(providers []string, want string) string {
	for _, p := range providers {
		if strings.EqualFold(p, strings.TrimSpace(want)) {
			return p
		}
	}
	return ""
}

// agentLabel is how the picker shows one agent.
func agentLabel(ag protocol.LendableAgent) string {
	if !ag.Available {
		return ag.Name + ": " + ag.Reason
	}
	if ag.Name == "agy" {
		return "Antigravity · Gemini Developer API"
	}
	return ag.Name
}

// pickAgent asks which agent to borrow, offering only lendable ones.
func (a *app) pickAgent(req *protocol.LeaseRequest, lendable lendableAgents) error {
	if lendable == nil {
		idx, err := a.pick("Agent:", "Pick an agent", knownAgents, 0)
		if err != nil {
			return err
		}
		req.Agent = knownAgents[idx]
		return nil
	}
	labels := make([]string, len(lendable))
	disabled := make([]bool, len(lendable))
	def := -1
	for i, ag := range lendable {
		labels[i] = agentLabel(ag)
		disabled[i] = !ag.Available
		if def < 0 && ag.Available {
			def = i
		}
	}
	if def < 0 {
		return lendable.nothingToLend("the lender")
	}
	idx, err := a.pickSome("Agent:", "Pick an agent", labels, disabled, def)
	if err != nil {
		return err
	}
	req.Agent = lendable[idx].Name
	return nil
}

// pickOpenCodeProvider asks which of the lender's shared OpenCode providers
// to use. Lenders too old to list them get a free-text answer, as before.
func (a *app) pickOpenCodeProvider(req *protocol.LeaseRequest, lendable lendableAgents) error {
	if ag, ok := lendable.find("opencode"); ok && lendable != nil {
		if len(ag.Providers) == 0 {
			return errors.New("opencode: " + reasonOr(ag.Reason, "lender hasn't shared any API keys"))
		}
		labels := make([]string, len(ag.Providers))
		for i, p := range ag.Providers {
			labels[i] = borrowProviderLabel(p)
		}
		idx, err := a.pick("OpenCode provider:", "Pick a provider", labels, 0)
		if err != nil {
			return err
		}
		req.Provider = ag.Providers[idx]
		return nil
	}
	prov, err := a.prompt("OpenCode provider (e.g. openrouter/anthropic)", "")
	if err != nil {
		return err
	}
	if strings.EqualFold(prov, "q") || strings.EqualFold(prov, "cancel") {
		return errPickCancelled
	}
	req.Provider = strings.TrimSpace(prov)
	return nil
}

func reasonOr(reason, fallback string) string {
	if reason == "" {
		return fallback
	}
	return reason
}

// borrowCatalog is the lender's list with what can't be borrowed marked so.
func (a *app) borrowCatalog(ctx context.Context, src lendableSource, lenderName string) (lendableAgents, error) {
	lendable, err := a.fetchLendable(ctx, src, lenderName)
	if err != nil {
		return nil, err
	}
	if lendable != nil {
		lendable = append(lendableAgents{}, lendable...)
	}
	requireGeminiKey(lendable)
	for i := range lendable {
		ag := &lendable[i]
		if ag.Name == "opencode" {
			ag.Providers = slices.DeleteFunc(slices.Clone(ag.Providers), isOpenCodeGo)
			ag.ProxyProviders = slices.DeleteFunc(slices.Clone(ag.ProxyProviders), isOpenCodeGo)
		}
		if ag.Available && len(ag.Modes) > 0 && ag.Name != "agy" && !containsFold(ag.Modes, protocol.ModeProxy) {
			ag.Available = false
			ag.Reason = "lender offers only chat mode, which was removed"
		}
	}
	orderGeminiPicker(lendable)
	return lendable, nil
}

// prepareLeaseFromList checks the request against what the lender can lend
// and, when interactive, walks the user through the picker. Everything here
// happens before the approval request, so the borrower never waits on a
// lease the lender would refuse.
func (a *app) prepareLeaseFromList(lenderName string, req *protocol.LeaseRequest, agentSpecified, interactive bool, lendable lendableAgents) (lendableAgents, error) {
	if lendable != nil && !lendable.anyAvailable() {
		return nil, lendable.nothingToLend(lenderName)
	}
	if agentSpecified {
		if err := lendable.check(req.Agent, req.Provider); err != nil {
			return nil, err
		}
	}
	if interactive && !agentSpecified {
		if err := a.pickAgent(req, lendable); err != nil {
			return nil, err
		}
		agentSpecified = true
	}
	if protocol.UsesUSD(req.Agent, req.Mode) {
		ag, ok := lendable.find(req.Agent)
		if !ok || ag.USDVersion != protocol.USDVersion {
			return nil, errors.New("updated lender with USD budget enforcement required")
		}
		req.USDVersion = protocol.USDVersion
		if req.Agent == "agy" {
			if err := prepareGeminiProvider(req); err != nil {
				return nil, err
			}
			fmt.Fprintln(a.err, "Antigravity · Gemini Developer API billing (paid by the lender)")
		}
		fmt.Fprintln(a.err, "Warning: A low balance can shorten replies or block new requests even when some money remains.")
		if req.Agent == "opencode" {
			for i := range lendable {
				if lendable[i].Name == req.Agent {
					lendable[i].Providers = ag.ProxyProviders
				}
			}
		}
	}
	if interactive {
		if err := a.pickLeaseRequestFrom(req, agentSpecified, lendable); err != nil {
			return nil, err
		}
	}
	if err := lendable.check(req.Agent, req.Provider); err != nil {
		return nil, err
	}
	if ag, ok := lendable.find(req.Agent); ok && ag.Name == "opencode" {
		if req.Provider == "" {
			return nil, errors.New("opencode: pass --provider (shared: " + strings.Join(ag.Providers, ", ") + ")")
		}
		req.Provider = matchProvider(ag.Providers, req.Provider)
	}
	if protocol.UsesUSD(req.Agent, req.Mode) {
		if req.Budget == 0 {
			return nil, errors.New(missingUSD)
		}
		if err := req.ValidateUSD(); err != nil {
			return nil, err
		}
	}
	return lendable, nil
}
