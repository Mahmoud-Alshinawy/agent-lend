package borrower

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/protocol"
	"github.com/agent-lend/agent-lend/internal/trust"
)

// handshakeTimeout bounds the pair or auth exchange after connecting.
const handshakeTimeout = 15 * time.Second

// reversePairTimeout is the extra time a joiner waits while the lender pairs
// back with it (see JoinMutual). It exceeds the lender's own budget.
const reversePairTimeout = 20 * time.Second

// Join pairs with a lender using a single-use code and returns the lender
// record to store in peers.json. alias overrides the lender's advertised
// name; myName is how this borrower appears in the lender's approval dialogs.
func Join(ctx context.Context, ep Endpoints, code, myName, alias string, opts DialOptions) (config.Peer, error) {
	peer, _, err := JoinMutual(ctx, ep, code, myName, alias, nil, opts)
	return peer, err
}

// JoinMutual is Join that also hands the lender reverse, an invite to this
// machine's own daemon, so each machine can borrow from the other.
// reverseErr says why that half failed: ErrUnsupported for a lender that
// predates it. It is nil when reverse is nil or was redeemed.
func JoinMutual(ctx context.Context, ep Endpoints, code, myName, alias string, reverse *protocol.ReverseInvite, opts DialOptions) (peer config.Peer, reverseErr, err error) {
	pin, err := trust.NormalizeSPKIFingerprint(ep.SPKIPin)
	if err != nil {
		return config.Peer{}, nil, err
	}
	ep.SPKIPin = pin
	c, err := Dial(ctx, ep, opts)
	if err != nil {
		return config.Peer{}, nil, err
	}
	defer func() { _ = c.Close() }()

	timeout := handshakeTimeout
	if reverse != nil {
		// The lender dials back and pairs with this machine before answering.
		timeout += reversePairTimeout
	}
	pairCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.Pair(pairCtx, strings.TrimSpace(code), myName, reverse)
	if err != nil {
		return config.Peer{}, nil, err
	}
	name := config.CleanPeerName(stripControls(alias))
	if name == "" {
		name = config.CleanPeerName(stripControls(resp.PeerName))
	}
	if name == "" {
		name = "lender"
	}
	if reverse != nil && !resp.ReversePaired {
		reverseErr = ErrUnsupported
		if msg := cleanField(resp.ReverseError); msg != "" {
			reverseErr = errors.New(msg)
		}
	}
	return config.Peer{
		ID:        resp.PeerID,
		Name:      name,
		Role:      config.RoleLender,
		Endpoints: config.PeerEndpoints{LAN: ep.LAN, Tailscale: ep.Tailscale},
		SPKIPin:   pin,
		Token:     resp.Token,
		AddedAt:   time.Now().UTC(),
	}, reverseErr, nil
}

// Connect dials a paired lender and authenticates with the stored token.
func Connect(ctx context.Context, p config.Peer, opts DialOptions) (*Conn, error) {
	if p.Role != config.RoleLender || p.Token == "" {
		return nil, fmt.Errorf("peer %q is not a paired lender", p.Name)
	}
	c, err := Dial(ctx, Endpoints{LAN: p.Endpoints.LAN, Tailscale: p.Endpoints.Tailscale, SPKIPin: p.SPKIPin}, opts)
	if err != nil {
		return nil, err
	}
	authCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	if _, err := c.Authenticate(authCtx, p.ID, p.Token); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// showKeyTimeout bounds ShowKey, which must leave time for the pairing itself.
const showKeyTimeout = 5 * time.Second

// ShowKey logs in to the lender at ep with the token saved for it, if any, and
// shows it opts.Identity. Call it before pairing again: the token proves that
// this machine is the one in the lender's record, so a record an older version
// saved without a key gets one and the pairing updates it instead of adding a
// second. It is best effort; without it the pairing still works.
func ShowKey(ctx context.Context, path string, ep Endpoints, opts DialOptions) {
	lenders, err := ListLenders(path)
	if err != nil || opts.Identity == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, showKeyTimeout)
	defer cancel()
	for _, p := range lenders {
		if !p.SameMachine(config.Peer{SPKIPin: ep.SPKIPin}) {
			continue
		}
		p.Endpoints = config.PeerEndpoints{LAN: ep.LAN, Tailscale: ep.Tailscale}
		if c, err := Connect(ctx, p, opts); err == nil {
			_ = c.Close()
		}
	}
}

