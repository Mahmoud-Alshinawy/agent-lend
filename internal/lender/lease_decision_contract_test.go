package lender

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

// The borrower shows these reasons as they are, so they are pinned word for
// word. Rows follow the order in which handleLeaseRequest checks: most rows
// also break a later rule, and must still get the earlier rule's reason.

func contractRegistry(t *testing.T, ads ...adapters.Adapter) *adapters.Registry {
	t.Helper()
	oc := installed("opencode")
	oc.KeyProviders = []string{"openrouter", "opencode"}
	if len(ads) == 0 {
		ads = []adapters.Adapter{
			&stubDetect{Adapter: adapters.NewCodex(), res: installed("codex")},
			&stubDetect{Adapter: adapters.NewOpenCode(), res: oc},
			&stubDetect{Adapter: adapters.NewAntigravity(), res: installed("agy")},
		}
	}
	reg, err := adapters.NewRegistry(ads...)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// popupTitle returns the title of the last approval dialog ("" if none).
func (h *chatHarness) popupTitle() string {
	h.plat.mu.Lock()
	defer h.plat.mu.Unlock()
	return h.plat.lastReq.Title
}

func TestLeaseDecision_RefusalsBeforeApproval(t *testing.T) {
	t.Parallel()
	const (
		noQuota     = "Lender has no quota to lend until the limit resets."
		weekUsed    = "Lender has no quota to lend until the limit resets (weekly limit reached)."
		weeklyOnly  = "Codex reported weekly usage but no current 5-hour quota. Request a new lease with --weekly and no --5h."
		usdOnly     = "invalid USD budget: minimum $0.01, whole cents required"
		usdCaps     = "USD leases cannot use percentage, token, turn or rollover caps"
		usdVersions = "USD enforcement requires updated lender and borrower versions"
	)
	pct := func(v float64) *proxypolicy.Window { return &proxypolicy.Window{UsedPct: v} }
	usd := func(r protocol.LeaseRequest, cents int64) protocol.LeaseRequest {
		r.USDVersion, r.Budget, r.MaxUSD = 1, proxypolicy.USD(cents)*proxypolicy.Cent, float64(cents)/100
		return r
	}
	openrouter := protocol.LeaseRequest{Agent: "opencode", Provider: "OpenRouter", Mode: "proxy"}
	with := func(r protocol.LeaseRequest, f func(*protocol.LeaseRequest)) protocol.LeaseRequest { f(&r); return r }

	// All requests share one daemon: a refusal must leave nothing behind.
	h := newChatHarness(t, harnessOpts{
		noLease:  true,
		adapters: contractRegistry(t),
		cfg: func(c *config.LenderConfig) {
			c.AllowedModels = []string{"gemini-3.1-flash-lite", "openai/gpt-4.1-mini"}
		},
	})
	for _, tt := range []struct {
		name    string
		windows *proxypolicy.Windows // Codex usage observed before the request
		req     protocol.LeaseRequest
		agent   string
		reason  string
	}{
		{name: "proxy: unknown agent", req: protocol.LeaseRequest{Agent: " Bogus ", Mode: "proxy", MaxUSD: 1}, agent: "bogus",
			reason: "bogus can't be lent in proxy mode; use `agent-lend use bogus --chat`"},
		{name: "proxy: usd cap", req: protocol.LeaseRequest{Mode: "proxy", MaxUSD: 1, MaxTurns: 1, MaxTokens: 1}, agent: "claude",
			reason: "--usd caps aren't supported in proxy mode (use --5h, --weekly or --tokens)"},
		{name: "proxy: turn cap", req: protocol.LeaseRequest{Mode: "proxy", MaxTurns: 1, MaxTokens: 1}, agent: "claude",
			reason: "--turns caps aren't supported in proxy mode: a turn is many API requests (use --5h, --weekly or --tokens)"},
		{name: "opencode-go: not opted in", req: protocol.LeaseRequest{Agent: "opencode-go", MaxUSD: 1}, agent: "opencode-go",
			reason: "lender hasn't opted in to OpenCode Go"},
		{name: "claude: token cap", req: protocol.LeaseRequest{MaxTokens: 1, USDVersion: 1}, agent: "claude",
			reason: "claude does not support --tokens caps (use --5h, --weekly, --usd, --turns, or --hours)"},
		{name: "gemini: no key", req: protocol.LeaseRequest{Agent: "agy", Provider: "gemini", Mode: "proxy"}, agent: "agy",
			reason: "Gemini Developer API lending unavailable or Flash Lite not permitted"},

		{name: "chat: unknown agent", req: protocol.LeaseRequest{Agent: "bogus", MaxUSD: 1}, agent: "bogus",
			reason: `unknown agent: "bogus" (known: agy, antigravity, codex, opencode)`},
		{name: "chat: experimental agent", req: protocol.LeaseRequest{Agent: "agy", MaxUSD: 1}, agent: "agy",
			reason: `agent is experimental and disabled by lender config: "agy"; set allow_experimental_agents to true in the lender config to lend it`},
		{name: "opencode: unsupported provider", req: protocol.LeaseRequest{Agent: "opencode", Provider: "groq", WeeklyPct: 1}, agent: "opencode",
			reason: `OpenCode provider "groq" is unsupported for paid API lending`},
		{name: "opencode: provider not allowed", req: protocol.LeaseRequest{Agent: "opencode", Provider: "opencode", WeeklyPct: 1}, agent: "opencode",
			reason: `opencode provider "opencode" is not in lender's allowed_opencode_providers (anthropic, deepseek, openai, openrouter)`},
		{name: "opencode: weekly cap", req: protocol.LeaseRequest{Agent: "opencode", Provider: "openai", WeeklyPct: 1, FiveHourPct: 1}, agent: "opencode",
			reason: `agent "opencode" does not support --weekly percentage caps`},
		{name: "opencode: 5h cap", req: protocol.LeaseRequest{Agent: "opencode", Provider: "openai", FiveHourPct: 1}, agent: "opencode",
			reason: `agent "opencode" does not support --5h percentage caps`},
		{name: "opencode: no API key", req: protocol.LeaseRequest{Agent: "opencode", Provider: "openai"}, agent: "opencode",
			reason: `lender has no API key for OpenCode provider "openai"`},
		{name: "codex: usd cap", req: protocol.LeaseRequest{Agent: "codex", MaxUSD: 1, USDVersion: 1}, agent: "codex",
			reason: `agent "codex" does not support --usd budget caps`},

		{name: "opencode: unpriced model", req: with(openrouter, func(r *protocol.LeaseRequest) { r.RequestedModel = "nope" }), agent: "opencode",
			reason: "requested model is unpriced or disallowed"},
		{name: "opencode: no USD version", req: openrouter, agent: "opencode", reason: usdVersions},
		{name: "opencode: part of a cent", req: with(usd(openrouter, 1), func(r *protocol.LeaseRequest) { r.Budget++; r.AllowRollover = true }), agent: "opencode", reason: usdOnly},
		{name: "opencode: mixed caps", req: with(usd(openrouter, 25), func(r *protocol.LeaseRequest) { r.AllowRollover = true }), agent: "opencode", reason: usdCaps},
		{name: "opencode: budget too small", req: usd(openrouter, 25), agent: "opencode",
			reason: "budget $0.25 is below the minimum $0.42 required for openai/gpt-4.1-mini"},

		{name: "codex: USD fields", req: protocol.LeaseRequest{Agent: "codex", USDVersion: 1}, agent: "codex", reason: "unsupported USD lease mode"},
		{name: "codex: weekly window only", windows: &proxypolicy.Windows{SevenDay: pct(10)},
			req: protocol.LeaseRequest{Agent: "codex", Mode: "proxy", FiveHourPct: 5, USDVersion: 1}, agent: "codex", reason: weeklyOnly},
		{name: "codex: weekly used up", windows: &proxypolicy.Windows{SevenDay: pct(100)},
			req: protocol.LeaseRequest{Agent: "codex", Mode: "proxy", FiveHourPct: 5}, agent: "codex", reason: weekUsed},
		{name: "codex: inside the reserve", windows: &proxypolicy.Windows{FiveHour: pct(75), SevenDay: pct(100)},
			req: protocol.LeaseRequest{Agent: "codex", USDVersion: 1}, agent: "codex", reason: noQuota},
	} {
		if tt.windows != nil {
			h.d.quota.ObserveExternal("codex", *tt.windows)
			h.clock.Advance(time.Second)
		}
		tt.req.RequestID = tt.name
		got := h.conn.requestLease(tt.req)
		if got.Approved || got.LeaseID != "" || got.RequestID != tt.name || got.Agent != tt.agent || got.Reason != tt.reason {
			t.Errorf("%s:\n got agent %q, reason %q (approved %v)\nwant agent %q, reason %q", tt.name, got.Agent, got.Reason, got.Approved, tt.agent, tt.reason)
		}
	}
	if err := h.paths.SaveGeminiKey([]byte("test-fake-key-1234567890")); err != nil {
		t.Fatal(err)
	}
	if got := h.conn.requestLease(protocol.LeaseRequest{Agent: "agy", Provider: "gemini", Mode: "proxy", RequestedModel: "gemini-3.6-flash"}); got.Approved || got.Reason != "Gemini model not allowed by the lender" {
		t.Errorf("disallowed Gemini model = %+v", got)
	}
	if title := h.popupTitle(); title != "" {
		t.Errorf("a refused request opened the dialog %q", title)
	}
	if n := len(h.d.quota.ListLeases()); n != 0 {
		t.Errorf("refusals left %d leases", n)
	}

	// An undecodable request gets an error message, not a lease.approval.
	if err := h.conn.ctrl.WriteMessage(protocol.MsgLeaseRequest, "bad", "not an object"); err != nil {
		t.Fatal(err)
	}
	if e, err := protocol.DecodePayload[protocol.ErrorMessage](h.conn.next(protocol.MsgError)); err != nil || e.Code != "bad_request" || e.Message != "invalid lease.request payload" || e.RefID != "bad" {
		t.Errorf("bad payload answer = %+v, %v", e, err)
	}
}

func TestLeaseDecision_ClaudeLoginMissing(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "claude.exe") // exists, but is no program
	if err := os.WriteFile(bin, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	h := newChatHarness(t, harnessOpts{noLease: true, credDir: t.TempDir(), cfg: func(c *config.LenderConfig) { c.ClaudeBinary = bin }})
	h.d.launcher.runner = ExecRunner{} // detection trusts any other runner
	got := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", Mode: "proxy"})
	if want := "claude: lender's Claude subscription login is missing or expired. Sign in on the lender and retry"; got.Approved || got.Reason != want {
		t.Errorf("approval = %+v, want %q", got, want)
	}
}

func TestLeaseDecision_OpenCodeGoRules(t *testing.T) {
	t.Parallel()
	h, _ := newGoHarness(t, true, nil)
	h.d.cfg.AllowedModels = []string{"kimi-k3"}
	for _, tt := range []struct {
		change func(*protocol.LeaseRequest)
		reason string
	}{
		{func(r *protocol.LeaseRequest) { r.Mode, r.MaxUSD = "chat", 1 }, "OpenCode Go requires proxy mode and provider opencode-go"},
		{func(r *protocol.LeaseRequest) { r.MaxUSD, r.MaxTokens = 1, 1 }, "OpenCode Go requires a zero paid budget"},
		{func(r *protocol.LeaseRequest) { r.MaxTokens, r.WeeklyPct = 1, 101 }, "OpenCode Go supports percentage caps with --5h and --weekly"},
		{func(r *protocol.LeaseRequest) { r.WeeklyPct, r.RequestedModel = 101, "other" }, "OpenCode Go caps must be percentages from 0 to 100"},
		{func(r *protocol.LeaseRequest) { r.RequestedModel = "opencode-go/other" }, "lender disallows OpenCode Go model other"},
		{func(*protocol.LeaseRequest) { h.d.proxy.goBillingBlocked.Store(true) },
			"OpenCode Go lending is suspended after unexpected billing. Check Use balance and your paid budget on the lender before restarting agent-lend."},
	} {
		req := goRequest()
		tt.change(&req)
		if got := h.conn.requestLease(req); got.Approved || got.Agent != "opencode-go" || got.Reason != tt.reason {
			t.Errorf("approval = %+v, want %q", got, tt.reason)
		}
	}
	if h.up.n() != 0 {
		t.Errorf("refusals sent %d upstream requests", h.up.n())
	}
}

// hookPlatform runs answer in place of the approval dialog.
type hookPlatform struct {
	*fakePlatform
	answer func(context.Context) (platform.ApprovalResult, error)
	notes  chan platform.Notification
}

func (p *hookPlatform) RequestApproval(ctx context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	_, _ = p.fakePlatform.RequestApproval(ctx, req) // records the dialog
	return p.answer(ctx)
}

func (p *hookPlatform) Notify(_ context.Context, n platform.Notification) error {
	p.notes <- n
	return nil
}

func hookedHarness(t *testing.T, o harnessOpts) (*chatHarness, *hookPlatform) {
	t.Helper()
	o.noLease = true
	h := newChatHarness(t, o)
	p := &hookPlatform{fakePlatform: h.plat, notes: make(chan platform.Notification, 4)}
	h.d.plat = p
	return h, p
}

// editPeer changes the borrower's record in peers.json, as the CLI does.
func (h *chatHarness) editPeer(change func(*config.Peer)) error {
	store, err := config.LoadPeers(h.paths.PeersPath())
	if err != nil {
		return err
	}
	p, ok := store.GetByID(h.peerID)
	if !ok {
		return errors.New("peer missing")
	}
	change(&p)
	if err := store.Upsert(p); err != nil {
		return err
	}
	return config.SavePeers(h.paths.PeersPath(), store)
}

func revoke(p *config.Peer) { p.Revoked = true }

func TestLeaseDecision_ApprovalOutcomes(t *testing.T) {
	t.Parallel()
	h, p := hookedHarness(t, harnessOpts{adapters: contractRegistry(t)})
	for _, tt := range []struct {
		name    string
		outcome platform.ApprovalOutcome
		err     error
		revoke  bool
		reason  string
	}{
		{name: "denied", outcome: platform.Denied, reason: "denied by lender"},
		{name: "timed out", outcome: platform.TimedOut, reason: "approval request timed out"},
		{name: "dialog failed", err: errors.New("no display"), reason: "approval dialog error: no display"},
		// Last: it ends the pairing. The lender said yes, but too late.
		{name: "revoked while pending", outcome: platform.ApprovedOnce, revoke: true, reason: "peer access has been revoked"},
	} {
		p.answer = func(context.Context) (platform.ApprovalResult, error) {
			if tt.revoke {
				if err := h.editPeer(revoke); err != nil {
					t.Error(err)
				}
			}
			return platform.ApprovalResult{Outcome: tt.outcome}, tt.err
		}
		got := h.conn.requestLease(protocol.LeaseRequest{RequestID: tt.name, Agent: "codex", Mode: "proxy", WeeklyPct: 5})
		// These answers do not name the agent, unlike the earlier refusals.
		if got.Approved || got.RequestID != tt.name || got.Agent != "" || got.Reason != tt.reason {
			t.Errorf("%s: approval = %+v, want reason %q", tt.name, got, tt.reason)
		}
	}
	if n := len(h.d.quota.ListLeases()); n != 0 {
		t.Errorf("refusals left %d leases", n)
	}
	// From now on the connection itself refuses.
	if err := h.conn.ctrl.WriteMessage(protocol.MsgLeaseRequest, "after", protocol.LeaseRequest{}); err != nil {
		t.Fatal(err)
	}
	if e, _ := protocol.DecodePayload[protocol.ErrorMessage](h.conn.next(protocol.MsgError)); e.Code != "peer_revoked" || e.Message != "peer access has been revoked" {
		t.Errorf("request after revocation = %+v", e)
	}
}

// revokingDetect revokes the borrower while its request is being checked.
type revokingDetect struct {
	stubDetect
	revoke func()
}

func (r *revokingDetect) Detect(ctx context.Context) adapters.DetectResult {
	r.revoke()
	return r.stubDetect.Detect(ctx)
}

func TestLeaseDecision_RevokedBeforeDialog(t *testing.T) {
	t.Parallel()
	ad := &revokingDetect{stubDetect: stubDetect{Adapter: adapters.NewCodex(), res: installed("codex")}}
	h := newChatHarness(t, harnessOpts{noLease: true, adapters: contractRegistry(t, ad), cfg: func(c *config.LenderConfig) { c.AutoApproveTrusted = true }})
	ad.revoke = func() {
		if err := h.editPeer(revoke); err != nil {
			t.Error(err)
		}
	}
	got := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", Agent: "codex", Mode: "proxy"})
	if got.Approved || got.Reason != "peer access has been revoked" || h.popupTitle() != "" {
		t.Errorf("approval = %+v, dialog %q", got, h.popupTitle())
	}
}

func TestLeaseDecision_AutoApprove(t *testing.T) {
	t.Parallel()
	denied := func(context.Context) (platform.ApprovalResult, error) {
		return platform.ApprovalResult{Outcome: platform.Denied}, nil
	}
	codex := protocol.LeaseRequest{RequestID: "r", Agent: "Codex", Mode: "proxy", WeeklyPct: 5, MaxHours: 1}
	paid := protocol.LeaseRequest{RequestID: "paid", Agent: "opencode", Provider: "openrouter", Mode: "proxy", USDVersion: 1, Budget: proxypolicy.Dollar, MaxUSD: 1}

	t.Run("trust everyone", func(t *testing.T) {
		t.Parallel()
		h, p := hookedHarness(t, harnessOpts{adapters: contractRegistry(t), cfg: func(c *config.LenderConfig) { c.AutoApproveTrusted = true }})
		p.answer = denied
		got := h.conn.requestLease(codex)
		if !got.Approved || got.LeaseID == "" || got.ExpiresAt == nil || h.popupTitle() != "" {
			t.Fatalf("approval = %+v, dialog %q", got, h.popupTitle())
		}
		got.LeaseID, got.ExpiresAt = "", nil
		raw, _ := json.Marshal(got)
		if want := `{"request_id":"r","agent":"codex","approved":true,"granted_duration_seconds":3600,"mode":"proxy"}`; canonicalJSON(t, raw) != canonicalJSON(t, []byte(want)) {
			t.Errorf("approval = %s, want %s", raw, want)
		}
		// Spending money always needs a person.
		if got := h.conn.requestLease(paid); got.Approved || got.Reason != "denied by lender" || h.popupTitle() == "" {
			t.Errorf("paid approval = %+v, dialog %q", got, h.popupTitle())
		}
	})
	t.Run("one borrower's rule", func(t *testing.T) {
		t.Parallel()
		h, p := hookedHarness(t, harnessOpts{adapters: contractRegistry(t)})
		p.answer = denied
		if err := h.editPeer(func(p *config.Peer) {
			p.AutoApprove = &config.AutoApprovePolicy{Enabled: true, MaxHours: 1, AllowedAgents: []string{"codex", "opencode"}}
		}); err != nil {
			t.Fatal(err)
		}
		if got := h.conn.requestLease(codex); !got.Approved || h.popupTitle() != "" {
			t.Fatalf("approval = %+v, dialog %q", got, h.popupTitle())
		}
		select {
		case n := <-p.notes:
			if n.Title != "Agent-Lend Auto-Approved" || n.Body != "Approved codex lease for borrower-laptop (1h0m0s)" {
				t.Errorf("notification = %+v", n)
			}
		case <-time.After(10 * time.Second):
			t.Error("no notification")
		}
		paid.MaxHours = 1
		if got := h.conn.requestLease(paid); got.Approved || got.Reason != "denied by lender" {
			t.Errorf("paid approval = %+v", got)
		}
	})
}

func TestLeaseDecision_TooManyPending(t *testing.T) {
	t.Parallel()
	h, p := hookedHarness(t, harnessOpts{adapters: contractRegistry(t)})
	release := make(chan struct{})
	p.answer = func(ctx context.Context) (platform.ApprovalResult, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return platform.ApprovalResult{Outcome: platform.Denied}, nil
	}
	req := protocol.LeaseRequest{RequestID: "waiting", Agent: "codex", Mode: "proxy"}
	for range 4 {
		if err := h.conn.ctrl.WriteMessage(protocol.MsgLeaseRequest, "w", req); err != nil {
			t.Fatal(err)
		}
	}
	req.RequestID = "fifth"
	if got := h.conn.requestLease(req); got.RequestID != "fifth" || got.Reason != "too many concurrent lease approval requests" {
		t.Errorf("fifth request = %+v", got)
	}
	close(release)
	for range 4 {
		if got, _ := protocol.DecodePayload[protocol.LeaseApproval](h.conn.next(protocol.MsgLeaseApproval)); got.Reason != "denied by lender" {
			t.Errorf("waiting request = %+v", got)
		}
	}
}
