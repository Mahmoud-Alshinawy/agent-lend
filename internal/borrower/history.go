package borrower

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
)

const (
	HistorySchemaVersion = 1
	maxHistoryEntries    = 200
)

// ResumeKind describes how a borrowed session can be continued.
const (
	ResumeSessionID   = "session-id"
	ResumeCWDLatest   = "cwd-latest"
	ResumeChatSession = "chat-session"
	ResumeLeaseOnly   = "lease-only"
)

// SessionUsage records numeric-only usage summary for a borrowed session.
type SessionUsage struct {
	Requests     int64   `json:"requests,omitempty"`
	InputTokens  int64   `json:"input_tokens,omitempty"`
	OutputTokens int64   `json:"output_tokens,omitempty"`
	UsedUSD      float64 `json:"used_usd,omitempty"`
	FiveHourPct  float64 `json:"five_hour_pct,omitempty"`
	WeeklyPct    float64 `json:"weekly_pct,omitempty"`
}

// BorrowedSession is one borrower-side history entry. It never stores tokens,
// proxy keys, or lender credentials.
type BorrowedSession struct {
	ID             string       `json:"id"`
	Agent          string       `json:"agent"`
	Provider       string       `json:"provider,omitempty"`
	Source         string       `json:"source,omitempty"`
	Mode           string       `json:"mode"`
	PeerID         string       `json:"peer_id"`
	PeerName       string       `json:"peer_name"`
	LeaseID        string       `json:"lease_id"`
	Model          string       `json:"model,omitempty"`
	WorkingDir     string       `json:"working_dir"`
	StartedAt      time.Time    `json:"started_at"`
	LastUsedAt     time.Time    `json:"last_used_at"`
	EndedAt        *time.Time   `json:"ended_at,omitempty"`
	LeaseExpiresAt *time.Time   `json:"lease_expires_at,omitempty"`
	LeaseState     string       `json:"lease_state"` // active | ended
	Usage          SessionUsage `json:"usage,omitzero"`
	AgentSessionID string       `json:"agent_session_id,omitempty"`
	ResumeKind     string       `json:"resume_kind,omitempty"`
	Title          string       `json:"title,omitempty"`
}

type historyDoc struct {
	Version  int               `json:"version"`
	Sessions []BorrowedSession `json:"sessions"`
}

// HistoryBook persists borrower session history atomically with advisory locking.
type HistoryBook struct {
	mu       sync.Mutex
	path     string
	lockPath string
}

// NewHistoryBook opens the borrower's session history store inside dataDir.
func NewHistoryBook(dataDir string) *HistoryBook {
	p := filepath.Join(dataDir, "borrowed_history.json")
	return &HistoryBook{
		path:     p,
		lockPath: p + ".lock",
	}
}

func (b *HistoryBook) withLock(fn func() error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	unlock, err := acquireHistoryLock(b.lockPath)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

func (b *HistoryBook) loadUnlocked() ([]BorrowedSession, error) {
	var doc historyDoc
	err := config.ReadJSON(b.path, &doc)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		// Recover from corrupt JSON by quarantining the bad file best-effort.
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) || strings.Contains(err.Error(), "unmarshal") {
			backup := fmt.Sprintf("%s.corrupt.%d", b.path, time.Now().Unix())
			_ = os.Rename(b.path, backup)
			return nil, nil
		}
		return nil, err
	}
	sortHistorySessions(doc.Sessions)
	return doc.Sessions, nil
}

func (b *HistoryBook) saveUnlocked(sessions []BorrowedSession) error {
	sortHistorySessions(sessions)
	sessions = pruneHistorySessions(sessions, maxHistoryEntries)
	if sessions == nil {
		sessions = []BorrowedSession{}
	}
	return config.WriteJSONAtomic(b.path, historyDoc{
		Version:  HistorySchemaVersion,
		Sessions: sessions,
	})
}

func sortHistorySessions(sessions []BorrowedSession) {
	sort.SliceStable(sessions, func(i, j int) bool {
		if !sessions[i].LastUsedAt.Equal(sessions[j].LastUsedAt) {
			return sessions[i].LastUsedAt.After(sessions[j].LastUsedAt)
		}
		return sessions[i].StartedAt.After(sessions[j].StartedAt)
	})
}

