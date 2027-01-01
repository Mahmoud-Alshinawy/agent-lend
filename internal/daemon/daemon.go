package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/platform"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// DaemonOptions configures a lender daemon run. Zero values load the
// lender config from disk and use the native platform.
type DaemonOptions struct {
	Foreground bool
	Paths      config.Paths
	// Config overrides lender.json.
	Config *config.LenderConfig
	// Lender passes through test hooks (Platform, CredentialsDir, QuotaOpts,
	// TimerInterval). Its Config and Paths fields are ignored.
	Lender lender.ServerOptions
	// DetectEndpoints finds this host's LAN and Tailscale addresses for
	// pairing invites (defaults to protocol.DetectEndpoints).
	DetectEndpoints func(context.Context) protocol.DetectedEndpoints
}

// Daemon is a running lender daemon plus its local control channel.
type Daemon struct {
	foreground bool
	*lender.Server
	cfg     config.LenderConfig
	paths   config.Paths
	control *controlServer
	broker  *approvalBroker
	// shutdown closes when a control client asks the process to exit.
	shutdown     chan struct{}
	shutdownOnce sync.Once
	detect       func(context.Context) protocol.DetectedEndpoints
}

// StartDaemon starts the lender daemon and its control channel. Stop must
// be called to release them.
func StartDaemon(ctx context.Context, opts DaemonOptions) (*Daemon, error) {
	paths := opts.Paths
	if err := paths.EnsureDirs(); err != nil {
		return nil, err
	}
	var cfg config.LenderConfig
	if opts.Config != nil {
		cfg = *opts.Config
	} else {
		loaded, err := config.LoadLenderConfig(paths.LenderConfigPath())
		switch {
		case errors.Is(err, os.ErrNotExist):
			loaded = config.DefaultLenderConfig()
		case err != nil:
			return nil, err
		}
		cfg = loaded
	}
	if cfg.DisplayName == "" {
		cfg.DisplayName, _ = os.Hostname()
	}

	lopts := opts.Lender
	lopts.Config = cfg
	lopts.Paths = paths
	native := lopts.Platform
	if native == nil {
		native = platform.New()
	}
	broker := newApprovalBroker(native)
	lopts.Platform = brokerPlatform{Platform: native, broker: broker}
	if opts.Config == nil {
		// Started from lender.json: follow later `config set` policy changes.
		lopts.ConfigPath = paths.LenderConfigPath()
	}
	ld, err := lender.NewServer(lopts)
	if err != nil {
		return nil, err
	}
	detect := opts.DetectEndpoints
	if detect == nil {
		detect = protocol.DetectEndpoints
	}
	d := &Daemon{foreground: opts.Foreground, Server: ld, cfg: cfg, paths: paths, detect: detect, broker: broker, shutdown: make(chan struct{})}

	ld.SetPeersChangedHandler(broker.peersChanged)

	if err := ld.Start(ctx); err != nil {
		return nil, err
	}
	ld.WarmAgentCatalog()
	ctl, err := startControlServer(paths, d.handleControl, d.streamControl)
	if err != nil {
		_ = ld.Stop()
		return nil, err
	}
	d.control = ctl
	ld.StartPeerSync()
	return d, nil
}

// Stop shuts down the lender server, then the control channel. Whoever waits
// for the control channel to go quiet before starting another daemon can then
// rely on the port being free.
func (d *Daemon) Stop() error {
	d.broker.Close()
	err := d.Server.Stop()
	_ = d.control.Close()
	return err
}

// RunDaemon runs the daemon until ctx is cancelled.
func RunDaemon(ctx context.Context, opts DaemonOptions) error {
	d, err := StartDaemon(ctx, opts)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
	case <-d.ShutdownRequested():
	}
	return d.Stop()
}

// ShutdownRequested closes when a local control client sent OpShutdown.
// Callers that own the process should then Stop the daemon and exit 0.
func (d *Daemon) ShutdownRequested() <-chan struct{} { return d.shutdown }

// streamControl serves the long-lived control ops.
func (d *Daemon) streamControl(req ControlRequest, conn net.Conn) bool {
	if req.Op != OpWatchApprovals {
		return false
	}
	d.broker.serveWatch(conn)
	return true
}

