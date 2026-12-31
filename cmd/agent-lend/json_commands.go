package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/lender"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/trust"
)

// `agent-lend api` is the machine-readable bridge for apps (such as T3 Code)
// that drive agent-lend without scraping terminal text. Every subcommand
// writes only JSON to stdout (NDJSON for streams), reports failures as
// {"error":"..."} with a non-zero exit status, and never prompts.

const (
	apiProbeTimeout = 5 * time.Second
	// apiAgentsTimeout bounds agents.list once connected; a lender's first
	// list after starting runs agent detection, which can take a while.
	apiAgentsTimeout  = 25 * time.Second
	apiDaemonWait     = 10 * time.Second
	apiStatusProbeTTL = 2 * time.Second
)

func cmdAPI(ctx context.Context, a *app, args []string) error {
	stdin := a.in
	// Nothing below may prompt: an interactive question reads EOF and fails.
	a.in = strings.NewReader("")
	a.stdin = nil
	err := runAPI(ctx, a, stdin, args)
	if err == nil {
		return nil
	}
	code := exitError
	var ue usageError
	if errors.As(err, &ue) || errors.Is(err, flag.ErrHelp) {
		code = exitUsage
	}
	msg := err.Error()
	if errors.Is(err, flag.ErrHelp) {
		msg = "help requested; see `agent-lend api` subcommands"
	}
	_ = writeJSON(a.out, map[string]string{"error": msg})
	return exitStatus{code}
}

func runAPI(ctx context.Context, a *app, stdin io.Reader, args []string) error {
	if len(args) == 0 {
		return usagef("api needs a subcommand: overview, peers, invite, join, peer, config, init, service, revoke, release, approvals or proxy-serve")
	}
	sub, rest := args[0], args[1:]
	two := func(want string) (string, []string, error) {
		if len(rest) == 0 {
			return "", nil, usagef("api %s needs a subcommand (%s)", sub, want)
		}
		return rest[0], rest[1:], nil
	}
	switch sub {
	case "overview":
		return apiOverview(ctx, a, rest)
	case "peers":
		op, r, err := two("probe")
		if err != nil {
			return err
		}
		if op != "probe" {
			return usagef("unknown api peers subcommand %q", op)
		}
		return apiPeersProbe(ctx, a, r)
	case "invite":
		return apiInvite(ctx, a, rest)
	case "join":
		return apiJoin(ctx, a, stdin, rest)
	case "peer":
		op, r, err := two("trust|remove|pair-back")
		if err != nil {
			return err
		}
		switch op {
		case "trust":
			return apiPeerTrust(a, r)
		case "remove":
			return apiPeerRemove(ctx, a, r)
		case "pair-back":
			return apiPeerPairBack(ctx, a, r)
		}
		return usagef("unknown api peer subcommand %q", op)
	case "config":
		op, r, err := two("set")
		if err != nil {
			return err
		}
		if op != "set" {
			return usagef("unknown api config subcommand %q", op)
		}
		return apiConfigSet(a, r)
	case "init":
		return apiInit(a, rest)
	case "service":
		return apiService(ctx, a, rest)
	case "revoke":
		return apiRevoke(ctx, a, rest)
	case "release":
		return apiRelease(ctx, a, rest)
	case "approvals":
		op, r, err := two("watch|decide")
		if err != nil {
			return err
		}
		switch op {
		case "watch":
			return apiApprovalsWatch(ctx, a, stdin, r)
		case "decide":
			return apiApprovalsDecide(ctx, a, r)
		}
		return usagef("unknown api approvals subcommand %q", op)
	case "proxy-serve":
		return apiProxyServe(ctx, a, stdin, rest)
	}
	return usagef("unknown api subcommand %q", sub)
}

// writeJSON writes v as one JSON line.
func writeJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	if f, ok := w.(interface{ Flush() error }); ok {
		_ = f.Flush()
	}
	return err
}

// ndjson serializes concurrent event writes, one line each.
type ndjson struct {
	mu sync.Mutex
	w  io.Writer
}

func (n *ndjson) emit(v any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	_ = writeJSON(n.w, v)
}

