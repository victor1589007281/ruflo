package goal

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type migAdapter struct {
	*fakeAdapter
	plane      Plane
	mu         sync.Mutex
	migrates   []Plane
	migrateTo  []Plane
	migrateErr error
	workerID   string
}

func newMigAdapter(p Plane) *migAdapter {
	return &migAdapter{fakeAdapter: newFakeAdapter(), plane: p}
}

func (m *migAdapter) Plane() Plane { return m.plane }

func (m *migAdapter) MigratePlane(ctx context.Context, sessionID string, fromPlane, toPlane Plane, targetWorkerID string) (string, error) {
	m.mu.Lock()
	m.migrates = append(m.migrates, fromPlane)
	m.migrateTo = append(m.migrateTo, toPlane)
	err := m.migrateErr
	m.mu.Unlock()
	if err != nil {
		return "", err
	}
	return m.workerID, nil
}

func waitSt(t *testing.T, m *Manager, sid string, pred func(GoalState) bool) GoalState {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st, has, err := m.GetGoal(context.Background(), sid)
		if err == nil && has && pred(st) {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, has, _ := m.GetGoal(context.Background(), sid)
	t.Fatalf("state condition not reached: has=%v st=%+v", has, st)
	return st
}

func TestHandoffMigrateUsesSourceBunnyPlaneAndCommits(t *testing.T) {
	bunny := newMigAdapter(PlaneBunny)
	bunny.workerID = "w-bunny-2"
	rc := newMigAdapter(PlaneRC)
	multi := &MultiAdapter{RC: rc, Bunny: bunny, PlaneOf: func(string) Plane { return PlaneBunny }}
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: multi, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
	defer m.Shutdown()
	ctx := context.Background()
	st, err := m.SetGoal(ctx, "h1", SetGoalInput{Condition: "finish handoff", Plane: PlaneBunny})
	if err != nil || st.Plane != PlaneBunny {
		t.Fatalf("set goal: %+v err=%v", st, err)
	}
	waitTurn(t, bunny.fakeAdapter)
	if _, err := m.Pause(ctx, "h1", "pause for handoff", PauseManual); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Handoff(ctx, "h1", HandoffInput{ToPlane: PlaneRC, DrainTimeout: time.Second}); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	got := waitSt(t, m, "h1", func(s GoalState) bool { return s.PendingHandoff == nil && s.Plane == PlaneRC })
	if got.HandoffError != "" {
		t.Fatalf("unexpected handoff error: %q", got.HandoffError)
	}
	bunny.mu.Lock()
	nBunny := len(bunny.migrates)
	bunny.mu.Unlock()
	rc.mu.Lock()
	nRC := len(rc.migrates)
	rc.mu.Unlock()
	if nBunny != 1 || nRC != 0 {
		t.Fatalf("migration must run on SOURCE bunny once: bunny=%d rc=%d", nBunny, nRC)
	}
	if got.BindingWorkerID != "w-bunny-2" {
		t.Fatalf("worker binding not carried over: %q", got.BindingWorkerID)
	}
}

func TestHandoffMigrateErrorRollsBackToSourcePlane(t *testing.T) {
	bunny := newMigAdapter(PlaneBunny)
	bunny.migrateErr = errors.New("bunny handoff busy")
	rc := newMigAdapter(PlaneRC)
	multi := &MultiAdapter{RC: rc, Bunny: bunny, PlaneOf: func(string) Plane { return PlaneBunny }}
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: multi, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
	defer m.Shutdown()
	ctx := context.Background()
	if _, err := m.SetGoal(ctx, "h2", SetGoalInput{Condition: "finish handoff", Plane: PlaneBunny}); err != nil {
		t.Fatal(err)
	}
	waitTurn(t, bunny.fakeAdapter)
	if _, err := m.Pause(ctx, "h2", "pause", PauseManual); err != nil {
		t.Fatal(err)
	}
	before, _, _ := m.GetGoal(ctx, "h2")
	if _, err := m.Handoff(ctx, "h2", HandoffInput{ToPlane: PlaneRC, DrainTimeout: time.Second}); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	got := waitSt(t, m, "h2", func(s GoalState) bool { return s.PendingHandoff == nil && s.HandoffError != "" })
	if got.Plane != PlaneBunny {
		t.Fatalf("rollback must keep source plane bunny, got %q", got.Plane)
	}
	if got.Epoch <= before.Epoch {
		t.Fatalf("rollback must bump epoch: before=%d after=%d", before.Epoch, got.Epoch)
	}
	if got.ActiveTurnKey != "" {
		t.Fatalf("rollback must clear active turn: %q", got.ActiveTurnKey)
	}
}

type cancelRecorder struct {
	*fakeAdapter
	mu      sync.Mutex
	session []string
	turn    []string
}

func (c *cancelRecorder) CancelGoalTurnForSession(ctx context.Context, sessionID, turnID string, reason CancelReason) error {
	c.mu.Lock()
	c.session = append(c.session, sessionID)
	c.turn = append(c.turn, turnID)
	c.mu.Unlock()
	return nil
}

func TestMultiAdapterCancelUsesSessionTurnCanceler(t *testing.T) {
	rc := &cancelRecorder{fakeAdapter: newFakeAdapter()}
	bunny := newMigAdapter(PlaneBunny)
	multi := &MultiAdapter{RC: rc, Bunny: bunny, PlaneOf: func(string) Plane { return PlaneRC }}
	if err := multi.CancelGoalTurnForSession(context.Background(), "sess-9", "goal:g1:3:e2", CancelUserAbort); err != nil {
		t.Fatal(err)
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.session) != 1 || rc.session[0] != "sess-9" || rc.turn[0] != "goal:g1:3:e2" {
		t.Fatalf("cancel did not pass session and turn key: %+v %+v", rc.session, rc.turn)
	}
}

func TestManagerColdSessionGates(t *testing.T) {
	ctx := context.Background()
	mk := func(gate func(string) (string, string, bool, bool, error)) *Manager {
		return NewManager(ManagerDeps{Store: NewMemStore(), Adapter: newFakeAdapter(), Eval: &fakeEval{}, Config: Config{Controller: "all"}, SessionGate: gate})
	}
	m := mk(func(string) (string, string, bool, bool, error) { return "/x", "", true, false, nil })
	if _, err := m.SetGoal(ctx, "cold1", SetGoalInput{Condition: "c"}); !errors.Is(err, ErrGateUntrusted) {
		t.Fatalf("cold untrusted gate lost: %v", err)
	}
	m.Shutdown()
	m = mk(func(string) (string, string, bool, bool, error) { return "", "plan", false, false, nil })
	if _, err := m.SetGoal(ctx, "cold2", SetGoalInput{Condition: "c"}); !errors.Is(err, ErrPlanMode) {
		t.Fatalf("cold plan gate lost: %v", err)
	}
	m.Shutdown()
	m = mk(func(string) (string, string, bool, bool, error) { return "", "", false, true, nil })
	if _, err := m.SetGoal(ctx, "cold3", SetGoalInput{Condition: "c"}); !errors.Is(err, ErrGateHooksRestricted) {
		t.Fatalf("cold hooks gate lost: %v", err)
	}
	m.Shutdown()
	m = mk(func(string) (string, string, bool, bool, error) { return "", "", false, false, nil })
	if _, err := m.SetGoal(ctx, "cold4", SetGoalInput{Condition: "c"}); err != nil {
		t.Fatalf("cold normal session rejected: %v", err)
	}
	m.Shutdown()
}

type slowMigAdapter struct {
	*migAdapter
	entered chan struct{}
	release chan struct{}
}

func (s *slowMigAdapter) MigratePlane(ctx context.Context, sessionID string, fromPlane, toPlane Plane, targetWorkerID string) (string, error) {
	if fromPlane == PlaneBunny && toPlane == PlaneRC {
		close(s.entered)
		<-s.release
	}
	return s.migAdapter.MigratePlane(ctx, sessionID, fromPlane, toPlane, targetWorkerID)
}

func TestHandoffAbortDuringMigrationCompensatesBack(t *testing.T) {
	bunny := &slowMigAdapter{migAdapter: newMigAdapter(PlaneBunny), entered: make(chan struct{}), release: make(chan struct{})}
	rc := newMigAdapter(PlaneRC)
	multi := &MultiAdapter{RC: rc, Bunny: bunny, PlaneOf: func(string) Plane { return PlaneBunny }}
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: multi, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
	defer m.Shutdown()
	ctx := context.Background()
	if _, err := m.SetGoal(ctx, "h-slow", SetGoalInput{Condition: "c", Plane: PlaneBunny}); err != nil {
		t.Fatal(err)
	}
	waitTurn(t, bunny.fakeAdapter)
	// Pause first puts the goal in paused state; handoff then migrates immediately.
	if _, err := m.Pause(ctx, "h-slow", "p", PauseManual); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Handoff(ctx, "h-slow", HandoffInput{ToPlane: PlaneRC, DrainTimeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bunny.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("migration did not start")
	}
	// Abort handoff (clear) while MigratePlane is blocked.
	if _, err := m.Clear(ctx, "h-slow", nil); err != nil {
		t.Fatalf("clear during migrate: %v", err)
	}
	close(bunny.release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rc.mu.Lock()
		n := len(rc.migrates)
		var from, to Plane
		if len(rc.migrateTo) > 0 {
			from = rc.migrates[len(rc.migrates)-1]
			to = rc.migrateTo[len(rc.migrateTo)-1]
		}
		rc.mu.Unlock()
		if n > 0 {
			if from != PlaneRC || to != PlaneBunny {
				t.Fatalf("compensation went wrong direction: %s -> %s", from, to)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no compensating migration after handoff aborted during MigratePlane")
}
