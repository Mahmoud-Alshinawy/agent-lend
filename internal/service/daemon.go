package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// DaemonOptions configures a lender daemon run. Zero values load the
// lender config from disk and use the native platform.
type DaemonOptions struct {
	Foreground bool
	Paths      config.Paths
	// Config overrides lender.json.
	Config *config.LenderConfig
	// Lender passes through test hooks (Platform, LauncherOpts, QuotaOpts,
	// TimerInterval). Its Config and Paths fields are ignored.
	Lender lender.DaemonOptions
	// DetectEndpoints finds this host's LAN and Tailscale addresses for
	// pairing invites (defaults to protocol.DetectEndpoints).
	DetectEndpoints func(context.Context) protocol.DetectedEndpoints
}

// Daemon is a running lender daemon plus its local control channel.
type Daemon struct {
	foreground bool
	*lender.Daemon
	cfg     config.LenderConfig
	paths   config.Paths
	control *controlServer
	detect  func(context.Context) protocol.DetectedEndpoints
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
	if opts.Config == nil {
		// Started from lender.json: follow later `config set` policy changes.
		lopts.ConfigPath = paths.LenderConfigPath()
	}
	ld, err := lender.NewDaemon(lopts)
	if err != nil {
		return nil, err
	}
	detect := opts.DetectEndpoints
	if detect == nil {
		detect = protocol.DetectEndpoints
	}
	d := &Daemon{foreground: opts.Foreground, Daemon: ld, cfg: cfg, paths: paths, detect: detect}

	if err := ld.Start(ctx); err != nil {
		return nil, err
	}
	ctl, err := startControlServer(paths, d.handleControl)
	if err != nil {
		_ = ld.Stop()
		return nil, err
	}
	d.control = ctl
	return d, nil
}

// Stop shuts down the control channel, then the daemon.
func (d *Daemon) Stop() error {
	_ = d.control.Close()
	return d.Daemon.Stop()
}

// RunDaemon runs the daemon until ctx is cancelled.
func RunDaemon(ctx context.Context, opts DaemonOptions) error {
	d, err := StartDaemon(ctx, opts)
	if err != nil {
		return err
	}
	<-ctx.Done()
	return d.Stop()
}

func (d *Daemon) handleControl(ctx context.Context, req ControlRequest) ControlResponse {
	switch req.Op {
	case OpPair:
		info, err := d.pairInfo(ctx)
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

func (d *Daemon) pairInfo(ctx context.Context) (PairInfo, error) {
	code, expires, err := d.GeneratePairingCode()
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
	for _, rec := range q.ListLeases() {
		if rec.IsTerminal() && rec.EndedAt != nil && time.Since(*rec.EndedAt) > 24*time.Hour {
			continue
		}
		row := summarize(rec, names)
		if row.Proxy {
			r := q.FreshReading(row.Agent)
			row.FiveHourKnown = rec.MissingFiveHour < 2 && r.FiveHour != nil
			row.WeeklyKnown = rec.MissingWeekly < 2 && r.SevenDay != nil
		}
		st.Leases = append(st.Leases, row)
	}
	return st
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
