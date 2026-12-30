package lender

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
		&stubDetect{Adapter: adapters.NewOpenCode(), res: adapters.DetectResult{Agent: "opencode", Binary: "opencode", AuthOK: true, KeyProviders: []string{"openai"}}},
		&stubAdapter{name: "agy", aliases: []string{"antigravity"}, experimental: true, usable: true, limits: adapters.QuotaCapabilities{Turns: true}},
	)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultLenderConfig()
	cfg.AllowedOpenCodeProviders = []string{}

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

func TestQuotaEngine_CodexAttributionAndClaudeIsolation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	fhReset := now.Add(4 * time.Hour).Unix()
	wkReset := now.Add(72 * time.Hour).Unix()

	eng, err := NewQuotaEngine(nil, 25, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-claude", PeerID: "p1", Agent: "claude", WeeklyCapPct: 30}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-codex", PeerID: "p2", Agent: "codex", WeeklyCapPct: 10, FiveHourCapPct: 50}); err != nil {
		t.Fatal(err)
	}

	f64 := func(v float64) *float64 { return &v }
	i64 := func(v int64) *int64 { return &v }

	// Baseline for Codex (20% 5h, 15% 7d).
	_, _ = eng.IngestAdapterSample("lease-codex", adapters.TelemetrySample{
		FiveHourUsedPct:  f64(20),
		FiveHourResetsAt: i64(fhReset),
		SevenDayUsedPct:  f64(15),
		SevenDayResetsAt: i64(wkReset),
	})

	// Codex incurs tokens (no USD!) and hits 80% 5h (inside 25% reserve) + 20% 7d (+5% weekly).
	_, _ = eng.IngestAdapterSample("lease-codex", adapters.TelemetrySample{
		FiveHourUsedPct:  f64(80),
		FiveHourResetsAt: i64(fhReset),
		SevenDayUsedPct:  f64(20),
		SevenDayResetsAt: i64(wkReset),
		InputTokens:      500,
		OutputTokens:     200,
		Turns:            1,
	})

	codexRec, _ := eng.GetLease("lease-codex")
	if codexRec.State != protocol.LeasePaused || codexRec.PauseCause != PauseLenderReserve {
		t.Fatalf("codex lease = (%s, %s), want (paused, lender_reserve)", codexRec.State, codexRec.PauseCause)
	}
	if codexRec.UsedWeeklyPct < 4.9 {
		t.Fatalf("codex UsedWeeklyPct = %.2f, want ~5.0 (attributed from tokens without USD)", codexRec.UsedWeeklyPct)
	}

	// Claude lease and Claude's global snapshot MUST be completely unaffected.
	claudeRec, _ := eng.GetLease("lease-claude")
	if claudeRec.State != protocol.LeaseActive || claudeRec.UsedWeeklyPct != 0 {
		t.Fatalf("claude lease contaminated by codex telemetry: %+v", claudeRec)
	}
	if snap := eng.Snapshot(); snap.FiveHourUtilization != 0 {
		t.Fatalf("claude global FiveHourUtilization = %.2f, want 0", snap.FiveHourUtilization)
	}

	// Another Codex tick (+5% weekly -> 10% total) hits Codex WeeklyCapPct=10% -> expires Codex.
	_, _ = eng.IngestAdapterSample("lease-codex", adapters.TelemetrySample{
		FiveHourUsedPct:  f64(80),
		FiveHourResetsAt: i64(fhReset),
		SevenDayUsedPct:  f64(25),
		SevenDayResetsAt: i64(wkReset),
		InputTokens:      900,
		OutputTokens:     400,
		Turns:            2,
	})
	codexRec, _ = eng.GetLease("lease-codex")
	if codexRec.State != protocol.LeaseExpired {
		t.Fatalf("codex lease after hitting 10%% weekly cap = %s, want expired", codexRec.State)
	}
	claudeRec, _ = eng.GetLease("lease-claude")
	if claudeRec.State != protocol.LeaseActive {
		t.Fatalf("claude lease state = %s, want active", claudeRec.State)
	}
}