// Identity returns this machine's certificate and its key fingerprint, creating
// it on first use. The lock keeps a CLI command and a starting daemon from each
// writing half of a pair.
func Identity(paths config.Paths, name string) (tls.Certificate, string, error) {
	unlock, err := config.LockFile(paths.KeyPath(), config.LockWait)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	defer unlock()
	return trust.LoadOrGenerateCert(paths.CertPath(), paths.KeyPath(), name)
}

// SaveLender stores a lender the user chose to join; see AddLender.
func SaveLender(path string, p config.Peer) error {
	_, _, err := AddLender(path, p)
	return err
}

// AddLender stores a lender the user chose to join and returns the record as
// saved. The pinned key is the lender's identity: a record with the same key is
// replaced, and a lender with another key never is. If the wanted name belongs
// to another machine, a known lender keeps the name it has and a new one gets a
// numbered name. oldName is the replaced record's name; if the two differ, the
// default_peer setting has to follow.
func AddLender(path string, p config.Peer) (saved config.Peer, oldName string, err error) {
	return putLender(path, p, func(store *config.PeerStore, own func(config.Peer) bool, current string) string {
		if current != "" && config.SamePeerName(current, p.Name) {
			return current
		}
		name := store.DistinctName(p.Name, own)
		if current != "" && name != p.Name {
			return current
		}
		return name
	}, "")
}

// AddLenderFromFriend is AddLender for a pairing the friend started. A friend
// this machine already knows keeps its name, so it cannot rename itself here.
// friendID is the borrower record of the friend that sent the invite.
func AddLenderFromFriend(path string, p config.Peer, friendID string) error {
	_, _, err := putLender(path, p, func(store *config.PeerStore, own func(config.Peer) bool, current string) string {
		if current != "" {
			return current
		}
		return store.DistinctName(p.Name, own)
	}, friendID)
	return err
}

func putLender(path string, p config.Peer, pickName func(store *config.PeerStore, own func(config.Peer) bool, current string) string, friendID string) (saved config.Peer, oldName string, err error) {
	// own marks records of the machine p describes. Older versions pair without
	// showing a key, so the friend's record counts too while it has none.
	own := func(q config.Peer) bool {
		return q.ID == p.ID || q.SameMachine(p) || (friendID != "" && q.ID == friendID && q.SPKIPin == "")
	}
	err = config.UpdatePeers(path, func(store *config.PeerStore) (bool, error) {
		// The lender picks the ID, so it must not be able to name someone else's record.
		if old, ok := store.GetByID(p.ID); ok && (old.Role != config.RoleLender || !strings.EqualFold(old.SPKIPin, p.SPKIPin)) {
			return false, fmt.Errorf("the lender sent an ID that belongs to %q; ask it for a new invite", old.Name)
		}
		current := ""
		for _, old := range append([]config.Peer(nil), store.Peers...) {
			if old.Revoked || !own(old) {
				continue
			}
			if current == "" || old.Role == config.RoleLender {
				current = old.Name
			}
			if old.Role == config.RoleLender {
				oldName = old.Name
				if old.ID != p.ID {
					store.Remove(old.ID)
				}
			}
		}
		p.Name = pickName(store, own, current)
		return true, store.Upsert(p)
	})
	return p, oldName, err
}

// ListLenders returns all paired, non-revoked lenders.
func ListLenders(path string) ([]config.Peer, error) {
	store, err := loadPeers(path)
	if err != nil {
		return nil, err
	}
	var lenders []config.Peer
	for _, p := range store.Peers {
		if p.Role == config.RoleLender && !p.Revoked {
			lenders = append(lenders, p)
		}
	}
	return lenders, nil
}

