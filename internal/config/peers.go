package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"
)

const PeersSchemaVersion = 1

// PeerRole identifies whether a stored peer record represents a lender or borrower.
type PeerRole string

const (
	RoleLender   PeerRole = "lender"
	RoleBorrower PeerRole = "borrower"
)

// PeerEndpoints stores both LAN and Tailscale host:port endpoints for a peer.
type PeerEndpoints struct {
	LAN       string `json:"lan,omitempty"`
	Tailscale string `json:"tailscale,omitempty"`
}

// Ordered returns non-empty endpoints in dial preference order.
func (e PeerEndpoints) Ordered(preferTailscale bool) []string {
	var out []string
	first, second := e.LAN, e.Tailscale
	if preferTailscale {
		first, second = e.Tailscale, e.LAN
	}
	if first != "" {
		out = append(out, first)
	}
	if second != "" && second != first {
		out = append(out, second)
	}
	return out
}

// AutoApprovePolicy controls automatic lease approval for a trusted borrower.
// A positive limit bounds what all of the borrower's automatically approved
// leases have together; requests beyond it fall back to the interactive popup.
type AutoApprovePolicy struct {
	Enabled        bool     `json:"enabled"`
	MaxHours       float64  `json:"max_hours,omitempty"`
	MaxFiveHourPct float64  `json:"max_five_hour_pct,omitempty"`
	MaxWeeklyPct   float64  `json:"max_weekly_pct,omitempty"`
	MaxUSD         float64  `json:"max_usd,omitempty"`
	MaxTurns       int64    `json:"max_turns,omitempty"`
	AllowedAgents  []string `json:"allowed_agents,omitempty"`
}

func invalidFloat(v float64) bool {
	return math.IsNaN(v) || math.IsInf(v, 0)
}

// Validate checks AutoApprovePolicy bounds.
func (p *AutoApprovePolicy) Validate() error {
	if p == nil {
		return nil
	}
	if invalidFloat(p.MaxHours) || invalidFloat(p.MaxFiveHourPct) || invalidFloat(p.MaxWeeklyPct) || invalidFloat(p.MaxUSD) {
		return errors.New("auto_approve limits must be finite numbers")
	}
	if p.MaxHours < 0 || p.MaxUSD < 0 || p.MaxTurns < 0 {
		return errors.New("auto_approve limits must not be negative")
	}
	if p.MaxFiveHourPct < 0 || p.MaxFiveHourPct > 100 {
		return errors.New("auto_approve max_five_hour_pct must be between 0 and 100")
	}
	if p.MaxWeeklyPct < 0 || p.MaxWeeklyPct > 100 {
		return errors.New("auto_approve max_weekly_pct must be between 0 and 100")
	}
	return nil
}