// apiPeer is a peer without its credentials (token, token_hash).
type apiPeer struct {
	ID          string                    `json:"id"`
	Name        string                    `json:"name"`
	Role        config.PeerRole           `json:"role"`
	Endpoints   config.PeerEndpoints      `json:"endpoints"`
	SPKIPin     string                    `json:"spki_pin"`
	AddedAt     time.Time                 `json:"added_at"`
	LastSeenAt  time.Time                 `json:"last_seen_at"`
	Revoked     bool                      `json:"revoked"`
	AutoApprove *config.AutoApprovePolicy `json:"auto_approve"`
}

func sanitizePeer(p config.Peer) apiPeer {
	return apiPeer{
		ID: p.ID, Name: p.Name, Role: p.Role, Endpoints: p.Endpoints, SPKIPin: p.SPKIPin,
		AddedAt: p.AddedAt, LastSeenAt: p.LastSeenAt, Revoked: p.Revoked, AutoApprove: p.AutoApprove,
	}
}

type apiDaemonInfo struct {
	Running          bool                 `json:"running"`
	ServiceInstalled bool                 `json:"service_installed"`
	Status           *daemon.DaemonStatus `json:"status"`
}

type apiCheck struct {
	Name     string          `json:"name"`
	Severity daemon.Severity `json:"severity"`
	Detail   string          `json:"detail"`
	Fix      string          `json:"fix"`
}

type apiOverviewReport struct {
	Version        string                   `json:"version"`
	Installed      bool                     `json:"installed"`
	Daemon         apiDaemonInfo            `json:"daemon"`
	LenderConfig   config.LenderConfig      `json:"lender_config"`
	BorrowerConfig config.BorrowerConfig    `json:"borrower_config"`
	Peers          []apiPeer                `json:"peers"`
	BorrowedLeases []borrower.BorrowedLease `json:"borrowed_leases"`
	Doctor         []apiCheck               `json:"doctor"`
}

func apiOverview(ctx context.Context, a *app, args []string) error {
	fs := a.flags("api overview", "")
	skipDoctor := fs.Bool("skip-doctor", false, "leave out the doctor checks (faster)")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	rep := apiOverviewReport{Version: version, Peers: []apiPeer{}, BorrowedLeases: []borrower.BorrowedLease{}, Doctor: []apiCheck{}}
	for _, p := range []string{paths.LenderConfigPath(), paths.BorrowerConfigPath(), paths.PeersPath(), paths.CertPath()} {
		if _, err := os.Stat(p); err == nil {
			rep.Installed = true
			break
		}
	}
	if rep.LenderConfig, err = loadLender(paths); err != nil {
		return err
	}
	if rep.BorrowerConfig, err = loadBorrower(paths); err != nil {
		return err
	}
	rep.Daemon = a.daemonInfo(ctx, paths)
	store, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	for _, p := range store.Peers {
		rep.Peers = append(rep.Peers, sanitizePeer(p))
	}
	if leases, err := borrower.NewLeaseBook(paths.DataDir).List(); err == nil {
		now := time.Now()
		for _, l := range leases {
			if !l.Expired(now) {
				rep.BorrowedLeases = append(rep.BorrowedLeases, l)
			}
		}
	}
	if !*skipDoctor {
		in, err := a.installer()
		if err != nil {
			in = nil
		}
		checks := daemon.Doctor(ctx, daemon.DoctorEnv{
			GOOS: runtime.GOOS, Paths: paths, Installer: in, Getenv: os.Getenv,
			LookPath: exec.LookPath, Stat: os.Stat, Run: daemon.ExecRunner,
			Status: func(ctx context.Context) (*daemon.DaemonStatus, error) {
				resp, err := daemon.Call(ctx, paths, daemon.ControlRequest{Op: daemon.OpStatus})
				return resp.Status, err
			},
		})
		for _, c := range checks {
			rep.Doctor = append(rep.Doctor, apiCheck{Name: c.Name, Severity: c.Severity, Detail: c.Detail, Fix: c.Fix})
		}
	}
	return writeJSON(a.out, rep)
}

// daemonInfo reports whether the daemon answers and the service is installed.
func (a *app) daemonInfo(ctx context.Context, paths config.Paths) apiDaemonInfo {
	var info apiDaemonInfo
	pctx, cancel := context.WithTimeout(ctx, apiStatusProbeTTL)
	resp, err := daemon.Call(pctx, paths, daemon.ControlRequest{Op: daemon.OpStatus})
	cancel()
	if err == nil {
		info.Running, info.Status = true, resp.Status
	}
	if in, err := a.installer(); err == nil && in != nil {
		info.ServiceInstalled = in.Installed(ctx)
	}
	return info
}

