package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/daemon"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/trust"
)

func cmdPair(ctx context.Context, a *app, args []string) error {
	if err := parseNoArgs(a.flags("invite", ""), args); err != nil {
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
	p := resp.Pair
	if p == nil {
		return errors.New("the lender daemon returned no invite")
	}
	cmd, hasAddress := inviteCommand(p)
	fmt.Fprintf(a.out, "On the borrower, run this (single use, expires %s):\n\n", p.ExpiresAt.Local().Format("15:04"))
	fmt.Fprintf(a.out, "  %s\n\n", cmd)
	fmt.Fprintln(a.out, "Share it privately: until it is used or expires, anyone with this command can pair as a borrower.")
	if !hasAddress {
		port := "7433"
		if cfg, err := loadLender(paths); err == nil {
			if _, pt, err := net.SplitHostPort(cfg.ListenAddr); err == nil && pt != "" {
				port = pt
			}
		}
		fmt.Fprintf(a.err, "warning: no LAN or Tailscale address was detected for this machine. Replace <lender-host:port> with an address the borrower can reach (port %s).\n", port)
	}
	return nil
}

func cmdJoin(ctx context.Context, a *app, args []string) error {
	fs := a.flags("join", "[agent-lend join command | alend1:invite]")
	pin := fs.String("pin", "", "expected lender certificate fingerprint; must match the invite's")
	lan := fs.String("lan", "", "lender LAN address host:port (overrides the invite's)")
	ts := fs.String("tailscale", "", "lender Tailscale address host:port (overrides the invite's)")
	alias := fs.String("name", "", "name to save this lender under (default: the lender's own name)")
	as := fs.String("as", "", "how this machine appears in the lender's approval dialogs")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	// Accept a pasted whole command: `agent-lend join agent-lend join alend1:...`.
	if len(pos) >= 2 && pos[0] == "agent-lend" && pos[1] == "join" {
		pos = pos[2:]
	}
	var tokenArg string
	switch {
	case len(pos) == 0:
		answer, err := a.prompt("Paste the invite from the lender (the `agent-lend join alend1:...` command)", "")
		if err != nil {
			return err
		}
		if strings.EqualFold(answer, "q") || strings.EqualFold(answer, "cancel") {
			return errPickCancelled
		}
		tokenArg = answer
	case len(pos) == 1 && isInviteToken(pos[0]):
		tokenArg = pos[0]
	case isInviteToken(pos[0]):
		return usagef("the invite already contains the pairing code; run the join command exactly as the lender printed it")
	default:
		return usagef("join needs the invite the lender printed: agent-lend join alend1:...")
	}

	payload, err := decodeInviteToken(tokenArg)
	if err != nil {
		return usageError{err.Error()}
	}
	if *pin != "" {
		want, err1 := trust.NormalizeSPKIFingerprint(payload.Pin)
		got, err2 := trust.NormalizeSPKIFingerprint(*pin)
		if err1 != nil || err2 != nil || want != got {
			return usagef("--pin does not match the certificate pin in the invite; ask the lender for a new invite")
		}
	}
	*pin = payload.Pin
	if *lan == "" && *ts == "" {
		*lan, *ts = payload.LAN, payload.Tailscale
	}
	if *lan == "" && *ts == "" {
		return usagef("the invite has no address for the lender (it found no LAN or Tailscale address); add --lan <lender-host:port>")
	}
	if *alias == "" {
		*alias = payload.Name
	}
	peer, reverseErr, err := a.joinLender(ctx, borrower.Endpoints{LAN: *lan, Tailscale: *ts, SPKIPin: *pin}, payload.Code, *alias, *as)
	if err != nil {
		return err
	}
	if reverseErr == nil {
		fmt.Fprintf(a.out, "Paired with %s both ways: each of you can now borrow from the other. Start a session with `agent-lend use`.\n", peer.Name)
		return nil
	}
	fmt.Fprintf(a.out, "Paired with %s. Start a session with `agent-lend use`.\n", peer.Name)
	fmt.Fprintf(a.out, "%s can't borrow from you yet: %v.\n", peer.Name, reverseErr)
	return nil
}

// joinLender redeems a pairing code, saves the lender and initializes
// borrower.json so new borrowers never have to run `init`. When this machine
// lends too, the lender is handed an invite back, so one pairing lets both
// machines borrow from each other; reverseErr says why that half failed.
func (a *app) joinLender(ctx context.Context, ep borrower.Endpoints, code, alias, as string) (peer config.Peer, reverseErr, err error) {
	paths, err := a.resolvePaths()
	if err != nil {
		return config.Peer{}, nil, err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return config.Peer{}, nil, err
	}
	myName := firstNonEmpty(as, bcfg.DisplayName)
	if myName == "" {
		myName, _ = os.Hostname()
	}
	reverse := reverseInvite(ctx, paths, myName, ep.SPKIPin)
	if reverse != nil {
		// Use one name for both directions so the other machine shows this
		// one as a single friend, not a borrower and a lender with
		// different names.
		if as != "" {
			reverse.Name = as
		}
		myName = reverse.Name
	}
	opts := a.dialOptions(bcfg)
	// Showing a certificate lets the lender recognise this machine when it pairs
	// again. Pairing works without one, so a broken key file is left to doctor.
	if cert, _, err := trust.LoadOrGenerateCert(paths.CertPath(), paths.KeyPath(), myName); err == nil {
		opts.Identity = &cert
	}
	peer, reverseErr, err = borrower.JoinMutual(ctx, ep, code, myName, alias, reverse, opts)
	if err != nil {
		if reason, ok := strings.CutPrefix(err.Error(), "pairing rejected: "); ok {
			return config.Peer{}, nil, fmt.Errorf("the lender refused this invite (%s); each invite works once, so ask the lender for a new one", reason)
		}
		return config.Peer{}, nil, err
	}
	if reverse == nil {
		reverseErr = errNotLending
	}
	wanted := peer.Name
	peer, oldName, err := borrower.AddLender(paths.PeersPath(), peer)
	if err != nil {
		return config.Peer{}, nil, err
	}
	if !config.SamePeerName(wanted, peer.Name) {
		fmt.Fprintf(a.err, "Another device you paired with is already called %s, so this one is saved as %s.\n", wanted, peer.Name)
	}
	changed := false
	if oldName != "" && bcfg.DefaultPeer != peer.Name && config.SamePeerName(bcfg.DefaultPeer, oldName) {
		bcfg.DefaultPeer = peer.Name
		changed = true
	}
	if bcfg.DisplayName == "" && myName != "" {
		bcfg.DisplayName = myName
		changed = true
	}
	if bcfg.DefaultPeer == "" {
		bcfg.DefaultPeer = peer.Name
		changed = true
	}
	if _, statErr := os.Stat(paths.BorrowerConfigPath()); os.IsNotExist(statErr) {
		changed = true
	}
	if changed {
		if err := config.SaveBorrowerConfig(paths.BorrowerConfigPath(), bcfg); err != nil {
			return config.Peer{}, nil, err
		}
	}
	return peer, reverseErr, nil
}

// errNotLending is why a join stays one-directional when this machine has no
// lender to offer.
var errNotLending = errors.New("agent-lend is not running as a lender on this device")

// reverseInvite asks this machine's running lender daemon for a fresh
// invite to hand the lender being joined. It returns nil when this machine
// does not lend (no daemon, or no address a friend could dial).
func reverseInvite(ctx context.Context, paths config.Paths, myName, lenderSPKI string) *protocol.ReverseInvite {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := daemon.Call(cctx, paths, daemon.ControlRequest{Op: daemon.OpPairReverse, PeerSPKI: lenderSPKI})
	if err != nil || resp.Pair == nil || (resp.Pair.LAN == "" && resp.Pair.Tailscale == "") {
		return nil
	}
	return &protocol.ReverseInvite{
		Code:      resp.Pair.Code,
		Name:      firstNonEmpty(resp.Pair.Name, myName),
		LAN:       resp.Pair.LAN,
		Tailscale: resp.Pair.Tailscale,
		SPKIPin:   resp.Pair.SPKIPin,
	}
}