// pruneHistorySessions keeps at most limit entries, dropping oldest ended
// sessions before any active sessions.
func pruneHistorySessions(sessions []BorrowedSession, limit int) []BorrowedSession {
	if len(sessions) <= limit {
		return sessions
	}
	var active, ended []BorrowedSession
	for _, s := range sessions {
		if s.LeaseState == "active" {
			active = append(active, s)
		} else {
			ended = append(ended, s)
		}
	}
	if len(active) >= limit {
		return active[:limit]
	}
	keepEnded := limit - len(active)
	if keepEnded > len(ended) {
		keepEnded = len(ended)
	}
	out := make([]BorrowedSession, 0, len(active)+keepEnded)
	out = append(out, active...)
	out = append(out, ended[:keepEnded]...)
	sortHistorySessions(out)
	return out
}

func sanitizeHistoryEntry(e BorrowedSession) BorrowedSession {
	e.ID = strings.TrimSpace(PlainText(e.ID))
	e.Agent = strings.ToLower(strings.TrimSpace(PlainText(e.Agent)))
	e.Provider = strings.TrimSpace(PlainText(e.Provider))
	e.Source = strings.TrimSpace(PlainText(e.Source))
	e.Mode = strings.TrimSpace(PlainText(e.Mode))
	e.PeerID = strings.TrimSpace(PlainText(e.PeerID))
	e.PeerName = CleanText(PlainText(e.PeerName), 120)
	e.LeaseID = strings.TrimSpace(PlainText(e.LeaseID))
	e.Model = CleanText(PlainText(e.Model), 120)
	e.WorkingDir = strings.TrimSpace(PlainText(e.WorkingDir))
	e.AgentSessionID = strings.TrimSpace(PlainText(e.AgentSessionID))
	e.ResumeKind = strings.TrimSpace(PlainText(e.ResumeKind))
	e.Title = CleanText(PlainText(e.Title), 120)
	return e
}

// List returns all saved borrowed sessions sorted newest-first.
func (b *HistoryBook) List() ([]BorrowedSession, error) {
	var out []BorrowedSession
	err := b.withLock(func() error {
		var err error
		out, err = b.loadUnlocked()
		return err
	})
	return out, err
}

// Upsert inserts or updates a borrowed session entry and returns the stored copy.
func (b *HistoryBook) Upsert(entry BorrowedSession) (BorrowedSession, error) {
	entry = sanitizeHistoryEntry(entry)
	now := time.Now().UTC()
	if entry.StartedAt.IsZero() {
		entry.StartedAt = now
	}
	if entry.LastUsedAt.IsZero() {
		entry.LastUsedAt = now
	}
	if entry.LeaseState == "" {
		entry.LeaseState = "active"
	}
	if entry.ID == "" {
		id, err := newHistoryID()
		if err != nil {
			return BorrowedSession{}, err
		}
		entry.ID = id
	}

	var saved BorrowedSession
	err := b.withLock(func() error {
		sessions, err := b.loadUnlocked()
		if err != nil {
			return err
		}
		idx := -1
		for i, cur := range sessions {
			if cur.ID == entry.ID {
				idx = i
				break
			}
			// Deduplicate when resuming the exact same underlying agent session or chat lease.
			if entry.AgentSessionID != "" && cur.Agent == entry.Agent && cur.AgentSessionID == entry.AgentSessionID && cur.WorkingDir == entry.WorkingDir {
				idx = i
				break
			}
		}
		if idx >= 0 {
			prev := sessions[idx]
			entry.ID = prev.ID
			if !prev.StartedAt.IsZero() && prev.StartedAt.Before(entry.StartedAt) {
				entry.StartedAt = prev.StartedAt
			}
			if entry.Title == "" {
				entry.Title = prev.Title
			}
			if entry.AgentSessionID == "" {
				entry.AgentSessionID = prev.AgentSessionID
				if entry.ResumeKind == "" {
					entry.ResumeKind = prev.ResumeKind
				}
			}
			if entry.Model == "" {
				entry.Model = prev.Model
			}
			sessions[idx] = entry
		} else {
			sessions = append(sessions, entry)
		}
		saved = entry
		return b.saveUnlocked(sessions)
	})
	return saved, err
}

