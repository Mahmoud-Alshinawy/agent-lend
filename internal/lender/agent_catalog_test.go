package lender

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

var (
	percentLimits = adapters.QuotaCapabilities{FiveHourPct: true, WeeklyPct: true}
	budgetLimits  = adapters.QuotaCapabilities{USD: true, Tokens: true, Turns: true}
)

func installed(name string) adapters.DetectResult {
	return adapters.DetectResult{Agent: name, Binary: "/usr/bin/" + name, Version: "1.0", AuthOK: true}
}

func TestBuildAgentAvailability(t *testing.T) {
	t.Parallel()
	openai := installed("opencode")
	openai.KeyProviders = []string{"openai", "anthropic"}
	ocOAuthOnly := adapters.DetectResult{Agent: "opencode", Binary: "/usr/bin/opencode", Problem: "OpenCode is signed in only through OAuth (github-copilot)"}

	tests := []struct {
		name          string
		det           AgentDetection
		allowExp      bool
		providers     []string
		wantAvailable bool
		wantReason    string
		wantKind      protocol.QuotaKind
		wantProviders string
		wantFixes     []string
	}{
		{
			name:          "claude installed",
			det:           AgentDetection{Name: "claude", Limits: claudeLimits, Result: installed("claude")},
			wantAvailable: true, wantKind: protocol.QuotaPercentWindows,
		},
		{
			name:       "claude missing",
			det:        AgentDetection{Name: "claude", Limits: claudeLimits, Result: adapters.DetectResult{Agent: "claude", Problem: `"claude" was not found on PATH`}},
			wantReason: reasonNotInstalled, wantKind: protocol.QuotaPercentWindows,
			wantFixes: []string{"install claude, or: agent-lend config set lender.claude_binary /path/to/claude"},
		},
		{
			name:       "experimental off",
			det:        AgentDetection{Name: "agy", Experimental: true, Limits: budgetLimits, Result: installed("agy")},
			wantReason: reasonExperimentalOff, wantKind: protocol.QuotaUSDTokensTurns,
			wantFixes: []string{"agent-lend config set lender.allow_experimental_agents true"},
		},
		{
			name:     "experimental on",
			det:      AgentDetection{Name: "agy", Experimental: true, Limits: budgetLimits, Result: installed("agy")},
			allowExp: true, wantAvailable: true, wantKind: protocol.QuotaUSDTokensTurns,
		},
		{
			name:     "experimental on, percent caps",
			det:      AgentDetection{Name: "agy", Experimental: true, Limits: percentLimits, Result: installed("agy")},
			allowExp: true, wantAvailable: true, wantKind: protocol.QuotaPercentWindows,
		},
		{
			name:       "experimental off and not signed in: config reason first, sign-in fixed first",
			det:        AgentDetection{Name: "agy", Experimental: true, Limits: budgetLimits, Result: adapters.DetectResult{Agent: "agy", Binary: "/usr/bin/agy", Problem: "agy is not signed in"}},
			wantReason: reasonExperimentalOff, wantKind: protocol.QuotaUSDTokensTurns,
			wantFixes: []string{"agy", "agent-lend config set lender.allow_experimental_agents true"},
		},
		{
			name:       "experimental on but not signed in",
			det:        AgentDetection{Name: "agy", Experimental: true, Limits: budgetLimits, Result: adapters.DetectResult{Agent: "agy", Binary: "/usr/bin/agy"}},
			allowExp:   true,
			wantReason: "lender isn't signed in to agy", wantKind: protocol.QuotaUSDTokensTurns,
			wantFixes: []string{"agy"},
		},
		{
			name:       "opencode with no providers configured",
			det:        AgentDetection{Name: "opencode", Limits: budgetLimits, Result: openai},
			wantReason: reasonOpenCodeOff, wantKind: protocol.QuotaUSDTokensTurns,
			wantFixes: []string{"agent-lend config set lender.allowed_opencode_providers anthropic,openai"},
		},
		{
			name:       "opencode signed-in providers disallowed",
			det:        AgentDetection{Name: "opencode", Limits: budgetLimits, Result: openai},
			providers:  []string{"groq", "mistral"},
			wantReason: "lender disallows the signed-in OpenCode providers", wantKind: protocol.QuotaUSDTokensTurns,
			wantFixes: []string{"agent-lend config set lender.allowed_opencode_providers anthropic,openai"},
		},
		{
			name:          "opencode provider with a key",
			det:           AgentDetection{Name: "opencode", Limits: budgetLimits, Result: openai},
			providers:     []string{"groq", "Anthropic", "anthropic"},
			wantAvailable: true, wantKind: protocol.QuotaUSDTokensTurns,
			wantProviders: "Anthropic",
		},
		{
			name:       "opencode signed in only through OAuth",
			det:        AgentDetection{Name: "opencode", Limits: budgetLimits, Result: ocOAuthOnly},
			providers:  []string{"openai"},
			wantReason: reasonNoAPIKeys, wantKind: protocol.QuotaUSDTokensTurns,
			wantFixes: []string{"opencode auth login"},
		},
		{
			name:       "opencode not signed in and no providers",
			det:        AgentDetection{Name: "opencode", Limits: budgetLimits, Result: adapters.DetectResult{Agent: "opencode", Binary: "/usr/bin/opencode"}},
			wantReason: reasonNoAPIKeys, wantKind: protocol.QuotaUSDTokensTurns,
			wantFixes: []string{"opencode auth login", "agent-lend config set lender.allowed_opencode_providers <name>"},
		},
		{
			name:       "codex broken for another reason",
			det:        AgentDetection{Name: "codex", Limits: percentLimits, Result: adapters.DetectResult{Agent: "codex", Binary: "/usr/bin/codex", AuthOK: true, Problem: "codex 0.1 is older than 0.2"}},
			wantReason: "codex isn't working on the lender", wantKind: protocol.QuotaPercentWindows,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.DefaultLenderConfig()
			cfg.AllowExperimentalAgents = tt.allowExp
			cfg.AllowedOpenCodeProviders = tt.providers
			got := BuildAgentAvailability([]AgentDetection{tt.det}, cfg)
			if len(got) != 1 {
				t.Fatalf("got %d entries", len(got))
			}
			a := got[0]
			if a.Available != tt.wantAvailable || a.Reason != tt.wantReason || a.QuotaKind != tt.wantKind {
				t.Errorf("got available=%v reason=%q kind=%q, want %v %q %q", a.Available, a.Reason, a.QuotaKind, tt.wantAvailable, tt.wantReason, tt.wantKind)
			}
			if a.Name != tt.det.Name || a.Experimental != tt.det.Experimental {
				t.Errorf("name/experimental = %q/%v", a.Name, a.Experimental)
			}
			if p := strings.Join(a.Providers, ","); p != tt.wantProviders {
				t.Errorf("providers = %q, want %q", p, tt.wantProviders)
			}
			if f := strings.Join(a.Fixes, " | "); f != strings.Join(tt.wantFixes, " | ") {
				t.Errorf("fixes = %q, want %q", a.Fixes, tt.wantFixes)
			}
			if !a.Available && a.Detail == "" {
				t.Error("an unavailable agent needs a detail for doctor")
			}
		})
	}
}

