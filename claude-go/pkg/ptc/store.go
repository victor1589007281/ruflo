package ptc

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// StoreEntry is one session-scoped JSON value saved by guest store().
type StoreEntry struct {
	Value     json.RawMessage `json:"value"`
	Desc      string          `json:"desc,omitempty"`
	UpdatedAt int64           `json:"updatedAt"`
}

// Store is the committed session-scoped KV used by guest store()/load().
// Values are committed only after a program finishes normally or with a guest
// JS error; stop/timeout/cancel/budget/crash discard the staged writes.
type Store struct {
	mu   sync.RWMutex
	data map[string]StoreEntry
}

// NewStore creates an empty session store.
func NewStore() *Store { return &Store{data: make(map[string]StoreEntry)} }

const maxStoreKeyLen = 256

func validStoreKey(key string) bool {
	if strings.TrimSpace(key) == "" || len(key) > maxStoreKeyLen {
		return false
	}
	return true
}

// Load returns a copy of the committed value for key.
func (s *Store) Load(key string) (json.RawMessage, bool) {
	if s == nil || !validStoreKey(key) {
		return nil, false
	}
	s.mu.RLock()
	e, ok := s.data[key]
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return append(json.RawMessage(nil), e.Value...), true
}

// Commit merges staged writes into the committed store. Empty staging is a
// no-op. Values must already be valid JSON.
func (s *Store) Commit(staged map[string]StoreEntry) {
	if s == nil || len(staged) == 0 {
		return
	}
	now := time.Now().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string]StoreEntry)
	}
	for k, e := range staged {
		if !validStoreKey(k) || !json.Valid(e.Value) {
			continue
		}
		if e.UpdatedAt == 0 {
			e.UpdatedAt = now
		}
		e.Value = append(json.RawMessage(nil), e.Value...)
		s.data[k] = e
	}
}

// Keys returns a snapshot of committed keys (used by observability/tests).
func (s *Store) Keys() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([]string, 0, len(s.data))
	for k := range s.data {
		keys = append(keys, k)
	}
	return keys
}

// Count returns the number of committed entries.
func (s *Store) Count() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.data)
}

// programStore overlays staged writes over the committed session store during
// one run_code invocation, so load() sees earlier store() calls in the same
// program. Commit is only invoked by the host after a committing outcome.
type programStore struct {
	base   *Store
	staged map[string]StoreEntry
}

func newProgramStore(base *Store) *programStore {
	return &programStore{base: base, staged: make(map[string]StoreEntry)}
}

func (p *programStore) Load(key string) (json.RawMessage, bool) {
	if !validStoreKey(key) {
		return nil, false
	}
	if e, ok := p.staged[key]; ok {
		return append(json.RawMessage(nil), e.Value...), true
	}
	if p.base == nil {
		return nil, false
	}
	return p.base.Load(key)
}

func (p *programStore) Stage(key, desc string, value json.RawMessage) bool {
	if !validStoreKey(key) || !json.Valid(value) {
		return false
	}
	p.staged[key] = StoreEntry{
		Value:     append(json.RawMessage(nil), value...),
		Desc:      desc,
		UpdatedAt: time.Now().UnixMilli(),
	}
	return true
}

func (p *programStore) Commit() int {
	if p.base == nil || len(p.staged) == 0 {
		return 0
	}
	p.base.Commit(p.staged)
	n := len(p.staged)
	p.staged = make(map[string]StoreEntry)
	return n
}
