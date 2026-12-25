package service

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/platform"
)

// In-app approvals. A local UI (such as T3 Code) can hold a long-lived
// OpWatchApprovals control connection; while one is connected, lease
// approvals are streamed to it as NDJSON and answered with OpDecideApproval
// instead of opening a native dialog. With no watcher, or when the last
// watcher disconnects while a request is pending, the native dialog is used.

// Approval event types streamed on an OpWatchApprovals connection.
const (
	ApprovalEventSubscribed = "subscribed"
	ApprovalEventPending    = "pending"
	ApprovalEventResolved   = "resolved"
	// ApprovalEventPeersChanged says a friend paired with or removed this
	// machine, so a UI should reload its peer list.
	ApprovalEventPeersChanged = "peers_changed"
)

// InAppApprovalBackend names the approver backend that answered in-app.
const InAppApprovalBackend = "in-app"

// approvalWatcherBuffer is how many events a slow watcher may lag behind
// before it is disconnected.
const approvalWatcherBuffer = 64

// PendingApproval is one lease request waiting for the lender's decision.
type PendingApproval struct {
	ID              string    `json:"id"`
	PeerID          string    `json:"peer_id"`
	PeerName        string    `json:"peer_name"`
	Agent           string    `json:"agent"`
	Provider        string    `json:"provider,omitempty"`
	Mode            string    `json:"mode,omitempty"`
	Model           string    `json:"model,omitempty"`
	WeeklyPct       float64   `json:"weekly_pct,omitempty"`
	FiveHourPct     float64   `json:"five_hour_pct,omitempty"`
	MaxUSD          float64   `json:"max_usd,omitempty"`
	MaxTokens       int64     `json:"max_tokens,omitempty"`
	DurationSeconds int64     `json:"duration_seconds,omitempty"`
	ExpiresAt       time.Time `json:"expires_at"`
	Title           string    `json:"title,omitempty"`
	Body            string    `json:"body"`
	ApproveLabel    string    `json:"approve_label"`
}

// PendingApprovalEvent is one NDJSON line on an OpWatchApprovals stream.
type PendingApprovalEvent struct {
	Type     string           `json:"type"`
	Approval *PendingApproval `json:"approval,omitempty"`
	ID       string           `json:"id,omitempty"`
	Outcome  string           `json:"outcome,omitempty"`
}

type approvalWatcher struct {
	events chan PendingApprovalEvent
	gone   chan struct{}
	once   sync.Once
}

func (w *approvalWatcher) drop() { w.once.Do(func() { close(w.gone) }) }

type pendingApproval struct {
	info   PendingApproval
	decide chan bool
	// orphaned closes when the last watcher leaves while this is pending.
	orphaned chan struct{}
	orphan   sync.Once
}

// approvalBroker wraps the native Approver with the in-app channel.
type approvalBroker struct {
	native platform.Approver

	mu       sync.Mutex
	closed   bool
	stop     chan struct{}
	nextW    uint64
	watchers map[uint64]*approvalWatcher
	pending  map[string]*pendingApproval
	order    []string // pending IDs in arrival order
}

func newApprovalBroker(native platform.Approver) *approvalBroker {
	return &approvalBroker{
		native:   native,
		stop:     make(chan struct{}),
		watchers: map[uint64]*approvalWatcher{},
		pending:  map[string]*pendingApproval{},
	}
}

// brokerPlatform is the lender's Platform with approvals routed via the broker.
type brokerPlatform struct {
	platform.Platform
	broker *approvalBroker
}

func (p brokerPlatform) RequestApproval(ctx context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	return p.broker.RequestApproval(ctx, req)
}

func (b *approvalBroker) peersChanged() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.broadcastLocked(PendingApprovalEvent{Type: ApprovalEventPeersChanged})
}

// watcherCount reports how many in-app watchers are connected.
func (b *approvalBroker) watcherCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.watchers)
}

