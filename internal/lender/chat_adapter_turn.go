package lender

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func buildAdapterRegistry(cfg config.LenderConfig) *adapters.Registry {
	codex := adapters.NewCodex()
	if cfg.CodexBinary != "" {
		codex.Binary = cfg.CodexBinary
	}
	oc := adapters.NewOpenCode()
	if cfg.OpenCodeBinary != "" {
		oc.Binary = cfg.OpenCodeBinary
	}
	agy := adapters.NewAntigravity()
	if cfg.AntigravityBinary != "" {
		agy.Binary = cfg.AntigravityBinary
	}
	reg, err := adapters.NewRegistry(codex, oc, agy)
	if err != nil {
		return adapters.DefaultRegistry()
	}
	return reg
}

func canonicalOpenCodeProvider(allowed []string, provider string) string {
	p := strings.TrimSpace(provider)
	if p == "" {
		return ""
	}
	for _, entry := range allowed {
		trimmed := strings.TrimSpace(entry)
		if strings.EqualFold(trimmed, p) {
			return trimmed
		}
	}
	return ""
}

func isOpenCodeProviderAllowed(allowed []string, provider string) bool {
	return canonicalOpenCodeProvider(allowed, provider) != ""
}

// validateAdapterLeaseRequest resolves a non-Claude agent, enforces OpenCode's
// fail-closed provider allowlist, checks requested caps against adapter.Limits(),
// and runs adapter.Detect(ctx) so an unusable agent fails before the approval popup.
func validateAdapterLeaseRequest(ctx context.Context, reg *adapters.Registry, cfg config.LenderConfig, req protocol.LeaseRequest) (adapters.Adapter, error) {
	ad, err := reg.Resolve(req.Agent, cfg.AllowExperimentalAgents)
	if err != nil {
		return nil, err
	}
	if ad.Name() == "opencode" {
		if !slices.ContainsFunc(config.SupportedOpenCodeProviders(), func(p string) bool {
			return strings.EqualFold(p, strings.TrimSpace(req.Provider))
		}) {
			return nil, fmt.Errorf("OpenCode provider %q is unsupported for paid API lending", req.Provider)
		}
		if !isOpenCodeProviderAllowed(cfg.AllowedOpenCodeProviders, req.Provider) {
			if len(cfg.AllowedOpenCodeProviders) == 0 {
				return nil, errors.New("opencode is disabled: lender has no allowed_opencode_providers configured")
			}
			return nil, fmt.Errorf("opencode provider %q is not in lender's allowed_opencode_providers (%s)", req.Provider, strings.Join(cfg.AllowedOpenCodeProviders, ", "))
		}
		if strings.EqualFold(strings.TrimSpace(req.Provider), proxypolicy.OpenCodeConsoleProvider) && req.Mode != protocol.ModeProxy {
			return nil, errors.New("OpenCode Console paid API lending requires proxy mode")
		}
	}
	limits := ad.Limits()
	if req.WeeklyPct > 0 && !limits.WeeklyPct {
		return nil, fmt.Errorf("agent %q does not support --weekly percentage caps", ad.Name())
	}
	if req.FiveHourPct > 0 && !limits.FiveHourPct {
		return nil, fmt.Errorf("agent %q does not support --5h percentage caps", ad.Name())
	}
	if req.MaxUSD > 0 && !limits.USD {
		return nil, fmt.Errorf("agent %q does not support --usd budget caps", ad.Name())
	}
	if req.MaxTurns > 0 && !limits.Turns {
		return nil, fmt.Errorf("agent %q does not support --turns caps", ad.Name())
	}
	if req.MaxTokens > 0 && !limits.Tokens {
		return nil, fmt.Errorf("agent %q does not support --tokens caps", ad.Name())
	}

	detectCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res := ad.Detect(detectCtx)
	if res.CheckFailed {
		return nil, fmt.Errorf("%s: %s", ad.Name(), reasonCheckFailed)
	}
	if res.Binary == "" || !res.AuthOK || res.Problem != "" {
		return nil, fmt.Errorf("agent %q is not usable on lender. Run agent-lend doctor there", ad.Name())
	}
	if req.Mode == protocol.ModeProxy {
		if res.ProxyProblem != "" {
			return nil, errors.New(res.ProxyProblem)
		}
	} else if res.ChatProblem != "" {
		return nil, fmt.Errorf("%s chat is unavailable on the lender. Run agent-lend doctor there", ad.Name())
	}
	// Real detection always lists the API-key integrations when it succeeds.
	if ad.Name() == "opencode" && !slices.ContainsFunc(res.KeyProviders, func(k string) bool {
		return strings.EqualFold(strings.TrimSpace(k), strings.TrimSpace(req.Provider))
	}) {
		return nil, fmt.Errorf("lender has no API key for OpenCode provider %q", req.Provider)
	}
	return ad, nil
}

