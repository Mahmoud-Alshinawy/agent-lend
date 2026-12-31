// Package adapters detects the coding agents a lender can lend besides Claude
// Code: OpenAI Codex and OpenCode. It only answers whether the agent is
// installed and signed in. The borrower runs the agent; the lender runs fixed
// commands here (a version check, a credential listing) and nothing a borrower
// sent.
package adapters

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrUnknownAgent reports a lease request naming an agent no adapter handles.
var ErrUnknownAgent = errors.New("unknown agent")

// Adapter detects one coding agent.
type Adapter interface {
	// Name is the canonical agent name used in lease requests.
	Name() string
	// Detect checks that the agent binary and its credentials are usable.
	Detect(ctx context.Context) DetectResult
	// Limits reports which percentage caps the agent's quota supports.
	Limits() QuotaCapabilities
}

// QuotaCapabilities lists the quota windows an agent's account reports.
type QuotaCapabilities struct {
	FiveHourPct bool
	WeeklyPct   bool
}

// HasPercentWindows reports whether the lender's safety reserve can apply.
func (q QuotaCapabilities) HasPercentWindows() bool {
	return q.FiveHourPct || q.WeeklyPct
}

// DetectResult reports whether an agent is installed and signed in.
type DetectResult struct {
	Agent   string
	Binary  string // resolved path; empty when not found
	Version string
	AuthOK  bool
	// CheckFailed distinguishes a broken CLI or failed probe from no login.
	CheckFailed bool
	// Problem prevents lending.
	Problem string
	// KeyProviders lists the integrations signed in with an API key (OpenCode
	// only). Names only: credentials never leave the adapter.
	KeyProviders []string
}

// Registry holds the adapters in menu order.
type Registry struct {
	adapters []Adapter
}

// NewRegistry builds a registry.
func NewRegistry(list ...Adapter) *Registry {
	return &Registry{adapters: list}
}

// Resolve finds the adapter for a lease by name, ignoring case.
func (r *Registry) Resolve(name string) (Adapter, error) {
	for _, a := range r.adapters {
		if strings.EqualFold(a.Name(), strings.TrimSpace(name)) {
			return a, nil
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrUnknownAgent, name)
}

// All returns the adapters in registration order.
func (r *Registry) All() []Adapter {
	return r.adapters
}