// RequestApproval asks connected watchers, falling back to the native dialog.
func (b *approvalBroker) RequestApproval(ctx context.Context, req platform.ApprovalRequest) (platform.ApprovalResult, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = platform.DefaultApprovalTimeout
	}
	b.mu.Lock()
	if b.closed || len(b.watchers) == 0 {
		b.mu.Unlock()
		return b.native.RequestApproval(ctx, req)
	}
	p := &pendingApproval{
		info:     pendingInfo(newApprovalID(), req, time.Now().Add(timeout)),
		decide:   make(chan bool, 1),
		orphaned: make(chan struct{}),
	}
	b.pending[p.info.ID] = p
	b.order = append(b.order, p.info.ID)
	info := p.info
	b.broadcastLocked(PendingApprovalEvent{Type: ApprovalEventPending, Approval: &info})
	b.mu.Unlock()

	res, err := b.await(ctx, p, req, timeout)

	b.mu.Lock()
	delete(b.pending, p.info.ID)
	for i, id := range b.order {
		if id == p.info.ID {
			b.order = append(b.order[:i], b.order[i+1:]...)
			break
		}
	}
	outcome := string(res.Outcome)
	if err != nil {
		outcome = "error"
	}
	b.broadcastLocked(PendingApprovalEvent{Type: ApprovalEventResolved, ID: p.info.ID, Outcome: outcome})
	b.mu.Unlock()
	return res, err
}

func (b *approvalBroker) await(ctx context.Context, p *pendingApproval, req platform.ApprovalRequest, timeout time.Duration) (platform.ApprovalResult, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ok := <-p.decide:
		return decided(ok), nil
	case <-p.orphaned:
	case <-timer.C:
		return platform.ApprovalResult{Outcome: platform.TimedOut, Backend: InAppApprovalBackend}, nil
	case <-ctx.Done():
		return platform.ApprovalResult{Outcome: platform.TimedOut, Backend: InAppApprovalBackend}, nil
	case <-b.stop:
		return platform.ApprovalResult{Outcome: platform.TimedOut, Backend: InAppApprovalBackend}, nil
	}
	// Every watcher left: show the native dialog for the remaining time. A
	// watcher that reconnects can still decide, which closes the dialog.
	if dl := time.Until(p.info.ExpiresAt); dl > 0 {
		req.Timeout = dl
	}
	nctx, cancel := context.WithDeadline(ctx, p.info.ExpiresAt)
	defer cancel()
	type result struct {
		res platform.ApprovalResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		r, err := b.native.RequestApproval(nctx, req)
		done <- result{r, err}
	}()
	select {
	case r := <-done:
		return r.res, r.err
	case ok := <-p.decide:
		cancel()
		<-done
		return decided(ok), nil
	}
}

func decided(ok bool) platform.ApprovalResult {
	if ok {
		return platform.ApprovalResult{Outcome: platform.ApprovedOnce, Backend: InAppApprovalBackend}
	}
	return platform.ApprovalResult{Outcome: platform.Denied, Backend: InAppApprovalBackend}
}

// Decide answers a pending approval.
func (b *approvalBroker) Decide(id string, approved bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.pending[id]
	if p == nil {
		return fmt.Errorf("approval %q is not pending", id)
	}
	select {
	case p.decide <- approved:
		return nil
	default:
		return fmt.Errorf("approval %q was already decided", id)
	}
}

// addWatcher registers a watcher and queues the subscribed event plus every
// request already pending.
func (b *approvalBroker) addWatcher() (uint64, *approvalWatcher, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, nil, errors.New("lender daemon is stopping")
	}
	w := &approvalWatcher{events: make(chan PendingApprovalEvent, approvalWatcherBuffer+len(b.order)+1), gone: make(chan struct{})}
	w.events <- PendingApprovalEvent{Type: ApprovalEventSubscribed}
	for _, id := range b.order {
		info := b.pending[id].info
		w.events <- PendingApprovalEvent{Type: ApprovalEventPending, Approval: &info}
	}
	b.nextW++
	b.watchers[b.nextW] = w
	return b.nextW, w, nil
}

