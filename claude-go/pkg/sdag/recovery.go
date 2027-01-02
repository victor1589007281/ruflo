package sdag

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// RestoreAll restores all non-terminal runs from Store into actors, rebuilds the
// session index, re-arms persisted retry timers, re-attempts pending wakes and
// reconciles active turns whose settlement hook was lost during downtime.
func (m *Manager) RestoreAll(ctx context.Context) error {
	states, err := m.deps.Store.ListActive()
	if err != nil {
		return err
	}
	for i := range states {
		st := states[i]
		if st.Status.Terminal() {
			continue
		}
		m.updateSessionIndex(&st)
		if m.getOrStartActor(st.RunID) == nil {
			continue
		}
		runID := st.RunID
		m.goBackground(func(bctx context.Context) {
			m.restoreRun(bctx, runID)
		})
	}
	return nil
}

func (m *Manager) restoreRun(ctx context.Context, runID string) {
	st, ok, err := m.deps.Store.Load(runID)
	if err != nil || !ok || st.Status.Terminal() {
		return
	}
	m.updateSessionIndex(&st)

	a := m.getOrStartActor(runID)
	if a == nil {
		return
	}
	// Give Step a chance to react to EventRestored (it may re-emit wake/timer effects).
	actx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, _, rerr := a.call(actx, Event{
		ID:   fmt.Sprintf("restored:%s:%d", runID, m.now().UnixNano()),
		Type: EventRestored,
		At:   m.now(),
	})
	cancel()
	if rerr != nil && !errors.Is(rerr, context.Canceled) {
		m.logf("sdag: EventRestored failed runID=%s err=%v", runID, rerr)
	}

	// Actor-level recovery independent of Step's EventRestored handling.
	m.reconcileRun(ctx, runID, 20*time.Second)
}

// reconcileRun runs recovery invariants on one run.
// minTurnIdleAge guards against settling a turn that was just submitted and whose
// runner has not flipped TurnRunning=true yet.
func (m *Manager) reconcileRun(ctx context.Context, runID string, minTurnIdleAge time.Duration) {
	st, ok, err := m.deps.Store.Load(runID)
	if err != nil || !ok || st.Status.Terminal() {
		return
	}

	// 1. Persisted pending outbox: redeliver with the SAME TurnKey/WakeKey.
	// inflightWakes dedups against a concurrent EffectDeliverCoordinatorWake.
	if st.Status == RunRunning && st.Coordinator.PendingOutbox != nil {
		m.deliverWake(ctx, runID, st.Coordinator.PendingOutbox.TurnKey, 0, 0)
	}

	// 2. Persisted retry timers on nodes.
	for _, ns := range st.Nodes {
		if ns == nil || ns.NextRetryAt == nil {
			continue
		}
		delay := time.Until(*ns.NextRetryAt)
		if delay < 0 {
			delay = 0
		}
		m.scheduleEffectTimer(runID, Effect{
			Type:      EffectScheduleTimer,
			NodeID:    ns.NodeID,
			TimerKey:  ns.NodeID,
			TimerKind: "retry",
			DelayMs:   delay.Milliseconds(),
		})
	}

	// 3. Coordinator wake turn lost while process was down.
	now := m.now()
	if st.Status == RunRunning && st.Coordinator.ActiveTurnKey != "" {
		ref := st.UpdatedAt
		if st.Coordinator.BusySince != nil {
			ref = *st.Coordinator.BusySince
		}
		if now.Sub(ref) >= minTurnIdleAge {
			coord := st.Coordinator
			target := SessionTarget{
				SessionID:      coord.SessionID,
				ExecutionTrack: coord.ExecutionTrack,
				WorkerID:       coord.WorkerID,
				Cwd:            coord.Cwd,
				Model:          coord.Model,
				PermMode:       coord.PermMode,
			}
			m.reconcileIdleTurn(ctx, runID, "", target, coord.ActiveTurnID, coord.ActiveTurnKey)
		}
	}

	// 4. Node turns still marked running/dispatching/verifying whose turn died.
	if st.Status == RunRunning || st.Status == RunPaused {
		for _, ns := range st.Nodes {
			if ns == nil || ns.ActiveTurnKey == "" {
				continue
			}
			if ns.Status != NodeRunning && ns.Status != NodeDispatching && ns.Status != NodeVerifying {
				continue
			}
			ref := ns.UpdatedAt
			if ref.IsZero() {
				ref = st.UpdatedAt
			}
			if now.Sub(ref) < minTurnIdleAge {
				continue
			}
			target := sdagTargetFromNode(SessionTarget{}, ns)
			m.reconcileIdleTurn(ctx, runID, ns.NodeID, target, ns.ActiveTurnID, ns.ActiveTurnKey)
		}
	}
}

func (m *Manager) reconcileIdleTurn(ctx context.Context, runID, nodeID string, target SessionTarget, turnID, turnKey string) {
	if m.deps.Driver == nil {
		return
	}
	ictx, cancel := context.WithTimeout(ctx, 5*time.Second)
	insp, ierr := m.deps.Driver.Inspect(ictx, target)
	cancel()
	if ierr != nil || insp.TurnRunning {
		return
	}
	// Re-check state before settling so we don't race a concurrently applied hook.
	cur, ok, lerr := m.deps.Store.Load(runID)
	if lerr != nil || !ok || cur.Status.Terminal() {
		return
	}
	if nodeID == "" {
		if cur.Coordinator.ActiveTurnKey != turnKey {
			return
		}
	} else {
		ns := cur.Nodes[nodeID]
		if ns == nil || ns.ActiveTurnKey != turnKey {
			return
		}
	}

	text := ""
	tctx, tcancel := context.WithTimeout(ctx, 5*time.Second)
	msgs, terr := m.deps.Driver.RecentTranscript(tctx, target, 5)
	tcancel()
	if terr == nil {
		text = extractTailText(msgs, 64*1024)
	}

	a := m.getOrStartActor(runID)
	if a == nil {
		return
	}
	a.send(ctx, Event{
		ID:         fmt.Sprintf("reconcile-turn:%s:%s", runID, turnKey),
		Type:       EventTurnSettled,
		At:         m.now(),
		SessionID:  target.SessionID,
		WorkerID:   target.WorkerID,
		TurnID:     turnID,
		TurnKey:    turnKey,
		Outcome:    "completed",
		Status:     "completed",
		NodeID:     nodeID,
		OutputText: text,
		Reason:     "reconcile_lost_turn",
	}, 5*time.Second)
}

func (m *Manager) reconcileLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			states, err := m.deps.Store.ListActive()
			if err != nil {
				m.logf("sdag: periodic ListActive failed: %v", err)
				continue
			}
			for i := range states {
				st := states[i]
				if st.Status.Terminal() {
					continue
				}
				m.updateSessionIndex(&st)
				if m.getOrStartActor(st.RunID) == nil {
					continue
				}
				runID := st.RunID
				m.goBackground(func(bctx context.Context) {
					// Actor-level reconcile only writes via CAS on real state changes.
					m.reconcileRun(bctx, runID, 20*time.Second)
				})
			}
		}
	}
}
