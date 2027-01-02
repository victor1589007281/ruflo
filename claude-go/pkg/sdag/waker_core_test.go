package sdag

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func wp4WaitInitialOutboxDone(t *testing.T, m *Manager, runID string) {
	t.Helper()
	wp4WaitFor(t, 3*time.Second, "initial wake settled before custom test setup", func() bool {
		st, err := m.GetRun(context.Background(), runID)
		return err == nil && st.Coordinator.PendingOutbox == nil
	})
}

func TestWakerPrecheckTurnRunningBlocksAndDeliversLater(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID
	wp4WaitInitialOutboxDone(t, m, runID)
	turnKey := "sdag-wake-" + runID + "-99"

	// Put a fresh outbox in Store directly so we control delivery synchronously.
	st, _, _ := store.Load(runID)
	st.Coordinator.ActiveTurnKey = ""
	st.Coordinator.ActiveTurnID = ""
	st.Coordinator.PendingOutbox = &WakeOutboxItem{
		WakeKey:     "wake:" + runID + ":99",
		TurnKey:     turnKey,
		MessageText: "custom wake " + WakeTokenPlaceholder,
		CreatedAt:   time.Now(),
	}
	if err := store.CompareAndSwap(st, st.Version); err != nil {
		t.Fatal(err)
	}
	drvSendsBefore := len(drv.sendSnapshot())

	// Simulate session already busy with an unrelated turn.
	var busy atomic.Bool
	busy.Store(true)
	drv.setInspect(func(target SessionTarget) SessionInspect {
		if busy.Load() {
			return SessionInspect{TurnRunning: true, RunningTurnKey: "someone-else"}
		}
		return SessionInspect{TurnRunning: false}
	})

	m.deliverWake(context.Background(), runID, turnKey, 0, 0)
	if len(drv.sendSnapshot()) != drvSendsBefore {
		t.Fatal("SendTurn must NOT be called while Inspect.TurnRunning is true")
	}
	// Precheck deferral scheduled a timer (with same TurnKey, not incrementing delivery attempt).
	m.timersMu.Lock()
	_, timerScheduled := m.timers["wake-retry:"+runID+"|"+turnKey]
	m.timersMu.Unlock()
	if !timerScheduled {
		t.Fatal("expected precheck retry timer scheduled")
	}

	// Session becomes idle -> deliverWake delivers with SAME TurnKey and substituted token.
	busy.Store(false)
	m.deliverWake(context.Background(), runID, turnKey, 0, 1)
	calls := drv.sendsForKey(turnKey)
	if len(calls) != 1 {
		t.Fatalf("expected 1 wake SendTurn after idle, got %d", len(calls))
	}
	if !strings.Contains(calls[0].Req.Text, m.runToken(runID)) {
		t.Fatalf("expected plaintext token in wake text, got %q", calls[0].Req.Text)
	}
	cur, _, _ := store.Load(runID)
	if cur.Coordinator.PendingOutbox != nil {
		t.Fatal("PendingOutbox should be cleared after EventTurnSubmitted")
	}
	if cur.Coordinator.ActiveTurnKey != turnKey {
		t.Fatalf("ActiveTurnKey mismatch: %s vs %s", cur.Coordinator.ActiveTurnKey, turnKey)
	}
}

func TestWakerPlanModeAndUserInterruptedPrechecks(t *testing.T) {
	deps, store, drv, audit, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID
	wp4WaitInitialOutboxDone(t, m, runID)

	setupOutbox := func(turnKey string) {
		st, _, _ := store.Load(runID)
		st.Coordinator.PendingOutbox = &WakeOutboxItem{
			WakeKey:     "wk-" + turnKey,
			TurnKey:     turnKey,
			MessageText: "hello " + WakeTokenPlaceholder,
			CreatedAt:   time.Now(),
		}
		if err := store.CompareAndSwap(st, st.Version); err != nil {
			t.Fatal(err)
		}
	}

	// Plan mode: blocked, audit logged, retry scheduled after 20s.
	tkPlan := "sdag-wake-plan-1"
	setupOutbox(tkPlan)
	drv.setInspect(func(target SessionTarget) SessionInspect {
		return SessionInspect{PermMode: "plan"}
	})
	m.deliverWake(context.Background(), runID, tkPlan, 0, 0)
	if len(drv.sendsForKey(tkPlan)) != 0 {
		t.Fatal("SendTurn must not be called in plan mode")
	}
	foundAudit := false
	audit.mu.Lock()
	for _, e := range audit.events {
		if e.Type == "wake_deferred_plan_mode" {
			foundAudit = true
		}
	}
	audit.mu.Unlock()
	if !foundAudit {
		t.Fatal("expected plan mode deferral audit event")
	}

	// UserInterrupted: blocked, retry scheduled after 15s.
	tkInt := "sdag-wake-interrupt-1"
	setupOutbox(tkInt)
	drv.setInspect(func(target SessionTarget) SessionInspect {
		return SessionInspect{UserInterrupted: true}
	})
	m.deliverWake(context.Background(), runID, tkInt, 0, 0)
	if len(drv.sendsForKey(tkInt)) != 0 {
		t.Fatal("SendTurn must not be called after UserInterrupted")
	}
	m.timersMu.Lock()
	_, okInt := m.timers["wake-retry:"+runID+"|"+tkInt]
	m.timersMu.Unlock()
	if !okInt {
		t.Fatal("expected user-interrupt retry timer scheduled")
	}
}

