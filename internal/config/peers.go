package config

import (
	"errors"
	"fmt"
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

// Peer represents a paired peer stored in peers.json.
// Borrowers persist Token (plaintext bearer token); lenders persist TokenHash (SHA-256 hex).
type Peer struct {
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	Role       PeerRole      `json:"role"`
	Endpoints  PeerEndpoints `json:"endpoints"`
	SPKIPin    string        `json:"spki_pin,omitempty"`
	Token      string        `json:"token,omitempty"`
	TokenHash  string        `json:"token_hash,omitempty"`
	AddedAt    time.Time     `json:"added_at"`
	LastSeenAt time.Time     `json:"last_seen_at,omitempty"`
	Revoked    bool          `json:"revoked,omitempty"`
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

// LoadPeers loads peers.json from path.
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
	for i, p := range store.Peers {
		if err := p.Validate(); err != nil {
			return nil, fmt.Errorf("invalid peer at index %d: %w", i, err)
		}
	}
	return store, nil
}

// SavePeers validates and atomically writes peers.json with 0600 permissions.
func SavePeers(path string, store *PeerStore) error {
	if store == nil {
		return errors.New("peer store must not be nil")
	}
	if store.Version == 0 {
		store.Version = PeersSchemaVersion
	}
	for i, p := range store.Peers {
		if err := p.Validate(); err != nil {
			return fmt.Errorf("invalid peer at index %d: %w", i, err)
		}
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

// GetByName finds a peer by case-insensitive Name.
func (s *PeerStore) GetByName(name string) (Peer, bool) {
	for _, p := range s.Peers {
		if strings.EqualFold(p.Name, name) {
			return p, true
		}
	}
	return Peer{}, false
}

// GetBySPKI finds a peer by exact SPKI pin.
func (s *PeerStore) GetBySPKI(pin string) (Peer, bool) {
	if pin == "" {
		return Peer{}, false
	}
	for _, p := range s.Peers {
		if p.SPKIPin == pin {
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
