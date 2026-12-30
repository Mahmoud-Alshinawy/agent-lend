package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestDuration_JSON(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    time.Duration
		wantErr bool
	}{
		{name: "string minutes", input: `"30m"`, want: 30 * time.Minute},
		{name: "string hours", input: `"2h15m"`, want: 2*time.Hour + 15*time.Minute},
		{name: "integer nanoseconds", input: `5000000000`, want: 5 * time.Second},
		{name: "null", input: `null`, want: 0},
		{name: "invalid string", input: `"not-a-duration"`, wantErr: true},
		{name: "invalid type", input: `{"a":1}`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var d Duration
			err := json.Unmarshal([]byte(tt.input), &d)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Unmarshal(%s) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if !tt.wantErr && d.Std() != tt.want {
				t.Errorf("got %v, want %v", d.Std(), tt.want)
			}
		})
	}

	raw, err := json.Marshal(DurationOf(45 * time.Minute))
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if string(raw) != `"45m0s"` {
		t.Errorf("Marshal() = %s, want %q", raw, `"45m0s"`)
	}
}

func TestLenderConfig_ValidateAndPersist(t *testing.T) {
	t.Parallel()

	def := DefaultLenderConfig()
	if def.ListenAddr != DefaultListenAddr {
		t.Errorf("ListenAddr = %q, want %q", def.ListenAddr, DefaultListenAddr)
	}
	if def.ReservePct != 25 {
		t.Errorf("ReservePct = %d, want 25", def.ReservePct)
	}
	if def.MaxConcurrentSessions != 2 {
		t.Errorf("MaxConcurrentSessions = %d, want 2", def.MaxConcurrentSessions)
	}

	path := filepath.Join(t.TempDir(), "lender.json")
	def.AllowedModels = []string{"claude-sonnet-4-6"}
	if err := SaveLenderConfig(path, def); err != nil {
		t.Fatalf("SaveLenderConfig() error = %v", err)
	}

	loaded, err := LoadLenderConfig(path)
	if err != nil {
		t.Fatalf("LoadLenderConfig() error = %v", err)
	}
	if loaded.ListenAddr != def.ListenAddr || loaded.ReservePct != def.ReservePct || loaded.MaxConcurrentSessions != def.MaxConcurrentSessions {
		t.Errorf("loaded = %+v, want %+v", loaded, def)
	}

	invalidCases := []struct {
		name   string
		mutate func(*LenderConfig)
	}{
		{"empty listen addr", func(c *LenderConfig) { c.ListenAddr = "" }},
		{"negative reserve pct", func(c *LenderConfig) { c.ReservePct = -1 }},
		{"zero reserve pct", func(c *LenderConfig) { c.ReservePct = 0 }},
		{"100 reserve pct", func(c *LenderConfig) { c.ReservePct = 100 }},
		{"over 100 reserve pct", func(c *LenderConfig) { c.ReservePct = 101 }},
		{"zero sessions", func(c *LenderConfig) { c.MaxConcurrentSessions = 0 }},
		{"max lease less than default", func(c *LenderConfig) { c.MaxLeaseDuration = DurationOf(time.Minute) }},
		{"zero approval timeout", func(c *LenderConfig) { c.ApprovalTimeout = DurationOf(0) }},
		{"empty claude binary", func(c *LenderConfig) { c.ClaudeBinary = "" }},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := DefaultLenderConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Errorf("Validate() succeeded for %s, want error", tc.name)
			}
		})
	}
}

func TestBorrowerConfig_ValidateAndPersist(t *testing.T) {
	t.Parallel()

	def := DefaultBorrowerConfig()
	def.DefaultPeer = "home-desktop"
	def.PreferTailscale = true

	path := filepath.Join(t.TempDir(), "borrower.json")
	if err := SaveBorrowerConfig(path, def); err != nil {
		t.Fatalf("SaveBorrowerConfig() error = %v", err)
	}

	loaded, err := LoadBorrowerConfig(path)
	if err != nil {
		t.Fatalf("LoadBorrowerConfig() error = %v", err)
	}
	if loaded.DefaultPeer != def.DefaultPeer || loaded.PreferTailscale != def.PreferTailscale {
		t.Errorf("loaded = %+v, want %+v", loaded, def)
	}

	bad := DefaultBorrowerConfig()
	bad.ConnectTimeout = DurationOf(0)
	if err := bad.Validate(); err == nil {
		t.Error("Validate() succeeded with zero ConnectTimeout, want error")
	}
}