// adapterNoQuotaReason refuses, before the approval popup, a lease for an
// agent that can report its quota windows when they are already inside the
// lender reserve (or the weekly window is used up). An unreadable quota
// refuses too: the reserve can't be checked.
func adapterNoQuotaReason(ctx context.Context, q *QuotaEngine, ad adapters.Adapter, model string) (string, *time.Time) {
	prober, ok := ad.(adapters.UsageProber)
	if !ok {
		return "", nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	sample, err := prober.ProbeUsage(probeCtx, model)
	if err != nil {
		return fmt.Sprintf("Lender couldn't read its %s quota to check the reserve: %v", ad.Name(), err), nil
	}
	return q.noQuotaReason(adapterUsageReading(sample))
}

func adapterUsageReading(s adapters.TelemetrySample) UsageReading {
	window := func(pct *float64, resetsAt *int64) *windowSnapshot {
		if pct == nil {
			return nil
		}
		w := &windowSnapshot{UsedPct: *pct}
		if resetsAt != nil && *resetsAt > 0 {
			w.ResetsAt = time.Unix(*resetsAt, 0).UTC()
		}
		return w
	}
	return UsageReading{
		FiveHour: window(s.FiveHourUsedPct, s.FiveHourResetsAt),
		SevenDay: window(s.SevenDayUsedPct, s.SevenDayResetsAt),
	}
}

func (s *chatSession) ensureAdapterPrepared(ctx context.Context, model string) error {
	s.mu.Lock()
	if s.adapterSpec != nil && s.adapterModel == model {
		s.mu.Unlock()
		return nil
	}
	oldStop := s.stopTelemetry
	oldHook := s.agyHook
	oldSpec := s.adapterSpec
	s.stopTelemetry = nil
	s.agyHook = nil
	s.adapterSpec = nil
	if oldSpec != nil {
		// Changing model tears down the old adapter workspace, so prior
		// conversation resume IDs inside that ephemeral dir are no longer valid.
		s.claudeID = ""
		s.resumable = false
	}
	s.mu.Unlock()
	if oldStop != nil {
		oldStop()
	}
	if oldHook != nil {
		_ = oldHook.Close()
	}
	if oldSpec != nil && oldSpec.Cleanup != nil {
		_ = oldSpec.Cleanup()
	}

	secret, err := generateIPCSecret()
	if err != nil {
		return err
	}
	instID, err := randomID("inst")
	if err != nil {
		return err
	}

	ipcEnv := []string{EnvIPCSecret + "=" + secret}
	var agySrv *AgyHookServer
	if s.adapter.Name() == "agy" {
		leaseGate := s.d.getOrCreateLeaseGate(s.leaseID)
		agySrv, err = StartAgyHookServer(s.ws.Dir.Path, s.leaseID, instID, secret, s.d.quota, leaseGate, s.gate)
		if err != nil {
			return fmt.Errorf("start agy hook IPC: %w", err)
		}
		ipcEnv = append(ipcEnv, EnvAgyHookAddr+"="+agySrv.Addr())
	}

	rec, _ := s.d.quota.GetLease(s.leaseID)
	var ln net.Listener
	var base, key string
	if s.adapter.Name() == "opencode" {
		if rec.Balance.Version != protocol.USDVersion || s.d.proxy == nil {
			return errLedger
		}
		ln, key, err = s.d.proxy.chatListener(rec)
		if err != nil {
			return err
		}
		base = "http://" + ln.Addr().String()
		if strings.EqualFold(rec.Provider, "anthropic") {
			base += "/v1"
		}
	}
	spec, err := s.adapter.Prepare(ctx, adapters.PrepareOpts{
		ProxyURL:            base,
		ProxyKey:            key,
		SessionID:           s.id,
		SelfExe:             s.d.launcher.selfExe,
		Model:               model,
		Provider:            rec.Provider,
		BorrowerWorkdir:     s.open.Workdir,
		SystemPromptContext: s.open.SystemPromptContext,
		Private:             rec.Private,
		IPCEnv:              ipcEnv,
		BaseEnv:             os.Environ(),
		Dirs:                s.d.plat,
	})
	if err != nil {
		if ln != nil {
			_ = ln.Close()
		}
		if agySrv != nil {
			_ = agySrv.Close()
		}
		return err
	}

	if ln != nil {
		cleanup := spec.Cleanup
		spec.Cleanup = func() error { _ = ln.Close(); return cleanup() }
	}
	parser := spec.NewParser()
	// ctx only bounds Prepare; telemetry lives until stopTel is called.
	var stopTel func()
	var telErr error
	if rec.Balance.Version == 0 {
		stopTel, telErr = s.adapter.StartTelemetry(context.WithoutCancel(ctx), spec, func(sample adapters.TelemetrySample) {
			_, _ = s.d.quota.ingestAdapterSampleForSession(s.leaseID, instID, sample)
			s.emitSampleUsage("", sample)
		})
	}
	if telErr != nil {
		s.d.logf("lease %s session %s: adapter telemetry error: %v", s.leaseID, s.id, telErr)
	}

	s.mu.Lock()
	s.adapterSecret = secret
	s.adapterModel = model
	s.adapterInstID = instID
	s.adapterSpec = spec
	s.adapterParser = parser
	s.agyHook = agySrv
	s.stopTelemetry = stopTel
	s.mu.Unlock()
	return nil
}

func (s *chatSession) leaseUsageEvent(turnID string) protocol.TurnEvent {
	ev := protocol.TurnEvent{
		TurnID: turnID,
		Kind:   protocol.TurnUsage,
	}
	rec, ok := s.d.quota.GetLease(s.leaseID)
	if !ok {
		return ev
	}
	ev.Balance = rec.Balance
	ev.Provider = rec.Provider
	fh := rec.UsedFiveHourPct
	wk := rec.UsedWeeklyPct
	usd := rec.UsedUSD
	ev.UsedFiveHourPct = &fh
	ev.UsedWeeklyPct = &wk
	ev.UsedUSD = &usd
	if rec.FiveHourCapPct > 0 {
		v := rec.FiveHourCapPct
		ev.FiveHourCapPct = &v
	}
	if rec.WeeklyCapPct > 0 {
		v := rec.WeeklyCapPct
		ev.WeeklyCapPct = &v
	}
	if rec.MaxUSD > 0 {
		v := rec.MaxUSD
		ev.MaxUSD = &v
	}
	ev.UsedTurns = rec.UsedTurns
	ev.MaxTurns = rec.MaxTurns
	ev.UsedTokens = rec.UsedInputTokens + rec.UsedOutputTokens
	ev.MaxTokens = rec.MaxTokens
	ev.ExpiresAt = rec.ExpiresAt
	return ev
}

func (s *chatSession) emitSampleUsage(turnID string, sample adapters.TelemetrySample) {
	ev := s.leaseUsageEvent(turnID)
	if ev.Balance.Version != 0 {
		s.send(ev)
		return
	}
	ev.FiveHourPct = sample.FiveHourUsedPct
	ev.WeeklyPct = sample.SevenDayUsedPct
	ev.CostUSD = sample.TotalCostUSD
	if sample.FiveHourResetsAt != nil && *sample.FiveHourResetsAt > 0 {
		t := time.Unix(*sample.FiveHourResetsAt, 0).UTC()
		ev.ResetsAt = &t
	}
	s.send(ev)
}

func (s *chatSession) runAdapterTurn(t *chatTurn, req protocol.TurnRequest) {
	var failed string
	var interrupted bool
	defer func() {
		s.clearTurn(t)
		if failed != "" {
			s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnError, Text: failed, IsError: true})
		}
		s.send(s.leaseUsageEvent(t.id))
		s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnEnd, Interrupted: interrupted, IsError: failed != ""})
	}()

	model, err := s.applyTurnModel(req.Model)
	if err != nil {
		failed = err.Error()
		return
	}

	s.mu.Lock()
	s.relay.add("user", req.Prompt)
	s.mu.Unlock()

	prepCtx, prepCancel := context.WithCancel(context.Background())
	prepDone := make(chan struct{})
	go func() {
		select {
		case <-s.gate.Done():
			prepCancel()
		case <-s.d.stopCh:
			prepCancel()
		case <-prepDone:
		}
	}()
	prepErr := s.ensureAdapterPrepared(prepCtx, model)
	close(prepDone)
	prepCancel()
	if prepErr != nil {
		failed = fmt.Sprintf("could not prepare %s on the lender: %v", s.adapter.Name(), prepErr)
		return
	}

	if req.NewConversation {
		s.mu.Lock()
		s.claudeID, s.resumable = "", false
		s.relay = transcriptLog{}
		s.mu.Unlock()
	}
	s.mu.Lock()
	resumeID := ""
	if s.resumable {
		resumeID = s.claudeID
	}
	spec := s.adapterSpec
	parser := s.adapterParser
	secret := s.adapterSecret
	instID := s.adapterInstID
	s.mu.Unlock()

	var mcpStream io.ReadWriteCloser
	timer := time.NewTimer(turnMCPTimeout)
	select {
	case mcpStream = <-s.mcpSlot(t.id):
		timer.Stop()
	case <-timer.C:
		s.mu.Lock()
		delete(s.mcp, t.id)
		s.mu.Unlock()
		failed = "timed out waiting for the borrower's tool stream"
		return
	case <-s.gate.Done():
		timer.Stop()
		return
	}
	defer func() { _ = mcpStream.Close() }()

	leaseGate := s.d.getOrCreateLeaseGate(s.leaseID)
	bridge, err := StartMCPBridgeServer(s.ws.Dir.Path, s.id+"-"+t.id, secret, mcpStream, leaseGate, s.gate)
	if err != nil {
		failed = "could not start MCP bridge: " + err.Error()
		return
	}
	defer func() { _ = bridge.Close() }()

	argv, err := spec.TurnArgs(req.Prompt, resumeID)
	if err != nil {
		failed = err.Error()
		return
	}
	turnEnv := setEnvVar(spec.Env, EnvMCPBridgeAddr, bridge.Addr())

	if err := s.d.launcher.waitStagger(context.Background()); err != nil {
		failed = err.Error()
		return
	}

	proc, err := s.d.launcher.runner.Start(context.Background(), ProcessSpec{
		Path: spec.Command,
		Args: argv,
		Env:  turnEnv,
		Dir:  spec.Dir,
	})
	if err != nil {
		failed = fmt.Sprintf("could not start %s on the lender: %v", s.adapter.Name(), err)
		return
	}
	_ = proc.Stdin().Close()

	t.mu.Lock()
	t.proc = proc
	alreadyInterrupted := t.interrupted
	t.mu.Unlock()
	if alreadyInterrupted {
		_ = proc.Kill()
	}

	stderr := &tailBuffer{max: maxStderrBytes}
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(stderr, proc.Stderr())
	}()

	handleEvents := func(evs []adapters.ExecEvent) {
		for _, ev := range evs {
			switch ev.Kind {
			case adapters.EventTextDelta:
				s.mu.Lock()
				s.relay.add("assistant", ev.Text)
				s.mu.Unlock()
				s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnTextDelta, Text: ev.Text})
			case adapters.EventToolCall:
				s.mu.Lock()
				s.relay.add("tool", strings.TrimSpace(ev.ToolName+" "+ev.ToolBrief))
				s.mu.Unlock()
				s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnToolCall, Tool: ev.ToolName, Text: ev.ToolBrief})
			case adapters.EventToolResult:
				s.send(protocol.TurnEvent{TurnID: t.id, Kind: protocol.TurnToolResult, Tool: ev.ToolName, Text: ev.ToolBrief, IsError: ev.IsError})
			case adapters.EventUsage:
				if ev.Sample != nil {
					_, _ = s.d.quota.ingestAdapterSampleForSession(s.leaseID, instID, *ev.Sample)
					s.emitSampleUsage(t.id, *ev.Sample)
				}
			case adapters.EventError:
				if ev.Text != "" {
					failed = ev.Text
				}
			case adapters.EventTurnEnd:
				if ev.SessionID != "" {
					s.mu.Lock()
					s.claudeID = ev.SessionID
					s.resumable = true
					s.mu.Unlock()
				}
			}
		}
	}

	sc := bufio.NewScanner(proc.Stdout())
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		if parser != nil {
			handleEvents(parser.Parse(sc.Bytes()))
		}
	}

	<-stderrDone
	exitCode, waitErr := proc.Wait()
	if parser != nil {
		handleEvents(parser.Finish())
	}

	t.mu.Lock()
	interrupted = t.interrupted
	t.mu.Unlock()

	if !interrupted && failed == "" && (waitErr != nil || exitCode != 0) {
		if line := lastLine(stderr.String()); line != "" {
			failed = fmt.Sprintf("%s failed: %s", s.adapter.Name(), truncateRunes(line, 200))
		} else {
			failed = fmt.Sprintf("%s exited with code %d", s.adapter.Name(), exitCode)
		}
	}
}

func setEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			out = append(out, prefix+val)
			replaced = true
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, prefix+val)
	}
	return out
}
