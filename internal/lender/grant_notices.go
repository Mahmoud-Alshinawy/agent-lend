package lender

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/platform"
)

const (
	defaultGrantNoticePause = 5 * time.Minute
	notifyTimeout           = 5 * time.Second
)

// grantNotices tells the lender about leases granted without asking. A friend's
// first one is shown at once. Later ones within pause are counted and shown
// together, so a friend can neither flood the desktop nor get leases unseen.
type grantNotices struct {
	pause time.Duration
	show  func(body string)

	mu      sync.Mutex
	stopped bool
	friends map[string]*friendGrants
}

type friendGrants struct {
	name  string
	last  string // the newest notice not shown yet
	more  int    // how many were not shown yet
	timer *time.Timer
}

func newGrantNotices(show func(body string)) *grantNotices {
	return &grantNotices{pause: defaultGrantNoticePause, show: show, friends: map[string]*friendGrants{}}
}

// granted reports one lease, described by body, for the friend called name.
func (g *grantNotices) granted(peerID, name, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f := g.friends[peerID]; f != nil {
		f.name, f.last = name, body
		f.more++
		return
	}
	go g.show(body)
	if g.stopped {
		return
	}
	f := &friendGrants{}
	f.timer = time.AfterFunc(g.pause, func() { g.pauseOver(peerID) })
	g.friends[peerID] = f
}

func (g *grantNotices) pauseOver(peerID string) {
	g.mu.Lock()
	f := g.friends[peerID]
	if f == nil {
		g.mu.Unlock()
		return
	}
	body := f.summary()
	if body == "" {
		delete(g.friends, peerID)
	} else {
		f.more = 0
		f.timer.Reset(g.pause)
	}
	g.mu.Unlock()
	if body != "" {
		g.show(body)
	}
}

func (f *friendGrants) summary() string {
	switch f.more {
	case 0:
		return ""
	case 1:
		return f.last
	}
	return fmt.Sprintf("Approved %d more leases for %s. See agent-lend status.", f.more, f.name)
}

// stop shows what is still waiting to be shown.
func (g *grantNotices) stop() {
	g.mu.Lock()
	g.stopped = true
	var wg sync.WaitGroup
	for id, f := range g.friends {
		f.timer.Stop()
		delete(g.friends, id)
		if body := f.summary(); body != "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				g.show(body)
			}()
		}
	}
	g.mu.Unlock()
	wg.Wait()
}

// notify shows a desktop notification about a lease granted without asking.
func (d *Server) notify(body string) {
	if d.plat == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	_ = d.plat.Notify(ctx, platform.Notification{Title: "Agent-Lend Auto-Approved", Body: body})
}
