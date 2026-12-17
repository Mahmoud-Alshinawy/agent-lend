package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agent-lend/agent-lend/internal/apiproxy"
	"github.com/agent-lend/agent-lend/internal/client"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

type borrowSource string

const (
	sourceSubscription borrowSource = "subscription"
	sourceAPIKey       borrowSource = "api-key"
	openCodeGo                      = apiproxy.OpenCodeGoProvider
)

func parseBorrowSource(agent, mode, provider, raw string, explicit bool) (borrowSource, error) {
	source := borrowSource(strings.ToLower(strings.TrimSpace(raw)))
	if !explicit && agent == "opencode" && isOpenCodeGo(provider) {
		source = sourceSubscription
	}
	if !explicit && source == "" {
		return "", nil
	}
	if mode != protocol.ModeProxy || agent == "agy" {
		return "", usagef("source selection requires native Claude, Codex or OpenCode (without --chat or a positional prompt)")
	}
	switch source {
	case sourceSubscription, sourceAPIKey:
	default:
		return "", usagef("--source must be subscription or api-key")
	}
	wireAgent, wantProvider := source.route(agent)
	switch {
	case wireAgent == openCodeGo && provider != "" && !isOpenCodeGo(provider):
		return "", usagef("the OpenCode subscription uses provider opencode-go")
	case agent == "opencode" && source == sourceAPIKey && isOpenCodeGo(provider):
		return "", usagef("OpenCode Go uses --source subscription and percentage caps")
	case agent != "opencode" && provider != "" && !strings.EqualFold(provider, wantProvider):
		return "", usagef("--provider %q cannot be used for %s with --source %s", provider, agent, source)
	}
	return source, nil
}

func isOpenCodeGo(provider string) bool {
	return strings.EqualFold(provider, openCodeGo) || strings.EqualFold(provider, "go")
}

func isOpenCodeZen(provider string) bool {
	switch strings.ToLower(provider) {
	case apiproxy.OpenCodeConsoleProvider, "opencode-zen", "zen":
		return true
	default:
		return false
	}
}

func canonicalProvider(provider string) string {
	p := strings.TrimSpace(provider)
	switch {
	case p == "":
		return ""
	case isOpenCodeZen(p):
		return apiproxy.OpenCodeConsoleProvider
	case isOpenCodeGo(p):
		return apiproxy.OpenCodeGoProvider
	default:
		return p
	}
}

func defaultBorrowSource(agent string) borrowSource {
	if agent == "opencode" || agent == "agy" {
		return sourceAPIKey
	}
	return sourceSubscription
}

// route maps the local CLI to the lender's agent and any fixed provider.
func (s borrowSource) route(agent string) (wireAgent, provider string) {
	switch {
	case s == sourceAPIKey && agent == "claude":
		return "opencode", "anthropic"
	case s == sourceAPIKey && agent == "codex":
		return "opencode", "openai"
	case s == sourceSubscription && agent == "opencode":
		return openCodeGo, openCodeGo
	default:
		return agent, ""
	}
}

func borrowProviderLabel(provider string) string {
	switch {
	case isOpenCodeZen(provider):
		return "OpenCode Console (Zen) pay-as-you-go"
	case provider == openCodeGo:
		return "OpenCode Go"
	default:
		return apiproxy.ProviderLabel(provider)
	}
}

func (s borrowSource) unavailable(list lendableAgents, agent string) string {
	wire, provider := s.route(agent)
	ag, ok := list.find(wire)
	if !ok {
		if wire == openCodeGo {
			return "5-hour and weekly quota telemetry unavailable"
		}
		return "lender does not advertise this source"
	}
	if !ag.Available {
		return reasonOr(ag.Reason, "lender has not enabled this source")
	}
	if !containsFold(ag.Modes, protocol.ModeProxy) {
		return "lender does not advertise native proxy support"
	}
	if wire == openCodeGo && !containsFold(ag.ProxyProviders, openCodeGo) {
		return "5-hour and weekly quota telemetry unavailable"
	}
	if s == sourceAPIKey {
		if ag.USDVersion != protocol.USDVersion {
			return "lender lacks USD budget enforcement"
		}
		if provider != "" && !containsFold(ag.ProxyProviders, provider) {
			return "lender has not shared a verified " + borrowProviderLabel(provider) + " API key"
		}
		if len(ag.ProxyProviders) == 0 {
			return "lender has not shared any metered API key for native borrowing"
		}
	}
	return ""
}

