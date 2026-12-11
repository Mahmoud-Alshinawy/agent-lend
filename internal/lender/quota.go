package lender

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/adapters"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

var (
	ErrInvalidReservePct = errors.New("reserve_pct must be strictly between 0 and 100")
	ErrLeaseNotFound     = errors.New("lease not found")
	ErrLeaseNotActive    = errors.New("lease is not active")
)

// FlexibleTime unmarshals either an RFC3339 string or a Unix epoch timestamp (seconds).
type FlexibleTime struct {
	time.Time
}

func (ft *FlexibleTime) UnmarshalJSON(b []byte) error {
	if string(b) == "null" || len(b) == 0 {
		ft.Time = time.Time{}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if s == "" {
			ft.Time = time.Time{}
			return nil
		}
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t, err = time.Parse(time.RFC3339, s)
			if err != nil {
				return fmt.Errorf("parse timestamp %q: %w", s, err)
			}
		}
		ft.Time = t.UTC()
		return nil
	}
	var sec float64
	if err := json.Unmarshal(b, &sec); err == nil {
		whole, frac := math.Modf(sec)
		ft.Time = time.Unix(int64(whole), int64(frac*1e9)).UTC()
		return nil
	}
	return fmt.Errorf("unsupported timestamp format: %s", string(b))
}

// RateLimitWindow mirrors Claude Code statusLine rate_limits window fields.
type RateLimitWindow struct {
	Utilization float64      `json:"utilization"`
	ResetsAt    FlexibleTime `json:"resets_at"`
}

