package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// savedLeases is a leases.json with running leases that are older than all the
// ended ones.
func savedLeases(running, ended int) []lender.LeaseRecord {
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	var out []lender.LeaseRecord
	add := func(id string, state protocol.LeaseState, age time.Duration) {
		r := lender.LeaseRecord{
			ID: id, PeerID: "peer-0123456789abcdef01234567", Agent: "claude", Mode: protocol.ModeProxy, State: state,
			WeeklyCapPct: 12.5, FiveHourCapPct: 33.3, UsedWeeklyPct: 1.234567, CreatedAt: now.Add(-age), UpdatedAt: now.Add(-age), ExpiresAt: &expires,
		}
		if r.IsTerminal() {
			at := now.Add(-age)
			r.EndedAt = &at
		}
		out = append(out, r)
	}
	for i := range running {
		state := protocol.LeaseActive
		if i%2 == 1 {
			state = protocol.LeasePaused
		}
		add(fmt.Sprintf("lease-running-%010d", i), state, 20*time.Hour)
	}
	for i := range ended {
		add(fmt.Sprintf("lease-ended-%012d", i), protocol.LeaseReleased, time.Duration(ended-i)*time.Second)
	}
	return out
}

func daemonWithLeases(t *testing.T, leases []lender.LeaseRecord) config.Paths {
	t.Helper()
	paths := testPaths(t)
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	if err := lender.NewLeaseStore(paths.LeasesPath()).Save(leases); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultLenderConfig()
	cfg.ListenAddr, cfg.DisplayName = "127.0.0.1:0", "box"
	d, err := StartDaemon(context.Background(), DaemonOptions{
		Paths: paths, Config: &cfg,
		Lender:          lender.ServerOptions{Platform: platform.New(), CredentialsDir: t.TempDir()},
		DetectEndpoints: func(context.Context) protocol.DetectedEndpoints { return protocol.DetectedEndpoints{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop() })
	return paths
}

// callLikeOlderCLI reads at most 64 KiB of the reply, as versions up to 0.3.5 do.
func callLikeOlderCLI(t *testing.T, paths config.Paths) (*DaemonStatus, error) {
	t.Helper()
	var info controlInfo
	if err := config.ReadJSON(controlInfoPath(paths), &info); err != nil {
		t.Fatal(err)
	}
	conn, err := dialControl(context.Background(), info.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := json.NewEncoder(conn).Encode(ControlRequest{Secret: info.Secret, Op: OpStatus}); err != nil {
		t.Fatal(err)
	}
	var resp ControlResponse
	err = json.NewDecoder(io.LimitReader(conn, 64*1024)).Decode(&resp)
	return resp.Status, err
}

func TestStatus_LongHistory(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		running, ended         int
		wantEndedMin, wantEnds int
		oldCLI                 bool
	}{
		{running: 2, ended: 10, wantEndedMin: 10, wantEnds: 10, oldCLI: true},
		{running: 2, ended: 2000, wantEndedMin: 50, wantEnds: 50, oldCLI: true},
		{running: 110, ended: 2000, wantEndedMin: 1, wantEnds: 50, oldCLI: true},
		// More running leases than an older CLI can read.
		{running: 1000, ended: 2000, wantEndedMin: 0, wantEnds: 0},
	} {
		t.Run(fmt.Sprintf("%d running, %d ended", tt.running, tt.ended), func(t *testing.T) {
			t.Parallel()
			paths := daemonWithLeases(t, savedLeases(tt.running, tt.ended))
			check := func(who string, st *DaemonStatus, err error) {
				t.Helper()
				if err != nil || st == nil {
					t.Errorf("%s: status = %v", who, err)
					return
				}
				running, ended := 0, 0
				for _, l := range st.Leases {
					if !l.Ended() {
						running++
						continue
					}
					ended++
				}
				if running != tt.running || ended < tt.wantEndedMin || ended > tt.wantEnds {
					t.Errorf("%s: %d running and %d ended leases, want %d and %d to %d", who, running, ended, tt.running, tt.wantEndedMin, tt.wantEnds)
				}
				if newest := fmt.Sprintf("lease-ended-%012d", tt.ended-1); ended > 0 && st.Leases[len(st.Leases)-1].ID != newest {
					t.Errorf("%s: last lease = %s, want the newest ended one", who, st.Leases[len(st.Leases)-1].ID)
				}
			}
			resp, err := Call(context.Background(), paths, ControlRequest{Op: OpStatus})
			check("this version", resp.Status, err)
			if tt.oldCLI {
				st, err := callLikeOlderCLI(t, paths)
				check("older CLI", st, err)
			}
		})
	}
}

// A new CLI also works with a daemon that still sends its whole history.
func TestCall_ReadsLongReplyOfOlderDaemon(t *testing.T) {
	t.Parallel()
	paths := testPaths(t)
	srv, err := startControlServer(paths, func(context.Context, ControlRequest) ControlResponse {
		st := &DaemonStatus{}
		for i := range 3000 {
			st.Leases = append(st.Leases, LeaseSummary{ID: fmt.Sprintf("lease-%024d", i), State: "released"})
		}
		return ControlResponse{Status: st}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	resp, err := Call(context.Background(), paths, ControlRequest{Op: OpStatus})
	if err != nil || len(resp.Status.Leases) != 3000 {
		t.Fatalf("Call = %v", err)
	}
}
