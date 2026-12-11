package lender

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// recordedExecTranscript is real `claude -p --output-format stream-json --verbose`
// output trimmed to the three line types the lender acts on.
const recordedExecTranscript = `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.29,"resetsAt":1797021000},"seven_day":{"utilization":0.28,"resetsAt":1797444000}}}}
{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"All 42 tests pass."},{"type":"tool_use","id":"tu_1","name":"mcp__remote__bash","input":{"command":"go test ./..."}}]}}
{"type":"result","subtype":"success","is_error":false,"result":"All 42 tests pass.","total_cost_usd":0.073}
`

func approxEqual(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestExecSession_TranscriptFeedsQuotaAndShowsOnlyAssistantText(t *testing.T) {
	t.Parallel()

	eng, err := NewQuotaEngine(NewLeaseStore(filepath.Join(t.TempDir(), "leases.json")), 25)
	if err != nil {
		t.Fatalf("NewQuotaEngine: %v", err)
	}
	if _, err := eng.CreateLease(LeaseCreateParams{ID: "lease-x", PeerID: "peer-x", WeeklyCapPct: 50}); err != nil {
		t.Fatalf("CreateLease: %v", err)
	}

	proc := newMockPTYProcess()
	lenderSide, borrowerSide := net.Pipe()
	sess := &activeSession{
		id:        "exec-1",
		leaseID:   "lease-x",
		proc:      proc,
		ptyStream: lenderSide,
		exec:      true,
		telemetry: func(p StatusLinePayload) {
			_, _ = eng.IngestStatusLine("lease-x", "exec-1", p)
		},
		doneCh: make(chan struct{}),
	}
	sess.start()

	received := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(borrowerSide)
		received <- string(b)
	}()

	go func() {
		_, _ = io.WriteString(proc.outWriter, recordedExecTranscript)
		proc.finish(0)
	}()

	select {
	case <-sess.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("exec session did not finish")
	}
	if got := <-received; got != "All 42 tests pass.\n" {
		t.Errorf("borrower received %q, want only the assistant text", got)
	}

	snap := eng.Snapshot()
	if !approxEqual(snap.FiveHourUtilization, 29) || !approxEqual(snap.SevenDayUtilization, 28) {
		t.Errorf("snapshot 5h=%.4f weekly=%.4f, want 29 and 28", snap.FiveHourUtilization, snap.SevenDayUtilization)
	}
	if want := time.Unix(1797021000, 0).UTC(); !snap.FiveHourResetsAt.Equal(want) {
		t.Errorf("5h resets_at = %v, want %v", snap.FiveHourResetsAt, want)
	}
	if want := time.Unix(1797444000, 0).UTC(); !snap.SevenDayResetsAt.Equal(want) {
		t.Errorf("weekly resets_at = %v, want %v", snap.SevenDayResetsAt, want)
	}
	rec, _ := eng.GetLease("lease-x")
	if !approxEqual(rec.UsedUSD, 0.073) {
		t.Errorf("lease UsedUSD = %v, want 0.073", rec.UsedUSD)
	}
}

