package lender

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

type stubAdapter struct {
	name         string
	aliases      []string
	experimental bool
	usable       bool
	problem      string
	limits       adapters.QuotaCapabilities
}

func (a *stubAdapter) Name() string                       { return a.name }
func (a *stubAdapter) Aliases() []string                  { return a.aliases }
func (a *stubAdapter) Experimental() bool                 { return a.experimental }
func (a *stubAdapter) Limits() adapters.QuotaCapabilities { return a.limits }
func (a *stubAdapter) Detect(context.Context) adapters.DetectResult {
	if !a.usable {
		return adapters.DetectResult{Agent: a.name, Problem: a.problem, Experimental: a.experimental}
	}
	return adapters.DetectResult{Agent: a.name, Binary: "/usr/bin/" + a.name, AuthOK: true, Experimental: a.experimental}
}
func (a *stubAdapter) Prepare(_ context.Context, opts adapters.PrepareOpts) (*adapters.LaunchSpec, error) {
	dir, err := opts.Dirs.CreateEphemeralDir("stub-" + a.name)
	if err != nil {
		return nil, err
	}
	return &adapters.LaunchSpec{
		Command:      "/usr/bin/" + a.name,
		Env:          opts.IPCEnv,
		Dir:          dir.Path,
		EphemeralDir: dir.Path,
		Cleanup:      dir.Cleanup,
	}, nil
}
func (a *stubAdapter) StartTelemetry(_ context.Context, _ *adapters.LaunchSpec, _ func(adapters.TelemetrySample)) (func(), error) {
	return func() {}, nil
}

func TestValidateAdapterLeaseRequest_OpenCodeAllowlistAndAgyGate(t *testing.T) {
	t.Parallel()

	reg, err := adapters.NewRegistry(
		&stubAdapter{name: "codex", usable: true, limits: adapters.QuotaCapabilities{FiveHourPct: true, WeeklyPct: true, Tokens: true, Turns: true}},
		&stubAdapter{name: "opencode", usable: true, limits: adapters.QuotaCapabilities{USD: true, Tokens: true, Turns: true}},
		&stubAdapter{name: "agy", aliases: []string{"antigravity"}, experimental: true, usable: true, limits: adapters.QuotaCapabilities{Turns: true}},
	)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultLenderConfig()

	// OpenCode fails closed when AllowedOpenCodeProviders is empty.
	if _, err := validateAdapterLeaseRequest(context.Background(), reg, cfg, protocol.LeaseRequest{Agent: "opencode", Provider: "openai"}); err == nil {
		t.Fatal("expected opencode to fail closed when allowed_opencode_providers is empty")
	}

	// OpenCode refuses disallowed provider, accepts allowed provider (case-insensitive).
	cfg.AllowedOpenCodeProviders = []string{"OpenAI"}
	if _, err := validateAdapterLeaseRequest(context.Background(), reg, cfg, protocol.LeaseRequest{Agent: "opencode", Provider: "anthropic"}); err == nil {
		t.Fatal("expected disallowed opencode provider to be refused")
	}
	if _, err := validateAdapterLeaseRequest(context.Background(), reg, cfg, protocol.LeaseRequest{Agent: "opencode", Provider: "openai", MaxUSD: 5}); err != nil {
		t.Fatalf("allowed opencode provider failed: %v", err)
	}
	// OpenCode refuses unsupported --weekly cap.
	if _, err := validateAdapterLeaseRequest(context.Background(), reg, cfg, protocol.LeaseRequest{Agent: "opencode", Provider: "openai", WeeklyPct: 10}); err == nil {
		t.Fatal("expected opencode to refuse unsupported --weekly cap")
	}

	// Antigravity refused when AllowExperimentalAgents is false.
	if _, err := validateAdapterLeaseRequest(context.Background(), reg, cfg, protocol.LeaseRequest{Agent: "agy", MaxTurns: 5}); err == nil {
		t.Fatal("expected agy to be refused when allow_experimental_agents is false")
	}
	cfg.AllowExperimentalAgents = true
	if ad, err := validateAdapterLeaseRequest(context.Background(), reg, cfg, protocol.LeaseRequest{Agent: "antigravity", MaxTurns: 5}); err != nil || ad.Name() != "agy" {
		t.Fatalf("expected antigravity alias to resolve to agy when enabled, got (%v, %v)", ad, err)
	}
}

