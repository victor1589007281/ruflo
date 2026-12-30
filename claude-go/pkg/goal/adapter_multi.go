package goal

import (
	"context"
	"fmt"
)

var (
	_ RuntimeAdapter      = (*MultiAdapter)(nil)
	_ SessionTurnCanceler = (*MultiAdapter)(nil)
	_ UserNotifier        = (*MultiAdapter)(nil)
	_ PlaneMigrator       = (*MultiAdapter)(nil)
)

// MultiAdapter routes RuntimeAdapter calls to the RC or Bunny plane based on
// req.Plane / the session's execution track.
type MultiAdapter struct {
	RC    RuntimeAdapter
	Bunny RuntimeAdapter
	// PlaneOf resolves a session's execution plane (used by Inspect/Cancel as
	// the adapters do not receive the persisted goal state).
	PlaneOf func(sessionID string) Plane
}

func (m *MultiAdapter) adapterFor(p Plane) RuntimeAdapter {
	if p == PlaneBunny && m.Bunny != nil {
		return m.Bunny
	}
	if m.RC != nil {
		return m.RC
	}
	return m.Bunny
}

func (m *MultiAdapter) Plane() Plane {
	if m.RC != nil {
		return PlaneRC
	}
	return PlaneBunny
}

func (m *MultiAdapter) SubmitGoalTurn(ctx context.Context, req SubmitTurnRequest) (string, error) {
	a := m.adapterFor(req.Plane)
	if a == nil {
		return "", &UpstreamFailure{Kind: FailureKind("admission_failed"), Message: "no runtime adapter for plane"}
	}
	return a.SubmitGoalTurn(ctx, req)
}

func (m *MultiAdapter) CancelGoalTurn(ctx context.Context, turnID string, reason CancelReason) error {
	if m.RC != nil {
		if err := m.RC.CancelGoalTurn(ctx, turnID, reason); err == nil {
			return nil
		}
	}
	if m.Bunny != nil {
		return m.Bunny.CancelGoalTurn(ctx, turnID, reason)
	}
	return nil
}

func (m *MultiAdapter) CancelGoalTurnForSession(ctx context.Context, sessionID, turnID string, reason CancelReason) error {
	a := m.adapterFor(m.plane(sessionID))
	if a == nil {
		return nil
	}
	if sc, ok := a.(SessionTurnCanceler); ok {
		return sc.CancelGoalTurnForSession(ctx, sessionID, turnID, reason)
	}
	return a.CancelGoalTurn(ctx, turnID, reason)
}

func (m *MultiAdapter) plane(sessionID string) Plane {
	if m.PlaneOf != nil {
		if p := m.PlaneOf(sessionID); p == PlaneBunny || p == PlaneRC {
			return p
		}
	}
	return m.Plane()
}

func (m *MultiAdapter) Inspect(ctx context.Context, sessionID string) (SessionSnapshot, error) {
	a := m.adapterFor(m.plane(sessionID))
	if a == nil {
		return SessionSnapshot{}, nil
	}
	snap, err := a.Inspect(ctx, sessionID)
	if err == nil {
		snap.Plane = m.plane(sessionID)
	}
	return snap, err
}

func (m *MultiAdapter) Transcript(ctx context.Context, sessionID string, opts TranscriptOpts) ([]Message, error) {
	a := m.adapterFor(m.plane(sessionID))
	if a == nil {
		return nil, nil
	}
	return a.Transcript(ctx, sessionID, opts)
}

func (m *MultiAdapter) EmitStatus(ctx context.Context, sessionID string, rec StatusRecord) error {
	a := m.adapterFor(m.plane(sessionID))
	if a == nil {
		return nil
	}
	return a.EmitStatus(ctx, sessionID, rec)
}

func (m *MultiAdapter) MigratePlane(ctx context.Context, sessionID string, fromPlane, toPlane Plane, targetWorkerID string) (string, error) {
	// Migration is orchestrated by the SOURCE adapter when it supports it
	// (e.g. Bunny -> RC must call HandoffWorkersToRC on the Bunny side), then
	// fall back to the target adapter (RC -> Bunny binds/creates a worker).
	source := m.adapterFor(fromPlane)
	target := m.adapterFor(toPlane)
	if fromPlane == PlaneRC && toPlane == PlaneBunny {
		if pm, ok := source.(PlaneMigrator); ok {
			if _, err := pm.MigratePlane(ctx, sessionID, fromPlane, toPlane, targetWorkerID); err != nil {
				return "", err
			}
		}
		if pm, ok := target.(PlaneMigrator); ok {
			return pm.MigratePlane(ctx, sessionID, fromPlane, toPlane, targetWorkerID)
		}
		return targetWorkerID, nil
	}
	if pm, ok := source.(PlaneMigrator); ok {
		return pm.MigratePlane(ctx, sessionID, fromPlane, toPlane, targetWorkerID)
	}
	if target == nil {
		return "", fmt.Errorf("goal: no adapter for target plane %s", toPlane)
	}
	if pm, ok := target.(PlaneMigrator); ok {
		return pm.MigratePlane(ctx, sessionID, fromPlane, toPlane, targetWorkerID)
	}
	if toPlane == target.Plane() {
		return targetWorkerID, nil
	}
	return "", fmt.Errorf("goal: adapter for %s cannot migrate", toPlane)
}

// BindWorker delegates binding restoration to the Bunny plane adapter.
func (m *MultiAdapter) BindWorker(sessionID, workerID string) {
	if b, ok := m.Bunny.(interface{ BindWorker(string, string) }); ok {
		b.BindWorker(sessionID, workerID)
	}
}

func (m *MultiAdapter) BoundWorker(sessionID string) string {
	a := m.adapterFor(m.plane(sessionID))
	if b, ok := a.(interface{ BoundWorker(string) string }); ok {
		return b.BoundWorker(sessionID)
	}
	return ""
}

func (m *MultiAdapter) EmitNotice(ctx context.Context, sessionID, text string) error {
	a := m.adapterFor(m.plane(sessionID))
	if n, ok := a.(UserNotifier); ok {
		return n.EmitNotice(ctx, sessionID, text)
	}
	return nil
}