func (b *approvalBroker) removeWatcher(id uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if w := b.watchers[id]; w != nil {
		w.drop()
		delete(b.watchers, id)
	}
	b.orphanIfUnwatchedLocked()
}

func (b *approvalBroker) orphanIfUnwatchedLocked() {
	if len(b.watchers) != 0 {
		return
	}
	for _, p := range b.pending {
		p.orphan.Do(func() { close(p.orphaned) })
	}
}

// broadcastLocked queues ev for every watcher; a watcher too far behind is
// disconnected rather than allowed to stall approvals.
func (b *approvalBroker) broadcastLocked(ev PendingApprovalEvent) {
	for id, w := range b.watchers {
		select {
		case w.events <- ev:
		default:
			w.drop()
			delete(b.watchers, id)
		}
	}
	b.orphanIfUnwatchedLocked()
}

// Close resolves pending in-app requests as timed out and disconnects
// watchers without falling back to native dialogs.
func (b *approvalBroker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	close(b.stop)
	for id, w := range b.watchers {
		w.drop()
		delete(b.watchers, id)
	}
}

// serveWatch streams events to one control connection until either side
// goes away.
func (b *approvalBroker) serveWatch(conn net.Conn) {
	id, w, err := b.addWatcher()
	if err != nil {
		_ = json.NewEncoder(conn).Encode(ControlResponse{Error: err.Error()})
		return
	}
	defer b.removeWatcher(id)
	_ = conn.SetDeadline(time.Time{})
	go func() {
		// The client sends nothing more; EOF or an error means it left.
		_, _ = io.Copy(io.Discard, conn)
		w.drop()
	}()
	enc := json.NewEncoder(conn)
	for {
		select {
		case ev := <-w.events:
			_ = conn.SetWriteDeadline(time.Now().Add(controlIOTimeout))
			if err := enc.Encode(ev); err != nil {
				return
			}
		case <-w.gone:
			return
		}
	}
}

func pendingInfo(id string, req platform.ApprovalRequest, expires time.Time) PendingApproval {
	info := PendingApproval{
		ID:           id,
		ExpiresAt:    expires.UTC(),
		Title:        req.Title,
		Body:         req.Body,
		ApproveLabel: req.ApproveLabel,
	}
	if info.ApproveLabel == "" {
		info.ApproveLabel = platform.DefaultApproveLabel
	}
	if d := req.Details; d != nil {
		info.PeerID, info.PeerName = d.PeerID, d.PeerName
		info.Agent, info.Provider, info.Mode, info.Model = d.Agent, d.Provider, d.Mode, d.Model
		info.WeeklyPct, info.FiveHourPct = d.WeeklyPct, d.FiveHourPct
		info.MaxUSD, info.MaxTokens, info.DurationSeconds = d.MaxUSD, d.MaxTokens, d.DurationSeconds
	}
	return info
}

func newApprovalID() string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return "apr_" + hex.EncodeToString(raw[:])
}

// WatchApprovals subscribes to the running daemon's in-app approval stream
// and calls fn for each event until ctx ends, the daemon goes away or fn
// returns an error. While subscribed, lease approvals are routed to this
// stream instead of native dialogs.
func WatchApprovals(ctx context.Context, paths config.Paths, fn func(PendingApprovalEvent) error) error {
	var info controlInfo
	if err := config.ReadJSON(controlInfoPath(paths), &info); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrDaemonNotRunning
		}
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, controlIOTimeout)
	conn, err := dialControl(dctx, info.Addr)
	cancel()
	if err != nil {
		return ErrDaemonNotRunning
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := json.NewEncoder(conn).Encode(ControlRequest{Secret: info.Secret, Op: OpWatchApprovals}); err != nil {
		return err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64*1024), maxControlMessage)
	for sc.Scan() {
		var probe struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &probe) == nil && probe.Error != "" {
			return errors.New(probe.Error)
		}
		var ev PendingApprovalEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return fmt.Errorf("read approval event: %w", err)
		}
		if err := fn(ev); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.EOF
}
