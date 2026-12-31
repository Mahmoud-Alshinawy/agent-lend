package trust

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	DefaultPairingTTL         = 5 * time.Minute
	DefaultMaxPairingAttempts = 5
	crockfordAlphabet         = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	pairingCodeLength         = 8
	maxTrackedIPs             = 1024
)

var (
	ErrNoActivePairingCode = errors.New("no active pairing code")
	ErrPairingCodeExpired  = errors.New("pairing code expired")
	ErrPairingCodeInvalid  = errors.New("invalid pairing code")
	ErrPairingCodeBurned   = errors.New("pairing code invalidated after too many failed attempts")
	ErrRateLimited         = errors.New("too many pairing attempts from this IP")
)

type ipLimiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// PairingOption configures a PairingManager.
type PairingOption func(*PairingManager)

// WithPairingTTL overrides the default 5-minute code lifetime.
func WithPairingTTL(ttl time.Duration) PairingOption {
	return func(m *PairingManager) {
		if ttl > 0 {
			m.ttl = ttl
		}
	}
}

// WithMaxPairingAttempts overrides the default max 5 attempts (both per-IP burst and global burn limit).
func WithMaxPairingAttempts(n int) PairingOption {
	return func(m *PairingManager) {
		if n > 0 {
			m.maxAttempts = n
		}
	}
}

// WithClock overrides the clock used for expiry and rate-limiter timestamps (intended for testing).
func WithClock(now func() time.Time) PairingOption {
	return func(m *PairingManager) {
		if now != nil {
			m.now = now
		}
	}
}

// PairingManager manages a single-use, time-bounded pairing code with per-IP rate limiting
// and a global failure burn threshold.
type PairingManager struct {
	mu          sync.Mutex
	ttl         time.Duration
	maxAttempts int
	now         func() time.Time

	activeCode  string // normalized 8-char Crockford Base32
	expiresAt   time.Time
	failedTotal int

	// reverseCode is a second, short-lived code handed to a lender this
	// machine is joining, so it can pair back. It lives apart from
	// activeCode so it never cancels an invite the user already sent.
	reverseCode    string
	reverseExpires time.Time
	reverseSPKI    string // the only machine reverseCode was sent to, if known

	limiters map[string]*ipLimiterEntry
}

