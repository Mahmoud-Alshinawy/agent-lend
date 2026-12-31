package lender

import (
	"fmt"
	"sync"
	"time"
)

// Limits on what one paired friend can make this machine hold at once. A friend
// running a dozen agents uses about a dozen connections, one lease request at a
// time each, and a few streams per agent (TestPeerLimits_NormalUse).
const (
	// maxPeerConns caps one friend's connections. Every running agent has one.
	maxPeerConns = 32
	// maxPeerOpenStreams caps the streams open on all of one friend's
	// connections: one control stream each, proxyMaxPeerStreams API streams,
	// and room for streams that are closing. Each can buffer 256 KiB.
	maxPeerOpenStreams = maxPeerConns + 3*proxyMaxPeerStreams
	// maxUnidentifiedStreams caps a connection's streams whose header has not
	// arrived.
	maxUnidentifiedStreams = 32
	// maxPeerLeaseRequests caps the lease requests being checked or waiting,
	// on all of one friend's connections; maxConnLeaseRequests on one.
	maxPeerLeaseRequests = 8
	maxConnLeaseRequests = 4
	// maxConnTasks caps the slow requests (agents.list, pair.reverse) one
	// connection has running.
	maxConnTasks = 8
	// maxControlPayload and maxControlID are far above any real request.
	maxControlPayload = 64 << 10
	maxControlID      = 128
	// controlWriteTimeout is how long a reply may wait for a friend that does
	// not read before the connection is closed.
	controlWriteTimeout = 15 * time.Second

	// maxPeerApprovals caps one friend's requests waiting for the lender's
	// answer, and maxApprovals everyone's.
	maxPeerApprovals = 2
	maxApprovals     = 6
	// defaultDenialPause is how long after a denial the friend must wait before
	// it can ask again.
	defaultDenialPause = 30 * time.Second
)

// peerSlots counts what each friend holds, up to max.
type peerSlots struct {
	max int

	mu   sync.Mutex
	held map[string]int
}

func newPeerSlots(limit int) *peerSlots { return &peerSlots{max: limit, held: map[string]int{}} }

func (s *peerSlots) take(peerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[peerID] >= s.max {
		return false
	}
	s.held[peerID]++
	return true
}

func (s *peerSlots) release(peerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[peerID]--; s.held[peerID] <= 0 {
		delete(s.held, peerID)
	}
}

// approvalQueue decides whether a request may be put in front of the lender.
type approvalQueue struct {
	pause time.Duration

	mu          sync.Mutex
	pending     map[string]int
	total       int
	deniedUntil map[string]time.Time
}

func newApprovalQueue() *approvalQueue {
	return &approvalQueue{pause: defaultDenialPause, pending: map[string]int{}, deniedUntil: map[string]time.Time{}}
}

// enter takes a place in the queue, or says why there is none.
func (q *approvalQueue) enter(peerID string) (problem string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if left := time.Until(q.deniedUntil[peerID]); left > 0 {
		return fmt.Sprintf("the lender just declined a request from you; try again in %d seconds", int(left/time.Second)+1)
	}
	delete(q.deniedUntil, peerID)
	switch {
	case q.pending[peerID] >= maxPeerApprovals:
		return fmt.Sprintf("you already have %d requests waiting for the lender's answer; wait for one or cancel it", maxPeerApprovals)
	case q.total >= maxApprovals:
		return "the lender has too many requests waiting for an answer; try again in a minute"
	}
	q.pending[peerID]++
	q.total++
	return ""
}

func (q *approvalQueue) leave(peerID string, denied bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending[peerID]--; q.pending[peerID] <= 0 {
		delete(q.pending, peerID)
	}
	q.total--
	if denied {
		q.deniedUntil[peerID] = time.Now().Add(q.pause)
	}
}

// openStreams counts the streams on all of a friend's connections, including
// those it has not finished closing.
func (d *Server) openStreams(peerID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, pc := range d.peerClients[peerID] {
		n += pc.mux.NumStreams()
	}
	return n
}