func (a *app) pickBorrowSource(list lendableAgents, agent string) (borrowSource, error) {
	labels := []string{"Subscription (% of account quota)", "Metered API key (USD budget)"}
	switch agent {
	case "claude":
		labels[0] = "Claude subscription (% of account quota)"
		labels[1] = "Anthropic API key (USD budget)"
	case "codex":
		labels[0] = "Codex subscription (% of account quota)"
		labels[1] = "OpenAI API key (USD budget)"
	case "opencode":
		labels[0] = "OpenCode Go (5-hour and weekly quota)"
		if ag, _ := list.find(agent); slices.ContainsFunc(ag.ProxyProviders, isOpenCodeZen) {
			labels[1] = "Metered API key (USD, includes Console / Zen)"
		}
	}
	sources := []borrowSource{sourceSubscription, sourceAPIKey}
	disabled := make([]bool, len(sources))
	def := -1
	for i, source := range sources {
		if why := source.unavailable(list, agent); why != "" {
			labels[i] += " — " + why
			disabled[i] = true
		} else if def < 0 || source == defaultBorrowSource(agent) {
			def = i
		}
	}
	if def < 0 {
		return "", errors.New(sanitizeMenuText("No borrowing source available for " + agent + " (" + strings.Join(labels, ". ") + ")"))
	}
	idx, err := a.pickSome("Borrowing source", "Pick a source", labels, disabled, def)
	if err != nil {
		return "", err
	}
	return sources[idx], nil
}

// nativeAgentMenu combines the separate wire entries under each local CLI.
func nativeAgentMenu(list lendableAgents) lendableAgents {
	if list == nil {
		return nil
	}
	menu := make(lendableAgents, 0, len(knownAgents))
	for _, name := range knownAgents {
		ag, ok := list.find(name)
		if name == "agy" {
			if ok {
				menu = append(menu, ag)
			}
			continue
		}
		ag.Name = name
		sub := sourceSubscription.unavailable(list, name)
		api := sourceAPIKey.unavailable(list, name)
		ag.Available = sub == "" || api == ""
		ag.Reason = "Subscription: " + sub + ". API key: " + api
		menu = append(menu, ag)
	}
	return menu
}

func (a *app) prepareProxyRequest(ctx context.Context, src lendableSource, peer string, r proxyRun) (string, protocol.LeaseRequest, error) {
	req := r.req
	req.Mode = protocol.ModeProxy
	list, err := a.borrowCatalog(ctx, src, peer, req.Mode)
	if err != nil {
		return "", req, err
	}
	if r.interactive && !r.agentSpecified {
		menu := slices.DeleteFunc(slices.Clone(list), func(ag protocol.LendableAgent) bool { return ag.Name == openCodeGo })
		if r.pickSource {
			menu = nativeAgentMenu(list)
		}
		if err := a.pickAgent(&req, menu); err != nil {
			return "", req, err
		}
	}
	agent := canonicalAgent(req.Agent)
	if !proxyCapable(agent) {
		return "", req, errors.New("agent does not support native proxy mode")
	}
	source := r.source
	if r.pickSource && agent != "agy" {
		source, err = a.pickBorrowSource(list, agent)
		if err != nil {
			return "", req, err
		}
	}
	if source != "" {
		if why := source.unavailable(list, agent); why != "" {
			return "", req, fmt.Errorf("%s %s unavailable: %s", agent, source, sanitizeMenuText(why))
		}
	}
	wireAgent, provider := source.route(agent)
	req.Agent = wireAgent
	if provider != "" {
		req.Provider = provider
	}
	if wireAgent == openCodeGo {
		model := strings.TrimPrefix(strings.TrimSpace(req.RequestedModel), openCodeGo+"/")
		if model != "" && model != apiproxy.OpenCodeGoModel {
			return "", req, usagef("OpenCode Go borrowing uses %s", apiproxy.OpenCodeGoModel)
		}
		req.RequestedModel = apiproxy.OpenCodeGoModel
	}
	list, err = a.prepareLeaseFromList(peer, &req, true, r.interactive, list)
	if err != nil {
		return "", req, err
	}
	return agent, req, proxySupported(list, peer, req.Agent, req.Provider)
}

// borrowedSource distinguishes previously saved leases using the local CLI,
// provider and the existing versioned USD balance.
func borrowedSource(l client.BorrowedLease) (borrowSource, bool) {
	agent := l.EffectiveAgent()
	if l.Balance == (protocol.Balance{}) {
		switch agent {
		case "claude", "codex":
			return sourceSubscription, l.Provider == ""
		case "opencode":
			return sourceSubscription, strings.EqualFold(l.Provider, openCodeGo)
		}
	}
	if l.Balance.Version == protocol.USDVersion && l.Balance.Limit >= apiproxy.Cent {
		switch agent {
		case "claude", "codex":
			_, provider := sourceAPIKey.route(agent)
			return sourceAPIKey, strings.EqualFold(l.Provider, provider)
		case "opencode":
			return sourceAPIKey, l.Provider != "" && !isOpenCodeGo(l.Provider)
		case "agy":
			return sourceAPIKey, strings.EqualFold(l.Provider, "gemini")
		}
	}
	return "", false
}
