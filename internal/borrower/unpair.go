package borrower

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// ErrUnpaired means the lender, whose certificate matched the pin, says it no
// longer knows this machine. The stored token can never work again.
var ErrUnpaired = errors.New("the lender removed this device; pair again with a new invite")

// ErrUnsupported means the other machine runs an agent-lend that predates
// the request.
var ErrUnsupported = errors.New("the other device runs an older agent-lend; update it and restart its service")

// pendingUnpairTTL is how long an unpair notice is kept for a lender that
// stays unreachable.
const pendingUnpairTTL = 30 * 24 * time.Hour

func supported(err error) error {
	var lerr *LenderError
	if errors.As(err, &lerr) && lerr.Code == "unsupported_message" {
		return ErrUnsupported
	}
	return err
}

// Unpair asks the lender to forget this borrower and end its leases.
func (c *Conn) Unpair(ctx context.Context) error {
	_, err := c.call(ctx, protocol.MsgPeerUnpair, protocol.PeerUnpairRequest{})
	return supported(err)
}

// PairReverse hands an already paired lender an invite to this machine's own
// daemon and waits for it to be redeemed.
func (c *Conn) PairReverse(ctx context.Context, inv protocol.ReverseInvite) error {
	ctx, cancel := context.WithTimeout(ctx, reversePairTimeout)
	defer cancel()
	env, err := c.call(ctx, protocol.MsgPairReverse, inv)
	if err != nil {
		return supported(err)
	}
	resp, err := protocol.DecodePayload[protocol.PairReverseResponse](env)
	if err != nil {
		return err
	}
	if !resp.Paired {
		return errors.New(firstNonBlank(cleanField(resp.Error), "the other device could not pair back"))
	}
	return nil
}

func firstNonBlank(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// NotifyUnpaired tells lender p that this machine removed it. A lender that
// already forgot this machine counts as told.
func NotifyUnpaired(ctx context.Context, p config.Peer, opts DialOptions) error {
	c, err := Connect(ctx, p, opts)
	if errors.Is(err, ErrUnpaired) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	return c.Unpair(ctx)
}

// ForgetLender deletes a lender record and everything that refers to it: the
// default-peer setting and the leases borrowed from it.
func ForgetLender(paths config.Paths, id string) error {
	store, err := loadPeers(paths.PeersPath())
	if err != nil {
		return err
	}
	target, ok := store.GetByID(id)
	if !ok || target.Role != config.RoleLender {
		return nil
	}
	store.Remove(id)
	if err := config.SavePeers(paths.PeersPath(), store); err != nil {
		return err
	}
	if bcfg, err := config.LoadBorrowerConfig(paths.BorrowerConfigPath()); err == nil && strings.EqualFold(bcfg.DefaultPeer, target.Name) {
		bcfg.DefaultPeer = ""
		_ = config.SaveBorrowerConfig(paths.BorrowerConfigPath(), bcfg)
	}
	book := NewLeaseBook(paths.DataDir)
	if leases, err := book.List(); err == nil {
		for _, l := range leases {
			if l.PeerID == id {
				_ = book.Remove(l.LeaseID)
			}
		}
	}
	return nil
}

// QueueUnpair remembers to tell p that it was removed, for when it could not
// be reached. FlushUnpairs delivers it.
func QueueUnpair(paths config.Paths, p config.Peer) error {
	store, err := loadPeers(paths.PendingUnpairPath())
	if err != nil {
		return err
	}
	p.AddedAt = time.Now().UTC()
	if err := store.Upsert(p); err != nil {
		return err
	}
	return config.SavePeers(paths.PendingUnpairPath(), store)
}

// FlushUnpairs retries queued unpair notices, dropping delivered and expired
// ones. Lenders that are still unreachable stay queued.
func FlushUnpairs(ctx context.Context, paths config.Paths, opts DialOptions) error {
	store, err := loadPeers(paths.PendingUnpairPath())
	if err != nil || len(store.Peers) == 0 {
		return err
	}
	done := map[string]bool{}
	for _, p := range store.Peers {
		if time.Since(p.AddedAt) > pendingUnpairTTL || NotifyUnpaired(ctx, p, opts) == nil {
			done[p.ID] = true
		}
	}
	if len(done) == 0 {
		return nil
	}
	// Reload: another process may have queued more meanwhile.
	if store, err = loadPeers(paths.PendingUnpairPath()); err != nil {
		return err
	}
	for id := range done {
		store.Remove(id)
	}
	if len(store.Peers) == 0 {
		if err := os.Remove(paths.PendingUnpairPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return config.SavePeers(paths.PendingUnpairPath(), store)
}
