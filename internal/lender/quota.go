package lender

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

var (
	ErrInvalidReservePct = errors.New("reserve_pct must be strictly between 0 and 100")
	ErrLeaseNotFound     = errors.New("lease not found")
	ErrLeaseNotActive    = errors.New("lease is not active")
)

// QuotaTransition describes a lease state transition triggered by quota enforcement.
type QuotaTransition struct {
	LeaseID             string
	PeerID              string
	NewState            protocol.LeaseState
	PauseCause          PauseCause
	Reason              string
	ResetsAt            *time.Time
	UsedWeeklyPct       float64
	FiveHourUtilization float64
	ReservePct          int
}

// QuotaSnapshot captures current account-wide telemetry for display in approval popups and status bars.
type QuotaSnapshot struct {
	ReservePct          int
	FiveHourUtilization float64
	FiveHourResetsAt    time.Time
	SevenDayUtilization float64
	SevenDayResetsAt    time.Time
}

// LeaseCreateParams specifies parameters for creating a new active lease.
type LeaseCreateParams struct {
	Budget           proxypolicy.USD
	ID               string
	PeerID           string
	Agent            string
	Provider         string
	Model            string
	GoKeyFingerprint string
	Mode             string
	WeeklyCapPct     float64
	FiveHourCapPct   float64
	MaxUSD           float64
	MaxTokens        int64
	AllowRollover    bool
	ExpiresAt        *time.Time
	// AutoApproveRule, when set, is the lender's rule this lease is granted
	// under without asking. CreateLease then fails with errOverTrustLimit if the
	// borrower's automatic leases would pass the rule's limits together.
	AutoApproveRule *config.AutoApprovePolicy
}

// QuotaEngine enforces lender safety reserve, borrower 5h burst cap, borrower weekly % cap,
// API-key USD fallback, concurrent lender+borrower attribution, and weekly epoch rollovers.
type QuotaEngine struct {
	usdBlocked bool
	mu         sync.Mutex
	store      *LeaseStore
	reservePct int
	now        func() time.Time
	onChange   func(QuotaTransition)

	leases       map[string]*LeaseRecord
	agentWindows map[string]*agentWindowState
	credits      map[string]*creditState // by agent, see quota_credits.go
	allowCredits bool
	// startedAt is when this engine started. Readings saved by an earlier one
	// say nothing about what was used in between.
	startedAt time.Time
	holds     map[string][]*planHold // by agent, see quota_plan.go
	// Claude uses the embedded state for legacy snapshot compatibility.
	agentWindowState
	snapshotPath string
}

// QuotaOption configures a QuotaEngine.
type QuotaOption func(*QuotaEngine)

// WithQuotaClock overrides the clock used by QuotaEngine (intended for testing).
func WithQuotaClock(now func() time.Time) QuotaOption {
	return func(e *QuotaEngine) {
		if now != nil {
			e.now = now
		}
	}
}

// WithQuotaTransitionHandler registers a callback invoked (without holding the engine lock)
// whenever a lease is paused, resumed, or ended by quota rules.
func WithQuotaTransitionHandler(fn func(QuotaTransition)) QuotaOption {
	return func(e *QuotaEngine) {
		e.onChange = fn
	}
}

// WithRateLimitSnapshot persists the latest rate-limit readings at path and
// loads them on start, so a restarted daemon can still refuse leases inside
// the reserve without probing.
func WithRateLimitSnapshot(path string) QuotaOption {
	return func(e *QuotaEngine) {
		e.snapshotPath = path
	}
}

// ValidateReservePct validates that reservePct is strictly in (0, 100).
func ValidateReservePct(reservePct int) error {
	if reservePct <= 0 || reservePct >= 100 {
		return fmt.Errorf("%w: got %d", ErrInvalidReservePct, reservePct)
	}
	return nil
}

