package lender

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// fixtureGroups mirror internal/adapters/testdata/agy_usage.json joined with
// agy_models.txt: Gemini at 70.25% of 5h and 98.28% weekly; the Claude/GPT
// group past its weekly limit (its 5h bucket disabled, so no reading).
func fixtureGroups() (groups []adapters.ModelGroup, fiveHourReset, geminiWeekly, claudeWeekly time.Time) {
	fiveHourReset = time.Date(2026, 12, 12, 3, 27, 50, 0, time.UTC)
	geminiWeekly = time.Date(2026, 12, 16, 17, 44, 43, 0, time.UTC)
	claudeWeekly = time.Date(2026, 12, 18, 1, 41, 3, 0, time.UTC)
	groups = []adapters.ModelGroup{
		{
			Name:             "Gemini Models",
			Models:           []string{"gemini-4-neon-high", "gemini-4-neon-low", "gemini-4-carbon-medium", "gemini-pro-orchestrator"},
			FiveHourUsedPct:  pf(70.25),
			FiveHourResetsAt: pi(fiveHourReset.Unix()),
			SevenDayUsedPct:  pf(98.28),
			SevenDayResetsAt: pi(geminiWeekly.Unix()),
		},
		{
			Name:             "Claude and GPT models",
			Models:           []string{"claude-opus-5-5-high", "claude-sonnet-5-5"},
			SevenDayUsedPct:  pf(100),
			SevenDayResetsAt: pi(claudeWeekly.Unix()),
		},
	}
	return groups, fiveHourReset, geminiWeekly, claudeWeekly
}

func modelIDs(c modelChoice) string {
	ids := make([]string, len(c.Models))
	for i, m := range c.Models {
		ids[i] = m.ID
	}
	return strings.Join(ids, ",")
}

func TestLendableModelsFilteredByReserve(t *testing.T) {
	t.Parallel()
	groups, fiveHourReset, _, _ := fixtureGroups()

	// Reserve 20%: Gemini has 9.75 points of 5h room and 1.72 weekly; the
	// Claude group is past its weekly limit.
	c := lendableModels(groups, 20, nil)
	if got := modelIDs(c); got != "gemini-4-neon-high,gemini-4-neon-low,gemini-4-carbon-medium,gemini-pro-orchestrator" {
		t.Fatalf("models = %s", got)
	}
	if m := c.Models[0]; m.Group != "Gemini Models" || *m.FiveHourPct != 70.25 || *m.WeeklyPct != 98.28 {
		t.Errorf("default model = %+v", m)
	}

	// Reserve 30%: 70.25% of 5h is inside it, so nothing is lendable; the
	// earliest a group frees up is Gemini's 5h reset (Claude's is weekly).
	c = lendableModels(groups, 30, nil)
	if len(c.Models) != 0 || !c.Considered || !c.FreesAt.Equal(fiveHourReset) {
		t.Fatalf("exhausted: %+v", c)
	}

	// Allowed models narrow the list.
	c = lendableModels(groups, 20, []string{"gemini-4-neon-low", "claude-sonnet-5-5"})
	if got := modelIDs(c); got != "gemini-4-neon-low" {
		t.Errorf("allowed = %s", got)
	}
	// Nothing allowed is in a group: not "out of quota".
	if c := lendableModels(groups, 20, []string{"other"}); c.Considered || len(c.Models) != 0 {
		t.Errorf("nothing allowed: %+v", c)
	}
}

func TestLendableModelsOrderAndCap(t *testing.T) {
	t.Parallel()
	var many []string
	for i := range 20 {
		many = append(many, fmt.Sprintf("roomy-%02d", i))
	}
	groups := []adapters.ModelGroup{
		{Name: "tight", Models: []string{"tight-a"}, FiveHourUsedPct: pf(70), SevenDayUsedPct: pf(10)},
		{Name: "roomy", Models: many, FiveHourUsedPct: pf(5), SevenDayUsedPct: pf(20)},
		{Name: "unread", Models: []string{"unread-a"}},
		{Name: "bad ids", Models: []string{"-rm", "has space"}, FiveHourUsedPct: pf(0)},
	}
	c := lendableModels(groups, 20, nil)
	if len(c.Models) != 16 {
		t.Fatalf("len = %d, want the cap of 16", len(c.Models))
	}
	if c.Models[0].ID != "roomy-00" || c.Models[0].Group != "roomy" {
		t.Errorf("default = %+v, want the group with the most headroom", c.Models[0])
	}
	for _, m := range c.Models {
		if strings.HasPrefix(m.ID, "unread") || m.ID == "-rm" || m.ID == "has space" {
			t.Errorf("unexpected model %q", m.ID)
		}
	}
}