// MarkLeaseEnded marks any history entries referencing leaseID as ended.
func (b *HistoryBook) MarkLeaseEnded(leaseID string, endedAt time.Time) error {
	if leaseID == "" {
		return nil
	}
	if endedAt.IsZero() {
		endedAt = time.Now().UTC()
	}
	return b.withLock(func() error {
		sessions, err := b.loadUnlocked()
		if err != nil {
			return err
		}
		changed := false
		for i := range sessions {
			if sessions[i].LeaseID == leaseID && sessions[i].LeaseState != "ended" {
				t := endedAt.UTC()
				sessions[i].LeaseState = "ended"
				sessions[i].EndedAt = &t
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return b.saveUnlocked(sessions)
	})
}

// Delete removes one history entry by ID (exact match or unique prefix).
func (b *HistoryBook) Delete(id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	deleted := false
	err := b.withLock(func() error {
		sessions, err := b.loadUnlocked()
		if err != nil {
			return err
		}
		out := make([]BorrowedSession, 0, len(sessions))
		for _, s := range sessions {
			if s.ID == id {
				deleted = true
				continue
			}
			out = append(out, s)
		}
		if !deleted {
			return nil
		}
		return b.saveUnlocked(out)
	})
	return deleted, err
}

// Clear removes all saved borrowed session history.
func (b *HistoryBook) Clear() error {
	return b.withLock(func() error {
		return b.saveUnlocked(nil)
	})
}

func newHistoryID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "hist-" + hex.EncodeToString(raw[:]), nil
}

// NewUUIDv4 generates a random RFC 4122 version 4 UUID.
func NewUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

var historyUUIDRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ExtractCodexRolloutUUID extracts the trailing UUID from a Codex rollout filename
// such as "rollout-2026-12-13T02-16-12-01a26c8a-e9b5-7001-ad4c-27654b87b1b4.jsonl".
func ExtractCodexRolloutUUID(filename string) (string, bool) {
	base := filepath.Base(filename)
	if !strings.HasPrefix(base, "rollout-") || !strings.HasSuffix(base, ".jsonl") {
		return "", false
	}
	stem := strings.TrimSuffix(base, ".jsonl")
	if len(stem) <= 37 || stem[len(stem)-37] != '-' {
		return "", false
	}
	id := stem[len(stem)-36:]
	if !historyUUIDRe.MatchString(id) {
		return "", false
	}
	return id, true
}

// CaptureCodexRollout scans codexHome/sessions for the newest Codex rollout file
// modified at or after startedAt (with 1s clock skew slack) and returns its UUID.
func CaptureCodexRollout(codexHome string, startedAt time.Time) string {
	if codexHome == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		codexHome = filepath.Join(home, ".codex")
	}
	root := filepath.Join(codexHome, "sessions")
	cutoff := startedAt.Add(-time.Second)
	var bestID string
	var bestTime time.Time
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		id, ok := ExtractCodexRolloutUUID(d.Name())
		if !ok {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().Before(cutoff) {
			return nil
		}
		if bestID == "" || info.ModTime().After(bestTime) {
			bestID = id
			bestTime = info.ModTime()
		}
		return nil
	})
	return bestID
}

// CaptureOpenCodeSession queries the isolated OpenCode CLI (`session list --standalone --format json -n 20`)
// for the newest session in cwd updated at or after startedAt. Best-effort: returns ("", "") on error.
func CaptureOpenCodeSession(ctx context.Context, opencodePath string, env []string, cwd string, startedAt time.Time) (sessionID, title string) {
	if opencodePath == "" {
		return "", ""
	}
	qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(qctx, opencodePath, "session", "list", "--standalone", "--format", "json", "-n", "20")
	cmd.Dir = cwd
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return "", ""
	}
	return matchOpenCodeSessionJSON(out, cwd, startedAt)
}

func matchOpenCodeSessionJSON(raw []byte, cwd string, startedAt time.Time) (string, string) {
	var items []struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		Updated   int64  `json:"updated"`
		Directory string `json:"directory"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return "", ""
	}
	wantDir := normalizeDirPath(cwd)
	cutoffMs := startedAt.Add(-time.Second).UnixMilli()
	var bestID, bestTitle string
	var bestUpdated int64
	for _, it := range items {
		if strings.TrimSpace(it.ID) == "" || it.Updated < cutoffMs {
			continue
		}
		if wantDir != "" && normalizeDirPath(it.Directory) != wantDir {
			continue
		}
		if bestID == "" || it.Updated > bestUpdated {
			bestID = strings.TrimSpace(it.ID)
			bestTitle = CleanText(PlainText(it.Title), 120)
			bestUpdated = it.Updated
		}
	}
	return bestID, bestTitle
}

func normalizeDirPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return filepath.Clean(p)
}
