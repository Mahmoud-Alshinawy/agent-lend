package lender

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
)

// conversationsFile maps each borrower session to its Claude conversation so
// `agent-lend open` re-attaches after a disconnect or a daemon restart. It is
// kept apart from leases.json, which holds numbers only.
const conversationsFile = "conversations.json"

type conversation struct {
	LeaseID         string    `json:"lease_id"`
	SessionID       string    `json:"session_id"`
	ClaudeSessionID string    `json:"claude_session_id"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type conversationsDoc struct {
	Version       int            `json:"version"`
	Conversations []conversation `json:"conversations"`
}

type conversationStore struct {
	mu   sync.Mutex
	path string
	byID map[string]conversation
}

func conversationKey(leaseID, sessionID string) string { return leaseID + "/" + sessionID }

func loadConversationStore(dataDir string) (*conversationStore, error) {
	s := &conversationStore{path: filepath.Join(dataDir, conversationsFile), byID: map[string]conversation{}}
	var doc conversationsDoc
	if err := config.ReadJSON(s.path, &doc); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, err
	}
	for _, c := range doc.Conversations {
		if c.LeaseID != "" && c.SessionID != "" && c.ClaudeSessionID != "" {
			s.byID[conversationKey(c.LeaseID, c.SessionID)] = c
		}
	}
	return s, nil
}

func (s *conversationStore) Get(leaseID, sessionID string) (conversation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.byID[conversationKey(leaseID, sessionID)]
	return c, ok
}

func (s *conversationStore) Put(c conversation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.UpdatedAt = time.Now().UTC()
	s.byID[conversationKey(c.LeaseID, c.SessionID)] = c
	return s.saveLocked()
}

func (s *conversationStore) Delete(leaseID, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, conversationKey(leaseID, sessionID))
	return s.saveLocked()
}

// DropLease forgets every conversation of a lease that ended.
func (s *conversationStore) DropLease(leaseID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, c := range s.byID {
		if c.LeaseID == leaseID {
			delete(s.byID, k)
		}
	}
	return s.saveLocked()
}

func (s *conversationStore) saveLocked() error {
	doc := conversationsDoc{Version: 1, Conversations: make([]conversation, 0, len(s.byID))}
	for _, c := range s.byID {
		doc.Conversations = append(doc.Conversations, c)
	}
	return config.WriteJSONAtomic(s.path, doc)
}

// transcriptPath finds Claude's session log for claudeSessionID inside a
// lease workspace (CLAUDE_CONFIG_DIR/projects/<cwd-slug>/<id>.jsonl).
func transcriptPath(workspaceDir, claudeSessionID string) (string, bool) {
	if workspaceDir == "" || claudeSessionID == "" {
		return "", false
	}
	matches, _ := filepath.Glob(filepath.Join(workspaceDir, "projects", "*", claudeSessionID+".jsonl"))
	for _, m := range matches {
		if info, err := os.Lstat(m); err == nil && info.Mode().IsRegular() {
			return m, true
		}
	}
	return "", false
}