type fakeAdapterProcRunner struct {
	prompts []string
	resumes []string
	onTurn  func(turn int, stdout io.Writer)
}

func (r *fakeAdapterProcRunner) Start(_ context.Context, spec ProcessSpec) (Process, error) {
	p := newFakeProc()
	turn := len(r.prompts) + 1
	// Extract prompt and resume from Codex-style args: `exec resume ... <id> <prompt>`.
	prompt := ""
	resume := ""
	hasResume := false
	for _, a := range spec.Args {
		if a == "resume" {
			hasResume = true
		}
	}
	if len(spec.Args) > 0 {
		prompt = spec.Args[len(spec.Args)-1]
	}
	if hasResume && len(spec.Args) >= 2 {
		resume = spec.Args[len(spec.Args)-2]
	}
	r.prompts = append(r.prompts, prompt)
	r.resumes = append(r.resumes, resume)
	go func() {
		r.onTurn(turn, p.stdoutW)
		p.finish(0)
	}()
	return p, nil
}

func TestAdapterSession_EndToEndMultiTurnResumeAndHandoff(t *testing.T) {
	t.Parallel()

	// Use a real Codex adapter with a fake binary path and temp CODEX_HOME so Prepare/TurnArgs/NewParser are exercised.
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"token":"fake"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "models_cache.json"), []byte(`{"models":[{"slug":"gpt-5"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeCodexBin := filepath.Join(codexHome, "fake-codex")
	fakeScript := "#!/bin/sh\ncase \"$*\" in *enabled=true*) echo '[{\"type\":\"additional_tools\",\"tools\":[{\"type\":\"namespace\",\"name\":\"functions\",\"tools\":[{\"name\":\"request_user_input\"}]}]}]';; *) echo '[]';; esac\n"
	if runtime.GOOS == "windows" {
		fakeCodexBin += ".cmd"
		fakeScript = "@echo off\r\necho %* | findstr enabled=true >nul\r\nif errorlevel 1 (echo []) else (echo [{\"type\":\"additional_tools\",\"tools\":[{\"type\":\"namespace\",\"name\":\"functions\",\"tools\":[{\"name\":\"request_user_input\"}]}]}])\r\n"
	}
	if err := os.WriteFile(fakeCodexBin, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	codex := adapters.NewCodex()
	codex.Binary = fakeCodexBin
	codex.LenderHome = codexHome
	wrapped := &detectOKAdapter{Adapter: codex}
	reg, err := adapters.NewRegistry(wrapped)
	if err != nil {
		t.Fatal(err)
	}

	runner := &fakeAdapterProcRunner{
		onTurn: func(turn int, w io.Writer) {
			if turn == 1 {
				_, _ = io.WriteString(w, `{"type":"thread.started","thread_id":"thread-abc"}`+"\n")
				_, _ = io.WriteString(w, `{"type":"item.started","item":{"type":"mcp_tool_call","server":"remote","tool":"read_file","arguments":{"path":"notes.txt"}}}`+"\n")
				_, _ = io.WriteString(w, `{"type":"item.completed","item":{"type":"agent_message","text":"First reply"}}`+"\n")
				_, _ = io.WriteString(w, `{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":50}}`+"\n")
				return
			}
			_, _ = io.WriteString(w, `{"type":"item.completed","item":{"type":"agent_message","text":"Second reply"}}`+"\n")
			_, _ = io.WriteString(w, `{"type":"turn.completed","usage":{"input_tokens":120,"output_tokens":60}}`+"\n")
		},
	}

	tmp := t.TempDir()
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.DisplayName = "lender-codex"
	plat := &fakePlatform{baseDir: tmp + "/eph"}

	d, err := NewServer(ServerOptions{
		Config:        cfg,
		Paths:         config.Paths{ConfigDir: tmp + "/cfg", DataDir: tmp + "/data"},
		Platform:      plat,
		Adapters:      reg,
		LauncherOpts:  []LauncherOption{WithProcessRunner(runner), WithLaunchStagger(0)},
		TimerInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Stop() }()

	// Pair + Auth + Request Codex lease.
	code, _, _ := d.GeneratePairingCode()
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "p", protocol.PairRequest{Code: code, PeerName: "borrower"})
	pairEnv, _ := pairCodec.ReadEnvelope()
	pr, _ := protocol.DecodePayload[protocol.PairResponse](pairEnv)

	mux, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "a", protocol.AuthRequest{PeerID: pr.PeerID, Token: pr.Token})
	_, _ = ctrl.ReadEnvelope()

	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "l", protocol.LeaseRequest{RequestID: "r1", Agent: "codex", MaxHours: 1})
	leaseEnv, _ := ctrl.ReadEnvelope()
	la, _ := protocol.DecodePayload[protocol.LeaseApproval](leaseEnv)
	if !la.Approved || la.Agent != "codex" {
		t.Fatalf("codex lease approval = %+v", la)
	}

	// Open chat session.
	_ = ctrl.WriteMessage(protocol.MsgSessionOpen, "o", protocol.SessionOpen{
		LeaseID: la.LeaseID, SessionID: "sess-codex", Workdir: "/proj", Chat: true,
	})
	ackEnv, _ := ctrl.ReadEnvelope()
	ack, _ := protocol.DecodePayload[protocol.SessionOpenAck](ackEnv)
	if !ack.Accepted || ack.Agent != "codex" {
		t.Fatalf("session open ack = %+v", ack)
	}

	chatStream, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamChat, SessionID: "sess-codex"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = chatStream.Close() }()
	chatCodec := protocol.NewControlCodec(chatStream)

	runTurn := func(tid, prompt string) string {
		t.Helper()
		_ = chatCodec.WriteMessage(protocol.MsgTurnRequest, "", protocol.TurnRequest{SessionID: "sess-codex", TurnID: tid, Prompt: prompt})
		mcpS, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamMCP, SessionID: "sess-codex/" + tid})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, mcpS) }()
		var text strings.Builder
		for {
			env, err := chatCodec.ReadEnvelope()
			if err != nil {
				t.Fatalf("read turn %s: %v", tid, err)
			}
			if env.Type != protocol.MsgTurnEvent {
				continue
			}
			ev, _ := protocol.DecodePayload[protocol.TurnEvent](env)
			if ev.Kind == protocol.TurnError {
				t.Logf("turn %s error: %s", tid, ev.Text)
			}
			if ev.Kind == protocol.TurnTextDelta {
				text.WriteString(ev.Text)
			}
			if ev.Kind == protocol.TurnEnd {
				if ev.IsError {
					t.Fatalf("turn %s ended with error", tid)
				}
				return text.String()
			}
		}
	}

	if got := runTurn("t1", "inspect repo"); got != "First reply" {
		t.Fatalf("turn 1 text = %q, want First reply", got)
	}
	if got := runTurn("t2", "follow up"); got != "Second reply" {
		t.Fatalf("turn 2 text = %q, want Second reply", got)
	}
	// Telemetry outlives Prepare: its context must still be live between turns.
	if ctx := wrapped.telemetryContext(); ctx == nil {
		t.Fatal("StartTelemetry was not called")
	} else if ctx.Err() != nil {
		t.Fatalf("telemetry context is done (%v); polling stopped after Prepare", ctx.Err())
	}
	if len(runner.resumes) != 2 || runner.resumes[0] != "" || runner.resumes[1] != "thread-abc" {
		t.Fatalf("resumes = %v, want ['', 'thread-abc']", runner.resumes)
	}

	// Revoke lease -> verify handoff transcript contains user prompt, tool call, and assistant text.
	if _, err := d.RevokeLease(la.LeaseID, "done"); err != nil {
		t.Fatal(err)
	}
	var handoff protocol.SessionHandoff
	for {
		env, err := chatCodec.ReadEnvelope()
		if err != nil {
			t.Fatalf("read handoff: %v", err)
		}
		if env.Type == protocol.MsgSessionHandoff {
			handoff, _ = protocol.DecodePayload[protocol.SessionHandoff](env)
			break
		}
	}
	for _, want := range []string{"inspect repo", "- → remote.read_file", "First reply", "Second reply"} {
		if !strings.Contains(handoff.Transcript, want) {
			t.Errorf("handoff transcript missing %q:\n%s", want, handoff.Transcript)
		}
	}
	if strings.Contains(handoff.Transcript, "- → → ") {
		t.Errorf("handoff transcript contains duplicate arrow:\n%s", handoff.Transcript)
	}
}