func TestAgentCatalog_CachesAndRefreshesInBackground(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	release := make(chan struct{}, 10)
	c := newAgentCatalog(context.Background(), func(context.Context) []AgentDetection {
		n := calls.Add(1)
		<-release
		return []AgentDetection{{Name: "claude", Result: adapters.DetectResult{Version: string(rune('0' + n))}}}
	})
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	c.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	version := func(d []AgentDetection) string { return d[0].Result.Version }

	// The first request waits for detection.
	release <- struct{}{}
	d, err := c.get(context.Background(), false)
	if err != nil || version(d) != "1" {
		t.Fatalf("first get = %v, %v", d, err)
	}
	// Within the TTL the cache answers.
	advance(agentCatalogTTL / 2)
	if d, _ := c.get(context.Background(), false); version(d) != "1" || calls.Load() != 1 {
		t.Fatalf("cached get ran detection: calls=%d", calls.Load())
	}
	// Once stale the old result is served at once while a refresh runs.
	advance(agentCatalogTTL)
	if d, _ := c.get(context.Background(), false); version(d) != "1" {
		t.Fatalf("stale get = %v, want the cached result without waiting", version(d))
	}
	release <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		v, running := version(c.dets), c.running != nil
		c.mu.Unlock()
		if v == "2" && !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background refresh never landed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// refresh=true (doctor) waits for a fresh pass even when the cache is fresh.
	release <- struct{}{}
	if d, _ := c.get(context.Background(), true); version(d) != "3" {
		t.Fatalf("forced refresh = %v", version(d))
	}
	// A cancelled caller stops waiting.
	c2 := newAgentCatalog(context.Background(), func(ctx context.Context) []AgentDetection { <-ctx.Done(); return nil })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c2.get(ctx, false); err == nil {
		t.Fatal("get with a cancelled context succeeded")
	}
}