// NewQuotaEngine constructs a QuotaEngine and loads any persisted leases from store.
func NewQuotaEngine(store *LeaseStore, reservePct int, opts ...QuotaOption) (*QuotaEngine, error) {
	if err := ValidateReservePct(reservePct); err != nil {
		return nil, err
	}
	e := &QuotaEngine{
		store:        store,
		reservePct:   reservePct,
		now:          time.Now,
		leases:       make(map[string]*LeaseRecord),
		agentWindows: make(map[string]*agentWindowState),
		credits:      make(map[string]*creditState),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	storeData, err := store.load()
	if err != nil {
		return nil, err
	}
	e.usdBlocked = storeData.USDBlocked
	now := e.now().UTC()
	e.startedAt = now
	for agent, doc := range storeData.Windows {
		e.windowsLocked(agent).restoreSnapshot(doc, now)
	}
	e.loadRateSnapshot(now)
	endedChat := false
	for _, rec := range storeData.Leases {
		// Legacy versions added repeated rises even in a single 5h window.
		// A lease cannot have consumed more than the whole window.
		rec.UsedFiveHourPct = min(100, max(0, rec.UsedFiveHourPct))
		if rec.StopAtWeeklyReset {
			rec.UsedWeeklyPct = min(100, max(0, rec.UsedWeeklyPct))
		}
		if err := restoreUSD(&rec, now); err != nil {
			return nil, err
		}
		rec.restoreTokenUsage()
		// Older versions saved these as the borrower sent them.
		rec.Provider, rec.Model = cleanLabel(rec.Provider), cleanLabel(rec.Model)
		// Chat leases ran the agent on this machine. Nothing can serve or
		// meter one any more, so it ends here instead of idling until expiry.
		if rec.Mode != protocol.ModeProxy && !rec.IsTerminal() {
			rec.State = protocol.LeaseRevoked
			rec.PauseCause = PauseNone
			rec.UpdatedAt = now
			rec.EndedAt = &now
			endedChat = true
		}
		e.leases[rec.ID] = &rec
		if !rec.IsTerminal() && rec.PauseCause == PauseUsageCredits {
			e.creditsLocked(leaseAgent(&rec)).inUseAt = now // until a new reading
		}
		if rec.restoresQuota(now) {
			e.restoreLeaseWindows(&rec, storeData.Windows[leaseAgent(&rec)], now)
		}
	}
	// Reconcile only after collecting all legacy marks, independent of order.
	for _, rec := range e.leases {
		if rec.restoresQuota(now) {
			e.reconcileLease(rec, storeData.Windows[leaseAgent(rec)], now)
		}
	}
	e.agentWindowState.dropExpired(now)
	for _, ws := range e.agentWindows {
		ws.dropExpired(now)
	}
	e.pruneLocked(now) // saved with the next change
	if endedChat {
		if err := e.persistLocked(); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// ReservePct returns the configured lender 5h safety reserve percentage.
func (e *QuotaEngine) ReservePct() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reservePct
}

// Snapshot returns current account-wide quota telemetry.
func (e *QuotaEngine) Snapshot() QuotaSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return QuotaSnapshot{
		ReservePct:          e.reserveLocked("claude"),
		FiveHourUtilization: e.fiveHour.UsedPct,
		FiveHourResetsAt:    e.fiveHour.ResetsAt,
		SevenDayUtilization: e.sevenDay.UsedPct,
		SevenDayResetsAt:    e.sevenDay.ResetsAt,
	}
}

// CreateLease creates and persists a new active lease.
func (e *QuotaEngine) CreateLease(p LeaseCreateParams) (LeaseRecord, error) {
	if p.ID == "" {
		return LeaseRecord{}, errors.New("lease id must not be empty")
	}
	if p.PeerID == "" {
		return LeaseRecord{}, errors.New("peer id must not be empty")
	}

	e.mu.Lock()
	now := e.now().UTC()
	agent := p.Agent
	if agent == "" {
		agent = "claude"
	}
	// The lender may have taken a while to approve.
	if e.creditsBlockLocked(agent) {
		e.mu.Unlock()
		return LeaseRecord{}, errUsageCreditsInUse
	}
	if p.AutoApproveRule != nil {
		if e.tooManyLeasesLocked(p.PeerID, now) {
			e.mu.Unlock()
			return LeaseRecord{}, errTooManyLeases
		}
		var ok bool
		if p.FiveHourCapPct, p.WeeklyCapPct, ok = e.trustRoomLocked(p, agent, now); !ok {
			e.mu.Unlock()
			return LeaseRecord{}, errOverTrustLimit
		}
	}
	rec := &LeaseRecord{
		AutoApproved:      p.AutoApproveRule != nil,
		ID:                p.ID,
		PeerID:            p.PeerID,
		Agent:             agent,
		Provider:          p.Provider,
		Model:             p.Model,
		GoKeyFingerprint:  p.GoKeyFingerprint,
		Mode:              p.Mode,
		State:             protocol.LeaseActive,
		StopAtWeeklyReset: !p.AllowRollover,
		WeeklyCapPct:      p.WeeklyCapPct,
		FiveHourCapPct:    p.FiveHourCapPct,
		MaxUSD:            p.MaxUSD,
		MaxTokens:         p.MaxTokens,
		CreatedAt:         now,
		UpdatedAt:         now,
		ExpiresAt:         cloneTimePtr(p.ExpiresAt),
	}
	if e.leases[p.ID] != nil {
		e.mu.Unlock()
		return LeaseRecord{}, errors.New("lease already exists")
	}
	if p.Budget != 0 || protocol.UsesUSD(agent, p.Mode) {
		if p.Budget < proxypolicy.Cent || p.Budget%proxypolicy.Cent != 0 || p.Budget.Float64() != p.MaxUSD || p.WeeklyCapPct != 0 || p.FiveHourCapPct != 0 || p.MaxTokens != 0 || p.AllowRollover {
			e.mu.Unlock()
			return LeaseRecord{}, errors.New("invalid USD lease")
		}
		rec.Balance = protocol.Balance{Version: protocol.USDVersion, Limit: p.Budget}
		rec.StopAtWeeklyReset = false
	} else if isClaudeLease(rec) {
		rec.LastPct = e.sevenDay.UsedPct
		rec.LastResetsAt = e.sevenDay.ResetsAt
		rec.FiveHourResetsAt = e.fiveHour.ResetsAt
		// If Claude's lender reserve is already breached, start paused immediately.
		if e.isReserveBreachedLocked() {
			rec.State = protocol.LeasePaused
			rec.PauseCause = PauseLenderReserve
		}
	} else if st := e.agentWindows[agent]; st != nil {
		rec.LastPct = st.sevenDay.UsedPct
		rec.LastResetsAt = st.sevenDay.ResetsAt
		rec.FiveHourResetsAt = st.fiveHour.ResetsAt
		if st.fiveHour.known && st.fiveHour.UsedPct >= e.fiveHourStopLocked(agent)-1e-9 {
			rec.State = protocol.LeasePaused
			rec.PauseCause = PauseLenderReserve
		}
	}
	// Do not carry expired windows into a new lease before the next reading.
	if !rec.LastResetsAt.After(now) {
		rec.LastResetsAt = time.Time{}
	}
	if !rec.FiveHourResetsAt.IsZero() && !rec.FiveHourResetsAt.After(now) {
		rec.FiveHourResetsAt = time.Time{}
		rec.State = protocol.LeaseActive
		rec.PauseCause = PauseNone
	}
	e.leases[rec.ID] = rec
	e.pruneLocked(now)
	cp := *rec
	err := e.persistLocked()
	if err != nil {
		delete(e.leases, rec.ID)
	}
	e.mu.Unlock()
	return cp, err
}

// GetLease returns a copy of the lease record by ID.
func (e *QuotaEngine) GetLease(leaseID string) (LeaseRecord, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rec, ok := e.leases[leaseID]
	if !ok {
		return LeaseRecord{}, false
	}
	return *rec, true
}

// ListLeases returns all leases sorted by creation time.
func (e *QuotaEngine) ListLeases() []LeaseRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]LeaseRecord, 0, len(e.leases))
	for _, rec := range e.leases {
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// ReleaseLease marks a lease as voluntarily released by the borrower.
func (e *QuotaEngine) ReleaseLease(leaseID, reason string) (LeaseRecord, error) {
	return e.endLease(leaseID, protocol.LeaseReleased, reason)
}

// RevokeLease permanently revokes a lease from the lender side.
func (e *QuotaEngine) RevokeLease(leaseID, reason string) (LeaseRecord, error) {
	return e.endLease(leaseID, protocol.LeaseRevoked, reason)
}

func (e *QuotaEngine) endLease(leaseID string, state protocol.LeaseState, reason string) (LeaseRecord, error) {
	e.mu.Lock()
	rec, ok := e.leases[leaseID]
	if !ok {
		e.mu.Unlock()
		return LeaseRecord{}, ErrLeaseNotFound
	}
	before := *rec
	var tr *QuotaTransition
	if !rec.IsTerminal() {
		now := e.now().UTC()
		rec.State = state
		rec.PauseCause = PauseNone
		rec.UpdatedAt = now
		rec.EndedAt = &now
		t := e.makeTransitionLocked(rec, reason)
		tr = &t
	}
	err := e.persistLocked()
	if err != nil {
		*rec = before
		e.mu.Unlock()
		return LeaseRecord{}, err
	}
	cp := *rec
	cb := e.onChange
	e.mu.Unlock()

	if tr != nil && cb != nil {
		cb(*tr)
	}
	return cp, nil
}

// CheckTimers evaluates wall-clock lease expirations and 5h pause auto-resumes.
func (e *QuotaEngine) CheckTimers() []QuotaTransition {
	e.mu.Lock()
	now := e.now().UTC()
	var transitions []QuotaTransition
	dirty := false

	// A window that reset makes its last reading meaningless; the next one
	// only arrives with an API response, so until then usage is unknown.
	if !e.fiveHour.ResetsAt.IsZero() && !now.Before(e.fiveHour.ResetsAt) && !e.fiveHour.ObservedAt.IsZero() {
		e.fiveHour.UsedPct = 0
		e.fiveHour.ObservedAt = time.Time{}
		e.saveRateSnapshotLocked()
	}
	if !e.sevenDay.ResetsAt.IsZero() && !now.Before(e.sevenDay.ResetsAt) && !e.sevenDay.ObservedAt.IsZero() {
		e.sevenDay.ObservedAt = time.Time{}
		e.saveRateSnapshotLocked()
	}

	for _, ws := range e.agentWindows {
		if !ws.fiveHour.ResetsAt.IsZero() && !now.Before(ws.fiveHour.ResetsAt) {
			ws.fiveHour.UsedPct = 0
			ws.fiveHour.ObservedAt = time.Time{}
		}
	}
	for _, rec := range e.leases {
		if rec.IsTerminal() {
			continue
		}
		if rec.StopAtWeeklyReset && !rec.LastResetsAt.IsZero() && !now.Before(rec.LastResetsAt) {
			transitions = append(transitions, e.expireLeaseLocked(rec, now, "weekly quota reset reached"))
			dirty = true
			continue
		}
		if rec.ExpiresAt != nil && !now.Before(*rec.ExpiresAt) {
			rec.State = protocol.LeaseExpired
			rec.PauseCause = PauseNone
			rec.UpdatedAt = now
			ended := now
			rec.EndedAt = &ended
			transitions = append(transitions, e.makeTransitionLocked(rec, "lease duration expired"))
			dirty = true
			continue
		}
		if !rec.FiveHourResetsAt.IsZero() && !now.Before(rec.FiveHourResetsAt) {
			// Active leases also need a fresh burst allowance after a reset,
			// even if a restart lost the previous account reading.
			rec.FiveHourResetsAt = time.Time{}
			rec.UsedFiveHourPct = 0
			rec.PendingFiveHourCost = 0
			rec.PendingFiveHourRequests = 0
			rec.UpdatedAt = now
			if rec.State == protocol.LeasePaused && (rec.PauseCause == PauseLenderReserve || rec.PauseCause == PauseFiveHourBurst) {
				rec.State = protocol.LeaseActive
				rec.PauseCause = PauseNone
				transitions = append(transitions, e.makeTransitionLocked(rec, "5-hour window reset; lease resumed"))
			}
			dirty = true
		}
	}

	if dirty {
		_ = e.persistLocked()
	}
	cb := e.onChange
	e.mu.Unlock()

	if cb != nil {
		for _, tr := range transitions {
			cb(tr)
		}
	}
	return transitions
}

func (e *QuotaEngine) isReserveBreachedLocked() bool {
	return e.fiveHour.UsedPct >= e.fiveHourStopLocked("claude")-1e-9
}

func (e *QuotaEngine) makeTransitionLocked(rec *LeaseRecord, reason string) QuotaTransition {
	var resetsAt *time.Time
	if rec.State == protocol.LeasePaused {
		if rec.PauseCause != PauseUsageCredits {
			resetsAt = timePtr(rec.FiveHourResetsAt)
		}
	} else if !rec.LastResetsAt.IsZero() {
		t := rec.LastResetsAt
		resetsAt = &t
	}
	return QuotaTransition{
		LeaseID:             rec.ID,
		PeerID:              rec.PeerID,
		NewState:            rec.State,
		PauseCause:          rec.PauseCause,
		Reason:              reason,
		ResetsAt:            resetsAt,
		UsedWeeklyPct:       rec.UsedWeeklyPct,
		FiveHourUtilization: e.windowsLocked(leaseAgent(rec)).fiveHour.UsedPct,
		ReservePct:          e.reserveLocked(leaseAgent(rec)),
	}
}

const (
	// keptEndedLeases is how many ended leases of each borrower are kept.
	keptEndedLeases = 100
	// keepEndedFor covers requests that are still being settled after their
	// lease ended, and autoLeaseWindow.
	keepEndedFor = time.Hour
)

// pruneLocked forgets old ended leases, because every change rewrites
// leases.json as a whole. It keeps each borrower's newest ones and those that
// still count for something. A borrower that asks about a forgotten lease is told
// that it was not found, and then asks for a new one.
func (e *QuotaEngine) pruneLocked(now time.Time) {
	old := map[string][]*LeaseRecord{}
	for _, r := range e.leases {
		if r.IsTerminal() && now.Sub(r.ended()) >= keepEndedFor && r.Balance.Reserved == 0 && !countsTowardsTrust(r, now) {
			old[r.PeerID] = append(old[r.PeerID], r)
		}
	}
	for _, list := range old {
		if len(list) <= keptEndedLeases {
			continue
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ended().After(list[j].ended()) })
		for _, r := range list[keptEndedLeases:] {
			delete(e.leases, r.ID)
		}
	}
}

func (e *QuotaEngine) persistLocked() error {
	if e.store == nil {
		return nil
	}
	records := make([]LeaseRecord, 0, len(e.leases))
	for _, rec := range e.leases {
		records = append(records, *rec)
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].CreatedAt.Before(records[j].CreatedAt)
	})
	// Commit baselines with the lease weights that consumed them so a crash
	// cannot replay a delta or discard a pending borrower.
	windows := map[string]rateSnapshotDoc{"claude": e.snapshot()}
	for agent, ws := range e.agentWindows {
		windows[agent] = ws.snapshot()
	}
	return e.store.save(leaseStoreFile{Version: LeasesSchemaVersion, USDBlocked: e.usdBlocked, Leases: records, Windows: windows})
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := t.UTC()
	return &cp
}
