package lender

import (
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

func TestLease_ReserveRefusalFromSnapshot(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	paths := config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	resets := now.Add(90 * time.Minute)
	writeSnapshot(t, paths, rateSnapshotDoc{FiveHour: &windowSnapshot{UsedPct: 80, ResetsAt: resets, ObservedAt: now.Add(-time.Minute)}})

	h := newServerHarness(t, harnessOpts{paths: &paths, noLease: true, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("probed %s although a snapshot existed", r.URL)
		return respond(500, nil, http.NoBody), nil
	})})
	appr := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", Mode: protocol.ModeProxy, MaxHours: 1})
	want := "Lender has no quota to lend until " + resets.Local().Format("15:04") + "."
	if appr.Approved || appr.Reason != want || appr.ResetsAt == nil {
		t.Errorf("approval = %+v, want refusal %q", appr, want)
	}
	if popup := h.popupTitle(); popup != "" {
		t.Errorf("an approval popup was shown: %q", popup)
	}
}

func TestLease_ReserveRefusalFromProbe(t *testing.T) {
	t.Parallel()
	resets := time.Now().Add(45 * time.Minute).UTC().Truncate(time.Second)
	up := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return respond(200, nil, strings.NewReader(`{"five_hour":{"utilization":77,"resets_at":"`+resets.Format(time.RFC3339)+
			`"},"seven_day":{"utilization":20,"resets_at":"`+resets.Add(72*time.Hour).Format(time.RFC3339)+`"}}`)), nil
	})
	h := newServerHarness(t, harnessOpts{noLease: true})
	h.d.proxy.client.Transport, h.d.proxy.liveProbes, h.d.proxy.claudeUsageURL = up, true, "https://usage.test"
	h.d.refreshAccountUsage(t.Context(), "claude")
	appr := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", Mode: protocol.ModeProxy, MaxHours: 1})
	if appr.Approved || !strings.HasPrefix(appr.Reason, "Lender has no quota to lend until ") {
		t.Errorf("approval = %+v", appr)
	}
	// The probe left a snapshot that a restarted daemon would load.
	var doc rateSnapshotDoc
	if err := config.ReadJSON(filepath.Join(h.paths.DataDir, rateSnapshotFile), &doc); err != nil || doc.FiveHour == nil || !approxEqual(doc.FiveHour.UsedPct, 77) {
		t.Errorf("snapshot = %+v, %v", doc.FiveHour, err)
	}
}

func TestLease_FailedProbeShowsUnknownUsage(t *testing.T) {
	t.Parallel()
	h := newServerHarness(t, harnessOpts{noLease: true})
	var probes atomic.Int32
	h.d.proxy.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		probes.Add(1)
		return respond(500, nil, http.NoBody), nil
	})
	h.d.proxy.liveProbes, h.d.proxy.claudeUsageURL = true, "https://usage.test"
	appr := h.conn.requestLease(protocol.LeaseRequest{RequestID: "r", Mode: protocol.ModeProxy, MaxHours: 1})
	if !appr.Approved {
		t.Fatalf("approval = %+v", appr)
	}
	h.plat.mu.Lock()
	body := h.plat.lastReq.Body
	h.plat.mu.Unlock()
	if !strings.Contains(body, "Current 5h Usage: unknown") {
		t.Errorf("popup body = %q", body)
	}
	if probes.Load() == 0 {
		t.Error("usage was never probed")
	}
}

func writeSnapshot(t *testing.T, paths config.Paths, doc rateSnapshotDoc) {
	t.Helper()
	if err := config.WriteJSONAtomic(filepath.Join(paths.DataDir, rateSnapshotFile), doc); err != nil {
		t.Fatal(err)
	}
}

func TestQuota_SnapshotDropsWindowsThatAlreadyReset(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, rateSnapshotFile)
	now := time.Now().UTC()
	// Clock skew or a long downtime: the 5-hour window already reset.
	if err := config.WriteJSONAtomic(path, rateSnapshotDoc{
		FiveHour: &windowSnapshot{UsedPct: 95, ResetsAt: now.Add(-time.Minute), ObservedAt: now.Add(-2 * time.Hour)},
		SevenDay: &windowSnapshot{UsedPct: 40, ResetsAt: now.Add(48 * time.Hour), ObservedAt: now.Add(-time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}
	eng, err := NewQuotaEngine(NewLeaseStore(filepath.Join(dir, "leases.json")), 25, WithRateLimitSnapshot(path))
	if err != nil {
		t.Fatal(err)
	}
	r := eng.Reading(0)
	if r.FiveHour != nil {
		t.Errorf("expired 5-hour window loaded: %+v", r.FiveHour)
	}
	if r.SevenDay == nil || !approxEqual(r.SevenDay.UsedPct, 40) {
		t.Errorf("weekly window = %+v", r.SevenDay)
	}
	if reason, _ := eng.noQuotaReason("claude", r); reason != "" {
		t.Errorf("refused on a reset window: %q", reason)
	}
	if fresh := eng.Reading(time.Second); fresh.SevenDay != nil {
		t.Errorf("a minute-old reading counted as fresh within 1s")
	}
}

func TestQuota_NoQuotaReason(t *testing.T) {
	t.Parallel()
	eng, err := NewQuotaEngine(NewLeaseStore(filepath.Join(t.TempDir(), "leases.json")), 25)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour)
	for _, tt := range []struct {
		name string
		r    UsageReading
		want bool
	}{
		{"unknown usage lends", UsageReading{}, false},
		{"below reserve lends", UsageReading{FiveHour: &windowSnapshot{UsedPct: 74.9, ResetsAt: at}}, false},
		{"at reserve refuses", UsageReading{FiveHour: &windowSnapshot{UsedPct: 75, ResetsAt: at}}, true},
		{"weekly used up refuses", UsageReading{SevenDay: &windowSnapshot{UsedPct: 100, ResetsAt: at}}, true},
	} {
		reason, _ := eng.noQuotaReason("claude", tt.r)
		if (reason != "") != tt.want {
			t.Errorf("%s: reason %q", tt.name, reason)
		}
	}
}

func approxEqual(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