func TestWakerStaleAndPausedGuards(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID
	wp4WaitInitialOutboxDone(t, m, runID)

	// Stale turnKey != current PendingOutbox.TurnKey.
	st, _, _ := store.Load(runID)
	st.Coordinator.PendingOutbox = &WakeOutboxItem{TurnKey: "newer-turn-key", MessageText: "new"}
	if err := store.CompareAndSwap(st, st.Version); err != nil {
		t.Fatal(err)
	}
	m.deliverWake(context.Background(), runID, "old-turn-key", 0, 0)
	if len(drv.sendsForKey("old-turn-key")) != 0 {
		t.Fatal("stale wake must not be delivered")
	}

	// Paused run never delivers wake.
	st, _, _ = store.Load(runID)
	st.Status = RunPaused
	if err := store.CompareAndSwap(st, st.Version); err != nil {
		t.Fatal(err)
	}
	m.deliverWake(context.Background(), runID, "newer-turn-key", 0, 0)
	if len(drv.sendsForKey("newer-turn-key")) != 0 {
		t.Fatal("paused run wake must not be delivered")
	}
}

func TestWakerAlreadyRunningMatchingTurnKeyJustAcks(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID
	wp4WaitInitialOutboxDone(t, m, runID)
	turnKey := "sdag-wake-existing-5"

	st, _, _ := store.Load(runID)
	st.Coordinator.PendingOutbox = &WakeOutboxItem{TurnKey: turnKey, WakeKey: "wk5", MessageText: "msg " + WakeTokenPlaceholder}
	if err := store.CompareAndSwap(st, st.Version); err != nil {
		t.Fatal(err)
	}
	drv.setInspect(func(target SessionTarget) SessionInspect {
		return SessionInspect{TurnRunning: true, RunningTurnKey: turnKey, RunningTurnID: "t-existing"}
	})
	m.deliverWake(context.Background(), runID, turnKey, 0, 0)
	if len(drv.sendsForKey(turnKey)) != 0 {
		t.Fatal("must not resend SendTurn when wake turn is already running with same TurnKey")
	}
	cur, _, _ := store.Load(runID)
	if cur.Coordinator.PendingOutbox != nil || cur.Coordinator.ActiveTurnKey != turnKey {
		t.Fatalf("expected ack to clear outbox and set active turn, got %+v", cur.Coordinator)
	}
}

func TestWakerSendErrorBackoffAndFailureThreshold(t *testing.T) {
	deps, store, drv, audit, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID
	wp4WaitInitialOutboxDone(t, m, runID)
	turnKey := "sdag-wake-err-7"

	st, _, _ := store.Load(runID)
	st.Coordinator.PendingOutbox = &WakeOutboxItem{TurnKey: turnKey, WakeKey: "wke7", MessageText: "hello " + WakeTokenPlaceholder}
	if err := store.CompareAndSwap(st, st.Version); err != nil {
		t.Fatal(err)
	}
	drv.setSendErr(errors.New("network down"))

	// 8 failed delivery attempts (attempt=0..7).
	for i := 0; i < 8; i++ {
		m.deliverWake(context.Background(), runID, turnKey, i, 0)
	}
	// PendingOutbox preserved for retry.
	cur, _, _ := store.Load(runID)
	if cur.Coordinator.PendingOutbox == nil {
		t.Fatal("failed wake delivery must keep PendingOutbox")
	}
	audit.mu.Lock()
	foundFailureLog := false
	for _, e := range audit.events {
		if e.Type == "wake_delivery_failed" {
			foundFailureLog = true
		}
	}
	audit.mu.Unlock()
	if !foundFailureLog {
		t.Fatal("expected wake_delivery_failed audit log after 8 failed attempts")
	}
	// Retry timer scheduled for backoff.
	m.timersMu.Lock()
	_, okT := m.timers["wake-retry:"+runID+"|"+turnKey]
	m.timersMu.Unlock()
	if !okT {
		t.Fatal("expected retry timer after SendTurn failure")
	}
}