type apiProbeResult struct {
	PeerID string `json:"peer_id"`
	Name   string `json:"name"`
	Online bool   `json:"online"`
	// Removed is set when the lender unpaired this machine; its record has
	// been dropped here too.
	Removed   bool   `json:"removed,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error"`
	// AgentsError is set when the lender answered but its agent list
	// failed, so an empty Agents does not mean "nothing to lend".
	AgentsError bool                     `json:"agents_error,omitempty"`
	Agents      []protocol.LendableAgent `json:"agents"`
}

func apiPeersProbe(ctx context.Context, a *app, args []string) error {
	fs := a.flags("api peers probe", "")
	only := fs.String("peer", "", "probe only this lender (peer ID)")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	store, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	var lenders []config.Peer
	for _, p := range store.Peers {
		if p.Role == config.RoleLender && !p.Revoked && (*only == "" || p.ID == *only) {
			lenders = append(lenders, p)
		}
	}
	if *only != "" && len(lenders) == 0 {
		return fmt.Errorf("no paired lender with ID %q", *only)
	}
	opts := a.dialOptions(bcfg)
	if opts.Timeout <= 0 || opts.Timeout > apiProbeTimeout {
		opts.Timeout = apiProbeTimeout
	}
	results := make([]apiProbeResult, len(lenders))
	var wg sync.WaitGroup
	for i, p := range lenders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = probeLender(ctx, p, opts)
		}()
	}
	wg.Wait()
	for _, r := range results {
		if r.Removed {
			if err := borrower.ForgetLender(paths, r.PeerID); err != nil {
				return err
			}
		}
	}
	return writeJSON(a.out, map[string]any{"peers": results})
}

func probeLender(ctx context.Context, p config.Peer, opts borrower.DialOptions) apiProbeResult {
	res := apiProbeResult{PeerID: p.ID, Name: p.Name, Agents: []protocol.LendableAgent{}}
	dialCtx, cancelDial := context.WithTimeout(ctx, apiProbeTimeout)
	defer cancelDial()
	start := time.Now()
	conn, err := borrower.Connect(dialCtx, p, opts)
	if err != nil {
		res.Error = err.Error()
		res.Removed = errors.Is(err, borrower.ErrUnpaired)
		return res
	}
	defer func() { _ = conn.Close() }()
	res.Online = true
	res.LatencyMS = time.Since(start).Milliseconds()
	listCtx, cancelList := context.WithTimeout(ctx, apiAgentsTimeout)
	defer cancelList()
	agents, err := conn.LendableAgents(listCtx)
	if err != nil {
		// Reachable but the list failed: say so instead of looking like a
		// lender with nothing to lend.
		res.Error = "could not load agents: " + err.Error()
		res.AgentsError = true
		return res
	}
	if agents != nil {
		res.Agents = agents
	}
	return res
}

