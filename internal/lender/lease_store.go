package lender

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/proxypolicy"
)

const LeasesSchemaVersion = 1

// PauseCause identifies why a lease is currently paused (machine-readable enum, never free text).
type PauseCause string

const (
	PauseNone          PauseCause = ""
	PauseLenderReserve PauseCause = "lender_reserve"
	PauseFiveHourBurst PauseCause = "five_hour_burst"
	// PauseUsageCredits ends when a new reading shows room, not when a window's time is up.
	PauseUsageCredits PauseCause = "usage_credits"
)

// LeaseRecord stores numeric-only quota and lifecycle metadata for a lease.
// It deliberately never persists prompts, replies, or free-form user strings.
type LeaseRecord struct {
	Balance  protocol.Balance                 `json:"balance,omitzero"`
	Holds    [proxypolicy.MaxInFlight]usdHold `json:"holds,omitzero"`
	ID       string                           `json:"id"`
	PeerID   string                           `json:"peer_id"`
	Agent    string                           `json:"agent,omitempty"`
	Provider string                           `json:"provider,omitempty"`
	Model    string                           `json:"model,omitempty"`
	// Only a digest of the OpenCode Go key reviewed at approval, kept local.
	GoKeyFingerprint string `json:"opencode_go_key_fingerprint,omitempty"`
	// Mode is protocol.ModeProxy. Older files also hold chat leases, whose
	// mode is empty; NewQuotaEngine ends those.
	Mode              string              `json:"mode,omitempty"`
	State             protocol.LeaseState `json:"state"`
	PauseCause        PauseCause          `json:"pause_cause,omitempty"`
	StopAtWeeklyReset bool                `json:"stop_at_weekly_reset"`
	// AutoApproved leases were granted by the borrower's auto-approve rule and
	// count towards its limits (quota_trust.go).
	AutoApproved bool `json:"auto_approved,omitempty"`

	// Approved caps (0 means uncapped on that dimension).
	WeeklyCapPct   float64 `json:"weekly_cap_pct,omitempty"`
	FiveHourCapPct float64 `json:"five_hour_cap_pct,omitempty"`
	MaxUSD         float64 `json:"max_usd,omitempty"`
	MaxTokens      int64   `json:"max_tokens,omitempty"`

	// Monotonic cumulative usage and epoch tracking.
	UsedWeeklyPct    float64             `json:"used_weekly_pct"`
	LastPct          float64             `json:"last_pct"`
	LastResetsAt     time.Time           `json:"last_resets_at,omitempty"`
	UsedFiveHourPct  float64             `json:"used_five_hour_pct"`
	FiveHourResetsAt time.Time           `json:"five_hour_resets_at,omitempty"`
	UsedUSD          float64             `json:"used_usd"`
	UsedInputTokens  int64               `json:"used_input_tokens,omitempty"`
	UsedOutputTokens int64               `json:"used_output_tokens,omitempty"`
	TokenUsage       protocol.TokenUsage `json:"token_usage,omitzero"`

	// Unattributed borrower cost accumulated across telemetry ticks until the next
	// utilization delta arrives (prevents 1-tick lag from granting free quota).
	LastActivityAt      time.Time    `json:"last_activity_at,omitzero"`
	PendingUnit         activityUnit `json:"pending_unit,omitempty"`
	PendingWeeklyCost   float64      `json:"pending_weekly_cost,omitempty"`
	PendingFiveHourCost float64      `json:"pending_five_hour_cost,omitempty"`
	// Generations without complete token counts must not replace measured activity.
	PendingWeeklyRequests   int64 `json:"pending_weekly_requests,omitempty"`
	PendingFiveHourRequests int64 `json:"pending_five_hour_requests,omitempty"`
	// What this lease's generations should have used by their token counts,
	// minus what it was charged, in percent of each window. See claimLocked.
	OwedWeeklyPct   float64   `json:"owed_weekly_pct,omitempty"`
	OwedFiveHourPct float64   `json:"owed_five_hour_pct,omitempty"`
	MeasuredAt      time.Time `json:"measured_at,omitzero"` // end of the last of them
	lastStarted     time.Time // start of the last of them
	lastPct         float64   // and its part of a five-hour window

	// Missing required telemetry after a generation blocks further generation
	// until another observation arrives, even if the borrower reconnects.
	MissingFiveHour uint8 `json:"missing_five_hour,omitempty"`
	MissingWeekly   uint8 `json:"missing_weekly,omitempty"`

	// Timestamps.
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

// IsTerminal reports whether the lease has permanently ended.
func (r LeaseRecord) IsTerminal() bool {
	switch r.State {
	case protocol.LeaseRevoked, protocol.LeaseReleased, protocol.LeaseExpired:
		return true
	default:
		return false
	}
}

// ended is when a terminal lease ended.
func (r *LeaseRecord) ended() time.Time {
	if r.EndedAt != nil {
		return *r.EndedAt
	}
	return r.UpdatedAt
}

type leaseStoreFile struct {
	Version    int                        `json:"version"`
	USDBlocked bool                       `json:"usd_blocked,omitempty"`
	Windows    map[string]rateSnapshotDoc `json:"windows,omitempty"`
	Leases     []LeaseRecord              `json:"leases"`
}

// LeaseStore persists numeric-only LeaseRecords atomically to leases.json.
type LeaseStore struct {
	mu   sync.Mutex
	path string
}

// NewLeaseStore creates a LeaseStore backed by path (typically paths.LeasesPath()).
func NewLeaseStore(path string) *LeaseStore {
	return &LeaseStore{path: path}
}

// Load reads all persisted LeaseRecords. Missing files return an empty slice.
func (s *LeaseStore) Load() ([]LeaseRecord, error) {
	file, err := s.load()
	return file.Leases, err
}

func (s *LeaseStore) load() (leaseStoreFile, error) {
	if s == nil || s.path == "" {
		return leaseStoreFile{}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var file leaseStoreFile
	if err := config.ReadJSON(s.path, &file); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return leaseStoreFile{}, nil
		}
		return leaseStoreFile{}, fmt.Errorf("load leases from %q: %w", s.path, err)
	}
	return file, nil
}

// Save atomically writes leases to leases.json with 0600 permissions.
func (s *LeaseStore) Save(leases []LeaseRecord) error {
	return s.save(leaseStoreFile{Version: LeasesSchemaVersion, Leases: leases})
}

func (s *LeaseStore) save(out leaseStoreFile) error {
	if s == nil || s.path == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if out.Leases == nil {
		out.Leases = []LeaseRecord{}
	}
	if err := config.WriteJSONAtomic(s.path, out); err != nil {
		return fmt.Errorf("save leases to %q: %w", s.path, err)
	}
	return nil
}