func TestLenderConfigOpenCodeGoOptIn(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "lender.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadLenderConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OpenCodeGoEnabled {
		t.Fatal("OpenCode Go is enabled without an explicit opt-in")
	}
	for _, provider := range cfg.AllowedOpenCodeProviders {
		if provider == "opencode-go" {
			t.Fatal("OpenCode Go appears in the default USD provider list")
		}
	}

	cfg.OpenCodeGoEnabled = true
	if err := SaveLenderConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	persisted, err := LoadLenderConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !persisted.OpenCodeGoEnabled {
		t.Fatal("OpenCode Go opt-in did not survive reload")
	}
	var wire map[string]json.RawMessage
	if err := ReadJSON(path, &wire); err != nil {
		t.Fatal(err)
	}
	if string(wire["opencode_go_enabled"]) != "true" {
		t.Errorf("opencode_go_enabled = %s, want true", wire["opencode_go_enabled"])
	}
}

func TestLenderConfig_SummaryOnCutoffDefaultsOn(t *testing.T) {
	t.Parallel()
	if !DefaultLenderConfig().SummaryOnCutoff {
		t.Fatal("summary_on_cutoff should default to true")
	}

	dir := t.TempDir()
	omitted := filepath.Join(dir, "omitted.json")
	if err := os.WriteFile(omitted, []byte(`{"listen_addr":":7433","reserve_pct":25}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadLenderConfig(omitted)
	if err != nil {
		t.Fatalf("LoadLenderConfig: %v", err)
	}
	if !cfg.SummaryOnCutoff {
		t.Error("a config file without summary_on_cutoff should keep the default (true)")
	}

	off := filepath.Join(dir, "off.json")
	if err := os.WriteFile(off, []byte(`{"listen_addr":":7433","reserve_pct":25,"summary_on_cutoff":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = LoadLenderConfig(off); err != nil || cfg.SummaryOnCutoff {
		t.Errorf("summary_on_cutoff:false loaded as %v (err %v)", cfg.SummaryOnCutoff, err)
	}
}

func TestProviderDiscoveryRespectsExplicitRestrictions(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lender.json")
	for raw, want := range map[string]int{`{}`: 4, `{"allowed_opencode_providers":[]}`: 0, `{"allowed_opencode_providers":null}`: 0, `{"allowed_opencode_providers":["openrouter"]}`: 1} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			cfg, err := LoadLenderConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.AllowedOpenCodeProviders) != want {
				t.Fatalf("%s got %v", raw, cfg.AllowedOpenCodeProviders)
			}
			if err := SaveLenderConfig(path, cfg); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestLenderConfigOpenCodeConsoleExplicitOptIn(t *testing.T) {
	t.Parallel()
	const console = "opencode"
	if !slices.Contains(SupportedOpenCodeProviders(), proxypolicy.OpenCodeConsoleProvider) {
		t.Fatal("OpenCode Console is missing from supported provider capabilities")
	}
	if slices.Contains(DefaultLenderConfig().AllowedOpenCodeProviders, console) {
		t.Fatal("OpenCode Console is enabled in default lender config")
	}

	path := filepath.Join(t.TempDir(), "lender.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		cfg, err := LoadLenderConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(cfg.AllowedOpenCodeProviders, console) {
			t.Fatalf("omitted allowlist included OpenCode Console: %v", cfg.AllowedOpenCodeProviders)
		}
		if err := SaveLenderConfig(path, cfg); err != nil {
			t.Fatal(err)
		}
	}

	// Explicit membership is the only Console opt-in and must round-trip.
	if err := os.WriteFile(path, []byte(`{"allowed_opencode_providers":["`+console+`"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadLenderConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cfg.AllowedOpenCodeProviders, console) {
		t.Fatalf("explicit Console opt-in was not loaded: %v", cfg.AllowedOpenCodeProviders)
	}
	if err := SaveLenderConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	if persisted, err := LoadLenderConfig(path); err != nil || !slices.Contains(persisted.AllowedOpenCodeProviders, console) {
		t.Fatalf("persisted Console opt-in = %v, %v", persisted.AllowedOpenCodeProviders, err)
	}

	for _, id := range []string{"opencode", " OpenCode "} {
		bad := DefaultLenderConfig()
		bad.AllowedOpenCodeProviders = []string{console}
		bad.OpenCodeProviderEndpoints = map[string]proxypolicy.Endpoint{
			id: {BaseURL: "https://example.org", Wire: proxypolicy.WireOpenAI},
		}
		if err := bad.Validate(); err == nil {
			t.Errorf("accepted Console endpoint override key %q", id)
		}
		if err := SaveLenderConfig(path, bad); err == nil {
			t.Errorf("saved Console endpoint override key %q", id)
		}
	}
}