func TestBuildAgentAvailabilityModels(t *testing.T) {
	t.Parallel()
	groups, fiveHourReset, _, _ := fixtureGroups()
	det := AgentDetection{
		Name: "agy", Experimental: true,
		Limits:      adapters.QuotaCapabilities{FiveHourPct: true, WeeklyPct: true, Turns: true},
		Result:      adapters.DetectResult{Agent: "agy", Binary: "/usr/bin/agy", AuthOK: true},
		ModelGroups: groups,
	}
	cfg := config.DefaultLenderConfig()
	cfg.AllowExperimentalAgents = true

	cfg.ReservePct = 20
	a := BuildAgentAvailability([]AgentDetection{det}, cfg)[0]
	if !a.Available || len(a.Models) != 4 || a.Models[0].ID != "gemini-4-neon-high" {
		t.Fatalf("agy = %+v", a.LendableAgent)
	}

	cfg.ReservePct = 30
	a = BuildAgentAvailability([]AgentDetection{det}, cfg)[0]
	want := "until " + clockTime(fiveHourReset)
	if a.Available || a.Models != nil || !strings.Contains(a.Reason, want) {
		t.Fatalf("exhausted agy = %+v, want reason with %q", a.LendableAgent, want)
	}

	// Groups that couldn't be read leave the list out; the lease path checks.
	det.ModelGroups = nil
	if a := BuildAgentAvailability([]AgentDetection{det}, cfg)[0]; !a.Available || a.Models != nil {
		t.Fatalf("no groups = %+v", a.LendableAgent)
	}
}

type fakeLister struct {
	fakeProber
	groups []adapters.ModelGroup
	err    error
}

func (f *fakeLister) ModelGroups(context.Context) ([]adapters.ModelGroup, error) {
	return f.groups, f.err
}

func TestChooseLeaseModel(t *testing.T) {
	t.Parallel()
	groups, fiveHourReset, _, claudeWeekly := fixtureGroups()
	engine := func(reserve int) *QuotaEngine {
		eng, err := NewQuotaEngine(nil, reserve)
		if err != nil {
			t.Fatal(err)
		}
		return eng
	}
	ad := &fakeLister{fakeProber: fakeProber{stubAdapter: stubAdapter{name: "agy"}}, groups: groups}

	t.Run("no model picks the default", func(t *testing.T) {
		t.Parallel()
		model, reason, _ := chooseLeaseModel(context.Background(), engine(20), ad, ad, nil, "")
		if model != "gemini-4-neon-high" || reason != "" {
			t.Fatalf("model = %q, reason = %q", model, reason)
		}
	})
	t.Run("all groups exhausted refuses with the earliest reset", func(t *testing.T) {
		t.Parallel()
		model, reason, resetsAt := chooseLeaseModel(context.Background(), engine(30), ad, ad, nil, "")
		if model != "" || resetsAt == nil || !resetsAt.Equal(fiveHourReset) {
			t.Fatalf("model = %q, resetsAt = %v", model, resetsAt)
		}
		if want := "no quota to lend for any model until " + clockTime(fiveHourReset); !strings.Contains(reason, want) {
			t.Fatalf("reason = %q, want %q", reason, want)
		}
	})
	t.Run("a requested model in an exhausted group is refused", func(t *testing.T) {
		t.Parallel()
		_, reason, resetsAt := chooseLeaseModel(context.Background(), engine(20), ad, ad, nil, "claude-sonnet-5-5")
		if !strings.Contains(reason, "claude-sonnet-5-5") || resetsAt == nil || !resetsAt.Equal(claudeWeekly) {
			t.Fatalf("reason = %q, resetsAt = %v", reason, resetsAt)
		}
	})
	t.Run("a requested model with room is kept", func(t *testing.T) {
		t.Parallel()
		model, reason, _ := chooseLeaseModel(context.Background(), engine(20), ad, ad, nil, "gemini-4-neon-low")
		if model != "gemini-4-neon-low" || reason != "" {
			t.Fatalf("model = %q, reason = %q", model, reason)
		}
	})
	t.Run("a model outside the allowed list is refused", func(t *testing.T) {
		t.Parallel()
		_, reason, _ := chooseLeaseModel(context.Background(), engine(20), ad, ad, []string{"gemini-4-neon-low"}, "gemini-4-neon-high")
		if !strings.Contains(reason, "not allowed") {
			t.Fatalf("reason = %q", reason)
		}
		model, reason, _ := chooseLeaseModel(context.Background(), engine(20), ad, ad, []string{"gemini-4-neon-low"}, "")
		if model != "gemini-4-neon-low" || reason != "" {
			t.Fatalf("default within allowed = %q, %q", model, reason)
		}
	})
	t.Run("unreadable groups refuse", func(t *testing.T) {
		t.Parallel()
		bad := &fakeLister{fakeProber: fakeProber{stubAdapter: stubAdapter{name: "agy"}}, err: errors.New("signed out")}
		if _, reason, _ := chooseLeaseModel(context.Background(), engine(20), bad, bad, nil, ""); !strings.Contains(reason, "couldn't read") {
			t.Fatalf("reason = %q", reason)
		}
	})
}