func TestPumpExecStream(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		input         string
		wantOut       string
		wantPayloads  int
		wantFiveHour  *float64
		wantSevenDay  *float64
		wantAuthError bool
	}{
		{
			name:         "missing window stays unknown",
			input:        `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"seven_day":{"utilization":0.5,"resetsAt":1797444000}}}}` + "\n",
			wantPayloads: 1,
			wantSevenDay: ptr(50.0),
		},
		{
			name:  "event without windows is ignored",
			input: `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{}}}` + "\n",
		},
		{
			name:    "plain CLI error lines pass through",
			input:   "Error: something broke\r\n",
			wantOut: "Error: something broke\n",
		},
		{
			name:          "401 in a failed result is detected and shown",
			input:         `{"type":"result","is_error":true,"result":"API Error: 401 {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\"}}","total_cost_usd":0}` + "\n",
			wantOut:       "API Error: 401 {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\"}}\n",
			wantPayloads:  1,
			wantAuthError: true,
		},
		{
			name: "line wrapped by a terminal with escape codes is rejoined",
			input: "\x1b[?25l{\"type\":\"rate_limit_event\",\"rate_limit_info\":{\"unifiedWindows\":{\"five_hour\":\r\n" +
				"{\"utilization\":0.81,\"resetsAt\":1797021000}}}}\x1b[?25h\r\n",
			wantPayloads: 1,
			wantFiveHour: ptr(81.0),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			var payloads []StatusLinePayload
			authHit := false
			pumpExecStream(strings.NewReader(tt.input), &out, execStreamHandlers{
				telemetry: func(p StatusLinePayload) { payloads = append(payloads, p) },
				auth401:   func(string) { authHit = true },
			})
			if out.String() != tt.wantOut {
				t.Errorf("output = %q, want %q", out.String(), tt.wantOut)
			}
			if len(payloads) != tt.wantPayloads {
				t.Fatalf("got %d telemetry payloads, want %d: %+v", len(payloads), tt.wantPayloads, payloads)
			}
			if authHit != tt.wantAuthError {
				t.Errorf("auth401 detected = %v, want %v", authHit, tt.wantAuthError)
			}
			checkWindow := func(label string, got *RateLimitWindow, want *float64) {
				t.Helper()
				switch {
				case want == nil && got != nil:
					t.Errorf("%s window = %+v, want unknown (nil)", label, got)
				case want != nil && (got == nil || !approxEqual(got.Utilization, *want)):
					t.Errorf("%s window = %+v, want utilization %v", label, got, *want)
				}
			}
			if tt.wantFiveHour != nil || tt.wantSevenDay != nil {
				rl := payloads[0].RateLimits
				checkWindow("five_hour", rl.FiveHour, tt.wantFiveHour)
				checkWindow("seven_day", rl.SevenDay, tt.wantSevenDay)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestRateLimitWindow_AcceptsUsedPercentage(t *testing.T) {
	t.Parallel()
	var p StatusLinePayload
	raw := `{"rate_limits":{"five_hour":{"used_percentage":23.5,"resets_at":1797021000},"seven_day":{"utilization":41,"resets_at":"2026-12-14T00:00:00Z"}}}`
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !approxEqual(p.RateLimits.FiveHour.Utilization, 23.5) || !p.RateLimits.FiveHour.ResetsAt.Equal(time.Unix(1797021000, 0)) {
		t.Errorf("five_hour = %+v, want 23.5%% resetting at 1797021000", p.RateLimits.FiveHour)
	}
	if !approxEqual(p.RateLimits.SevenDay.Utilization, 41) {
		t.Errorf("seven_day = %+v, want 41%%", p.RateLimits.SevenDay)
	}
}

func TestDaemon_ExecRateLimitInsideReserveTripsCutoff(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	plat := &fakePlatform{baseDir: filepath.Join(tmp, "eph"), outcome: platform.ApprovedOnce}
	runner := &mockPTYRunner{
		onNew: func(_ ProcessSpec, p *mockPTYProcess) {
			// 80% of the 5h window used leaves the lender inside its 25% reserve.
			go func() {
				_, _ = io.WriteString(p.outWriter, `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.80,"resetsAt":1797021000},"seven_day":{"utilization":0.28,"resetsAt":1797444000}}}}`+"\n")
			}()
		},
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	d, err := NewDaemon(DaemonOptions{
		Config:        cfg,
		Paths:         config.Paths{ConfigDir: filepath.Join(tmp, "cfg"), DataDir: filepath.Join(tmp, "data")},
		Platform:      plat,
		LauncherOpts:  []LauncherOption{WithPTYRunner(runner), WithLaunchStagger(0)},
		TimerInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Stop() }()

	code, _, _ := d.GeneratePairingCode()
	_, pairCodec := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = pairCodec.WriteMessage(protocol.MsgPairRequest, "1", protocol.PairRequest{Code: code, PeerName: "exec-peer"})
	pairEnv, _ := pairCodec.ReadEnvelope()
	pairResp, _ := protocol.DecodePayload[protocol.PairResponse](pairEnv)

	mux, ctrl := dialTestClient(t, d.Addr(), d.SPKIPin())
	_ = ctrl.WriteMessage(protocol.MsgAuthRequest, "2", protocol.AuthRequest{PeerID: pairResp.PeerID, Token: pairResp.Token})
	_, _ = ctrl.ReadEnvelope()
	_ = ctrl.WriteMessage(protocol.MsgLeaseRequest, "3", protocol.LeaseRequest{RequestID: "r1", WeeklyPct: 20})
	leaseEnv, _ := ctrl.ReadEnvelope()
	lease, _ := protocol.DecodePayload[protocol.LeaseApproval](leaseEnv)
	if !lease.Approved {
		t.Fatalf("lease not approved: %+v", lease)
	}
	gate := d.getOrCreateLeaseGate(lease.LeaseID)

	_ = ctrl.WriteMessage(protocol.MsgSessionOpen, "4", protocol.SessionOpen{
		LeaseID:    lease.LeaseID,
		SessionID:  "exec-1",
		ExecPrompt: "run the tests",
	})
	ackEnv, _ := ctrl.ReadEnvelope()
	if ack, _ := protocol.DecodePayload[protocol.SessionOpenAck](ackEnv); !ack.Accepted {
		t.Fatalf("session.open rejected: %+v", ack)
	}
	ptyStream, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamPTY, SessionID: "exec-1"})
	if err != nil {
		t.Fatalf("open PTY stream: %v", err)
	}
	defer func() { _ = ptyStream.Close() }()
	mcpStream, err := protocol.OpenTypedStream(mux, protocol.StreamHeader{Type: protocol.StreamMCP, SessionID: "exec-1"})
	if err != nil {
		t.Fatalf("open MCP stream: %v", err)
	}
	defer func() { _ = mcpStream.Close() }()

	var pause protocol.LeasePause
	for range 4 {
		env, err := ctrl.ReadEnvelope()
		if err != nil {
			t.Fatalf("read control envelope: %v", err)
		}
		if env.Type == protocol.MsgLeasePause {
			pause, _ = protocol.DecodePayload[protocol.LeasePause](env)
			break
		}
	}
	if !pause.Paused || !strings.Contains(pause.Reason, "reserve") {
		t.Fatalf("lease.pause = %+v, want a reserve pause", pause)
	}
	if tripped, reason := gate.IsTripped(); !tripped {
		t.Errorf("lease cutoff gate not tripped after reserve breach")
	} else if !strings.Contains(reason, "reserve") {
		t.Errorf("cutoff reason = %q, want lender reserve", reason)
	}
	rec, _ := d.quota.GetLease(lease.LeaseID)
	if rec.State != protocol.LeasePaused || rec.PauseCause != PauseLenderReserve {
		t.Errorf("lease state = %s/%v, want paused by lender reserve", rec.State, rec.PauseCause)
	}
}
