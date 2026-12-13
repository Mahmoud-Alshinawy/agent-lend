package lender

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/apiproxy"
	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
)

const LeasesSchemaVersion = 1

// PauseCause identifies why a lease is currently paused (machine-readable enum, never free text).
type PauseCause string

const (
	PauseNone          PauseCause = ""
	PauseLenderReserve PauseCause = "lender_reserve"
	PauseFiveHourBurst PauseCause = "five_hour_burst"
)

// LeaseRecord stores numeric-only quota and lifecycle metadata for a lease.
// It deliberately never persists chat text, prompts, or free-form user strings.
type LeaseRecord struct {
	Balance  protocol.Balance              `json:"balance,omitzero"`
	Holds    [apiproxy.MaxInFlight]usdHold `json:"holds,omitzero"`
	ID       string                        `json:"id"`
	PeerID   string                        `json:"peer_id"`
	Agent    string                        `json:"agent,omitempty"`
	Provider string                        `json:"provider,omitempty"`
	Model    string                        `json:"model,omitempty"` // default model for sessions that name none
	// Mode is protocol.ModeProxy or empty (chat).
	Mode              string              `json:"mode,omitempty"`
	State             protocol.LeaseState `json:"state"`
	PauseCause        PauseCause          `json:"pause_cause,omitempty"`
	Private           bool                `json:"private,omitempty"`
	StopAtWeeklyReset bool                `json:"stop_at_weekly_reset"`

	// Approved caps (0 means uncapped on that dimension).
	WeeklyCapPct   float64 `json:"weekly_cap_pct,omitempty"`
	FiveHourCapPct float64 `json:"five_hour_cap_pct,omitempty"`
	MaxUSD         float64 `json:"max_usd,omitempty"`
	MaxTurns       int64   `json:"max_turns,omitempty"`
	MaxTokens      int64   `json:"max_tokens,omitempty"`

	// Monotonic cumulative usage and epoch tracking.
	UsedWeeklyPct    float64   `json:"used_weekly_pct"`
	LastPct          float64   `json:"last_pct"`
	LastResetsAt     time.Time `json:"last_resets_at,omitempty"`
	UsedFiveHourPct  float64   `json:"used_five_hour_pct"`
	FiveHourResetsAt time.Time `json:"five_hour_resets_at,omitempty"`
	UsedUSD          float64   `json:"used_usd"`
	UsedTurns        int64     `json:"used_turns,omitempty"`
	UsedInputTokens  int64     `json:"used_input_tokens,omitempty"`
	UsedOutputTokens int64     `json:"used_output_tokens,omitempty"`

	// Unattributed borrower cost accumulated across telemetry ticks until the next
	// utilization delta arrives (prevents 1-tick lag from granting free quota).
	PendingWeeklyCost   float64 `json:"pending_weekly_cost,omitempty"`
	PendingFiveHourCost float64 `json:"pending_five_hour_cost,omitempty"`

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

type leaseStoreFile struct {
	Version int           `json:"version"`
	Leases  []LeaseRecord `json:"leases"`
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
	if s == nil || s.path == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var file leaseStoreFile
	if err := config.ReadJSON(s.path, &file); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("load leases from %q: %w", s.path, err)
	}
	return file.Leases, nil
}

// Save atomically writes leases to leases.json with 0600 permissions.
func (s *LeaseStore) Save(leases []LeaseRecord) error {
	if s == nil || s.path == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	out := leaseStoreFile{
		Version: LeasesSchemaVersion,
		Leases:  leases,
	}
	if out.Leases == nil {
		out.Leases = []LeaseRecord{}
	}
	if err := config.WriteJSONAtomic(s.path, out); err != nil {
		return fmt.Errorf("save leases to %q: %w", s.path, err)
	}
	return nil
}
