package lender

import (
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestGeminiSubscriptionIsolation(t *testing.T) {
	e, err := NewQuotaEngine(nil, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []LeaseCreateParams{
		{ID: "chat", PeerID: "p", Agent: "agy", Mode: protocol.ModeChat},
		{ID: "native", PeerID: "p", Agent: "agy", Mode: protocol.ModeProxy, Provider: "gemini", Budget: proxypolicy.Dollar, MaxUSD: 1},
	} {
		if _, err := e.CreateLease(p); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	for _, at := range []time.Time{now, now.Add(7 * 24 * time.Hour)} {
		_, err := e.IngestAdapterSample("chat", adapters.TelemetrySample{FiveHourUsedPct: pf(99), FiveHourResetsAt: pi(at.Add(time.Hour).Unix()), SevenDayUsedPct: pf(90), SevenDayResetsAt: pi(at.Add(time.Hour).Unix())})
		if err != nil {
			t.Fatal(err)
		}
		r, _ := e.GetLease("native")
		if r.State != protocol.LeaseActive || r.UsedFiveHourPct != 0 || r.UsedWeeklyPct != 0 || !r.FiveHourResetsAt.IsZero() {
			t.Fatalf("subscription leaked into Gemini: %+v", r)
		}
	}
}

func TestGeminiCatalogAndApproval(t *testing.T) {
	cfg := config.DefaultLenderConfig()
	paths := config.Paths{ConfigDir: t.TempDir()}
	if geminiAvailable(paths, cfg) {
		t.Fatal("advertised without a key")
	}
	if err := paths.SaveGeminiKey([]byte("test-fake-key-1234567890")); err != nil {
		t.Fatal(err)
	}
	d := &Server{paths: paths, cfg: cfg}
	r := protocol.LeaseRequest{Agent: "agy", Provider: "gemini", Mode: protocol.ModeProxy, RequestedModel: proxypolicy.GeminiLite, Budget: proxypolicy.Dollar, MaxUSD: 1, USDVersion: protocol.USDVersion}
	if !manualUSD("agy", r) || d.geminiLease(r) != nil || protocol.UsesUSD("agy", protocol.ModeChat) {
		t.Fatal("incorrect financial policy")
	}
	r.Budget, r.MaxUSD = 50*proxypolicy.Cent, 0.5
	r.RequestedModel = proxypolicy.GeminiFlash
	if d.geminiLease(r) == nil {
		t.Fatal("unaffordable model accepted")
	}
	r.RequestedModel = proxypolicy.GeminiLite
	cfg.AllowedModels = []string{proxypolicy.GeminiFlash}
	if geminiAvailable(paths, cfg) {
		t.Fatal("missing auxiliary model")
	}
	if err := paths.RemoveGeminiKey(); err != nil {
		t.Fatal(err)
	}
	if d.geminiLease(r) == nil {
		t.Fatal("removed key")
	}
}
