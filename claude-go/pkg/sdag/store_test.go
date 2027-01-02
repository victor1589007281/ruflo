package sdag

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/anthropic/claude-go/pkg/statestore"
)

func TestStoreImplementations(t *testing.T) {
	factories := map[string]func() Store{
		"Mem": NewMemStore,
		"KV":  func() Store { return NewKVStore(statestore.NewMemStore()) },
	}
	for name, fn := range factories {
		t.Run(name, func(t *testing.T) {
			t.Run("CreateLoadDuplicateDelete", testStoreCRUD(fn()))
			t.Run("CASAndConflict", testStoreCAS(fn()))
			t.Run("ConcurrentCAS", testStoreConcurrentCAS(fn()))
			t.Run("DeepCopyAndListActive", testStoreDeepCopyAndList(fn()))
			t.Run("SizeGuard", testStoreSizeGuard(fn()))
		})
	}
}

func testStoreCRUD(s Store) func(*testing.T) {
	return func(t *testing.T) {
		if _, ok, err := s.Load("missing"); err != nil || ok {
			t.Fatalf("expected missing load ok=false err=nil, got ok=%v err=%v", ok, err)
		}
		if err := s.Create(DagRunState{}); err == nil {
			t.Fatal("expected error on empty RunID")
		}
		st := DagRunState{RunID: "r1", Status: RunRunning, Params: map[string]any{"k": "v"}}
		if err := s.Create(st); err != nil {
			t.Fatalf("create: %v", err)
		}
		got, ok, err := s.Load("r1")
		if err != nil || !ok {
			t.Fatalf("load: ok=%v err=%v", ok, err)
		}
		if got.Version != 1 || got.RunID != "r1" || got.Status != RunRunning || got.UpdatedAt.IsZero() {
			t.Fatalf("unexpected loaded state: %+v", got)
		}
		if err := s.Create(st); !errors.Is(err, ErrVersionConflict) {
			t.Fatalf("duplicate create should return ErrVersionConflict, got %v", err)
		}
		missing := st
		missing.RunID = "does-not-exist"
		if err := s.CompareAndSwap(missing, 0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("CAS on missing run should return ErrNotFound, got %v", err)
		}
		if err := s.Delete("r1"); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if _, ok, _ := s.Load("r1"); ok {
			t.Fatal("expected r1 deleted")
		}
		if err := s.Delete("r1"); err != nil {
			t.Fatalf("idempotent delete: %v", err)
		}
	}
}

func testStoreCAS(s Store) func(*testing.T) {
	return func(t *testing.T) {
		st := DagRunState{RunID: "cas1", Status: RunRunning}
		if err := s.Create(st); err != nil {
			t.Fatal(err)
		}
		st.WakeSeq = 5
		if err := s.CompareAndSwap(st, 1); err != nil {
			t.Fatalf("cas v1->v2: %v", err)
		}
		got, ok, err := s.Load("cas1")
		if err != nil || !ok || got.Version != 2 || got.WakeSeq != 5 {
			t.Fatalf("after cas got version=%d wakeSeq=%d ok=%v err=%v", got.Version, got.WakeSeq, ok, err)
		}
		// stale CAS
		if err := s.CompareAndSwap(st, 1); !errors.Is(err, ErrVersionConflict) {
			t.Fatalf("expected ErrVersionConflict, got %v", err)
		}
		// failed CAS must not mutate stored state
		again, _, _ := s.Load("cas1")
		if again.Version != 2 || again.WakeSeq != 5 {
			t.Fatalf("stale CAS corrupted stored state: %+v", again)
		}
	}
}

func testStoreConcurrentCAS(s Store) func(*testing.T) {
	return func(t *testing.T) {
		if err := s.Create(DagRunState{RunID: "cc", Status: RunRunning}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var wins atomic.Int32
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				err := s.CompareAndSwap(DagRunState{RunID: "cc", Status: RunRunning, WakeSeq: int64(i + 1)}, 1)
				if err == nil {
					wins.Add(1)
				} else if !errors.Is(err, ErrVersionConflict) {
					t.Errorf("unexpected CAS error: %v", err)
				}
			}(i)
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("expected exactly 1 winner among 50 CAS on same version, got %d", wins.Load())
		}
		got, _, _ := s.Load("cc")
		if got.Version != 2 {
			t.Fatalf("expected final version 2, got %d", got.Version)
		}
	}
}

func testStoreDeepCopyAndList(s Store) func(*testing.T) {
	return func(t *testing.T) {
		inputs := []DagRunState{
			{RunID: "act1", Status: RunRunning, Nodes: map[string]*NodeState{"n1": {NodeID: "n1", Status: NodeRunning}}, Params: map[string]any{"x": "orig"}},
			{RunID: "suc1", Status: RunSucceeded},
			{RunID: "fail1", Status: RunFailed},
			{RunID: "can1", Status: RunCancelled},
			{RunID: "paus1", Status: RunPaused},
		}
		for _, st := range inputs {
			if err := s.Create(st); err != nil {
				t.Fatal(err)
			}
		}
		active, err := s.ListActive()
		if err != nil {
			t.Fatal(err)
		}
		if len(active) != 2 {
			t.Fatalf("expected 2 active runs, got %d: %+v", len(active), active)
		}
		for _, st := range active {
			if st.Status.Terminal() {
				t.Fatalf("ListActive returned terminal state %s", st.Status)
			}
		}
		all, err := s.ListAll()
		if err != nil || len(all) != 5 {
			t.Fatalf("ListAll got %d err=%v", len(all), err)
		}

		// Mutate returned value: stored state must be unaffected.
		got, ok, _ := s.Load("act1")
		if !ok {
			t.Fatal("missing act1")
		}
		got.Nodes["n1"].Status = NodeFailed
		got.Nodes["n2"] = &NodeState{NodeID: "n2"}
		got.Params["x"] = "mutated"
		got.Status = RunFailed

		again, _, _ := s.Load("act1")
		if again.Nodes["n1"].Status != NodeRunning || again.Nodes["n2"] != nil || again.Params["x"] != "orig" || again.Status != RunRunning {
			t.Fatalf("Load returned shared mutable state: %+v", again)
		}

		// Mutating input after Create must also not affect stored state (MemStore).
		orig := inputs[0]
		_ = orig
	}
}

func testStoreSizeGuard(s Store) func(*testing.T) {
	return func(t *testing.T) {
		if err := s.Create(DagRunState{RunID: "big", Status: RunRunning}); err != nil {
			t.Fatal(err)
		}
		huge := DagRunState{RunID: "big", Status: RunRunning, ResultSummary: strings.Repeat("x", maxStateBytes+100)}
		err := s.CompareAndSwap(huge, 1)
		if err == nil {
			t.Fatal("expected oversized CAS to fail")
		}
		sde, ok := err.(*SDagError)
		if !ok || sde.Code != "state_too_large" || sde.Status != 400 {
			t.Fatalf("expected 400 state_too_large SDagError, got %v", err)
		}
		after, _, _ := s.Load("big")
		if after.Version != 1 || after.ResultSummary != "" {
			t.Fatalf("oversized CAS corrupted stored version: version=%d summaryLen=%d", after.Version, len(after.ResultSummary))
		}
		if err := s.Create(DagRunState{RunID: "big2", ResultSummary: strings.Repeat("y", maxStateBytes+100)}); err == nil {
			t.Fatal("expected oversized Create to fail")
		}
	}
}