// stubDetect keeps a real adapter's name, limits and experimental flag but
// reports a fixed detection result, so tests never run agent binaries.
type stubDetect struct {
	adapters.Adapter
	res adapters.DetectResult
}

func (s *stubDetect) Detect(context.Context) adapters.DetectResult { return s.res }

// TestDaemon_AgentsListAndLiveLendingPolicy checks agents.list over the wire
// and that `config set` changes to the lending policy apply to the next
// agents.list and lease request without a restart.
func TestDaemon_AgentsListAndLiveLendingPolicy(t *testing.T) {
	t.Parallel()
	ocRes := installed("opencode")
	ocRes.KeyProviders = []string{"openai", "opencode"}
	reg, err := adapters.NewRegistry(
		&stubDetect{Adapter: adapters.NewOpenCode(), res: ocRes},
		&stubDetect{Adapter: adapters.NewAntigravity(), res: installed("agy")},
	)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveLenderConfig(paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	d, err := NewDaemon(DaemonOptions{
		Config:        cfg,
		Paths:         paths,
		ConfigPath:    paths.LenderConfigPath(),
		Platform:      &fakePlatform{baseDir: filepath.Join(tmp, "eph")},
		Adapters:      reg,
		LauncherOpts:  []LauncherOption{WithProcessRunner(newFakeClaude()), WithLaunchStagger(0)},
		TimerInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	code, _, _ := d.GeneratePairingCode()
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "p", protocol.PairRequest{Code: code, PeerName: "borrower"})
	pairEnv, _ := pairCodec.ReadEnvelope()
	pr, _ := protocol.DecodePayload[protocol.PairResponse](pairEnv)
	_, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "a", protocol.AuthRequest{PeerID: pr.PeerID, Token: pr.Token})
	if env, _ := ctrl.ReadEnvelope(); env.Type != protocol.MsgAuthResponse {
		t.Fatalf("auth reply = %s", env.Type)
	}

	list := func() map[string]protocol.LendableAgent {
		t.Helper()
		_ = ctrl.WriteMessage(protocol.MsgAgentsList, "g", protocol.AgentsListRequest{})
		env, err := ctrl.ReadEnvelope()
		if err != nil || env.Type != protocol.MsgAgentsListResponse || env.ID != "g" {
			t.Fatalf("agents.list reply = %+v, %v", env, err)
		}
		resp, err := protocol.DecodePayload[protocol.AgentsListResponse](env)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]protocol.LendableAgent{}
		for _, a := range resp.Agents {
			out[a.Name] = a
		}
		return out
	}
	lease := func(agent, provider string) protocol.LeaseApproval {
		t.Helper()
		_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "l", protocol.LeaseRequest{RequestID: "r", Agent: agent, Provider: provider, MaxHours: 1})
		env, _ := ctrl.ReadEnvelope()
		la, _ := protocol.DecodePayload[protocol.LeaseApproval](env)
		return la
	}

	got := list()
	if len(got) != 4 || !got["claude"].Available || got["claude"].QuotaKind != protocol.QuotaPercentWindows {
		t.Fatalf("agents = %+v", got)
	}
	if a := got["agy"]; a.Available || a.Reason != reasonExperimentalOff || !a.Experimental {
		t.Errorf("agy = %+v", a)
	}
	if a := got["opencode"]; !a.Available || strings.Join(a.Providers, ",") != "openai" {
		t.Errorf("opencode discovery = %+v", a)
	}
	if a := got["opencode-go"]; a.Available || a.Reason != reasonOpenCodeGoOff || a.QuotaKind != protocol.QuotaPercentWindows || a.USDVersion != 0 {
		t.Errorf("opencode-go disabled = %+v", a)
	}
	cfg.AllowedOpenCodeProviders = []string{}
	if err := config.SaveLenderConfig(paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	if a := list()["opencode"]; a.Available || a.Reason != reasonOpenCodeOff || len(a.Providers) != 0 {
		t.Errorf("opencode disabled = %+v", a)
	}
	if la := lease("opencode", "openai"); la.Approved || !strings.Contains(la.Reason, "no allowed_opencode_providers") {
		t.Errorf("opencode lease before config set = %+v", la)
	}

	// `agent-lend config set` writes lender.json; no restart follows.
	cfg.AllowExperimentalAgents = true
	cfg.AllowedOpenCodeProviders = []string{"OpenAI", "groq"}
	if err := config.SaveLenderConfig(paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	got = list()
	if a := got["agy"]; !a.Available || a.Reason != "" {
		t.Errorf("agy after enabling experimental agents = %+v", a)
	}
	if a := got["opencode"]; !a.Available || strings.Join(a.Providers, ",") != "OpenAI" {
		t.Errorf("opencode after sharing providers = %+v", a)
	}
	if la := lease("opencode", "anthropic"); la.Approved || !strings.Contains(la.Reason, "(OpenAI, groq)") {
		t.Errorf("opencode lease after config set = %+v", la)
	}
	cfg.OpenCodeGoEnabled = true
	if err := config.SaveLenderConfig(paths.LenderConfigPath(), cfg); err != nil {
		t.Fatal(err)
	}
	if a := list()["opencode-go"]; !a.Available || a.Reason != "" || a.QuotaKind != protocol.QuotaPercentWindows || a.USDVersion != 0 ||
		strings.Join(a.Providers, ",") != "opencode-go" || strings.Join(a.Modes, ",") != "proxy" {
		t.Errorf("opencode-go after live opt-in = %+v", a)
	}

	// An unreadable config keeps the policy the daemon started with.
	if err := os.WriteFile(paths.LenderConfigPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := list()["agy"]; a.Available {
		t.Errorf("agy with an unreadable config = %+v, want the start-up policy (disabled)", a)
	}
}

// TestDaemon_RefusesClaudeWithoutBinaryBeforeApproval covers borrowers too
// old to ask agents.list: the lender itself refuses, without a dialog.
func TestDaemon_RefusesClaudeWithoutBinaryBeforeApproval(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.ClaudeBinary = filepath.Join(tmp, "no-such-claude")
	plat := &fakePlatform{baseDir: filepath.Join(tmp, "eph")}
	reg, _ := adapters.NewRegistry()
	d, err := NewDaemon(DaemonOptions{
		Config:        cfg,
		Paths:         config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")},
		Platform:      plat,
		Adapters:      reg,
		TimerInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	code, _, _ := d.GeneratePairingCode()
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "p", protocol.PairRequest{Code: code, PeerName: "borrower"})
	pairEnv, _ := pairCodec.ReadEnvelope()
	pr, _ := protocol.DecodePayload[protocol.PairResponse](pairEnv)
	_, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "a", protocol.AuthRequest{PeerID: pr.PeerID, Token: pr.Token})
	_, _ = ctrl.ReadEnvelope()

	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "l", protocol.LeaseRequest{RequestID: "r", Agent: "claude", MaxHours: 1})
	env, _ := ctrl.ReadEnvelope()
	la, _ := protocol.DecodePayload[protocol.LeaseApproval](env)
	if la.Approved || la.Reason != "claude: not installed on the lender" {
		t.Fatalf("approval = %+v", la)
	}
	plat.mu.Lock()
	defer plat.mu.Unlock()
	if !reflect.DeepEqual(plat.lastReq, platform.ApprovalRequest{}) {
		t.Error("the approval dialog was shown")
	}
}

func TestModeSpecificAvailabilityAndAdmission(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"opencode", "codex"} {
		r := installed(name)
		r.ChatProblem = "too old for chat"
		var ad adapters.Adapter = adapters.NewCodex()
		if name == "opencode" {
			r.KeyProviders = []string{"openrouter"}
			ad = adapters.NewOpenCode()
		}
		cfg := config.DefaultLenderConfig()
		dets := []AgentDetection{{Name: name, Result: r}}
		a := BuildAgentAvailability(dets, cfg)[0]
		if !a.Available || strings.Join(a.Modes, ",") != "proxy" || !strings.Contains(a.Detail, "too old") {
			t.Fatalf("proxy-only %s = %+v", name, a)
		}
		reg, err := adapters.NewRegistry(&stubDetect{Adapter: ad, res: r})
		if err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"", protocol.ModeChat, protocol.ModeProxy} {
			req := protocol.LeaseRequest{Agent: name, Mode: mode, Provider: "openrouter"}
			_, err := validateAdapterLeaseRequest(context.Background(), reg, cfg, req)
			if (err == nil) != (mode == protocol.ModeProxy) {
				t.Fatalf("%s mode=%q: %v", name, mode, err)
			}
		}
		dets[0].Result = adapters.DetectResult{Binary: name, CheckFailed: true, Problem: "bad executable"}
		a = BuildAgentAvailability(dets, cfg)[0]
		if a.Available || a.Reason != reasonCheckFailed || !strings.Contains(a.Detail, "bad executable") || strings.Contains(strings.Join(a.Fixes, " "), "login") {
			t.Fatalf("CLI failure reported as an auth issue: %+v", a)
		}
	}
}

