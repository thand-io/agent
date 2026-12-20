package grants

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// UsedGrantStore records which execution first used each grant for
// authorize. A Temporal retry of the same activity presents the same
// execution key and is allowed; any other execution presenting the same grant
// is a replay.
type UsedGrantStore interface {
	Claim(grantID, executionKey string, expiresAt, now time.Time) error
}

type usedGrant struct {
	ExecutionKey string    `json:"execution_key"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// MemoryStore is an in-process UsedGrantStore. It forgets everything on
// restart, so use FileStore on real devices.
type MemoryStore struct {
	mu      sync.Mutex
	entries map[string]usedGrant
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{entries: map[string]usedGrant{}}
}

func (s *MemoryStore) Claim(grantID, executionKey string, expiresAt, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return claim(s.entries, grantID, executionKey, expiresAt, now)
}

// FileStore is a UsedGrantStore kept in a JSON file (mode 0600), so replay
// protection survives agent restarts. Entries are dropped once their grant has
// expired, because an expired grant fails verification anyway.
type FileStore struct {
	mu   sync.Mutex
	path string
}

func NewFileStore(path string) *FileStore {
	return &FileStore{path: path}
}

func (s *FileStore) Claim(grantID, executionKey string, expiresAt, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries := map[string]usedGrant{}
	data, err := os.ReadFile(s.path)
	switch {
	case err == nil:
		if len(data) > 0 {
			if err := json.Unmarshal(data, &entries); err != nil {
				// Fail closed: a corrupt store must not reset replay protection.
				return fmt.Errorf("used-grant store %s is unreadable: %w", s.path, err)
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("reading used-grant store: %w", err)
	}

	if err := claim(entries, grantID, executionKey, expiresAt, now); err != nil {
		return err
	}

	encoded, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("creating used-grant store directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".used-grants-*")
	if err != nil {
		return fmt.Errorf("writing used-grant store: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

func claim(entries map[string]usedGrant, grantID, executionKey string, expiresAt, now time.Time) error {
	if grantID == "" || executionKey == "" {
		return fmt.Errorf("grant id and execution key are required to record grant use")
	}
	for id, entry := range entries {
		if now.After(entry.ExpiresAt) {
			delete(entries, id)
		}
	}
	if existing, ok := entries[grantID]; ok && existing.ExecutionKey != executionKey {
		return ErrReplayed
	}
	entries[grantID] = usedGrant{ExecutionKey: executionKey, ExpiresAt: expiresAt}
	return nil
}
