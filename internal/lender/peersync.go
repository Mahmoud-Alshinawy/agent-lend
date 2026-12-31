package lender

import (
	"context"
	"crypto/tls"
	"errors"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const (
	peerSyncInterval = 5 * time.Minute
	// peerSyncDelay lets a friend finish removing both directions before
	// this machine checks whether it still knows us.
	peerSyncDelay       = 2 * time.Second
	peerSyncDialTimeout = 5 * time.Second
)

// SetPeersChangedHandler registers fn to run after this daemon adds or drops
// a peer on its own. Call it before Start.
func (d *Server) SetPeersChangedHandler(fn func()) { d.onPeersChanged = fn }

func (d *Server) peersChanged() {
	if d.onPeersChanged != nil {
		d.onPeersChanged()
	}
}

// StartPeerSync keeps removals in step with the machines this one is paired
// with: it delivers queued unpair notices and drops lenders that removed us.
func (d *Server) StartPeerSync() {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-d.stopCh:
				cancel()
			case <-ctx.Done():
			}
		}()
		timer := time.NewTimer(peerSyncDelay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-d.syncPeers:
				timer.Reset(peerSyncDelay)
			case <-timer.C:
				d.SyncPeers(ctx)
				timer.Reset(peerSyncInterval)
			}
		}
	}()
}

func (d *Server) requestPeerSync() {
	select {
	case d.syncPeers <- struct{}{}:
	default:
	}
}

// identity is the certificate this machine shows lenders when it borrows.
func (d *Server) identity() *tls.Certificate {
	if len(d.tlsConfig.Certificates) == 0 {
		return nil
	}
	return &d.tlsConfig.Certificates[0]
}

// SyncPeers runs one pass of StartPeerSync.
func (d *Server) SyncPeers(ctx context.Context) {
	opts := borrower.DialOptions{Timeout: peerSyncDialTimeout, Identity: d.identity()}
	if err := borrower.FlushUnpairs(ctx, d.paths, opts); err != nil {
		d.logf("sending unpair notices failed: %v", err)
	}
	lenders, err := borrower.ListLenders(d.paths.PeersPath())
	if err != nil {
		return
	}
	for _, p := range lenders {
		if ctx.Err() != nil {
			return
		}
		c, err := borrower.Connect(ctx, p, opts)
		if err == nil {
			_ = c.Close()
			continue
		}
		if errors.Is(err, borrower.ErrUnpaired) {
			d.forgetLender(p)
		}
	}
}

func (d *Server) forgetLender(p config.Peer) {
	d.peersMu.Lock()
	err := borrower.ForgetLender(d.paths, p)
	if fresh, lerr := config.LoadPeers(d.paths.PeersPath()); lerr == nil {
		d.peers = fresh
	}
	d.peersMu.Unlock()
	if err != nil {
		d.logf("forgetting %q failed: %v", p.Name, err)
		return
	}
	d.logf("%q removed this device; removed it here too", p.Name)
	d.peersChanged()
}

// removeBorrower deletes an already revoked borrower record.
func (d *Server) removeBorrower(id string) error {
	return d.updatePeers(func(fresh *config.PeerStore) (bool, error) {
		return fresh.Remove(id), nil
	})
}

// handleUnpair drops the borrower that sent it. Only that borrower's own
// record is touched; whether it also stopped lending to us is checked by
// asking its daemon (SyncPeers), not taken from this message.
func (pc *peerConn) handleUnpair(env protocol.Envelope) {
	d := pc.daemon
	err := d.revokePeer(pc.peer.ID, "borrower removed this device", pc)
	if err == nil {
		err = d.removeBorrower(pc.peer.ID)
	}
	if err != nil {
		d.logf("unpairing %q failed: %v", pc.peer.Name, err)
		_ = pc.codec.WriteMessage(protocol.MsgError, env.ID, protocol.ErrorMessage{
			Code: "unavailable", Message: "could not unpair; try again", RefID: env.ID,
		})
		return
	}
	d.peersChanged()
	d.requestPeerSync()
	_ = pc.codec.WriteMessage(protocol.MsgPeerUnpairResponse, env.ID, protocol.PeerUnpairResponse{Removed: true})
}

func (pc *peerConn) handlePairReverse(env protocol.Envelope) {
	var resp protocol.PairReverseResponse
	inv, err := protocol.DecodePayload[protocol.ReverseInvite](env)
	switch {
	case err != nil:
		resp.Error = "invalid invite"
	case !pc.daemon.pairBackMu.TryLock():
		resp.Error = "already pairing; try again in a moment"
	default:
		err := pc.daemon.pairBack(inv, pc.peer.ID)
		pc.daemon.pairBackMu.Unlock()
		resp.Paired = err == nil
		if err != nil {
			resp.Error = err.Error()
		}
	}
	_ = pc.codec.WriteMessage(protocol.MsgPairReverseResponse, env.ID, resp)
}
