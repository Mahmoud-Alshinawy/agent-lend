package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/agent-lend/agent-lend/internal/borrower"
	"github.com/agent-lend/agent-lend/internal/config"
)

func (a *app) dialOptions(b config.BorrowerConfig) borrower.DialOptions {
	o := a.dial
	if o.Timeout == 0 {
		o.Timeout = b.ConnectTimeout.Std()
	}
	o.PreferTailscale = o.PreferTailscale || b.PreferTailscale
	// Showing a certificate lets the lender recognise this machine when it pairs
	// again. Borrowing works without one, so a broken key file is left to doctor.
	if paths, err := a.resolvePaths(); err == nil && o.Identity == nil {
		name := b.DisplayName
		if name == "" {
			name, _ = os.Hostname()
		}
		if cert, _, err := borrower.Identity(paths, name); err == nil {
			o.Identity = &cert
		}
	}
	return o
}

// sessionEnv is what a borrowed session runs with.
type sessionEnv struct {
	paths   config.Paths
	bcfg    config.BorrowerConfig
	peer    config.Peer
	book    *borrower.LeaseBook
	project string
	// historyID links a continued history entry across lease refreshes.
	historyID string
}

func (a *app) newSessionEnv(project string) (sessionEnv, error) {
	env := sessionEnv{project: project}
	var err error
	if env.project == "" {
		if env.project, err = os.Getwd(); err != nil {
			return env, err
		}
	}
	if env.paths, err = a.resolvePaths(); err != nil {
		return env, err
	}
	if env.bcfg, err = loadBorrower(env.paths); err != nil {
		return env, err
	}
	env.book = borrower.NewLeaseBook(env.paths.DataDir)
	return env, nil
}

func untilText(t *time.Time) string {
	if t == nil {
		return ""
	}
	return " until " + t.Local().Format("Mon 15:04")
}

func releaseBorrowedLease(ctx context.Context, a *app, paths config.Paths, bcfg config.BorrowerConfig, book *borrower.LeaseBook, lease borrower.BorrowedLease) error {
	notified, err := releaseLeaseQuietly(ctx, a, paths, bcfg, book, lease, "released by borrower")
	if err != nil {
		return err
	}
	if !notified {
		fmt.Fprintf(a.out, "Released lease %s here. The lender is offline; its side ends when the lease expires.\n", sanitizeMenuText(lease.LeaseID))
		return nil
	}
	fmt.Fprintf(a.out, "Released lease %s.\n", sanitizeMenuText(lease.LeaseID))
	return nil
}

// releaseLeaseQuietly ends a borrowed lease on its lender and forgets it here.
func releaseLeaseQuietly(ctx context.Context, a *app, paths config.Paths, bcfg config.BorrowerConfig, book *borrower.LeaseBook, lease borrower.BorrowedLease, reason string) (notified bool, err error) {
	forget := func() error {
		if err := book.Remove(lease.LeaseID); err != nil {
			return err
		}
		_ = borrower.NewHistoryBook(paths.DataDir).MarkLeaseEnded(lease.LeaseID, time.Now())
		return nil
	}
	peer, err := borrower.FindLender(paths.PeersPath(), lease.PeerID, "")
	if err != nil {
		return false, err
	}
	conn, err := borrower.Connect(ctx, peer, a.dialOptions(bcfg))
	if err != nil {
		if errors.Is(err, borrower.ErrLenderUnreachable) {
			// An offline lender must not trap a lease here. Its side ends
			// on its own when the lease expires.
			return false, forget()
		}
		return false, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.ReleaseLease(ctx, lease.LeaseID, reason); err != nil {
		return false, err
	}
	return true, forget()
}

func cmdRelease(ctx context.Context, a *app, args []string) error {
	fs := a.flags("release", "[lease-id]")
	peerName := fs.String("peer", "", "lender the lease is from")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef("release takes at most one lease id")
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

	var lease borrower.BorrowedLease
	if len(pos) == 1 {
		var ok bool
		lease, ok, err = book.Find(pos[0])
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("no matching lease to release")
		}
	} else {
		filterPeerID := ""
		if *peerName != "" {
			peer, err := borrower.FindLender(paths.PeersPath(), *peerName, "")
			if err != nil {
				return err
			}
			filterPeerID = peer.ID
		}
		active, err := book.Active(filterPeerID, "")
		if err != nil {
			return err
		}
		switch len(active) {
		case 0:
			return errors.New("no matching lease to release")
		case 1:
			lease = active[0]
		default:
			opts := make([]string, len(active))
			for i, l := range active {
				opts[i] = formatBorrowedOption(l, false)
			}
			idx, err := a.pick("Active borrowed leases:", "Pick a lease to release", opts, -1)
			if err != nil {
				return err
			}
			lease = active[idx]
		}
	}
	return releaseBorrowedLease(ctx, a, paths, bcfg, book, lease)
}
