package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

// redialLimit bounds one attempt to reconnect: both addresses, the login and
// the lease check.
const redialLimit = 45 * time.Second

// linkLender keeps a running session connected to its lender. A new connection
// must reach the same pinned identity and the same lease.
func (a *app) linkLender(conn *borrower.Conn, env sessionEnv, lease borrower.BorrowedLease) (*borrower.LenderLink, error) {
	path := env.paths.PeersPath()
	first, err := borrower.FindLenderByID(path, lease.PeerID)
	if err != nil {
		return nil, err
	}
	name := sanitizeMenuText(first.Name)
	over := func(reason string) error { return &borrower.LeaseOverError{Reason: reason} }
	redial := func(ctx context.Context) (*borrower.Conn, protocol.LeaseStatus, error) {
		var none protocol.LeaseStatus
		if lease.Expired(time.Now()) {
			return nil, none, over("lease expired")
		}
		// Read again, since the lender's address may have been updated.
		lenders, err := borrower.ListLenders(path)
		if err != nil {
			return nil, none, err
		}
		peer := first
		peer.ID = ""
		for _, p := range lenders {
			if p.ID == first.ID && strings.EqualFold(p.SPKIPin, first.SPKIPin) {
				peer = p
			}
		}
		if peer.ID == "" {
			return nil, none, over("the pairing with " + name + " was removed on this device")
		}
		ctx, cancel := context.WithTimeout(ctx, redialLimit)
		defer cancel()
		conn, err := borrower.Connect(ctx, peer, a.dialOptions(env.bcfg))
		if errors.Is(err, borrower.ErrUnpaired) {
			return nil, none, over(name + " removed this device. To borrow again, pair with a new invite")
		}
		if err != nil {
			return nil, none, err
		}
		st, err := conn.LeaseStatus(ctx, lease.LeaseID)
		var refused *borrower.LenderError
		switch {
		case errors.As(err, &refused) && refused.Code == "not_found":
			err = over(name + " no longer has this lease")
		case err != nil:
		case borrower.LeaseEnded(st.State):
			err = over(firstNonEmpty(sanitizeMenuText(st.Reason), "lease "+string(st.State)))
		case validateProxyBilling(lease, st) != nil:
			err = over(errProxyBilling.Error())
		default:
			return conn, st, nil
		}
		_ = conn.Close()
		return nil, none, err
	}
	return borrower.NewLenderLink(conn, lease.LeaseID, redial), nil
}
