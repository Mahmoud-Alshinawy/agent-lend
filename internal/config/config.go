package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const (
	DefaultListenAddr            = ":7433"
	DefaultReservePct            = 25
	DefaultMaxConcurrentSessions = 2
	DefaultClaudeBinary          = "claude"
)

// Duration wraps time.Duration for human-readable JSON encoding (e.g. "30m0s").
type Duration struct {
	time.Duration
}

// DurationOf constructs a Duration from a standard time.Duration.
func DurationOf(d time.Duration) Duration {
	return Duration{Duration: d}
}

// Std returns the underlying time.Duration.
func (d Duration) Std() time.Duration {
	return d.Duration
}

// MarshalJSON encodes Duration as a Go duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.Duration.String())
}

// UnmarshalJSON decodes either a Go duration string (e.g. "30m") or integer nanoseconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		d.Duration = 0
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		d.Duration = parsed
		return nil
	}
	var ns int64
	if err := json.Unmarshal(b, &ns); err == nil {
		d.Duration = time.Duration(ns)
		return nil
	}
	return fmt.Errorf("duration must be a string or integer nanoseconds, got %s", string(b))
}

// LenderConfig configures the lender daemon.
type LenderConfig struct {
	ListenAddr              string   `json:"listen_addr"`
	DisplayName             string   `json:"display_name,omitempty"`
	ReservePct              int      `json:"reserve_pct"`
	MaxConcurrentSessions   int      `json:"max_concurrent_sessions"`
	DefaultLeaseDuration    Duration `json:"default_lease_duration"`
	MaxLeaseDuration        Duration `json:"max_lease_duration"`
	ApprovalTimeout         Duration `json:"approval_timeout"`
	ClaudeBinary            string   `json:"claude_binary"`
	CodexBinary             string   `json:"codex_binary,omitempty"`
	OpenCodeBinary          string   `json:"opencode_binary,omitempty"`
	AntigravityBinary       string   `json:"antigravity_binary,omitempty"`
	AllowExperimentalAgents bool     `json:"allow_experimental_agents"`
	// Omission discovers default providers with local keys. OpenCode Console
	// requires an explicit "opencode" entry. Empty or null lists disable USD
	// OpenCode lending and must survive subsequent config writes.
	AllowedOpenCodeProviders []string `json:"allowed_opencode_providers"`
	// OpenCodeProviderEndpoints adds or overrides proxy-mode upstreams for
	// OpenCode providers ({id: {base_url, wire}}, https only). anthropic,
	// openai, deepseek and openrouter are built in. Console has a fixed endpoint.
	OpenCodeProviderEndpoints map[string]proxypolicy.Endpoint `json:"opencode_provider_endpoints,omitempty"`
	// OpenCodeGoEnabled confirms that the OpenCode workspace has Use balance
	// turned off and a $0 paid budget. Go lending is disabled by default.
	OpenCodeGoEnabled  bool `json:"opencode_go_enabled"`
	AutoApproveTrusted bool `json:"auto_approve_trusted"`
	// AllowedModels, when set, is the only models any lent agent may use.
	// It is one list for every agent: in proxy mode each request's "model"
	// is checked against it, so list Claude, Codex and OpenCode model IDs
	// together if you lend more than one agent.
	AllowedModels []string `json:"allowed_models,omitempty"`
	// SummaryOnCutoff adds a short model-written summary to the handoff a
	// borrower receives when a session ends for good. It costs one small
	// Haiku call, charged to the lease.
	SummaryOnCutoff bool `json:"summary_on_cutoff"`
	// ShareUsageSummary lets paired borrowers see this lender's current
	// subscription window usage in agents.list. nil means on (the default).
	ShareUsageSummary *bool `json:"share_usage_summary,omitempty"`
}

// SharesUsageSummary reports whether agents.list includes live usage
// summaries. It is on unless the lender explicitly turned it off.
func (c LenderConfig) SharesUsageSummary() bool {
	return c.ShareUsageSummary == nil || *c.ShareUsageSummary
}

// SupportedOpenCodeProviders are candidates for discovery. Every lease still
// requires a detected API key, verified pricing and explicit spending approval.
func SupportedOpenCodeProviders() []string {
	return append(defaultOpenCodeProviders(), proxypolicy.OpenCodeConsoleProvider)
}

func defaultOpenCodeProviders() []string {
	return []string{"anthropic", "deepseek", "openai", "openrouter"}
}