// UnmarshalJSON reads Claude Code's documented `used_percentage` field and
// falls back to `utilization`; both are percentages from 0 to 100.
func (w *RateLimitWindow) UnmarshalJSON(b []byte) error {
	var raw struct {
		UsedPercentage *float64     `json:"used_percentage"`
		Utilization    *float64     `json:"utilization"`
		ResetsAt       FlexibleTime `json:"resets_at"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*w = RateLimitWindow{ResetsAt: raw.ResetsAt}
	switch {
	case raw.UsedPercentage != nil:
		w.Utilization = *raw.UsedPercentage
	case raw.Utilization != nil:
		w.Utilization = *raw.Utilization
	}
	return nil
}

// RateLimits mirrors Claude Code statusLine rate_limits payload (nil for API-key lenders).
type RateLimits struct {
	FiveHour *RateLimitWindow `json:"five_hour,omitempty"`
	SevenDay *RateLimitWindow `json:"seven_day,omitempty"`
}

// StatusLineCost mirrors Claude Code statusLine cost payload.
type StatusLineCost struct {
	TotalCostUSD float64 `json:"total_cost_usd"`
}

// StatusLinePayload is the JSON object Claude Code writes to the statusLine command on stdin.
type StatusLinePayload struct {
	SessionID  string          `json:"session_id,omitempty"`
	Cost       *StatusLineCost `json:"cost,omitempty"`
	RateLimits *RateLimits     `json:"rate_limits,omitempty"`
}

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
	ID             string
	PeerID         string
	Agent          string
	Provider       string
	WeeklyCapPct   float64
	FiveHourCapPct float64
	MaxUSD         float64
	MaxTurns       int64
	MaxTokens      int64
	AllowRollover  bool
	Private        bool
	ExpiresAt      *time.Time
}

// QuotaEngine enforces lender safety reserve, borrower 5h burst cap, borrower weekly % cap,
// API-key USD fallback, concurrent lender+borrower attribution, and weekly epoch rollovers.
type QuotaEngine struct {
	mu         sync.Mutex
	store      *LeaseStore
	reservePct int
	now        func() time.Time
	onChange   func(QuotaTransition)

	leases           map[string]*LeaseRecord
	sessionLastCost  map[string]float64
	sessionMaxTurns  map[string]int64
	sessionMaxInTok  map[string]int64
	sessionMaxOutTok map[string]int64

	hasFiveHourBaseline  bool
	lastFiveHourPct      float64
	lastFiveHourResetsAt time.Time
	hasSevenDayBaseline  bool
	lastSevenDayPct      float64
	lastSevenDayResetsAt time.Time

	// When each window was last read; zero means unknown (never read, or
	// the window reset since).
	fiveHourObservedAt time.Time
	sevenDayObservedAt time.Time
	snapshotPath       string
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

// ClampReservePct clamps reservePct into (0, 100), defaulting to config.DefaultReservePct when <= 0.
func ClampReservePct(reservePct int) int {
	if reservePct <= 0 {
		return config.DefaultReservePct
	}
	if reservePct >= 100 {
		return 99
	}
	return reservePct
}

// NewQuotaEngine constructs a QuotaEngine and loads any persisted leases from store.
func NewQuotaEngine(store *LeaseStore, reservePct int, opts ...QuotaOption) (*QuotaEngine, error) {
	if err := ValidateReservePct(reservePct); err != nil {
		return nil, err
	}
	e := &QuotaEngine{
		store:            store,
		reservePct:       reservePct,
		now:              time.Now,
		leases:           make(map[string]*LeaseRecord),
		sessionLastCost:  make(map[string]float64),
		sessionMaxTurns:  make(map[string]int64),
		sessionMaxInTok:  make(map[string]int64),
		sessionMaxOutTok: make(map[string]int64),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	e.loadRateSnapshot()
	if store != nil {
		records, err := store.Load()
		if err != nil {
			return nil, err
		}
		for i := range records {
			rec := records[i]
			e.leases[rec.ID] = &rec
			if rec.LastResetsAt.After(e.lastSevenDayResetsAt) {
				e.lastSevenDayResetsAt = rec.LastResetsAt
				e.lastSevenDayPct = rec.LastPct
				e.hasSevenDayBaseline = true
			}
			if rec.FiveHourResetsAt.After(e.lastFiveHourResetsAt) {
				e.lastFiveHourResetsAt = rec.FiveHourResetsAt
				e.hasFiveHourBaseline = true
			}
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
		ReservePct:          e.reservePct,
		FiveHourUtilization: e.lastFiveHourPct,
		FiveHourResetsAt:    e.lastFiveHourResetsAt,
		SevenDayUtilization: e.lastSevenDayPct,
		SevenDayResetsAt:    e.lastSevenDayResetsAt,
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
	rec := &LeaseRecord{
		ID:                p.ID,
		PeerID:            p.PeerID,
		Agent:             agent,
		Provider:          p.Provider,
		State:             protocol.LeaseActive,
		Private:           p.Private,
		StopAtWeeklyReset: !p.AllowRollover,
		WeeklyCapPct:      p.WeeklyCapPct,
		FiveHourCapPct:    p.FiveHourCapPct,
		MaxUSD:            p.MaxUSD,
		MaxTurns:          p.MaxTurns,
		MaxTokens:         p.MaxTokens,
		LastPct:           e.lastSevenDayPct,
		LastResetsAt:      e.lastSevenDayResetsAt,
		FiveHourResetsAt:  e.lastFiveHourResetsAt,
		CreatedAt:         now,
		UpdatedAt:         now,
		ExpiresAt:         cloneTimePtr(p.ExpiresAt),
	}
	// If lender reserve is already breached, start paused immediately.
	if e.isReserveBreachedLocked() {
		rec.State = protocol.LeasePaused
		rec.PauseCause = PauseLenderReserve
	}
	e.leases[rec.ID] = rec
	cp := *rec
	err := e.persistLocked()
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
	cp := *rec
	err := e.persistLocked()
	cb := e.onChange
	e.mu.Unlock()

	if tr != nil && cb != nil {
		cb(*tr)
	}
	return cp, err
}

// CheckTimers evaluates wall-clock lease expirations and 5h pause auto-resumes.
func (e *QuotaEngine) CheckTimers() []QuotaTransition {
	e.mu.Lock()
	now := e.now().UTC()
	var transitions []QuotaTransition
	dirty := false

	// A window that reset makes its last reading meaningless; the next one
	// only arrives with an API response, so until then usage is unknown.
	if !e.lastFiveHourResetsAt.IsZero() && !now.Before(e.lastFiveHourResetsAt) && !e.fiveHourObservedAt.IsZero() {
		e.lastFiveHourPct = 0
		e.fiveHourObservedAt = time.Time{}
		e.saveRateSnapshotLocked()
	}
	if !e.lastSevenDayResetsAt.IsZero() && !now.Before(e.lastSevenDayResetsAt) && !e.sevenDayObservedAt.IsZero() {
		e.sevenDayObservedAt = time.Time{}
		e.saveRateSnapshotLocked()
	}

	for _, rec := range e.leases {
		if rec.IsTerminal() {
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
		if rec.State == protocol.LeasePaused &&
			(rec.PauseCause == PauseLenderReserve || rec.PauseCause == PauseFiveHourBurst) &&
			!rec.FiveHourResetsAt.IsZero() && !now.Before(rec.FiveHourResetsAt) {
			rec.State = protocol.LeaseActive
			rec.PauseCause = PauseNone
			rec.UsedFiveHourPct = 0
			rec.PendingFiveHourCost = 0
			rec.UpdatedAt = now
			transitions = append(transitions, e.makeTransitionLocked(rec, "5-hour window reset; lease resumed"))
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

// IngestStatusLine processes a Claude Code statusLine telemetry sample for leaseID/sessionID,
// updates quota counters, enforces all caps/reserve/rollover rules, and returns any transitions.
func (e *QuotaEngine) IngestStatusLine(leaseID, sessionID string, payload StatusLinePayload) ([]QuotaTransition, error) {
	e.mu.Lock()
	now := e.now().UTC()

	// An empty leaseID records account-wide readings only (the lease-request
	// probe); its cost belongs to the lender.
	rec, ok := e.leases[leaseID]
	if !ok && leaseID != "" {
		e.mu.Unlock()
		return nil, ErrLeaseNotFound
	}

	// 1. Track per-session cost delta and accumulate unattributed borrower cost.
	var deltaCost float64
	if rec != nil && payload.Cost != nil && payload.Cost.TotalCostUSD >= 0 {
		costKey := sessionID
		if costKey == "" {
			costKey = leaseID
		}
		prevCost := e.sessionLastCost[costKey]
		if payload.Cost.TotalCostUSD > prevCost {
			deltaCost = payload.Cost.TotalCostUSD - prevCost
			e.sessionLastCost[costKey] = payload.Cost.TotalCostUSD
		} else if prevCost == 0 && payload.Cost.TotalCostUSD > 0 {
			deltaCost = payload.Cost.TotalCostUSD
			e.sessionLastCost[costKey] = payload.Cost.TotalCostUSD
		}
	}
	if deltaCost > 0 {
		// An ended lease still pays for its handoff summary.
		rec.UsedUSD += deltaCost
		rec.UpdatedAt = now
		if !rec.IsTerminal() {
			rec.PendingWeeklyCost += deltaCost
			rec.PendingFiveHourCost += deltaCost
		}
	}

	var transitions []QuotaTransition

	// 2. Process rate_limits if present (subscription lenders); otherwise USD fallback.
	if payload.RateLimits != nil {
		if sd := payload.RateLimits.SevenDay; sd != nil {
			transitions = append(transitions, e.applySevenDayLocked(sd, now)...)
			e.sevenDayObservedAt = now
		}
		if fh := payload.RateLimits.FiveHour; fh != nil {
			transitions = append(transitions, e.applyFiveHourLocked(fh, now)...)
			e.fiveHourObservedAt = now
		}
		e.saveRateSnapshotLocked()
	} else if rec != nil {
		// API-key lender fallback: enforce MaxUSD when rate_limits is null.
		if !rec.IsTerminal() && rec.MaxUSD > 0 && rec.UsedUSD >= rec.MaxUSD {
			rec.State = protocol.LeaseExpired
			rec.PauseCause = PauseNone
			rec.UpdatedAt = now
			ended := now
			rec.EndedAt = &ended
			transitions = append(transitions, e.makeTransitionLocked(rec, fmt.Sprintf("USD budget cap reached ($%.2f/$%.2f)", rec.UsedUSD, rec.MaxUSD)))
		}
	}

	// 3. Enforce weekly % cap across all non-terminal leases.
	for _, l := range e.leases {
		if l.IsTerminal() {
			continue
		}
		if l.WeeklyCapPct > 0 && l.UsedWeeklyPct >= l.WeeklyCapPct-1e-9 {
			l.State = protocol.LeaseExpired
			l.PauseCause = PauseNone
			l.UpdatedAt = now
			ended := now
			l.EndedAt = &ended
			transitions = append(transitions, e.makeTransitionLocked(l, fmt.Sprintf("weekly quota cap reached (%.1f%%/%.1f%%)", l.UsedWeeklyPct, l.WeeklyCapPct)))
		}
	}

	// 4. Enforce USD cap even when rate_limits is present if MaxUSD was explicitly set.
	if rec != nil && !rec.IsTerminal() && rec.MaxUSD > 0 && rec.UsedUSD >= rec.MaxUSD {
		rec.State = protocol.LeaseExpired
		rec.PauseCause = PauseNone
		rec.UpdatedAt = now
		ended := now
		rec.EndedAt = &ended
		transitions = append(transitions, e.makeTransitionLocked(rec, fmt.Sprintf("USD budget cap reached ($%.2f/$%.2f)", rec.UsedUSD, rec.MaxUSD)))
	}

	err := e.persistLocked()
	cb := e.onChange
	e.mu.Unlock()

	if cb != nil {
		for _, tr := range transitions {
			cb(tr)
		}
	}
	return transitions, err
}

func (e *QuotaEngine) applySevenDayLocked(sd *RateLimitWindow, now time.Time) []QuotaTransition {
	var transitions []QuotaTransition
	resetsAt := sd.ResetsAt.Time

	// Detect first observation vs epoch rollover.
	if !e.hasSevenDayBaseline {
		e.hasSevenDayBaseline = true
		e.lastSevenDayResetsAt = resetsAt
		e.lastSevenDayPct = sd.Utilization
		for _, l := range e.leases {
			if !l.IsTerminal() && l.LastResetsAt.IsZero() {
				l.LastResetsAt = resetsAt
				l.LastPct = sd.Utilization
			}
		}
		return nil
	}

	if !resetsAt.IsZero() && !e.lastSevenDayResetsAt.IsZero() && resetsAt.After(e.lastSevenDayResetsAt) {
		// Weekly epoch rolled over!
		for _, l := range e.leases {
			if l.IsTerminal() {
				continue
			}
			if l.StopAtWeeklyReset {
				l.State = protocol.LeaseExpired
				l.PauseCause = PauseNone
				l.LastResetsAt = resetsAt
				l.UpdatedAt = now
				ended := now
				l.EndedAt = &ended
				transitions = append(transitions, e.makeTransitionLocked(l, "weekly quota reset reached"))
			} else {
				// --allow-rollover: preserve monotonic UsedWeeklyPct, reset baseline to 0%.
				l.LastPct = 0
				l.LastResetsAt = resetsAt
				l.UpdatedAt = now
			}
		}
		e.lastSevenDayPct = 0
		e.lastSevenDayResetsAt = resetsAt
	}

	deltaPct := sd.Utilization - e.lastSevenDayPct
	if deltaPct > 0 {
		e.lastSevenDayPct = sd.Utilization
		e.attributeWeeklyDeltaLocked(deltaPct, sd.Utilization, resetsAt, now)
	}
	return transitions
}

func (e *QuotaEngine) attributeWeeklyDeltaLocked(deltaPct, currentPct float64, resetsAt, now time.Time) {
	var totalPending float64
	for _, l := range e.leases {
		if !l.IsTerminal() && l.PendingWeeklyCost > 0 {
			totalPending += l.PendingWeeklyCost
		}
	}
	if totalPending <= 0 {
		// Pure lender-side usage; no borrower incurred cost since last attribution.
		for _, l := range e.leases {
			if !l.IsTerminal() {
				l.LastPct = currentPct
				if !resetsAt.IsZero() {
					l.LastResetsAt = resetsAt
				}
			}
		}
		return
	}

	for _, l := range e.leases {
		if l.IsTerminal() {
			continue
		}
		if l.PendingWeeklyCost > 0 {
			share := deltaPct * (l.PendingWeeklyCost / totalPending)
			l.UsedWeeklyPct += share
			l.PendingWeeklyCost = 0
			l.UpdatedAt = now
		}
		l.LastPct = currentPct
		if !resetsAt.IsZero() {
			l.LastResetsAt = resetsAt
		}
	}
}

func (e *QuotaEngine) applyFiveHourLocked(fh *RateLimitWindow, now time.Time) []QuotaTransition {
	var transitions []QuotaTransition
	resetsAt := fh.ResetsAt.Time

	if !e.hasFiveHourBaseline {
		e.hasFiveHourBaseline = true
		e.lastFiveHourResetsAt = resetsAt
		e.lastFiveHourPct = fh.Utilization
		for _, l := range e.leases {
			if !l.IsTerminal() {
				l.FiveHourResetsAt = resetsAt
			}
		}
	} else if !resetsAt.IsZero() && !e.lastFiveHourResetsAt.IsZero() && resetsAt.After(e.lastFiveHourResetsAt) {
		// 5-hour epoch rolled over: reset burst counters and resume paused leases.
		e.lastFiveHourPct = 0
		e.lastFiveHourResetsAt = resetsAt
		for _, l := range e.leases {
			if l.IsTerminal() {
				continue
			}
			l.UsedFiveHourPct = 0
			l.PendingFiveHourCost = 0
			l.FiveHourResetsAt = resetsAt
			if l.State == protocol.LeasePaused && (l.PauseCause == PauseLenderReserve || l.PauseCause == PauseFiveHourBurst) {
				l.State = protocol.LeaseActive
				l.PauseCause = PauseNone
				l.UpdatedAt = now
				transitions = append(transitions, e.makeTransitionLocked(l, "5-hour window reset; lease resumed"))
			}
		}
	}

	deltaFH := fh.Utilization - e.lastFiveHourPct
	if deltaFH > 0 {
		e.lastFiveHourPct = fh.Utilization
		e.attributeFiveHourDeltaLocked(deltaFH, resetsAt, now)
	} else {
		e.lastFiveHourPct = fh.Utilization
		for _, l := range e.leases {
			if !l.IsTerminal() && !resetsAt.IsZero() {
				l.FiveHourResetsAt = resetsAt
			}
		}
	}

	// Enforce lender 5h safety reserve (account-wide hard pause).
	if e.isReserveBreachedLocked() {
		reason := fmt.Sprintf("lender 5h safety reserve reached (%.1f%% used, %d%% reserve)", e.lastFiveHourPct, e.reservePct)
		for _, l := range e.leases {
			if l.IsTerminal() {
				continue
			}
			if !resetsAt.IsZero() {
				l.FiveHourResetsAt = resetsAt
			}
			if l.State == protocol.LeaseActive || (l.State == protocol.LeasePaused && l.PauseCause != PauseLenderReserve) {
				l.State = protocol.LeasePaused
				l.PauseCause = PauseLenderReserve
				l.UpdatedAt = now
				transitions = append(transitions, e.makeTransitionLocked(l, reason))
			}
		}
		return transitions
	}

	// Reserve is NOT breached: resume any lender-reserve-paused leases (unless burst cap holds),
	// and enforce per-lease 5h burst cap.
	for _, l := range e.leases {
		if l.IsTerminal() {
			continue
		}
		if l.FiveHourCapPct > 0 && l.UsedFiveHourPct >= l.FiveHourCapPct-1e-9 {
			if l.State != protocol.LeasePaused || l.PauseCause != PauseFiveHourBurst {
				l.State = protocol.LeasePaused
				l.PauseCause = PauseFiveHourBurst
				l.UpdatedAt = now
				reason := fmt.Sprintf("borrower 5h burst cap reached (%.1f%%/%.1f%%)", l.UsedFiveHourPct, l.FiveHourCapPct)
				transitions = append(transitions, e.makeTransitionLocked(l, reason))
			}
			continue
		}
		if l.State == protocol.LeasePaused && l.PauseCause == PauseLenderReserve {
			l.State = protocol.LeaseActive
			l.PauseCause = PauseNone
			l.UpdatedAt = now
			transitions = append(transitions, e.makeTransitionLocked(l, "lender 5h reserve cleared; lease resumed"))
		}
	}

	return transitions
}

func (e *QuotaEngine) attributeFiveHourDeltaLocked(deltaFH float64, resetsAt, now time.Time) {
	var totalPending float64
	for _, l := range e.leases {
		if !l.IsTerminal() && l.PendingFiveHourCost > 0 {
			totalPending += l.PendingFiveHourCost
		}
	}
	if totalPending <= 0 {
		for _, l := range e.leases {
			if !l.IsTerminal() && !resetsAt.IsZero() {
				l.FiveHourResetsAt = resetsAt
			}
		}
		return
	}
	for _, l := range e.leases {
		if l.IsTerminal() {
			continue
		}
		if l.PendingFiveHourCost > 0 {
			share := deltaFH * (l.PendingFiveHourCost / totalPending)
			l.UsedFiveHourPct += share
			l.PendingFiveHourCost = 0
			l.UpdatedAt = now
		}
		if !resetsAt.IsZero() {
			l.FiveHourResetsAt = resetsAt
		}
	}
}

func (e *QuotaEngine) isReserveBreachedLocked() bool {
	threshold := float64(100 - e.reservePct)
	return e.lastFiveHourPct >= threshold-1e-9
}

func (e *QuotaEngine) makeTransitionLocked(rec *LeaseRecord, reason string) QuotaTransition {
	var resetsAt *time.Time
	if rec.State == protocol.LeasePaused && !rec.FiveHourResetsAt.IsZero() {
		t := rec.FiveHourResetsAt
		resetsAt = &t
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
		FiveHourUtilization: e.lastFiveHourPct,
		ReservePct:          e.reservePct,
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
	return e.store.Save(records)
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := t.UTC()
	return &cp
}

// FormatStatusBar renders a concise single-line status string for Claude Code's statusLine.
func (e *QuotaEngine) FormatStatusBar(leaseID string) string {
	e.mu.Lock()
	defer e.mu.Unlock()

	rec, ok := e.leases[leaseID]
	if !ok {
		return "[agent-lend] unknown lease"
	}
	now := e.now().UTC()

	if rec.State == protocol.LeasePaused {
		cause := "paused"
		switch rec.PauseCause {
		case PauseLenderReserve:
			cause = "lender reserve"
		case PauseFiveHourBurst:
			cause = "5h burst cap"
		}
		if !rec.FiveHourResetsAt.IsZero() && rec.FiveHourResetsAt.After(now) {
			return fmt.Sprintf("[agent-lend] PAUSED (%s) | reset %s", cause, formatCountdown(rec.FiveHourResetsAt.Sub(now)))
		}
		return fmt.Sprintf("[agent-lend] PAUSED (%s)", cause)
	}

	if rec.IsTerminal() {
		return fmt.Sprintf("[agent-lend] %s", rec.State)
	}

	var parts string
	if rec.WeeklyCapPct > 0 {
		parts = fmt.Sprintf("wk %.1f/%.1f%%", rec.UsedWeeklyPct, rec.WeeklyCapPct)
	} else if rec.MaxUSD > 0 {
		parts = fmt.Sprintf("usd $%.2f/$%.2f", rec.UsedUSD, rec.MaxUSD)
	} else {
		parts = fmt.Sprintf("wk %.1f%%", rec.UsedWeeklyPct)
	}

	if rec.FiveHourCapPct > 0 {
		parts += fmt.Sprintf(" | 5h %.1f/%.1f%%", rec.UsedFiveHourPct, rec.FiveHourCapPct)
	} else {
		parts += fmt.Sprintf(" | 5h %.1f%% (res %d%%)", e.lastFiveHourPct, e.reservePct)
	}

	if !rec.FiveHourResetsAt.IsZero() && rec.FiveHourResetsAt.After(now) {
		parts += fmt.Sprintf(" | 5h-rst %s", formatCountdown(rec.FiveHourResetsAt.Sub(now)))
	}
	return "[agent-lend] " + parts
}

func formatCountdown(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	d = d.Round(time.Minute)
	days := d / (24 * time.Hour)
	d -= days * 24 * time.Hour
	hours := d / time.Hour
	d -= hours * time.Hour
	mins := d / time.Minute
	switch {
	case days > 0:
		return fmt.Sprintf("%dd%dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh%02dm", hours, mins)
	default:
		return fmt.Sprintf("%dm", mins)
	}
}

// IngestAdapterSample feeds a third-party adapter TelemetrySample into the QuotaEngine,
// updating rate-limit windows, USD cost, monotonic turns, and token counters, and enforcing
// all configured caps (reserve, 5h burst, weekly %, USD, turns, and tokens).
func (e *QuotaEngine) IngestAdapterSample(leaseID string, sample adapters.TelemetrySample) ([]QuotaTransition, error) {
	return e.ingestAdapterSampleForSession(leaseID, leaseID, sample)
}

func (e *QuotaEngine) ingestAdapterSampleForSession(leaseID, sessionID string, sample adapters.TelemetrySample) ([]QuotaTransition, error) {
	var transitions []QuotaTransition

	// 1. Feed any reported percent windows or USD cost through the shared status-line path.
	if sample.FiveHourUsedPct != nil || sample.SevenDayUsedPct != nil || sample.TotalCostUSD != nil {
		payload := StatusLinePayload{SessionID: sessionID}
		if sample.TotalCostUSD != nil {
			payload.Cost = &StatusLineCost{TotalCostUSD: *sample.TotalCostUSD}
		}
		if sample.FiveHourUsedPct != nil || sample.SevenDayUsedPct != nil {
			rl := &RateLimits{}
			if sample.FiveHourUsedPct != nil {
				w := &RateLimitWindow{Utilization: *sample.FiveHourUsedPct}
				if sample.FiveHourResetsAt != nil && *sample.FiveHourResetsAt > 0 {
					w.ResetsAt = FlexibleTime{time.Unix(*sample.FiveHourResetsAt, 0).UTC()}
				}
				rl.FiveHour = w
			}
			if sample.SevenDayUsedPct != nil {
				w := &RateLimitWindow{Utilization: *sample.SevenDayUsedPct}
				if sample.SevenDayResetsAt != nil && *sample.SevenDayResetsAt > 0 {
					w.ResetsAt = FlexibleTime{time.Unix(*sample.SevenDayResetsAt, 0).UTC()}
				}
				rl.SevenDay = w
			}
			payload.RateLimits = rl
		}
		trs, err := e.IngestStatusLine(leaseID, sessionID, payload)
		if err != nil {
			return nil, err
		}
		transitions = append(transitions, trs...)
	}

	// 2. Update monotonic per-session turns and token counters, and enforce MaxTurns / MaxTokens.
	e.mu.Lock()
	rec, ok := e.leases[leaseID]
	if !ok {
		e.mu.Unlock()
		return transitions, ErrLeaseNotFound
	}
	now := e.now().UTC()
	key := sessionID
	if key == "" {
		key = leaseID
	}
	dirty := false
	if sample.Turns > e.sessionMaxTurns[key] {
		delta := sample.Turns - e.sessionMaxTurns[key]
		e.sessionMaxTurns[key] = sample.Turns
		rec.UsedTurns += delta
		rec.UpdatedAt = now
		dirty = true
	}
	if sample.InputTokens > e.sessionMaxInTok[key] {
		delta := sample.InputTokens - e.sessionMaxInTok[key]
		e.sessionMaxInTok[key] = sample.InputTokens
		rec.UsedInputTokens += delta
		rec.UpdatedAt = now
		dirty = true
	}
	if sample.OutputTokens > e.sessionMaxOutTok[key] {
		delta := sample.OutputTokens - e.sessionMaxOutTok[key]
		e.sessionMaxOutTok[key] = sample.OutputTokens
		rec.UsedOutputTokens += delta
		rec.UpdatedAt = now
		dirty = true
	}

	var extraTransitions []QuotaTransition
	if !rec.IsTerminal() {
		if rec.MaxTurns > 0 && rec.UsedTurns >= rec.MaxTurns {
			rec.State = protocol.LeaseExpired
			rec.PauseCause = PauseNone
			rec.UpdatedAt = now
			ended := now
			rec.EndedAt = &ended
			extraTransitions = append(extraTransitions, e.makeTransitionLocked(rec, fmt.Sprintf("turn cap reached (%d/%d turns)", rec.UsedTurns, rec.MaxTurns)))
			dirty = true
		} else if rec.MaxTokens > 0 && (rec.UsedInputTokens+rec.UsedOutputTokens) >= rec.MaxTokens {
			rec.State = protocol.LeaseExpired
			rec.PauseCause = PauseNone
			rec.UpdatedAt = now
			ended := now
			rec.EndedAt = &ended
			extraTransitions = append(extraTransitions, e.makeTransitionLocked(rec, fmt.Sprintf("token cap reached (%d/%d tokens)", rec.UsedInputTokens+rec.UsedOutputTokens, rec.MaxTokens)))
			dirty = true
		}
	}

	var saveErr error
	if dirty {
		saveErr = e.persistLocked()
	}
	cb := e.onChange
	e.mu.Unlock()

	if cb != nil {
		for _, tr := range extraTransitions {
			cb(tr)
		}
	}
	transitions = append(transitions, extraTransitions...)
	return transitions, saveErr
}