// NewPairingManager constructs a PairingManager with safe defaults.
func NewPairingManager(opts ...PairingOption) *PairingManager {
	m := &PairingManager{
		ttl:         DefaultPairingTTL,
		maxAttempts: DefaultMaxPairingAttempts,
		now:         time.Now,
		limiters:    make(map[string]*ipLimiterEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// Generate creates a fresh single-use 8-character Crockford Base32 pairing code ("XXXX-XXXX"),
// replacing any previous active code and resetting the global failure count.
func (m *PairingManager) Generate() (code string, expiresAt time.Time, err error) {
	raw, err := generateCrockfordCode(pairingCodeLength)
	if err != nil {
		return "", time.Time{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	m.activeCode = raw
	m.expiresAt = now.Add(m.ttl)
	m.failedTotal = 0

	return raw[:4] + "-" + raw[4:], m.expiresAt, nil
}

// ReversePairingTTL bounds a reverse code: the lender redeems it during the
// join that carried it, or never.
const ReversePairingTTL = time.Minute

// GenerateReverse creates a single-use reverse code (see reverseCode) that
// expires after ReversePairingTTL. It leaves the active invite code alone.
func (m *PairingManager) GenerateReverse() (code string, expiresAt time.Time, err error) {
	return m.GenerateReverseFor("")
}

// GenerateReverseFor is GenerateReverse for a code that is only sent to the
// machine with key spki, over a connection pinned to it. VerifyPeer reports
// that key when the code is redeemed.
func (m *PairingManager) GenerateReverseFor(spki string) (code string, expiresAt time.Time, err error) {
	raw, err := generateCrockfordCode(pairingCodeLength)
	if err != nil {
		return "", time.Time{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.reverseCode, m.reverseSPKI = raw, spki
	m.reverseExpires = m.now().Add(ReversePairingTTL)
	return raw[:4] + "-" + raw[4:], m.reverseExpires, nil
}

// Revoke invalidates any active pairing code.
func (m *PairingManager) Revoke() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clearActiveLocked()
}

// Verify checks candidate against the active pairing code for remoteIP.
// Enforces per-IP rate limiting (golang.org/x/time/rate), expiry, constant-time match,
// single-use consumption on success, and global burn after maxAttempts failed attempts.
func (m *PairingManager) Verify(remoteIP, candidate string) error {
	_, err := m.VerifyPeer(remoteIP, candidate)
	return err
}

// VerifyPeer is Verify that also returns the key given to GenerateReverseFor
// when candidate is that reverse code.
func (m *PairingManager) VerifyPeer(remoteIP, candidate string) (spki string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	ip := normalizeIP(remoteIP)
	limiter := m.getLimiterLocked(ip, now)
	if !limiter.AllowN(now, 1) {
		return "", ErrRateLimited
	}

	reverseLive := m.reverseCode != "" && now.Before(m.reverseExpires)
	if !reverseLive {
		m.reverseCode, m.reverseExpires = "", time.Time{}
	}
	primaryLive := m.activeCode != "" && now.Before(m.expiresAt)
	if !primaryLive && !reverseLive {
		if m.activeCode == "" {
			return "", ErrNoActivePairingCode
		}
		m.clearActiveLocked()
		return "", ErrPairingCodeExpired
	}

	norm := normalizePairingCode(candidate)
	if reverseLive && codesEqual(norm, m.reverseCode) {
		m.reverseCode, m.reverseExpires = "", time.Time{}
		return m.reverseSPKI, nil
	}
	if primaryLive && codesEqual(norm, m.activeCode) {
		m.clearActiveLocked()
		return "", nil
	}

	m.failedTotal++
	if m.failedTotal >= m.maxAttempts {
		m.clearActiveLocked()
		m.reverseCode, m.reverseExpires = "", time.Time{}
		return "", ErrPairingCodeBurned
	}
	return "", ErrPairingCodeInvalid
}

func codesEqual(candidate, code string) bool {
	return len(candidate) == len(code) && subtle.ConstantTimeCompare([]byte(candidate), []byte(code)) == 1
}

func (m *PairingManager) clearActiveLocked() {
	m.activeCode = ""
	m.expiresAt = time.Time{}
	m.failedTotal = 0
}

func (m *PairingManager) getLimiterLocked(ip string, now time.Time) *rate.Limiter {
	if entry, ok := m.limiters[ip]; ok {
		entry.lastSeen = now
		return entry.limiter
	}
	if len(m.limiters) >= maxTrackedIPs {
		m.evictStaleLimitersLocked(now)
	}
	lim := rate.NewLimiter(rate.Every(m.ttl), m.maxAttempts)
	m.limiters[ip] = &ipLimiterEntry{
		limiter:  lim,
		lastSeen: now,
	}
	return lim
}

func (m *PairingManager) evictStaleLimitersLocked(now time.Time) {
	cutoff := now.Add(-2 * m.ttl)
	for k, v := range m.limiters {
		if v.lastSeen.Before(cutoff) {
			delete(m.limiters, k)
		}
	}
	// If still at capacity, remove the oldest entry.
	if len(m.limiters) >= maxTrackedIPs {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range m.limiters {
			if oldestKey == "" || v.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastSeen
			}
		}
		if oldestKey != "" {
			delete(m.limiters, oldestKey)
		}
	}
}

func generateCrockfordCode(length int) (string, error) {
	buf := make([]byte, length)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	out := make([]byte, length)
	for i, b := range buf {
		// 256 is an exact multiple of 32, so b & 0x1F has zero modulo bias.
		out[i] = crockfordAlphabet[b&0x1F]
	}
	return string(out), nil
}

func normalizePairingCode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		switch r {
		case '-', ' ', '\t':
			continue
		case 'I', 'L':
			b.WriteByte('1')
		case 'O':
			b.WriteByte('0')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func normalizeIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	if parsed := net.ParseIP(raw); parsed != nil {
		return parsed.String()
	}
	if raw == "" {
		return "unknown"
	}
	return raw
}