// FindLenderByID resolves a saved identity without falling back to a display name.
func FindLenderByID(path, id string) (config.Peer, error) {
	lenders, err := ListLenders(path)
	if err != nil {
		return config.Peer{}, err
	}
	for _, p := range lenders {
		if id != "" && p.ID == id {
			return p, nil
		}
	}
	return config.Peer{}, fmt.Errorf("no paired lender with ID %q", id)
}

// FindLender accepts an unambiguous lender name or ID.
func FindLender(path, name, fallback string) (config.Peer, error) {
	lenders, err := ListLenders(path)
	if err != nil {
		return config.Peer{}, err
	}
	if name == "" {
		name = fallback
	}
	if name == "" {
		switch len(lenders) {
		case 0:
			return config.Peer{}, errors.New("no lender paired yet; run `agent-lend join` first")
		case 1:
			return lenders[0], nil
		}
		return config.Peer{}, errors.New("several lenders are paired; pick one with --peer")
	}
	found, err := config.FindPeers(lenders, name)
	if err != nil {
		return config.Peer{}, err
	}
	if len(found) == 0 {
		return config.Peer{}, fmt.Errorf("no paired lender named %q", name)
	}
	return found[0], nil
}

func loadPeers(path string) (*config.PeerStore, error) {
	store, err := config.LoadPeers(path)
	if errors.Is(err, os.ErrNotExist) {
		return config.NewPeerStore(), nil
	}
	return store, err
}

// BorrowedLease is the borrower's record of a lease it holds.
type BorrowedLease struct {
	Balance   protocol.Balance `json:"balance,omitzero"`
	LeaseID   string           `json:"lease_id"`
	PeerID    string           `json:"peer_id"`
	PeerName  string           `json:"peer_name"`
	Agent     string           `json:"agent,omitempty"`
	GrantedAt time.Time        `json:"granted_at"`
	ExpiresAt *time.Time       `json:"expires_at,omitempty"`
	// Mode is protocol.ModeProxy. Leases of the removed chat mode have none.
	Mode string `json:"mode,omitempty"`
	// Model and provider are the defaults granted by the lender.
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	// AllowedModels are the lender's model restrictions for the lease.
	AllowedModels []string `json:"allowed_models,omitempty"`
}

// IsProxy reports whether the lease runs the agent CLI locally.
func (l BorrowedLease) IsProxy() bool { return l.Mode == "proxy" }

// EffectiveAgent returns the canonical agent name for this lease (defaulting to "claude").
func (l BorrowedLease) EffectiveAgent() string {
	a := strings.ToLower(strings.TrimSpace(l.Agent))
	if a == "" {
		return "claude"
	}
	if a == "antigravity" {
		return "agy"
	}
	return a
}

// Expired reports whether the lease's wall-clock deadline has passed.
func (l BorrowedLease) Expired(now time.Time) bool {
	return l.ExpiresAt != nil && !now.Before(*l.ExpiresAt)
}

type leaseBookFile struct {
	Leases []BorrowedLease `json:"leases"`
}

// LeaseBook persists the borrower's leases in borrowed.json (0600).
type LeaseBook struct {
	path string
}

// NewLeaseBook returns the lease book stored under dataDir.
func NewLeaseBook(dataDir string) *LeaseBook {
	return &LeaseBook{path: filepath.Join(dataDir, "borrowed.json")}
}

// List returns all recorded leases, oldest first.
func (b *LeaseBook) List() ([]BorrowedLease, error) {
	var f leaseBookFile
	if err := config.ReadJSON(b.path, &f); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	sort.SliceStable(f.Leases, func(i, j int) bool { return f.Leases[i].GrantedAt.Before(f.Leases[j].GrantedAt) })
	return f.Leases, nil
}

