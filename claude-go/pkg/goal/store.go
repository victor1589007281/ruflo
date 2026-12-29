package goal

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/statestore"
)

// Store is the authoritative persistence layer (statestore KV bucket "goals",
// key "goal:<sessionID>"). CompareAndSwap implements the optimistic Version
// lock; terminal tombstones are retained for 7 days and excluded from
// ListActive.
type Store interface {
	Load(sessionID string) (GoalState, bool, error)
	// Create writes a new state (expectedVersion 0). Fails if a live state
	// already exists.
	Create(st GoalState) error
	// CompareAndSwap writes st if the stored Version equals expectedVersion
	// and bumps Version to expectedVersion+1.
	CompareAndSwap(st GoalState, expectedVersion int64) error
	ListActive() ([]GoalState, error)
	// ListAll returns active and non-expired tombstone states.
	ListAll() ([]GoalState, error)
	Delete(sessionID string) error
}

const goalBucket = "goals"
const goalKeyPrefix = "goal:"
const tombstoneTTL = 7 * 24 * time.Hour

func goalKey(sessionID string) string { return goalKeyPrefix + sessionID }

// MemStore is an in-memory Store used by tests and the local core.
type MemStore struct {
	mu     sync.Mutex
	states map[string]GoalState
	clock  func() time.Time
}

// NewMemStore constructs an empty in-memory store.
func NewMemStore() *MemStore {
	return &MemStore{states: map[string]GoalState{}, clock: time.Now}
}

// SetClock overrides the time source (tests).
func (m *MemStore) SetClock(fn func() time.Time) { m.clock = fn }

func (m *MemStore) Load(sessionID string) (GoalState, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[sessionID]
	if !ok {
		return GoalState{}, false, nil
	}
	if st.Status.Terminal() && st.EndedAt != nil && m.clock().Sub(*st.EndedAt) > tombstoneTTL {
		delete(m.states, sessionID)
		return GoalState{}, false, nil
	}
	return st, true, nil
}

func (m *MemStore) Create(st GoalState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.states[st.SessionID]; ok && !cur.Status.Terminal() {
		return ErrVersionConflict
	}
	st.Version = 1
	if st.CreatedAt.IsZero() {
		st.CreatedAt = m.clock()
	}
	st.UpdatedAt = m.clock()
	m.states[st.SessionID] = st
	return nil
}

func (m *MemStore) CompareAndSwap(st GoalState, expectedVersion int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.states[st.SessionID]
	if !ok {
		if expectedVersion != 0 {
			return ErrVersionConflict
		}
		st.Version = 1
	} else {
		if cur.Version != expectedVersion {
			return ErrVersionConflict
		}
		st.Version = expectedVersion + 1
	}
	st.UpdatedAt = m.clock()
	m.states[st.SessionID] = st
	return nil
}

func (m *MemStore) ListAll() ([]GoalState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	out := make([]GoalState, 0, len(m.states))
	for sid, st := range m.states {
		if st.Status.Terminal() && st.EndedAt != nil && now.Sub(*st.EndedAt) > tombstoneTTL {
			delete(m.states, sid)
			continue
		}
		out = append(out, st)
	}
	return out, nil
}

func (m *MemStore) ListActive() ([]GoalState, error) {
	all, err := m.ListAll()
	if err != nil {
		return nil, err
	}
	out := make([]GoalState, 0, len(all))
	for _, st := range all {
		if !st.Status.Terminal() {
			out = append(out, st)
		}
	}
	return out, nil
}

func (m *MemStore) Delete(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.states, sessionID)
	return nil
}

// KVStore is a statestore-backed Store with in-process CAS serialization.
type KVStore struct {
	kv statestore.KVStore
	mu sync.Mutex
}

// NewKVStore wraps a statestore KV bucket (stateStore.KV("goals")).
func NewKVStore(ss statestore.StateStore) *KVStore {
	if ss == nil {
		return nil
	}
	return &KVStore{kv: ss.KV(goalBucket)}
}

// NewKVStoreFromKV wraps an existing KVStore (tests).
func NewKVStoreFromKV(kv statestore.KVStore) *KVStore {
	return &KVStore{kv: kv}
}

func (s *KVStore) Load(sessionID string) (GoalState, bool, error) {
	if !strings.HasPrefix(goalKey(sessionID), goalKeyPrefix) {
		return GoalState{}, false, fmt.Errorf("goal: invalid session id")
	}
	var st GoalState
	ok, err := s.kv.Get(goalKey(sessionID), &st)
	if err != nil || !ok {
		return GoalState{}, false, err
	}
	if st.SessionID == "" {
		st.SessionID = sessionID
	}
	return st, true, nil
}

func (s *KVStore) Create(st GoalState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur GoalState
	ok, err := s.kv.Get(goalKey(st.SessionID), &cur)
	if err != nil {
		return err
	}
	if ok && !cur.Status.Terminal() {
		return ErrVersionConflict
	}
	st.Version = 1
	if st.CreatedAt.IsZero() {
		st.CreatedAt = time.Now()
	}
	st.UpdatedAt = time.Now()
	return s.kv.Put(goalKey(st.SessionID), st)
}

func (s *KVStore) CompareAndSwap(st GoalState, expectedVersion int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur GoalState
	ok, err := s.kv.Get(goalKey(st.SessionID), &cur)
	if err != nil {
		return err
	}
	if !ok {
		if expectedVersion != 0 {
			return ErrVersionConflict
		}
		st.Version = 1
	} else {
		if cur.Version != expectedVersion {
			return ErrVersionConflict
		}
		st.Version = expectedVersion + 1
	}
	st.UpdatedAt = time.Now()
	return s.kv.Put(goalKey(st.SessionID), st)
}

func (s *KVStore) ListAll() ([]GoalState, error) {
	keys, err := s.kv.Keys()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]GoalState, 0, len(keys))
	for _, k := range keys {
		if !strings.HasPrefix(k, goalKeyPrefix) {
			continue
		}
		var st GoalState
		ok, err := s.kv.Get(k, &st)
		if err != nil || !ok {
			continue
		}
		if st.Status.Terminal() && st.EndedAt != nil && now.Sub(*st.EndedAt) > tombstoneTTL {
			_ = s.kv.Delete(k)
			continue
		}
		out = append(out, st)
	}
	return out, nil
}

func (s *KVStore) ListActive() ([]GoalState, error) {
	all, err := s.ListAll()
	if err != nil {
		return nil, err
	}
	out := make([]GoalState, 0, len(all))
	for _, st := range all {
		if !st.Status.Terminal() {
			out = append(out, st)
		}
	}
	return out, nil
}

func (s *KVStore) Delete(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kv.Delete(goalKey(sessionID))
}
