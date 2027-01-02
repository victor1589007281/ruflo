package sdag

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOnTurnSettledUnknownSessionFastDrop(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)

	start := time.Now()
	for i := 0; i < 50; i++ {
		m.OnTurnSettled(context.Background(), TurnSettledEvent{
			SessionID: "unrelated-session",
			TurnKey:   "some-other-turn",
			Outcome:   "completed",
		})
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("unknown session OnTurnSettled took too long: %v", elapsed)
	}
	if got := drv.transcriptCallCount(); got != 0 {
		t.Fatalf("RecentTranscript must not be called for unrelated sessions, called %d times", got)
	}
	store.mu.Lock()
	scans := store.listActiveN
	store.mu.Unlock()
	if scans > 1 {
		t.Fatalf("lazy session index rebuild should be throttled, ListActive called %d times", scans)
	}
}

func TestOnTurnSettledKnownNodeFetchesTranscriptAndSettles(t *testing.T) {
	deps, _, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	ctx := context.Background()
	runID := r.RunID

	// Dispatch dev via tool so ActiveTurnKey matches.
	token := m.runToken(runID)
	wp4ForceNodeReady(t, deps.Store.(*wp4Store), runID, "dev")
	_, err := m.InvokeTool(ctx, ToolDispatch, map[string]any{
		"_auth":   map[string]any{"runId": runID, "runToken": token},
		"nodeIds": []any{"dev"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wp4WaitFor(t, 2*time.Second, "node running", func() bool {
		st, _ := m.GetRun(ctx, runID)
		return st.Nodes["dev"].Status == NodeRunning
	})
	st, _ := m.GetRun(ctx, runID)
	turnKey := st.Nodes["dev"].ActiveTurnKey

	drv.mu.Lock()
	drv.bySession["node-sess-dev"] = []TranscriptMessage{
		{Role: "assistant", Content: "older message"},
		{Role: "user", Content: "tool feedback"},
		{Role: "assistant", Content: `done! {"verdict":"PASS"}`},
	}
	drv.mu.Unlock()

	m.OnTurnSettled(ctx, TurnSettledEvent{
		SessionID: "node-sess-dev",
		TurnID:    st.Nodes["dev"].ActiveTurnID,
		TurnKey:   turnKey,
		Outcome:   "completed",
		Tokens:    42,
	})
	wp4WaitFor(t, 3*time.Second, "node settled succeeded with transcript OutputText", func() bool {
		s, _ := m.GetRun(ctx, runID)
		return s.Nodes["dev"].Status == NodeSucceeded && s.Nodes["dev"].LastOutput == `done! {"verdict":"PASS"}`
	})
	if drv.transcriptCallCount() == 0 {
		t.Fatal("expected RecentTranscript called for known node session")
	}
}

func TestOnTurnSettledCoordinatorClearsActiveTurnAndUserMessage(t *testing.T) {
	deps, _, _, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	ctx := context.Background()
	runID := r.RunID

	wp4WaitFor(t, 3*time.Second, "initial coordinator wake active", func() bool {
		st, _ := m.GetRun(ctx, runID)
		return st.Coordinator.ActiveTurnKey != "" && st.Coordinator.PendingOutbox == nil
	})
	st, _ := m.GetRun(ctx, runID)
	wakeTK := st.Coordinator.ActiveTurnKey

	m.OnTurnSettled(ctx, TurnSettledEvent{
		SessionID: "coord-sess-1",
		TurnKey:   wakeTK,
		Outcome:   "completed",
	})
	wp4WaitFor(t, 3*time.Second, "coordinator active turn cleared", func() bool {
		s, _ := m.GetRun(ctx, runID)
		return s.Coordinator.ActiveTurnKey == ""
	})

	// OnUserMessage on run session posts EventUserMessage.
	beforeInbox := len(st.Inbox)
	m.OnUserMessage(ctx, "coord-sess-1")
	wp4WaitFor(t, 2*time.Second, "user message inbox item appended", func() bool {
		s, _ := m.GetRun(ctx, runID)
		if len(s.Inbox) <= beforeInbox {
			return false
		}
		for _, it := range s.Inbox {
			if it.Type == "user.message" {
				return true
			}
		}
		return false
	})
}

func TestRestartRecoveryResendsPendingOutboxAndReconcilesLostTurn(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	ctx := context.Background()

	// Seed a crashed run directly in Store (simulating pre-restart persistence).
	runID := "run-recover1234"
	var spec SessionDagSpec
	if err := json.Unmarshal(wp4SpecJSON(), &spec); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	lostTurnKey := "sdag-node-" + runID + "-dev-1-1"
	seed := DagRunState{
		Version:     0,
		RunID:       runID,
		Spec:        spec,
		SpecVersion: 1,
		Status:      RunRunning,
		CreatedAt:   now.Add(-10 * time.Minute),
		UpdatedAt:   now.Add(-60 * time.Second),
		Coordinator: CoordinatorState{
			SessionID:      "rec-coord-sess",
			ExecutionTrack: "rc",
			Model:          "m-coord",
			RunTokenHash:   "placeholder-hash",
			PendingOutbox: &WakeOutboxItem{
				WakeKey:     "wake:" + runID + ":2",
				TurnKey:     "sdag-wake-recover-fixed-2",
				MessageText: "restart wake " + WakeTokenPlaceholder,
				CreatedAt:   now.Add(-40 * time.Second),
			},
		},
		Nodes: map[string]*NodeState{
			"dev": {
				NodeID:         "dev",
				Status:         NodeRunning,
				Iteration:      1,
				Attempt:        1,
				SessionID:      "rec-dev-sess",
				ExecutionTrack: "rc",
				Model:          "m-work",
				ActiveTurnKey:  lostTurnKey,
				ActiveTurnID:   "lost-tid-1",
				UpdatedAt:      now.Add(-60 * time.Second),
			},
			"rev": {NodeID: "rev", Status: NodePending, Iteration: 1},
		},
		FeedbackIters: map[string]int{},
	}
	if err := store.Create(seed); err != nil {
		t.Fatal(err)
	}

	drv.mu.Lock()
	drv.bySession["rec-dev-sess"] = []TranscriptMessage{{Role: "assistant", Content: "finished before crash"}}
	drv.mu.Unlock()

	// Brand new Manager instance over the same Store -> Start triggers RestoreAll.
	m := wp4NewManager(t, deps, true)

	// 1. PendingOutbox resent with SAME TurnKey, token substituted in delivery only.
	wp4WaitFor(t, 4*time.Second, "pending outbox redelivered and cleared", func() bool {
		cur, _, err := store.Load(runID)
		return err == nil && cur.Coordinator.PendingOutbox == nil &&
			len(drv.sendsForKey("sdag-wake-recover-fixed-2")) >= 1
	})
	// No duplicate concurrent sends for the same outbox item.
	wp4WaitFor(t, 300*time.Millisecond, "settle down", func() bool { return true })
	sends := drv.sendsForKey("sdag-wake-recover-fixed-2")
	if len(sends) != 1 {
		t.Fatalf("expected exactly 1 SendTurn for restored outbox, got %d", len(sends))
	}
	plainToken := m.runToken(runID)
	if !strings.Contains(sends[0].Req.Text, plainToken) || strings.Contains(sends[0].Req.Text, WakeTokenPlaceholder) {
		t.Fatalf("restored wake text must substitute token only at delivery: %q", sends[0].Req.Text)
	}
	rawJSON := store.rawJSON(t, runID)
	if strings.Contains(rawJSON, plainToken) {
		t.Fatal("plaintext token must never be persisted to Store during recovery")
	}

	// 2. Lost running node turn (Inspect TurnRunning=false, UpdatedAt old) synthesized as settled.
	wp4WaitFor(t, 4*time.Second, "lost node turn reconciled to succeeded", func() bool {
		cur, err := m.GetRun(ctx, runID)
		return err == nil && cur.Nodes["dev"].Status == NodeSucceeded &&
			cur.Nodes["dev"].LastOutput == "finished before crash"
	})
}

func TestOnTurnSettledLazyIndexRebuildAfterManagerRestart(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	m1 := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m1)
	ctx := context.Background()
	runID := r.RunID

	// Dispatch dev on m1.
	token := m1.runToken(runID)
	wp4ForceNodeReady(t, store, runID, "dev")
	_, err := m1.InvokeTool(ctx, ToolDispatch, map[string]any{
		"_auth":   map[string]any{"runId": runID, "runToken": token},
		"nodeIds": []any{"dev"},
	})
	if err != nil {
		t.Fatal(err)
	}
	wp4WaitFor(t, 2*time.Second, "node running", func() bool {
		st, _ := m1.GetRun(ctx, runID)
		return st.Nodes["dev"].Status == NodeRunning
	})
	st, _ := m1.GetRun(ctx, runID)
	tk := st.Nodes["dev"].ActiveTurnKey
	m1.Shutdown()

	// Fresh manager m2 with empty sessionToRun index.
	m2 := wp4NewManager(t, deps, false)
	drv.mu.Lock()
	drv.bySession["node-sess-dev"] = []TranscriptMessage{{Role: "assistant", Content: "post restart settle"}}
	drv.mu.Unlock()

	m2.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "node-sess-dev", TurnKey: tk, Outcome: "completed"})
	wp4WaitFor(t, 3*time.Second, "m2 rebuilt session index and settled node", func() bool {
		s, err := m2.GetRun(ctx, runID)
		return err == nil && s.Nodes["dev"].Status == NodeSucceeded && s.Nodes["dev"].LastOutput == "post restart settle"
	})
}

func TestReconcileTimerRearmFromNextRetryAt(t *testing.T) {
	deps, store, _, _, _ := wp4Deps(t)
	var fired atomic.Int32
	base := deps.StepFn
	deps.StepFn = func(st *DagRunState, ev Event) StepResult {
		if ev.Type == EventTimer && ev.Reason == "retry" && ev.NodeID == "rev" {
			fired.Add(1)
		}
		return base(st, ev)
	}
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID

	retryAt := time.Now().Add(50 * time.Millisecond)
	wp4PutNodeState(t, store, runID, func(s *DagRunState) {
		s.Nodes["rev"].Status = NodePending
		s.Nodes["rev"].NextRetryAt = &retryAt
	})
	if err := m.RestoreAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	wp4WaitFor(t, 2*time.Second, "re-armed retry timer fired", func() bool { return fired.Load() >= 1 })
	wp4WaitFor(t, 2*time.Second, "node rev became ready from retry timer", func() bool {
		st, _ := m.GetRun(context.Background(), runID)
		return st.Nodes["rev"].Status == NodeReady
	})
}
