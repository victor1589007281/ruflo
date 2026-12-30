package goal

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// PlaneMigrator is an optional RuntimeAdapter capability: it moves execution
// between RC and Bunny planes (worker handoff / worker creation) during a goal
// handoff. It returns the new BindingWorkerID (empty for RC).
type PlaneMigrator interface {
	MigratePlane(ctx context.Context, sessionID string, fromPlane, toPlane Plane, targetWorkerID string) (bindingWorkerID string, err error)
}

// HandoffInput is the REST POST /goal/handoff payload.
type HandoffInput struct {
	ToPlane        Plane
	DrainTimeout   time.Duration
	TargetWorkerID string
	IdempotencyKey string
}

// Handoff starts a two-phase goal handoff (P0–P7, §7). The goal identity
// (GoalID/Condition/Progress) never moves: only Plane and BindingWorkerID
// change after the old plane's turn has drained/cancelled.
func (m *Manager) Handoff(ctx context.Context, sid string, in HandoffInput) (GoalState, error) {
	if in.ToPlane != PlaneRC && in.ToPlane != PlaneBunny {
		return GoalState{}, fmt.Errorf("goal: invalid toPlane %q", in.ToPlane)
	}
	a, ok, err := m.getActor(sid, false)
	if err != nil {
		return GoalState{}, err
	}
	if !ok {
		st, has, lerr := m.store.Load(sid)
		if lerr != nil || !has || st.Status.Terminal() {
			return GoalState{}, fmt.Errorf("goal: no active goal to hand off")
		}
		a, _, err = m.getActor(sid, true)
		if err != nil {
			return GoalState{}, err
		}
	}
	st, _ := a.snapshot()
	if st.GoalID == "" || st.Status.Terminal() {
		return st, fmt.Errorf("goal: no active goal to hand off")
	}
	if st.PendingHandoff != nil {
		if in.IdempotencyKey != "" && in.IdempotencyKey == st.PendingHandoff.HandoffID {
			return st, nil
		}
		return st, ErrHandoffInProgress
	}
	if st.Plane == in.ToPlane {
		return st, fmt.Errorf("goal: goal is already on plane %s", in.ToPlane)
	}
	ev := Event{
		Type:         EventStartHandoff,
		Now:          m.now(),
		ToPlane:      in.ToPlane,
		DrainTimeout: in.DrainTimeout,
		WorkerID:     in.TargetWorkerID,
		HandoffPhase: in.IdempotencyKey,
	}
	return a.call(ctx, ev)
}

// runHandoffMigrate executes P3–P5 after the old plane has drained.
func (m *Manager) runHandoffMigrate(a *actor, toPlane Plane, epoch int64) {
	st, has := a.snapshot()
	if !has || st.PendingHandoff == nil {
		return
	}
	plan := *st.PendingHandoff
	migCtx, migCancel := context.WithTimeout(context.Background(), 30*time.Second)
	newWorkerID := plan.TargetWorkerID
	var mErr error
	if pm, ok := m.adapter.(PlaneMigrator); ok {
		var wid string
		wid, mErr = pm.MigratePlane(migCtx, a.sid, plan.FromPlane, toPlane, plan.TargetWorkerID)
		if mErr == nil {
			newWorkerID = wid
		}
	} else if m.adapter != nil && m.adapter.Plane() != toPlane {
		mErr = fmt.Errorf("goal: adapter %s cannot migrate to plane %s", m.adapter.Plane(), toPlane)
	}
	migCancel()
	// Commit/rollback/compensation always use a fresh context: the migration
	// timeout must never leave PendingHandoff stuck in KV.
	callCtx, callCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer callCancel()
	if mErr != nil {
		_, _ = a.call(callCtx, Event{Type: EventHandoffRollback, Now: m.now(), Reason: mErr.Error()})
		return
	}
	after, err := a.call(callCtx, Event{Type: EventHandoffCommit, Now: m.now(), ToPlane: toPlane, WorkerID: newWorkerID, Epoch: epoch})
	if err != nil {
		_, _ = a.call(callCtx, Event{Type: EventHandoffRollback, Now: m.now(), Reason: err.Error()})
		return
	}
	if after.PendingHandoff == nil || after.Plane != toPlane {
		// Pause/clear aborted the handoff while MigratePlane was in flight: the
		// underlying session has already moved, so compensate back to the source plane.
		m.logf("goal: handoff aborted during migration sid=%s -> compensating back to %s", a.sid, plan.FromPlane)
		if pm, ok := m.adapter.(PlaneMigrator); ok {
			var cerr error
			for attempt := 0; attempt < 2; attempt++ {
				cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
				_, cerr = pm.MigratePlane(cctx, a.sid, toPlane, plan.FromPlane, plan.FromWorkerID)
				ccancel()
				if cerr == nil {
					break
				}
			}
			if cerr != nil {
				m.logf("goal: handoff compensation failed sid=%s: %v", a.sid, cerr)
				_, _ = a.call(callCtx, Event{Type: EventHandoffRollback, Now: m.now(), Reason: "handoff compensation failed: " + cerr.Error()})
			}
		}
		return
	}
	if _, err := a.call(callCtx, Event{Type: EventHandoffComplete, Now: m.now()}); err != nil {
		m.logf("goal: handoff complete failed sid=%s: %v", a.sid, err)
	}
}

var errNoAdapter = errors.New("goal: adapter not configured")