// startModelDaemon runs a lender whose agy reports the fixture groups, and
// returns an authenticated control codec.
func startModelDaemon(t *testing.T, reservePct int) (*Daemon, *protocol.ControlCodec) {
	t.Helper()
	groups, _, _, _ := fixtureGroups()
	agy := &fakeLister{fakeProber: fakeProber{stubAdapter: stubAdapter{name: "agy", experimental: true, usable: true,
		limits: adapters.QuotaCapabilities{FiveHourPct: true, WeeklyPct: true, Turns: true}}}, groups: groups}
	reg, err := adapters.NewRegistry(agy)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.AllowExperimentalAgents = true
	cfg.ReservePct = reservePct
	d, err := NewDaemon(DaemonOptions{
		Config:        cfg,
		Paths:         config.Paths{ConfigDir: tmp + "/cfg", DataDir: tmp + "/data"},
		Platform:      &fakePlatform{baseDir: tmp + "/eph"},
		Adapters:      reg,
		LauncherOpts:  []LauncherOption{WithLaunchStagger(0)},
		TimerInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop() })
	code, _, _ := d.GeneratePairingCode()
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "p", protocol.PairRequest{Code: code, PeerName: "borrower"})
	pairEnv, _ := pairCodec.ReadEnvelope()
	pr, _ := protocol.DecodePayload[protocol.PairResponse](pairEnv)
	_, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "a", protocol.AuthRequest{PeerID: pr.PeerID, Token: pr.Token})
	_, _ = ctrl.ReadEnvelope()
	return d, ctrl
}

func requestAgyLease(t *testing.T, ctrl *protocol.ControlCodec, model string) protocol.LeaseApproval {
	t.Helper()
	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "l", protocol.LeaseRequest{RequestID: "r1", Agent: "agy", MaxHours: 1, RequestedModel: model})
	env, err := ctrl.ReadEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	la, err := protocol.DecodePayload[protocol.LeaseApproval](env)
	if err != nil {
		t.Fatal(err)
	}
	return la
}

func TestAgyLeaseWithoutModelPicksTheDefault(t *testing.T) {
	t.Parallel()
	d, ctrl := startModelDaemon(t, 20)

	_ = ctrl.WriteMessage(protocol.MsgAgentsList, "g", protocol.AgentsListRequest{})
	env, _ := ctrl.ReadEnvelope()
	list, _ := protocol.DecodePayload[protocol.AgentsListResponse](env)
	var agy protocol.LendableAgent
	for _, a := range list.Agents {
		if a.Name == "agy" {
			agy = a
		}
	}
	if !agy.Available || len(agy.Models) != 4 || agy.Models[0].ID != "gemini-4-neon-high" {
		t.Fatalf("agents.list agy = %+v", agy)
	}

	la := requestAgyLease(t, ctrl, "")
	if !la.Approved || la.Model != "gemini-4-neon-high" {
		t.Fatalf("approval = %+v", la)
	}
	if rec, ok := d.quota.GetLease(la.LeaseID); !ok || rec.Model != "gemini-4-neon-high" {
		t.Fatalf("lease record model = %q", rec.Model)
	}
	// A session that names a model from an exhausted group is refused.
	_ = ctrl.WriteMessage(protocol.MsgSessionOpen, "o", protocol.SessionOpen{
		LeaseID: la.LeaseID, SessionID: "sess-agy", Workdir: "/proj", Chat: true, Model: "claude-sonnet-5-5",
	})
	env, _ = ctrl.ReadEnvelope()
	ack, _ := protocol.DecodePayload[protocol.SessionOpenAck](env)
	if ack.Accepted || !strings.Contains(ack.Reason, "no quota") {
		t.Fatalf("session open with an exhausted model = %+v", ack)
	}
}

func TestAgyLeaseRefusedWhenEveryGroupIsExhausted(t *testing.T) {
	t.Parallel()
	_, fiveHourReset, _, _ := fixtureGroups()
	_, ctrl := startModelDaemon(t, 30)
	la := requestAgyLease(t, ctrl, "")
	if la.Approved || la.ResetsAt == nil || !la.ResetsAt.Equal(fiveHourReset) {
		t.Fatalf("approval = %+v, want a refusal resetting at %s", la, fiveHourReset)
	}
	if want := "until " + clockTime(fiveHourReset); !strings.Contains(la.Reason, want) {
		t.Fatalf("reason = %q, want %q", la.Reason, want)
	}
}
