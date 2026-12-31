package lender

import (
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

func TestGeminiSubscriptionIsolation(t *testing.T) {
	e, err := NewQuotaEngine(nil, 20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateLease(LeaseCreateParams{ID: "native", PeerID: "p", Agent: "agy", Mode: protocol.ModeProxy, Provider: "gemini", Budget: proxypolicy.Dollar, MaxUSD: 1}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, at := range []time.Time{now, now.Add(7 * 24 * time.Hour)} {
		e.ObserveExternal("agy", proxypolicy.Windows{
			FiveHour: &proxypolicy.Window{UsedPct: 99, ResetsAt: at.Add(time.Hour)},
			SevenDay: &proxypolicy.Window{UsedPct: 90, ResetsAt: at.Add(time.Hour)},
		})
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
	if !manualUSD("agy", r) || d.geminiLease(r) != nil {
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