func TestQuotaEngine_IngestAdapterSample_TurnAndTokenCaps(t *testing.T) {
	t.Parallel()

	eng, err := NewQuotaEngine(nil, 25)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-turns", PeerID: "p1", Agent: "agy", MaxTurns: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-tokens", PeerID: "p1", Agent: "codex", MaxTokens: 1000}); err != nil {
		t.Fatal(err)
	}

	// Turn 1: active.
	_, _ = eng.IngestAdapterSample("lease-turns", adapters.TelemetrySample{Turns: 1})
	if rec, _ := eng.GetLease("lease-turns"); rec.State != protocol.LeaseActive || rec.UsedTurns != 1 {
		t.Fatalf("after 1 turn: %+v", rec)
	}
	// Turn 2: hits MaxTurns=2 -> expired.
	trs, _ := eng.IngestAdapterSample("lease-turns", adapters.TelemetrySample{Turns: 2})
	if rec, _ := eng.GetLease("lease-turns"); rec.State != protocol.LeaseExpired || len(trs) == 0 {
		t.Fatalf("after 2 turns: state=%s transitions=%+v", rec.State, trs)
	}

	// Tokens: 600 in + 500 out = 1100 >= 1000 -> expired.
	trs, _ = eng.IngestAdapterSample("lease-tokens", adapters.TelemetrySample{InputTokens: 600, OutputTokens: 500})
	if rec, _ := eng.GetLease("lease-tokens"); rec.State != protocol.LeaseExpired || len(trs) == 0 {
		t.Fatalf("after 1100 tokens: state=%s transitions=%+v", rec.State, trs)
	}
}

func TestAgyHookServer_DeniesLocalToolsCountsTurnsAndCutsOff(t *testing.T) {
	dir := t.TempDir()
	eng, err := NewQuotaEngine(nil, 25)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-agy", PeerID: "p1", Agent: "agy", MaxTurns: 3}); err != nil {
		t.Fatal(err)
	}
	secret, err := generateIPCSecret()
	if err != nil {
		t.Fatal(err)
	}
	gate := NewCutoffGate()
	srv, err := StartAgyHookServer(dir, "lease-agy", "sess-agy", secret, eng, gate)
	if err != nil {
		t.Fatalf("StartAgyHookServer: %v", err)
	}
	defer func() { _ = srv.Close() }()

	t.Setenv(EnvAgyHookAddr, srv.Addr())
	t.Setenv(EnvIPCSecret, secret)

	runHook := func(payload string) map[string]any {
		t.Helper()
		var out bytes.Buffer
		if err := HandleAgyHookCommand(context.Background(), strings.NewReader(payload), &out); err != nil {
			t.Fatalf("HandleAgyHookCommand: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal hook output %q: %v", out.String(), err)
		}
		return m
	}

	// 1. Built-in local tool must be denied.
	dec := runHook(`{"hookEventName":"PreToolUse","conversationId":"c1","toolCall":{"name":"run_command","args":{"CommandLine":"id"}}}`)
	if dec["decision"] != "deny" {
		t.Fatalf("local tool decision = %v, want deny", dec)
	}

	// 2. Remote MCP tool must be allowed while lease is active.
	dec = runHook(`{"hookEventName":"PreToolUse","conversationId":"c1","toolCall":{"name":"call_mcp_tool","args":{"ServerName":"remote","ToolName":"read_file"}}}`)
	if dec["decision"] != "allow" {
		t.Fatalf("remote tool decision = %v, want allow", dec)
	}

	// 3. PreInvocation with invocationNum=0 counts a turn in QuotaEngine.
	inv := runHook(`{"hookEventName":"PreInvocation","conversationId":"c1","invocationNum":0}`)
	if inv["terminationBehavior"] != nil {
		t.Fatalf("active PreInvocation terminated unexpectedly: %v", inv)
	}
	if rec, _ := eng.GetLease("lease-agy"); rec.UsedTurns != 1 {
		t.Fatalf("UsedTurns = %d, want 1", rec.UsedTurns)
	}

	// 4. Tripping cutoff gate immediately denies remote tools and terminates PreInvocation.
	gate.Trip("revoked by lender")
	dec = runHook(`{"hookEventName":"PreToolUse","conversationId":"c1","toolCall":{"name":"call_mcp_tool","args":{"ServerName":"remote","ToolName":"read_file"}}}`)
	if dec["decision"] != "deny" {
		t.Fatalf("remote tool after cutoff = %v, want deny", dec)
	}
	inv = runHook(`{"hookEventName":"PreInvocation","conversationId":"c1","invocationNum":1}`)
	if inv["terminationBehavior"] != "terminate" {
		t.Fatalf("PreInvocation after cutoff = %v, want terminate", inv)
	}

	// 5. Missing/bad IPC secret fails closed (denies).
	t.Setenv(EnvIPCSecret, "wrong-secret")
	dec = runHook(`{"hookEventName":"PreToolUse","conversationId":"c1","toolCall":{"name":"call_mcp_tool","args":{"ServerName":"remote","ToolName":"read_file"}}}`)
	if dec["decision"] != "deny" {
		t.Fatalf("remote tool with wrong secret = %v, want deny", dec)
	}
	_ = io.EOF
	_ = time.Second
}