func TestClaudeLoginDetection(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultLenderConfig()
	var err error
	cfg.ClaudeBinary, err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	l := NewLauncher(cfg, nil)
	creds := newCredStore(t.TempDir(), cfg.ClaudeBinary, "", "", "", nil)
	creds.goos = "linux"
	creds.now = func() time.Time { return time.Unix(1000, 0) }
	for _, tc := range []struct {
		data string
		want bool
	}{
		{"", false}, {"{}", false},
		{`{"claudeAiOauth":{"accessToken":"dummy","expiresAt":900000}}`, false},
		{`{"claudeAiOauth":{"accessToken":"dummy","expiresAt":2000000}}`, true},
	} {
		creds.readFile = func(string) ([]byte, error) {
			if tc.data == "" {
				return nil, os.ErrNotExist
			}
			return []byte(tc.data), nil
		}
		if got := l.detectClaude(context.Background(), creds); got.AuthOK != tc.want || strings.Contains(got.Problem, "dummy") {
			t.Errorf("detection = %+v want auth %v", got, tc.want)
		}
	}
}

type countCatalogProbe struct {
	adapters.Adapter
	count atomic.Int32
}

func (p *countCatalogProbe) Detect(context.Context) adapters.DetectResult {
	p.count.Add(1)
	return installed(p.Name())
}