func TestQuotaEngine_ClaudeResetDoesNotAffectCodexLease(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	q, err := NewQuotaEngine(nil, 25, WithQuotaClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateLease(LeaseCreateParams{ID: "lease-claude", PeerID: "p1", Agent: "claude"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateLease(LeaseCreateParams{ID: "lease-codex", PeerID: "p2", Agent: "codex"}); err != nil {
		t.Fatal(err)
	}
	// Pause Codex via Codex's own 5h reserve breach.
	r5 := now.Add(2 * time.Hour).Unix()
	fh80 := 80.0
	if _, err := q.IngestAdapterSample("lease-codex", adapters.TelemetrySample{
		FiveHourUsedPct:  &fh80,
		FiveHourResetsAt: &r5,
	}); err != nil {
		t.Fatal(err)
	}
	if rec, _ := q.GetLease("lease-codex"); rec.State != protocol.LeasePaused {
		t.Fatalf("codex state = %s, want paused", rec.State)
	}
	// Claude reports low 5h usage and rolls over its weekly window; Codex must stay paused (not resumed or expired).
	if _, err := q.IngestStatusLine("lease-claude", "s1", StatusLinePayload{
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 10, ResetsAt: FlexibleTime{now.Add(time.Hour)}},
			SevenDay: &RateLimitWindow{Utilization: 20, ResetsAt: FlexibleTime{now.Add(24 * time.Hour)}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.IngestStatusLine("lease-claude", "s1", StatusLinePayload{
		RateLimits: &RateLimits{
			FiveHour: &RateLimitWindow{Utilization: 15, ResetsAt: FlexibleTime{now.Add(time.Hour)}},
			SevenDay: &RateLimitWindow{Utilization: 1, ResetsAt: FlexibleTime{now.Add(8 * 24 * time.Hour)}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if rec, _ := q.GetLease("lease-claude"); rec.State != protocol.LeaseExpired {
		t.Fatalf("claude state after weekly reset = %s, want expired", rec.State)
	}
	if rec, _ := q.GetLease("lease-codex"); rec.State != protocol.LeasePaused {
		t.Fatalf("codex state after claude weekly reset + low 5h = %s, want paused", rec.State)
	}
}

type detectOKAdapter struct {
	adapters.Adapter
	mu     sync.Mutex
	telCtx context.Context // the context StartTelemetry got
}

func (d *detectOKAdapter) StartTelemetry(ctx context.Context, spec *adapters.LaunchSpec, onSample func(adapters.TelemetrySample)) (func(), error) {
	d.mu.Lock()
	d.telCtx = ctx
	d.mu.Unlock()
	return d.Adapter.StartTelemetry(ctx, spec, onSample)
}

func (d *detectOKAdapter) telemetryContext() context.Context {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.telCtx
}

func (d *detectOKAdapter) Detect(context.Context) adapters.DetectResult {
	return adapters.DetectResult{Agent: d.Name(), Binary: "/usr/bin/true", AuthOK: true}
}
