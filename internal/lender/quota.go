package lender

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	MaxTurns         int64
	MaxTokens        int64
	AllowRollover    bool
	Private          bool
	ExpiresAt        *time.Time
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

	leases           map[string]*LeaseRecord
	sessionLastCost  map[string]float64
	sessionMaxTurns  map[string]int64
	sessionMaxInTok  map[string]int64
	sessionMaxOutTok map[string]int64
	agentWindows     map[string]*agentWindowState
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
		agentWindows:     make(map[string]*agentWindowState),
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
	for agent, doc := range storeData.Windows {
		e.windowsLocked(agent).restoreSnapshot(doc, now)
	}
	e.loadRateSnapshot(now)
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
		e.leases[rec.ID] = &rec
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
	rec := &LeaseRecord{
		ID:                p.ID,
		PeerID:            p.PeerID,
		Agent:             agent,
		Provider:          p.Provider,
		Model:             p.Model,
		GoKeyFingerprint:  p.GoKeyFingerprint,
		Mode:              p.Mode,
		State:             protocol.LeaseActive,
		Private:           p.Private,
		StopAtWeeklyReset: !p.AllowRollover,
		WeeklyCapPct:      p.WeeklyCapPct,
		FiveHourCapPct:    p.FiveHourCapPct,
		MaxUSD:            p.MaxUSD,
		MaxTurns:          p.MaxTurns,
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
		if p.Budget < proxypolicy.Cent || p.Budget%proxypolicy.Cent != 0 || p.Budget.Float64() != p.MaxUSD || p.WeeklyCapPct != 0 || p.FiveHourCapPct != 0 || p.MaxTokens != 0 || p.MaxTurns != 0 || p.AllowRollover {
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
		if st.fiveHour.known && st.fiveHour.UsedPct >= float64(100-e.reservePct)-1e-9 {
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

	if rec != nil && rec.Balance.Version != 0 {
		e.mu.Unlock()
		return nil, nil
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
			rec.addActivity(activityCost, deltaCost, now)
		}
	}

	var windows proxypolicy.Windows
	if payload.RateLimits != nil {
		if w := payload.RateLimits.FiveHour; w != nil {
			windows.FiveHour = &proxypolicy.Window{UsedPct: w.Utilization, ResetsAt: w.ResetsAt.Time}
		}
		if w := payload.RateLimits.SevenDay; w != nil {
			windows.SevenDay = &proxypolicy.Window{UsedPct: w.Utilization, ResetsAt: w.ResetsAt.Time}
		}
	}
	trs := e.accountLocked("claude", windows, now, now, rec != nil)
	return e.finishSampleLocked(trs)
}

// RecordTurn increments the completed turn counter for leaseID and expires the
// lease if MaxTurns has been reached.
func (e *QuotaEngine) RecordTurn(leaseID string) ([]QuotaTransition, error) {
	e.mu.Lock()
	rec, ok := e.leases[leaseID]
	if !ok {
		e.mu.Unlock()
		return nil, ErrLeaseNotFound
	}
	now := e.now().UTC()
	rec.UsedTurns++
	rec.UpdatedAt = now
	var transitions []QuotaTransition
	if !rec.IsTerminal() && rec.MaxTurns > 0 && rec.UsedTurns >= rec.MaxTurns {
		rec.State = protocol.LeaseExpired
		rec.PauseCause = PauseNone
		ended := now
		rec.EndedAt = &ended
		transitions = append(transitions, e.makeTransitionLocked(rec, fmt.Sprintf("turn cap reached (%d/%d turns)", rec.UsedTurns, rec.MaxTurns)))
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

func (e *QuotaEngine) isReserveBreachedLocked() bool {
	threshold := float64(100 - e.reservePct)
	return e.fiveHour.UsedPct >= threshold-1e-9
}

func (e *QuotaEngine) makeTransitionLocked(rec *LeaseRecord, reason string) QuotaTransition {
	var resetsAt *time.Time
	if rec.State == protocol.LeasePaused {
		resetsAt = timePtr(rec.FiveHourResetsAt)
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

// FormatStatusBar renders a concise single-line status string for Claude Code's statusLine.
func (e *QuotaEngine) FormatStatusBar(leaseID string) string {
	e.mu.Lock()
	defer e.mu.Unlock()

	rec, ok := e.leases[leaseID]
	if !ok {
		return "[agent-lend] unknown lease"
	}
	if b := rec.Balance; b.Version != 0 {
		if b.Exhausted() {
			return exhaustedMessage(b)
		}
		return fmt.Sprintf("[agent-lend] %s · %s / %s · %s remaining", proxypolicy.ProviderLabel(rec.Provider), b.Spent(), b.Limit, b.Available())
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
		parts += fmt.Sprintf(" | 5h %.1f%% (res %d%%)", e.fiveHour.UsedPct, e.reservePct)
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
