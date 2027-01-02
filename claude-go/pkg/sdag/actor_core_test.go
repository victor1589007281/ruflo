package sdag

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestActorCASConflictRetryAndPersistentConflict(t *testing.T) {
	deps, store, _, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	ctx := context.Background()

	// Seed run directly in Store (no background EventStarted wake effects racing CAS).
	var spec SessionDagSpec
	_ = json.Unmarshal(wp4SpecJSON(), &spec)
	seed := DagRunState{
		RunID:   "run-castest",
		Spec:    spec,
		Status:  RunRunning,
		Nodes:   map[string]*NodeState{},
		Version: 0,
	}
	if err := store.Create(seed); err != nil {
		t.Fatal(err)
	}
	runID := seed.RunID
	stBefore, _ := m.GetRun(ctx, runID)
	vBefore := stBefore.Version

	// 2 conflicts then success (actor retries up to 3 times).
	store.mu.Lock()
	store.conflictTimes = 2
	store.mu.Unlock()

	st, err := m.PauseRun(ctx, runID)
	if err != nil || st.Status != RunPaused {
		t.Fatalf("expected pause to succeed after CAS retries, got %+v err=%v", st, err)
	}
	stAfter, _ := m.GetRun(ctx, runID)
	// 2 injected external writes bumped stored Version twice; our CAS lands once on top.
	if stAfter.Version != vBefore+3 {
		t.Fatalf("expected one committed version bump after 2 external bumps, got %d -> %d", vBefore, stAfter.Version)
	}

	// Exhaust conflicts -> error returned.
	store.mu.Lock()
	store.conflictTimes = 5
	store.mu.Unlock()
	_, err = m.ResumeRun(ctx, runID)
	if err == nil {
		t.Fatal("expected error when CAS conflicts persist beyond retry limit")
	}
	store.mu.Lock()
	store.conflictTimes = 0
	store.mu.Unlock()
}

func TestActorStepPanicAndErrorDoNotKillActor(t *testing.T) {
	deps, store, _, _, _ := wp4Deps(t)
	var calls atomic.Int32
	baseStep := deps.StepFn
	deps.StepFn = func(st *DagRunState, ev Event) StepResult {
		calls.Add(1)
		if ev.Reason == "panic-please" {
			panic("boom in step")
		}
		return baseStep(st, ev)
	}
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	a := m.getOrStartActor(r.RunID)
	wp4WaitInitialOutboxDone(t, m, r.RunID)

	vBefore, _, _ := store.Load(r.RunID)
	_, _, err := a.call(context.Background(), Event{Type: EventToolAction, Reason: "panic-please", At: time.Now()})
	if err == nil || !strings.Contains(err.Error(), "StepFn panic") {
		t.Fatalf("expected panic converted to error, got %v", err)
	}
	vAfter, _, _ := store.Load(r.RunID)
	if vAfter.Version != vBefore.Version {
		t.Fatalf("panic in Step must not CAS state: %d -> %d", vBefore.Version, vAfter.Version)
	}

	// Actor still alive and processes subsequent messages.
	st, err := m.PauseRun(context.Background(), r.RunID)
	if err != nil || st.Status != RunPaused {
		t.Fatalf("actor died after Step panic: %+v %v", st, err)
	}
	if calls.Load() < 3 {
		t.Fatalf("expected multiple StepFn invocations, got %d", calls.Load())
	}
}

func TestActorStepErrAndSkipSkipCAS(t *testing.T) {
	deps, store, _, _, _ := wp4Deps(t)
	wantErr := NewError(409, "turn_already_active", "busy")
	deps.StepFn = func(st *DagRunState, ev Event) StepResult {
		if ev.Type == EventPause {
			return StepResult{Err: wantErr}
		}
		return StepResult{Next: st, Skip: true, Reply: map[string]any{"cached": true}}
	}
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	vBefore, _, _ := store.Load(r.RunID)

	_, err := m.PauseRun(context.Background(), r.RunID)
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected wantErr, got %v", err)
	}

	// InvokeTool returns cached reply on Skip without CAS.
	res, err := m.InvokeTool(context.Background(), ToolCheckpoint, map[string]any{
		"_auth": map[string]any{"runId": r.RunID, "runToken": m.runToken(r.RunID)},
	})
	if err != nil {
		t.Fatalf("InvokeTool failed: %v", err)
	}
	if res.(map[string]any)["cached"] != true {
		t.Fatalf("expected Skip Reply to be returned, got %+v", res)
	}
	vAfter, _, _ := store.Load(r.RunID)
	if vAfter.Version != vBefore.Version {
		t.Fatalf("expected no version change on Skip/Err, got %d -> %d", vBefore.Version, vAfter.Version)
	}
}

