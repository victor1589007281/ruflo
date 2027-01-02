package sdag

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/statestore"
)

const (
	sdagBucket    = "sdags"
	sdagKeyPrefix = "sdag:"
	maxStateBytes = 2 * 1024 * 1024 // 2 MiB hard cap on serialized DagRunState
)

func sdagKey(runID string) string { return sdagKeyPrefix + runID }

var (
	_ Store = (*sdagKVStore)(nil)
	_ Store = (*sdagMemStore)(nil)
)

// NewKVStore returns a Store backed by statestore bucket "sdags" (key "sdag:<runID>").
// An internal mutex serializes Create/CompareAndSwap/Delete sequences so
// optimistic CAS is atomic within the process.
func NewKVStore(ss statestore.StateStore) Store {
	if ss == nil {
		return nil
	}
	return &sdagKVStore{kv: ss.KV(sdagBucket)}
}

type sdagKVStore struct {
	kv statestore.KVStore
	mu sync.Mutex
}

func (s *sdagKVStore) Load(runID string) (DagRunState, bool, error) {
	var st DagRunState
	ok, err := s.kv.Get(sdagKey(runID), &st)
	if err != nil || !ok {
		return DagRunState{}, false, err
	}
	return st, true, nil
}

func (s *sdagKVStore) Create(st DagRunState) error {
	if st.RunID == "" {
		return NewError(400, "invalid_run_id", "runId is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var cur DagRunState
	ok, err := s.kv.Get(sdagKey(st.RunID), &cur)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("%w: run %s already exists", ErrVersionConflict, st.RunID)
	}

	// Create always initializes a fresh aggregate at Version 1.
	st.Version = 1
	now := time.Now().UTC()
	if st.CreatedAt.IsZero() {
		st.CreatedAt = now
	}
	st.UpdatedAt = now
	if err := checkStateSize(st); err != nil {
		return err
	}
	return s.kv.Put(sdagKey(st.RunID), st)
}

func (s *sdagKVStore) CompareAndSwap(st DagRunState, expectedVersion int64) error {
	if st.RunID == "" {
		return NewError(400, "invalid_run_id", "runId is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var cur DagRunState
	ok, err := s.kv.Get(sdagKey(st.RunID), &cur)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, st.RunID)
	}
	if cur.Version != expectedVersion {
		return fmt.Errorf("%w: run %s expected version %d, got %d", ErrVersionConflict, st.RunID, expectedVersion, cur.Version)
	}

	st.Version = expectedVersion + 1
	if st.CreatedAt.IsZero() {
		st.CreatedAt = cur.CreatedAt
	}
	st.UpdatedAt = time.Now().UTC()
	if err := checkStateSize(st); err != nil {
		return err
	}
	return s.kv.Put(sdagKey(st.RunID), st)
}

func (s *sdagKVStore) ListAll() ([]DagRunState, error) {
	keys, err := s.kv.Keys()
	if err != nil {
		return nil, err
	}
	out := make([]DagRunState, 0, len(keys))
	for _, k := range keys {
		if !strings.HasPrefix(k, sdagKeyPrefix) {
			continue
		}
		var st DagRunState
		ok, err := s.kv.Get(k, &st)
		if err != nil || !ok {
			continue
		}
		out = append(out, st)
	}
	sortStates(out)
	return out, nil
}

func (s *sdagKVStore) ListActive() ([]DagRunState, error) {
	all, err := s.ListAll()
	if err != nil {
		return nil, err
	}
	out := make([]DagRunState, 0, len(all))
	for _, st := range all {
		if !st.Status.Terminal() {
			out = append(out, st)
		}
	}
	return out, nil
}

func (s *sdagKVStore) Delete(runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kv.Delete(sdagKey(runID))
}

// NewMemStore returns an in-memory Store with JSON round-trip deep-copy semantics
// on every read and write, plus mutex-serialized CAS identical to NewKVStore.
func NewMemStore() Store {
	return &sdagMemStore{data: map[string][]byte{}}
}

type sdagMemStore struct {
	mu   sync.Mutex
	data map[string][]byte // runID -> JSON
}

func (m *sdagMemStore) Load(runID string) (DagRunState, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.data[runID]
	if !ok {
		return DagRunState{}, false, nil
	}
	st, err := decodeState(raw)
	if err != nil {
		return DagRunState{}, false, err
	}
	return st, true, nil
}

func (m *sdagMemStore) Create(st DagRunState) error {
	if st.RunID == "" {
		return NewError(400, "invalid_run_id", "runId is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[st.RunID]; ok {
		return fmt.Errorf("%w: run %s already exists", ErrVersionConflict, st.RunID)
	}
	st.Version = 1
	now := time.Now().UTC()
	if st.CreatedAt.IsZero() {
		st.CreatedAt = now
	}
	st.UpdatedAt = now
	raw, err := marshalStateChecked(st)
	if err != nil {
		return err
	}
	m.data[st.RunID] = raw
	return nil
}

func (m *sdagMemStore) CompareAndSwap(st DagRunState, expectedVersion int64) error {
	if st.RunID == "" {
		return NewError(400, "invalid_run_id", "runId is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.data[st.RunID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, st.RunID)
	}
	cur, err := decodeState(raw)
	if err != nil {
		return err
	}
	if cur.Version != expectedVersion {
		return fmt.Errorf("%w: run %s expected version %d, got %d", ErrVersionConflict, st.RunID, expectedVersion, cur.Version)
	}
	st.Version = expectedVersion + 1
	if st.CreatedAt.IsZero() {
		st.CreatedAt = cur.CreatedAt
	}
	st.UpdatedAt = time.Now().UTC()
	enc, err := marshalStateChecked(st)
	if err != nil {
		return err
	}
	m.data[st.RunID] = enc
	return nil
}

func (m *sdagMemStore) ListAll() ([]DagRunState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]DagRunState, 0, len(m.data))
	for _, raw := range m.data {
		st, err := decodeState(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	sortStates(out)
	return out, nil
}

func (m *sdagMemStore) ListActive() ([]DagRunState, error) {
	all, err := m.ListAll()
	if err != nil {
		return nil, err
	}
	out := make([]DagRunState, 0, len(all))
	for _, st := range all {
		if !st.Status.Terminal() {
			out = append(out, st)
		}
	}
	return out, nil
}

func (m *sdagMemStore) Delete(runID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, runID)
	return nil
}

func marshalStateChecked(st DagRunState) ([]byte, error) {
	raw, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	if len(raw) >= maxStateBytes {
		return nil, NewError(400, "state_too_large", fmt.Sprintf("serialized state is %d bytes (max < %d)", len(raw), maxStateBytes))
	}
	return raw, nil
}

func checkStateSize(st DagRunState) error {
	_, err := marshalStateChecked(st)
	return err
}

func decodeState(raw []byte) (DagRunState, error) {
	var st DagRunState
	if err := json.Unmarshal(raw, &st); err != nil {
		return DagRunState{}, err
	}
	return st, nil
}

func sortStates(out []DagRunState) {
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].RunID < out[j].RunID
	})
}