func apiInvite(ctx context.Context, a *app, args []string) error {
	if err := parseNoArgs(a.flags("api invite", ""), args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	resp, err := daemon.Call(ctx, paths, daemon.ControlRequest{Op: daemon.OpPair})
	if err != nil {
		return err
	}
	if resp.Pair == nil {
		return errors.New("the lender daemon returned no invite")
	}
	cmd, _ := inviteCommand(resp.Pair)
	return writeJSON(a.out, map[string]any{"pair": resp.Pair, "command": cmd, "invite_token": encodeInviteToken(resp.Pair)})
}

func apiJoin(ctx context.Context, a *app, stdin io.Reader, args []string) error {
	fs := a.flags("api join", "")
	invite := fs.String("invite", "", "the alend1:... invite, whole join command, or - for stdin")
	alias := fs.String("alias", "", "name to save this lender under")
	as := fs.String("as", "", "how this machine appears in the lender's approval dialogs")
	host := fs.String("host", "", "lender LAN address host:port (without --invite, or to override it)")
	ts := fs.String("tailscale", "", "lender Tailscale address host:port")
	code := fs.String("code", "", "pairing code (without --invite)")
	pin := fs.String("pin", "", "lender certificate fingerprint (required without --invite)")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *invite == "-" {
		const limit = 64 << 10
		raw, err := io.ReadAll(io.LimitReader(stdin, limit+1))
		if err != nil {
			return err
		}
		if len(raw) > limit {
			return usagef("invite too long")
		}
		*invite = strings.TrimSpace(string(raw))
		if *invite == "" {
			return usagef("empty invite on stdin")
		}
	}
	ep := borrower.Endpoints{LAN: *host, Tailscale: *ts, SPKIPin: *pin}
	pairCode := *code
	if *invite != "" {
		payload, err := decodeInviteToken(*invite)
		if err != nil {
			return usageError{err.Error()}
		}
		if *pin != "" {
			want, err1 := trust.NormalizeSPKIFingerprint(payload.Pin)
			got, err2 := trust.NormalizeSPKIFingerprint(*pin)
			if err1 != nil || err2 != nil || want != got {
				return usagef("--pin does not match the certificate pin in the invite")
			}
		}
		ep.SPKIPin = payload.Pin
		if ep.LAN == "" && ep.Tailscale == "" {
			ep.LAN, ep.Tailscale = payload.LAN, payload.Tailscale
		}
		if pairCode == "" {
			pairCode = payload.Code
		}
		if *alias == "" {
			*alias = payload.Name
		}
	}
	switch {
	case ep.LAN == "" && ep.Tailscale == "":
		return usagef("join needs --invite or --host")
	case pairCode == "":
		return usagef("join needs --invite or --code")
	case ep.SPKIPin == "":
		return usagef("join needs --invite or --pin")
	}
	peer, reverseErr, err := a.joinLender(ctx, ep, pairCode, *alias, *as)
	if err != nil {
		return err
	}
	return writeJSON(a.out, pairResult(peer, reverseErr))
}

// pairResult reports a pairing and, when only one direction works, why:
// mutual_code is not_lending, friend_outdated or failed.
func pairResult(peer config.Peer, reverseErr error) map[string]any {
	out := map[string]any{"peer": sanitizePeer(peer), "mutual": reverseErr == nil}
	if reverseErr != nil {
		code := "failed"
		switch {
		case errors.Is(reverseErr, errNotLending):
			code = "not_lending"
		case errors.Is(reverseErr, borrower.ErrUnsupported):
			code = "friend_outdated"
		}
		out["mutual_code"], out["mutual_error"] = code, reverseErr.Error()
	}
	return out
}

// apiPeerPairBack finishes a pairing that only lets this machine borrow, by
// handing the lender an invite to this machine's own daemon.
func apiPeerPairBack(ctx context.Context, a *app, args []string) error {
	fs := a.flags("api peer pair-back", "")
	id := fs.String("peer", "", "lender peer ID")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *id == "" {
		return usagef("--peer is required")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	peer, err := borrower.FindLenderByID(paths.PeersPath(), *id)
	if err != nil {
		return err
	}
	myName := bcfg.DisplayName
	if myName == "" {
		myName, _ = os.Hostname()
	}
	inv := reverseInvite(ctx, paths, myName)
	if inv == nil {
		return writeJSON(a.out, pairResult(peer, errNotLending))
	}
	conn, err := borrower.Connect(ctx, peer, a.dialOptions(bcfg))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return writeJSON(a.out, pairResult(peer, conn.PairReverse(ctx, *inv)))
}

func apiPeerTrust(a *app, args []string) error {
	fs := a.flags("api peer trust", "")
	id := fs.String("peer", "", "borrower peer ID")
	enabled := fs.Bool("enabled", true, "false removes the auto-approve rule")
	maxHours := fs.Float64("max-hours", 0, "maximum lease hours (0 = no cap)")
	max5h := fs.Float64("max-5h", 0, "maximum 5-hour quota % (0 = no cap)")
	maxWeekly := fs.Float64("max-weekly", 0, "maximum weekly quota % (0 = no cap)")
	maxUSD := fs.Float64("max-usd", 0, "maximum USD budget (0 = no cap)")
	maxTurns := fs.Int64("max-turns", 0, "maximum turns (0 = no cap)")
	var agents listFlag
	fs.Var(&agents, "allowed-agents", "comma-separated allowed agents")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *id == "" {
		return usagef("--peer is required")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	var policy *config.AutoApprovePolicy
	if *enabled {
		policy = &config.AutoApprovePolicy{
			Enabled: true, MaxHours: *maxHours, MaxFiveHourPct: *max5h, MaxWeeklyPct: *maxWeekly,
			MaxUSD: *maxUSD, MaxTurns: *maxTurns, AllowedAgents: []string(agents),
		}
		if err := policy.Validate(); err != nil {
			return usageError{err.Error()}
		}
	}
	store, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	cur, ok := store.GetByID(*id)
	if !ok || cur.Revoked || cur.Role != config.RoleBorrower {
		return fmt.Errorf("no active paired borrower with ID %q", *id)
	}
	cur.AutoApprove = policy
	if err := store.Upsert(cur); err != nil {
		return err
	}
	if err := config.SavePeers(paths.PeersPath(), store); err != nil {
		return err
	}
	return writeJSON(a.out, map[string]any{"peer": sanitizePeer(cur)})
}

func apiPeerRemove(ctx context.Context, a *app, args []string) error {
	fs := a.flags("api peer remove", "")
	id := fs.String("peer", "", "peer ID")
	reason := fs.String("reason", "", "reason shown if revoking active borrower leases")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *id == "" {
		return usagef("--peer is required")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	store, err := loadPeersOrEmpty(paths.PeersPath())
	if err != nil {
		return err
	}
	target, ok := store.GetByID(*id)
	if !ok {
		return fmt.Errorf("no paired peer with ID %q", *id)
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	notified, err := removePeer(ctx, paths, target, *reason, a.dialOptions(bcfg))
	if err != nil {
		return err
	}
	return writeJSON(a.out, map[string]bool{"removed": true, "friend_notified": notified})
}

func apiConfigSet(a *app, args []string) error {
	fs := a.flags("api config set", "")
	key := fs.String("key", "", "setting such as lender.reserve_pct")
	value := fs.String("value", "", "new value")
	patch := fs.String("json", "", `JSON patch: {"lender":{...},"borrower":{...}}`)
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	switch {
	case *patch != "" && *key != "":
		return usagef("pass either --key/--value or --json, not both")
	case *patch != "":
		if err := applyConfigPatch(paths, *patch); err != nil {
			return err
		}
	case *key != "":
		section, field, ok := strings.Cut(*key, ".")
		if !ok || (section != "lender" && section != "borrower") {
			return usagef("unknown key %q", *key)
		}
		if err := a.setConfigKey(paths, section, field, *value); err != nil {
			return err
		}
	default:
		return usagef("config set needs --key and --value, or --json")
	}
	return writeConfigs(a, paths)
}

func writeConfigs(a *app, paths config.Paths) error {
	lcfg, err := loadLender(paths)
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	return writeJSON(a.out, map[string]any{"lender_config": lcfg, "borrower_config": bcfg})
}

// applyConfigPatch merges a JSON patch into the saved configs. Unknown keys
// are rejected and each config is validated before anything is written.
func applyConfigPatch(paths config.Paths, raw string) error {
	var patch struct {
		Lender   json.RawMessage `json:"lender"`
		Borrower json.RawMessage `json:"borrower"`
	}
	if err := strictJSON([]byte(raw), &patch); err != nil {
		return usagef("--json: %v", err)
	}
	if len(patch.Lender) == 0 && len(patch.Borrower) == 0 {
		return usagef(`--json needs a "lender" or "borrower" object`)
	}
	lcfg, err := loadLender(paths)
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	if len(patch.Lender) > 0 {
		if patch.Lender, err = dropChatOnlyKeys(patch.Lender); err != nil {
			return usagef("--json lender: %v", err)
		}
		if err := strictJSON(patch.Lender, &lcfg); err != nil {
			return usagef("--json lender: %v", err)
		}
		if err := lender.ValidateReservePct(lcfg.ReservePct); err != nil {
			return usageError{err.Error()}
		}
		if err := lcfg.Validate(); err != nil {
			return usageError{err.Error()}
		}
	}
	if len(patch.Borrower) > 0 {
		if err := strictJSON(patch.Borrower, &bcfg); err != nil {
			return usagef("--json borrower: %v", err)
		}
		if err := bcfg.Validate(); err != nil {
			return usageError{err.Error()}
		}
	}
	if len(patch.Lender) > 0 {
		if err := config.SaveLenderConfig(paths.LenderConfigPath(), lcfg); err != nil {
			return err
		}
	}
	if len(patch.Borrower) > 0 {
		return config.SaveBorrowerConfig(paths.BorrowerConfigPath(), bcfg)
	}
	return nil
}

// dropChatOnlyKeys ignores settings that went with chat mode, so an app that
// still sends them with every change can keep saving the others.
func dropChatOnlyKeys(raw json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, key := range config.ChatOnlyLenderKeys {
		delete(fields, key)
	}
	return json.Marshal(fields)
}

func strictJSON(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data after the JSON object")
	}
	return nil
}

func apiInit(a *app, args []string) error {
	fs := a.flags("api init", "")
	name := fs.String("name", "", "display name other machines see")
	reserve := fs.Int("reserve", 0, "lender safety reserve % (1-99; default keeps the current value)")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	lcfg, err := loadLender(paths)
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	display := firstNonEmpty(strings.TrimSpace(*name), lcfg.DisplayName, bcfg.DisplayName, host, "agent-lend")
	if *reserve != 0 {
		if err := lender.ValidateReservePct(*reserve); err != nil {
			return usageError{err.Error()}
		}
		lcfg.ReservePct = *reserve
	}
	lcfg.DisplayName, bcfg.DisplayName = display, display
	if err := config.SaveLenderConfig(paths.LenderConfigPath(), lcfg); err != nil {
		return err
	}
	if err := config.SaveBorrowerConfig(paths.BorrowerConfigPath(), bcfg); err != nil {
		return err
	}
	if _, _, err := trust.LoadOrGenerateCert(paths.CertPath(), paths.KeyPath(), display); err != nil {
		return fmt.Errorf("create lender certificate: %w", err)
	}
	return writeJSON(a.out, map[string]any{"initialized": true, "lender_config": lcfg, "borrower_config": bcfg})
}

func apiService(ctx context.Context, a *app, args []string) error {
	pos, err := parse(a.flags("api service", "start|stop|restart|install|uninstall"), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("api service needs start, stop, restart, install or uninstall")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	installer := func() (*daemon.Installer, error) {
		in, err := a.installer()
		if err == nil && in == nil {
			err = errors.New("auto-start is not supported here")
		}
		return in, err
	}
	installed := func() bool {
		in, err := a.installer()
		return err == nil && in != nil && in.Installed(ctx)
	}
	switch pos[0] {
	case "start":
		err = a.startDaemon(ctx, paths, installed())
	case "stop":
		err = stopDaemon(ctx, paths)
	case "restart":
		if installed() {
			in, ierr := installer()
			if ierr != nil {
				return ierr
			}
			if err = in.Restart(ctx); err == nil {
				err = waitDaemon(ctx, paths, true)
			}
			break
		}
		if err = stopDaemon(ctx, paths); err == nil {
			err = a.startDaemon(ctx, paths, false)
		}
	case "install":
		in, ierr := installer()
		if ierr != nil {
			return ierr
		}
		err = in.Install(ctx)
	case "uninstall":
		in, ierr := installer()
		if ierr != nil {
			return ierr
		}
		err = in.Uninstall(ctx)
	default:
		return usagef("api service needs start, stop, restart, install or uninstall, not %q", pos[0])
	}
	if err != nil {
		return err
	}
	info := a.daemonInfo(ctx, paths)
	return writeJSON(a.out, map[string]any{"ok": true, "running": info.Running, "service_installed": info.ServiceInstalled})
}

func daemonRunning(ctx context.Context, paths config.Paths) bool {
	pctx, cancel := context.WithTimeout(ctx, apiStatusProbeTTL)
	defer cancel()
	_, err := daemon.Call(pctx, paths, daemon.ControlRequest{Op: daemon.OpStatus})
	return err == nil
}

// waitDaemon waits until the daemon does (or no longer) answer.
func waitDaemon(ctx context.Context, paths config.Paths, running bool) error {
	deadline := time.Now().Add(apiDaemonWait)
	for {
		if daemonRunning(ctx, paths) == running {
			return nil
		}
		if time.Now().After(deadline) {
			if running {
				return errors.New("the lender daemon did not start; run `agent-lend doctor`")
			}
			return errors.New("the lender daemon did not stop")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// startDaemon starts the installed service, or a detached `agent-lend
// daemon` when auto-start is not installed.
func (a *app) startDaemon(ctx context.Context, paths config.Paths, installed bool) error {
	if daemonRunning(ctx, paths) {
		return nil
	}
	if installed {
		in, err := a.installer()
		if err != nil {
			return err
		}
		if err := in.Start(ctx); err != nil {
			return err
		}
	} else {
		spawn := a.spawnDaemon
		if spawn == nil {
			spawn = spawnDetachedDaemon
		}
		if err := spawn(paths); err != nil {
			return err
		}
	}
	return waitDaemon(ctx, paths, true)
}

func stopDaemon(ctx context.Context, paths config.Paths) error {
	if !daemonRunning(ctx, paths) {
		return nil
	}
	if _, err := daemon.Call(ctx, paths, daemon.ControlRequest{Op: daemon.OpShutdown}); err != nil && !errors.Is(err, daemon.ErrDaemonNotRunning) {
		return err
	}
	return waitDaemon(ctx, paths, false)
}

func spawnDetachedDaemon(paths config.Paths) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(paths.DataDir, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logf.Close() }()
	cmd := exec.Command(exe, "daemon")
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = detachedProcAttr()
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func apiRevoke(ctx context.Context, a *app, args []string) error {
	fs := a.flags("api revoke", "")
	id := fs.String("lease", "", "lent lease ID")
	reason := fs.String("reason", "", "reason shown to the borrower")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *id == "" {
		return usagef("--lease is required")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	resp, err := daemon.Call(ctx, paths, daemon.ControlRequest{Op: daemon.OpRevoke, LeaseID: *id, Reason: *reason})
	if err != nil {
		return err
	}
	return writeJSON(a.out, map[string]any{"lease": resp.Lease})
}

func apiRelease(ctx context.Context, a *app, args []string) error {
	fs := a.flags("api release", "")
	id := fs.String("lease", "", "borrowed lease ID")
	reason := fs.String("reason", "released by borrower", "reason shown to the lender")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *id == "" {
		return usagef("--lease is required")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	book := borrower.NewLeaseBook(paths.DataDir)
	lease, ok, err := book.Find(*id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no borrowed lease %q", *id)
	}
	notified, err := releaseLeaseQuietly(ctx, a, paths, bcfg, book, lease, *reason)
	if err != nil {
		return err
	}
	return writeJSON(a.out, map[string]bool{"released": true, "lender_notified": notified})
}

func apiApprovalsWatch(ctx context.Context, a *app, stdin io.Reader, args []string) error {
	if err := parseNoArgs(a.flags("api approvals watch", ""), args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		// Closing stdin ends the watch (and hands approvals back to the
		// native dialog).
		_, _ = io.Copy(io.Discard, stdin)
		cancel()
	}()
	out := &ndjson{w: a.out}
	err = daemon.WatchApprovals(ctx, paths, func(ev daemon.PendingApprovalEvent) error {
		out.emit(ev)
		return nil
	})
	if errors.Is(err, io.EOF) {
		return errors.New("the lender daemon closed the approval stream")
	}
	return err
}

func apiApprovalsDecide(ctx context.Context, a *app, args []string) error {
	fs := a.flags("api approvals decide", "")
	id := fs.String("id", "", "pending approval ID")
	approve := fs.Bool("approve", false, "true approves, false denies")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *id == "" {
		return usagef("--id is required")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	if _, err := daemon.Call(ctx, paths, daemon.ControlRequest{Op: daemon.OpDecideApproval, ApprovalID: *id, Approved: *approve}); err != nil {
		return err
	}
	return writeJSON(a.out, map[string]bool{"ok": true})
}

// driverEnv returns what a driver must set (changed or added variables) and
// unset (variables the launch isolation drops) relative to base.
func driverEnv(base, launch []string) (set map[string]string, unset []string) {
	have := map[string]string{}
	for _, kv := range base {
		k, v, _ := strings.Cut(kv, "=")
		have[k] = v
	}
	set = map[string]string{}
	kept := map[string]bool{}
	for _, kv := range launch {
		k, v, _ := strings.Cut(kv, "=")
		kept[k] = true
		if old, ok := have[k]; !ok || old != v {
			set[k] = v
		}
	}
	for k := range have {
		if !kept[k] {
			unset = append(unset, k)
		}
	}
	sort.Strings(unset)
	if unset == nil {
		unset = []string{}
	}
	return set, unset
}

// readCommands forwards NDJSON stdin commands until EOF.
func readCommands(r io.Reader, cmds chan<- proxyServeCmd) {
	defer close(cmds)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 64*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var c proxyServeCmd
		if err := json.Unmarshal(line, &c); err != nil {
			c = proxyServeCmd{Cmd: "", bad: true}
		}
		cmds <- c
	}
}

type proxyServeCmd struct {
	Cmd    string `json:"cmd"`
	Reason string `json:"reason,omitempty"`
	bad    bool
}