// DefaultLenderConfig returns a LenderConfig populated with safe defaults.
func DefaultLenderConfig() LenderConfig {
	host, _ := os.Hostname()
	return LenderConfig{
		ListenAddr:               DefaultListenAddr,
		DisplayName:              host,
		ReservePct:               DefaultReservePct,
		MaxConcurrentSessions:    DefaultMaxConcurrentSessions,
		DefaultLeaseDuration:     DurationOf(2 * time.Hour),
		MaxLeaseDuration:         DurationOf(24 * time.Hour),
		ApprovalTimeout:          DurationOf(60 * time.Second),
		ClaudeBinary:             DefaultClaudeBinary,
		AllowedOpenCodeProviders: defaultOpenCodeProviders(),
		AutoApproveTrusted:       false,
		SummaryOnCutoff:          true,
	}
}

// Validate checks LenderConfig invariants.
func (c LenderConfig) Validate() error {
	if c.ListenAddr == "" {
		return errors.New("listen_addr must not be empty")
	}
	if c.ReservePct <= 0 || c.ReservePct >= 100 {
		return fmt.Errorf("reserve_pct must be between 1 and 99, got %d", c.ReservePct)
	}
	if c.MaxConcurrentSessions < 1 {
		return fmt.Errorf("max_concurrent_sessions must be >= 1, got %d", c.MaxConcurrentSessions)
	}
	if c.DefaultLeaseDuration.Duration <= 0 {
		return errors.New("default_lease_duration must be > 0")
	}
	if c.MaxLeaseDuration.Duration < c.DefaultLeaseDuration.Duration {
		return errors.New("max_lease_duration must be >= default_lease_duration")
	}
	if c.ApprovalTimeout.Duration <= 0 {
		return errors.New("approval_timeout must be > 0")
	}
	if c.ClaudeBinary == "" {
		return errors.New("claude_binary must not be empty")
	}
	for id, ep := range c.OpenCodeProviderEndpoints {
		if strings.EqualFold(strings.TrimSpace(id), proxypolicy.OpenCodeConsoleProvider) {
			return fmt.Errorf("opencode_provider_endpoints[%q]: OpenCode Console has a fixed proxy endpoint", id)
		}
		if err := proxypolicy.ValidateEndpoint(ep); err != nil {
			return fmt.Errorf("opencode_provider_endpoints[%q]: %w", id, err)
		}
	}
	return nil
}

// LoadLenderConfig loads LenderConfig from path, applying defaults for omitted fields.
func LoadLenderConfig(path string) (LenderConfig, error) {
	cfg := DefaultLenderConfig()
	if err := ReadJSON(path, &cfg); err != nil {
		return LenderConfig{}, err
	}
	if err := cfg.Validate(); err != nil {
		return LenderConfig{}, fmt.Errorf("invalid lender config: %w", err)
	}
	return cfg, nil
}

// SaveLenderConfig validates and atomically writes LenderConfig with 0600 permissions.
func SaveLenderConfig(path string, cfg LenderConfig) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid lender config: %w", err)
	}
	return WriteJSONAtomic(path, cfg)
}

// BorrowerConfig configures the borrower CLI/client.
type BorrowerConfig struct {
	DisplayName          string   `json:"display_name,omitempty"`
	DefaultPeer          string   `json:"default_peer,omitempty"`
	ConnectTimeout       Duration `json:"connect_timeout"`
	DefaultLeaseDuration Duration `json:"default_lease_duration"`
	PreferTailscale      bool     `json:"prefer_tailscale"`
}

// DefaultBorrowerConfig returns a BorrowerConfig populated with safe defaults.
func DefaultBorrowerConfig() BorrowerConfig {
	host, _ := os.Hostname()
	return BorrowerConfig{
		DisplayName:          host,
		ConnectTimeout:       DurationOf(10 * time.Second),
		DefaultLeaseDuration: DurationOf(1 * time.Hour),
		PreferTailscale:      false,
	}
}

// Validate checks BorrowerConfig invariants.
func (c BorrowerConfig) Validate() error {
	if c.ConnectTimeout.Duration <= 0 {
		return errors.New("connect_timeout must be > 0")
	}
	if c.DefaultLeaseDuration.Duration <= 0 {
		return errors.New("default_lease_duration must be > 0")
	}
	return nil
}

// LoadBorrowerConfig loads BorrowerConfig from path, applying defaults for omitted fields.
func LoadBorrowerConfig(path string) (BorrowerConfig, error) {
	cfg := DefaultBorrowerConfig()
	if err := ReadJSON(path, &cfg); err != nil {
		return BorrowerConfig{}, err
	}
	if err := cfg.Validate(); err != nil {
		return BorrowerConfig{}, fmt.Errorf("invalid borrower config: %w", err)
	}
	return cfg, nil
}

// SaveBorrowerConfig validates and atomically writes BorrowerConfig with 0600 permissions.
func SaveBorrowerConfig(path string, cfg BorrowerConfig) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid borrower config: %w", err)
	}
	return WriteJSONAtomic(path, cfg)
}