func TestCatalogDoesNotRunDisabledAgents(t *testing.T) {
	t.Parallel()
	oc := &countCatalogProbe{Adapter: adapters.NewOpenCode()}
	agy := &countCatalogProbe{Adapter: adapters.NewAntigravity()}
	reg, err := adapters.NewRegistry(oc, agy)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.AllowExperimentalAgents = false
	cfg.AllowedOpenCodeProviders = nil
	launcher := NewLauncher(cfg, nil, WithProcessRunner(newFakeClaude()))
	dets := detectAgents(t.Context(), reg, launcher, nil, cfg)
	if oc.count.Load() != 0 || agy.count.Load() != 0 {
		t.Fatal("listing agents launched disabled integrations")
	}
	for _, a := range BuildAgentAvailability(dets, cfg) {
		if a.Name == "claude" {
			continue
		}
		if a.Available || a.Reason == reasonNotInstalled || len(a.Fixes) != 1 || !strings.HasPrefix(a.Fixes[0], "agent-lend config set") {
			t.Fatalf("disabled %s reported an installation or authentication problem: %+v", a.Name, a)
		}
	}
}

func TestAgentCatalog_WarmServesFirstRequestFromCache(t *testing.T) {
	var calls atomic.Int32
	c := newAgentCatalog(context.Background(), func(context.Context) []AgentDetection {
		calls.Add(1)
		return []AgentDetection{{}}
	})
	c.warm()
	c.warm() // a second warm while detecting or after must not re-run detection
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.get(ctx, false); err != nil {
		t.Fatalf("get: %v", err)
	}
	c.warm()
	if _, err := c.get(ctx, false); err != nil {
		t.Fatalf("get: %v", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("detection ran %d times, want 1", n)
	}
}