func (d *Daemon) handleControl(ctx context.Context, req ControlRequest) ControlResponse {
	switch req.Op {
	case OpShutdown:
		d.shutdownOnce.Do(func() { close(d.shutdown) })
		return ControlResponse{}
	case OpDecideApproval:
		if req.ApprovalID == "" {
			return ControlResponse{Error: "approval_id is required"}
		}
		if err := d.broker.Decide(req.ApprovalID, req.Approved); err != nil {
			return ControlResponse{Error: err.Error()}
		}
		return ControlResponse{}
	case OpPair, OpPairReverse:
		info, err := d.pairInfo(ctx, req.Op == OpPairReverse, req.PeerSPKI)
		if err != nil {
			return ControlResponse{Error: err.Error()}
		}
		return ControlResponse{Pair: &info}
	case OpRevoke:
		reason := strings.TrimSpace(req.Reason)
		if reason == "" {
			reason = "revoked by lender"
		}
		rec, err := d.RevokeLease(req.LeaseID, reason)
		if err != nil {
			return ControlResponse{Error: err.Error()}
		}
		s := summarize(rec, d.peerNames())
		return ControlResponse{Lease: &s}
	case OpRevokePeer:
		if req.PeerID == "" {
			return ControlResponse{Error: "peer_id is required"}
		}
		if err := d.RevokePeer(req.PeerID, strings.TrimSpace(req.Reason)); err != nil {
			return ControlResponse{Error: err.Error()}
		}
		return ControlResponse{}
	case OpStatus:
		st := d.status()
		return ControlResponse{Status: &st}
	case OpAgents:
		list, err := d.LendableAgents(ctx, true)
		if err != nil {
			return ControlResponse{Error: err.Error()}
		}
		return ControlResponse{Agents: list}
	}
	return ControlResponse{Error: fmt.Sprintf("unknown operation %q", req.Op)}
}

func (d *Daemon) pairInfo(ctx context.Context, reverse bool, lenderSPKI string) (PairInfo, error) {
	generate := d.GeneratePairingCode
	if reverse {
		generate = func() (string, time.Time, error) { return d.GenerateReversePairingCode(lenderSPKI) }
	}
	code, expires, err := generate()
	if err != nil {
		return PairInfo{}, err
	}
	lan, ts := d.endpoints(ctx)
	return PairInfo{
		Code:      code,
		ExpiresAt: expires,
		Name:      d.cfg.DisplayName,
		LAN:       lan,
		Tailscale: ts,
		SPKIPin:   d.SPKIPin(),
	}, nil
}

// endpoints derives the LAN and Tailscale addresses borrowers should dial.
// A daemon bound to a specific host is advertised as exactly that address.
func (d *Daemon) endpoints(ctx context.Context) (lan, ts string) {
	host, portStr, err := net.SplitHostPort(d.Addr())
	if err != nil {
		return "", ""
	}
	port, _ := strconv.Atoi(portStr)
	if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() {
		return d.Addr(), ""
	}
	det := d.detect(ctx)
	if det.PreferredLAN != "" {
		lan = protocol.FormatEndpoint(det.PreferredLAN, port)
	}
	switch {
	case det.TailscaleDNS != "":
		ts = protocol.FormatEndpoint(strings.TrimSuffix(det.TailscaleDNS, "."), port)
	case det.TailscaleIP != "":
		ts = protocol.FormatEndpoint(det.TailscaleIP, port)
	}
	return lan, ts
}