func TestActorDefensiveOutboxClearWhenStepLeavesIt(t *testing.T) {
	deps, _, drv, _, _ := wp4Deps(t)
	// Step leaves PendingOutbox set even after EventTurnSubmitted.
	deps.StepFn = wp4Step(wp4StepOptions{leaveOutboxOnSubmit: true})
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)

	wp4WaitFor(t, 3*time.Second, "defensive outbox clear", func() bool {
		st, err := m.GetRun(context.Background(), r.RunID)
		return err == nil && st.Coordinator.PendingOutbox == nil &&
			st.Coordinator.ActiveTurnKey == "sdag-wake-"+r.RunID+"-1" && len(drv.sendSnapshot()) == 1
	})
	// Extra 50ms to confirm no second SendTurn is triggered.
	time.Sleep(60 * time.Millisecond)
	if got := len(drv.sendSnapshot()); got != 1 {
		t.Fatalf("expected 1 SendTurn, got %d", got)
	}
}

func TestAuditProjectionAttemptsDecisionsAndUniqueEventIDs(t *testing.T) {
	deps, store, drv, audit, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	ctx := context.Background()
	runID := r.RunID
	token := m.runToken(runID)
	auth := map[string]any{"runId": runID, "runToken": token}

	wp4ForceNodeReady(t, store, runID, "dev")
	_, err := m.InvokeTool(ctx, ToolDispatch, map[string]any{
		"_auth":   auth,
		"nodeIds": []any{"dev"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wp4WaitFor(t, 3*time.Second, "node running", func() bool {
		st, _ := m.GetRun(ctx, runID)
		return st.Nodes["dev"].Status == NodeRunning
	})
	st, _ := m.GetRun(ctx, runID)
	tk := st.Nodes["dev"].ActiveTurnKey
	drv.mu.Lock()
	drv.bySession["node-sess-dev"] = []TranscriptMessage{{Role: "assistant", Content: "implemented feature"}}
	drv.mu.Unlock()

	m.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "node-sess-dev", TurnKey: tk, Outcome: "completed", Tokens: 123})
	wp4WaitFor(t, 3*time.Second, "node succeeded", func() bool {
		st, _ := m.GetRun(ctx, runID)
		return st.Nodes["dev"].Status == NodeSucceeded
	})

	// Open decision -> audit UpsertDecision.
	_, err = m.InvokeTool(ctx, ToolRequestDecision, map[string]any{"_auth": auth, "question": "q?"})
	if err != nil {
		t.Fatal(err)
	}

	audit.mu.Lock()
	defer audit.mu.Unlock()
	ids := map[string]bool{}
	for _, e := range audit.events {
		if ids[e.EventID] {
			t.Fatalf("duplicate audit EventID: %s", e.EventID)
		}
		ids[e.EventID] = true
	}
	if len(audit.attempts) == 0 || audit.attempts[0].Attempt != 1 || audit.attempts[0].Status != "submitted" {
		t.Fatalf("expected attempt row status=submitted attempt=1, got %+v", audit.attempts)
	}
	foundUpdate := false
	for _, u := range audit.updates {
		if strings.HasSuffix(u, ":completed") {
			foundUpdate = true
		}
	}
	if !foundUpdate {
		t.Fatalf("expected UpdateAttemptStatus completed, got %v", audit.updates)
	}
	if len(audit.decisions) == 0 || audit.decisions[0].Question != "q?" {
		t.Fatalf("expected UpsertDecision recorded, got %+v", audit.decisions)
	}
}

func TestNoGlobalHookSettersInNonTestSources(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		// Check function-call spellings split so this test file's own literals
		// are irrelevant and non-test sources cannot sneak the calls in comments.
		for _, call := range []string{"SetTurn" + "SettledHook(", "SetTurn" + "Hooks("} {
			if strings.Contains(src, call) {
				t.Fatalf("forbidden global hook setter call %s in %s", call, f)
			}
		}
		checked++
	}
	if checked < 6 {
		t.Fatalf("expected to scan at least 6 non-test files, scanned %d (cwd wrong?)", checked)
	}
}