// Add records a newly granted lease and drops expired ones.
func (b *LeaseBook) Add(l BorrowedLease) error {
	return b.update(func(leases []BorrowedLease) ([]BorrowedLease, bool) {
		now := time.Now()
		kept := leases[:0]
		for _, old := range leases {
			if !old.Expired(now) && old.LeaseID != l.LeaseID {
				kept = append(kept, old)
			}
		}
		return append(kept, l), true
	})
}

// update is the only way to change borrowed.json: it holds the file's lock
// from reading to saving, so changes by other processes are not lost. change
// must not call back into the book's writing methods.
func (b *LeaseBook) update(change func([]BorrowedLease) (leases []BorrowedLease, changed bool)) error {
	unlock, err := config.LockFile(b.path, config.LockWait)
	if err != nil {
		return err
	}
	defer unlock()
	leases, err := b.List()
	if err != nil {
		return err
	}
	leases, changed := change(leases)
	if !changed {
		return nil
	}
	return config.WriteJSONAtomic(b.path, leaseBookFile{Leases: leases})
}

// SetBalance caches the last lender snapshot for offline menus only.
func (b *LeaseBook) SetBalance(id string, balance protocol.Balance) error {
	return b.update(func(leases []BorrowedLease) ([]BorrowedLease, bool) {
		for i, l := range leases {
			if l.LeaseID == id && l.Balance.Sequence <= balance.Sequence {
				leases[i].Balance = balance
				return leases, true
			}
		}
		return leases, false
	})
}

// Remove forgets a lease.
func (b *LeaseBook) Remove(leaseID string) error {
	return b.removeWhere(func(l BorrowedLease) bool { return l.LeaseID == leaseID })
}

func (b *LeaseBook) removeWhere(gone func(BorrowedLease) bool) error {
	return b.update(func(leases []BorrowedLease) ([]BorrowedLease, bool) {
		n := len(leases)
		leases = slices.DeleteFunc(leases, gone)
		return leases, len(leases) != n
	})
}

// Latest returns the newest unexpired lease, optionally for one lender.
func (b *LeaseBook) Latest(peerID string) (BorrowedLease, bool, error) {
	leases, err := b.List()
	if err != nil {
		return BorrowedLease{}, false, err
	}
	now := time.Now()
	for i := len(leases) - 1; i >= 0; i-- {
		l := leases[i]
		if l.Expired(now) || (peerID != "" && l.PeerID != peerID) {
			continue
		}
		return l, true, nil
	}
	return BorrowedLease{}, false, nil
}

// Find returns the lease with the given ID.
func (b *LeaseBook) Find(leaseID string) (BorrowedLease, bool, error) {
	leases, err := b.List()
	if err != nil {
		return BorrowedLease{}, false, err
	}
	for _, l := range leases {
		if l.LeaseID == leaseID {
			return l, true, nil
		}
	}
	return BorrowedLease{}, false, nil
}

// Active returns all non-expired borrowed leases matching the optional peerID
// and agent filters, sorted newest first.
func (b *LeaseBook) Active(peerID, agent string) ([]BorrowedLease, error) {
	wantAgent := strings.ToLower(strings.TrimSpace(agent))
	if wantAgent == "antigravity" {
		wantAgent = "agy"
	}
	all, err := b.List()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	var out []BorrowedLease
	for _, l := range all {
		if l.Expired(now) {
			continue
		}
		if peerID != "" && l.PeerID != peerID {
			continue
		}
		if wantAgent != "" && l.EffectiveAgent() != wantAgent {
			continue
		}
		out = append(out, l)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].GrantedAt.After(out[j].GrantedAt)
	})
	return out, nil
}

// LatestForAgent returns the newest non-expired lease for peerID and agent.
func (b *LeaseBook) LatestForAgent(peerID, agent string) (BorrowedLease, bool, error) {
	wantAgent := strings.ToLower(strings.TrimSpace(agent))
	if wantAgent == "" {
		wantAgent = "claude"
	}
	active, err := b.Active(peerID, wantAgent)
	if err != nil || len(active) == 0 {
		return BorrowedLease{}, false, err
	}
	return active[0], true, nil
}