func (d *Daemon) status() DaemonStatus {
	q := d.Quota()
	snap := q.Snapshot()
	reading := q.FreshReading("claude")
	st := DaemonStatus{
		Foreground:    d.foreground,
		Name:          d.cfg.DisplayName,
		Addr:          d.Addr(),
		SPKIPin:       d.SPKIPin(),
		ReservePct:    snap.ReservePct,
		FiveHourKnown: reading.FiveHour != nil, WeeklyKnown: reading.SevenDay != nil,
		FiveHourPct: snap.FiveHourUtilization,
		WeeklyPct:   snap.SevenDayUtilization,
		Leases:      []LeaseSummary{},
		CreditNotes: q.CreditNotes(),
	}
	if !snap.FiveHourResetsAt.IsZero() {
		t := snap.FiveHourResetsAt
		st.FiveHourResetsAt = &t
	}
	if !snap.SevenDayResetsAt.IsZero() {
		t := snap.SevenDayResetsAt
		st.WeeklyResetsAt = &t
	}
	names := d.peerNames()
	for _, rec := range statusLeases(q.ListLeases()) {
		row := summarize(rec, names)
		if row.Proxy {
			r := q.FreshReading(row.Agent)
			row.FiveHourKnown = rec.MissingFiveHour < 2 && r.FiveHour != nil
			row.WeeklyKnown = rec.MissingWeekly < 2 && r.SevenDay != nil
		}
		st.Leases = append(st.Leases, row)
	}
	dropEndedRows(&st)
	return st
}

// maxEndedRows is how many ended leases status lists.
const maxEndedRows = 50

// statusLeases picks the leases status lists, in the same order: every running
// one, and the newest of those that ended in the last 24 hours.
func statusLeases(all []lender.LeaseRecord) []lender.LeaseRecord {
	var ended []time.Time
	for _, r := range all {
		if r.IsTerminal() && time.Since(endedAt(r)) <= 24*time.Hour {
			ended = append(ended, endedAt(r))
		}
	}
	slices.SortFunc(ended, func(a, b time.Time) int { return b.Compare(a) })
	room := min(len(ended), maxEndedRows)
	return slices.DeleteFunc(all, func(r lender.LeaseRecord) bool {
		if !r.IsTerminal() {
			return false
		}
		if room == 0 || endedAt(r).Before(ended[min(len(ended), maxEndedRows)-1]) {
			return true
		}
		room--
		return false
	})
}

func endedAt(r lender.LeaseRecord) time.Time {
	if r.EndedAt != nil {
		return *r.EndedAt
	}
	return r.UpdatedAt
}

// dropEndedRows removes ended leases, oldest first, while the reply would be too
// long for an older CLI.
func dropEndedRows(st *DaemonStatus) {
	size := func(v any) int {
		b, _ := json.Marshal(v)
		return len(b) + 1
	}
	over := size(ControlResponse{Status: st}) - oldControlReply
	if over <= 0 {
		return
	}
	st.Leases = slices.DeleteFunc(st.Leases, func(l LeaseSummary) bool {
		if over <= 0 || !l.Ended() {
			return false
		}
		over -= size(l)
		return true
	})
}

// peerNames maps peer IDs to display names from peers.json.
func (d *Daemon) peerNames() map[string]string {
	names := map[string]string{}
	if peers, err := config.LoadPeers(d.paths.PeersPath()); err == nil {
		for _, p := range peers.Peers {
			names[p.ID] = p.Name
		}
	}
	return names
}

func summarize(rec lender.LeaseRecord, names map[string]string) LeaseSummary {
	peer := names[rec.PeerID]
	if peer == "" {
		peer = rec.PeerID
	}
	agent := rec.Agent
	if agent == "" {
		agent = "claude"
	}
	return LeaseSummary{Balance: rec.Balance,
		Provider:   rec.Provider,
		ID:         rec.ID,
		Peer:       peer,
		Agent:      agent,
		State:      string(rec.State),
		PauseCause: string(rec.PauseCause),
		Proxy:      rec.Mode == protocol.ModeProxy && rec.Balance.Version == 0,
		TokenUsage: rec.TokenUsage, MaxTokens: rec.MaxTokens,
		UsedFiveHourPct: rec.UsedFiveHourPct,
		FiveHourCapPct:  rec.FiveHourCapPct,
		UsedWeeklyPct:   rec.UsedWeeklyPct,
		WeeklyCapPct:    rec.WeeklyCapPct,
		UsedUSD:         rec.UsedUSD,
		MaxUSD:          rec.MaxUSD,
		ExpiresAt:       rec.ExpiresAt,
	}
}