// Allows reports whether a lease request qualifies for automatic approval under
// this policy. Experimental agents are never auto-approved unless explicitly
// named in AllowedAgents, and weekly rollover requests always require manual
// lender approval.
func (p *AutoApprovePolicy) Allows(agent string, experimental, allowRollover bool, dur time.Duration, fiveHourPct, weeklyPct, maxUSD float64, maxTurns int64) bool {
	if p == nil || !p.Enabled || allowRollover {
		return false
	}
	if p.Validate() != nil || dur <= 0 || invalidFloat(fiveHourPct) || invalidFloat(weeklyPct) || invalidFloat(maxUSD) {
		return false
	}
	agent = strings.ToLower(strings.TrimSpace(agent))
	if agent == "" {
		agent = "claude"
	} else if agent == "antigravity" {
		agent = "agy"
	}
	if len(p.AllowedAgents) > 0 {
		matched := false
		for _, allowed := range p.AllowedAgents {
			a := strings.ToLower(strings.TrimSpace(allowed))
			if a == "antigravity" {
				a = "agy"
			}
			if a == agent {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	} else if experimental {
		return false
	}
	if p.MaxHours > 0 && !(dur.Hours() > 0 && dur.Hours() <= p.MaxHours+1e-9) {
		return false
	}
	if p.MaxFiveHourPct > 0 && !(fiveHourPct > 0 && fiveHourPct <= p.MaxFiveHourPct+1e-9) {
		return false
	}
	if p.MaxWeeklyPct > 0 && !(weeklyPct > 0 && weeklyPct <= p.MaxWeeklyPct+1e-9) {
		return false
	}
	if p.MaxUSD > 0 && !(maxUSD > 0 && maxUSD <= p.MaxUSD+1e-9) {
		return false
	}
	if p.MaxTurns > 0 && !(maxTurns > 0 && maxTurns <= p.MaxTurns) {
		return false
	}
	return true
}

// Peer represents a paired peer stored in peers.json.
// Borrowers persist Token (plaintext bearer token); lenders persist TokenHash (SHA-256 hex).
type Peer struct {
	ID          string             `json:"id"`
	Name        string             `json:"name"`
	Role        PeerRole           `json:"role"`
	Endpoints   PeerEndpoints      `json:"endpoints"`
	SPKIPin     string             `json:"spki_pin,omitempty"`
	Token       string             `json:"token,omitempty"`
	TokenHash   string             `json:"token_hash,omitempty"`
	AddedAt     time.Time          `json:"added_at"`
	LastSeenAt  time.Time          `json:"last_seen_at,omitempty"`
	Revoked     bool               `json:"revoked,omitempty"`
	AutoApprove *AutoApprovePolicy `json:"auto_approve,omitempty"`
}

// Validate checks required fields on a Peer record.
func (p Peer) Validate() error {
	if strings.TrimSpace(p.ID) == "" {
		return errors.New("peer id must not be empty")
	}
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("peer name must not be empty")
	}
	switch p.Role {
	case RoleLender, RoleBorrower:
	default:
		return fmt.Errorf("invalid peer role %q", p.Role)
	}
	if p.Token != "" && p.TokenHash != "" {
		return errors.New("peer must not store both plaintext token and token_hash")
	}
	if err := p.AutoApprove.Validate(); err != nil {
		return err
	}
	return nil
}

// PeerStore is the persisted schema for peers.json.
type PeerStore struct {
	Version int    `json:"version"`
	Peers   []Peer `json:"peers"`
}

// NewPeerStore initializes an empty PeerStore at the current schema version.
func NewPeerStore() *PeerStore {
	return &PeerStore{
		Version: PeersSchemaVersion,
		Peers:   []Peer{},
	}
}

// LoadPeers loads peers.json from path. Names are cleaned again, because older
// versions saved them as the other machine sent them.
func LoadPeers(path string) (*PeerStore, error) {
	store := NewPeerStore()
	if err := ReadJSON(path, store); err != nil {
		return nil, err
	}
	if store.Version == 0 {
		store.Version = PeersSchemaVersion
	}
	if store.Peers == nil {
		store.Peers = []Peer{}
	}
	seen := make(map[string]struct{}, len(store.Peers))
	for i, p := range store.Peers {
		if err := p.Validate(); err != nil {
			return nil, fmt.Errorf("invalid peer at index %d: %w", i, err)
		}
		if _, dup := seen[p.ID]; dup {
			return nil, fmt.Errorf("duplicate peer id %q at index %d", p.ID, i)
		}
		seen[p.ID] = struct{}{}
		if store.Peers[i].Name = CleanPeerName(p.Name); store.Peers[i].Name == "" {
			store.Peers[i].Name = p.ID
		}
	}
	return store, nil
}

// UpdatePeers is the only way to change a peers file that others may use: it
// locks the file against every other process, loads it (a missing file is an
// empty store), runs change and saves the result if change reports true.
//
// Do not call UpdatePeers for the same path, or anything slow, inside change.
func UpdatePeers(path string, change func(*PeerStore) (changed bool, err error)) error {
	unlock, err := LockFile(path, LockWait)
	if err != nil {
		return err
	}
	defer unlock()
	store, err := LoadPeers(path)
	if errors.Is(err, os.ErrNotExist) {
		store = NewPeerStore()
	} else if err != nil {
		return err
	}
	changed, err := change(store)
	if err != nil || !changed {
		return err
	}
	return writePeers(path, store)
}

// SavePeers replaces the whole file, dropping what others wrote since store
// was loaded. Use UpdatePeers to change an existing file.
func SavePeers(path string, store *PeerStore) error {
	unlock, err := LockFile(path, LockWait)
	if err != nil {
		return err
	}
	defer unlock()
	return writePeers(path, store)
}

// writePeers validates and atomically writes peers.json with 0600 permissions.
func writePeers(path string, store *PeerStore) error {
	if store == nil {
		return errors.New("peer store must not be nil")
	}
	if store.Version == 0 {
		store.Version = PeersSchemaVersion
	}
	seen := make(map[string]struct{}, len(store.Peers))
	for i, p := range store.Peers {
		if err := p.Validate(); err != nil {
			return fmt.Errorf("invalid peer at index %d: %w", i, err)
		}
		if _, dup := seen[p.ID]; dup {
			return fmt.Errorf("duplicate peer id %q at index %d", p.ID, i)
		}
		seen[p.ID] = struct{}{}
	}
	return WriteJSONAtomic(path, store)
}

// GetByID finds a peer by ID.
func (s *PeerStore) GetByID(id string) (Peer, bool) {
	for _, p := range s.Peers {
		if p.ID == id {
			return p, true
		}
	}
	return Peer{}, false
}

// GetBySPKI finds a peer by case-insensitive SPKI pin.
func (s *PeerStore) GetBySPKI(pin string) (Peer, bool) {
	pin = strings.TrimSpace(pin)
	if pin == "" {
		return Peer{}, false
	}
	for _, p := range s.Peers {
		if strings.EqualFold(strings.TrimSpace(p.SPKIPin), pin) {
			return p, true
		}
	}
	return Peer{}, false
}

// Upsert inserts or replaces a peer with matching ID.
func (s *PeerStore) Upsert(p Peer) error {
	if err := p.Validate(); err != nil {
		return err
	}
	for i := range s.Peers {
		if s.Peers[i].ID == p.ID {
			s.Peers[i] = p
			return nil
		}
	}
	s.Peers = append(s.Peers, p)
	return nil
}

// Remove deletes a peer by ID and reports whether one was removed.
func (s *PeerStore) Remove(id string) bool {
	for i := range s.Peers {
		if s.Peers[i].ID == id {
			s.Peers = append(s.Peers[:i], s.Peers[i+1:]...)
			return true
		}
	}
	return false
}

// SetRevoked updates a peer's revoked flag and reports whether the peer was found.
func (s *PeerStore) SetRevoked(id string, revoked bool) bool {
	for i := range s.Peers {
		if s.Peers[i].ID == id {
			s.Peers[i].Revoked = revoked
			return true
		}
	}
	return false
}
