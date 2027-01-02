package sdag

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func wp4PutNodeState(t *testing.T, store *wp4Store, runID string, mutate func(st *DagRunState)) {
	t.Helper()
	st, ok, err := store.Load(runID)
	if err != nil || !ok {
		t.Fatalf("load run failed: %v", err)
	}
	mutate(&st)
	if err := store.CompareAndSwap(st, st.Version); err != nil {
		t.Fatalf("CAS failed: %v", err)
	}
}

func TestEffectDispatchNodeHappyPathAndStaleGuards(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	ctx := context.Background()
	runID := r.RunID

	// Stale: node not dispatching (still ready).
	wp4ForceNodeReady(t, store, runID, "dev")
	st, _ := m.GetRun(ctx, runID)
	m.executeOneEffect(ctx, st, Effect{
		Type:    EffectDispatchNode,
		NodeID:  "dev",
		TurnKey: "tk-stale-1",
		Prompt:  "stale prompt",
	})
	if len(drv.sendsForKey("tk-stale-1")) != 0 {
		t.Fatal("dispatch effect must not fire when node is not dispatching")
	}

	// Dispatching but ActiveTurnKey changed (superseded).
	wp4PutNodeState(t, store, runID, func(s *DagRunState) {
		s.Nodes["dev"].Status = NodeDispatching
		s.Nodes["dev"].ActiveTurnKey = "tk-current"
		s.Nodes["dev"].Attempt = 1
	})
	st, _ = m.GetRun(ctx, runID)
	m.executeOneEffect(ctx, st, Effect{
		Type:    EffectDispatchNode,
		NodeID:  "dev",
		TurnKey: "tk-old-changed",
		Prompt:  "stale",
	})
	if len(drv.sendsForKey("tk-old-changed")) != 0 {
		t.Fatal("dispatch effect must not fire when ActiveTurnKey mismatches")
	}

	// Valid effect -> SendTurn with Source=sdag and IdemKey == ActiveTurnKey, then EventTurnSubmitted.
	eff := Effect{
		Type:         EffectDispatchNode,
		NodeID:       "dev",
		TurnKey:      "tk-current",
		Prompt:       "do the work",
		MaxRunTokens: 5000,
		TimeoutMs:    120000,
	}
	m.executeOneEffect(ctx, st, eff)
	calls := drv.sendsForKey("tk-current")
	if len(calls) != 1 {
		t.Fatalf("expected 1 SendTurn for tk-current, got %d", len(calls))
	}
	req := calls[0].Req
	if req.Source != "sdag" || req.IdemKey != "tk-current" || req.Text != "do the work" || req.Delivery != "next_turn" {
		t.Fatalf("unexpected TurnRequest: %+v", req)
	}
	if req.Budget == nil || req.Budget.MaxTokens != 5000 || req.Budget.WallTimeoutSec != 120 {
		t.Fatalf("budget not mapped correctly: %+v", req.Budget)
	}
	wp4WaitFor(t, 2*time.Second, "node running with worker/cwd recorded", func() bool {
		s, _ := m.GetRun(ctx, runID)
		return s.Nodes["dev"].Status == NodeRunning &&
			s.Nodes["dev"].ActiveTurnKey == "tk-current" &&
			s.Nodes["dev"].ActiveTurnID != ""
	})

	// Paused run: new dispatch effect skipped.
	_, _ = m.PauseRun(ctx, runID)
	wp4PutNodeState(t, store, runID, func(s *DagRunState) {
		s.Nodes["rev"].Status = NodeDispatching
		s.Nodes["rev"].ActiveTurnKey = "tk-rev-paused"
		s.Nodes["rev"].SessionID = "node-sess-rev"
	})
	st, _ = m.GetRun(ctx, runID)
	m.executeOneEffect(ctx, st, Effect{Type: EffectDispatchNode, NodeID: "rev", TurnKey: "tk-rev-paused", Prompt: "x"})
	if len(drv.sendsForKey("tk-rev-paused")) != 0 {
		t.Fatal("dispatch on paused run must be skipped")
	}
}

func TestNodeDispatchBusyPrecheckAndExhaustion(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID

	wp4PutNodeState(t, store, runID, func(s *DagRunState) {
		s.Nodes["dev"].Status = NodeDispatching
		s.Nodes["dev"].ActiveTurnKey = "tk-busy-node"
		s.Nodes["dev"].Attempt = 1
	})
	st, _ := m.GetRun(context.Background(), runID)
	eff := Effect{Type: EffectDispatchNode, NodeID: "dev", TurnKey: "tk-busy-node", Prompt: "p"}
	drv.setInspect(func(target SessionTarget) SessionInspect {
		return SessionInspect{TurnRunning: true}
	})
	m.executeOneEffect(context.Background(), st, eff)
	if len(drv.sendsForKey("tk-busy-node")) != 0 {
		t.Fatal("busy node session must not receive SendTurn")
	}
	m.timersMu.Lock()
	_, scheduled := m.timers["node-retry:"+runID+"|tk-busy-node"]
	m.timersMu.Unlock()
	if !scheduled {
		t.Fatal("expected busy retry timer scheduled")
	}

	// Exhausted retries (retryNo=12) -> posts EventTurnSubmitted with Error.
	m.deliverNodeTurn(context.Background(), runID, eff, 12)
	wp4WaitFor(t, 2*time.Second, "busy timeout failure applied", func() bool {
		s, _ := m.GetRun(context.Background(), runID)
		return s.Nodes["dev"].Status == NodeFailed && strings.Contains(s.Nodes["dev"].LastError, "busy timeout")
	})
}

func TestLazyNodeProvisioningDuringDispatch(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	deps.ProvisionSession = func(ctx context.Context, req ProvisionRequest) (ResolvedSession, error) {
		if req.NodeID != "dev" {
			t.Errorf("unexpected provision NodeID: %s", req.NodeID)
		}
		return ResolvedSession{SessionID: "lazy-dev-session", ExecutionTrack: "rc", WorkerID: "lw1"}, nil
	}
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID

	wp4PutNodeState(t, store, runID, func(s *DagRunState) {
		s.Nodes["dev"].SessionID = "" // force lazy provision
		s.Nodes["dev"].Status = NodeDispatching
		s.Nodes["dev"].ActiveTurnKey = "tk-lazy-1"
		s.Nodes["dev"].Attempt = 1
	})
	eff := Effect{Type: EffectDispatchNode, NodeID: "dev", TurnKey: "tk-lazy-1", Prompt: "lazy go"}
	m.deliverNodeTurn(context.Background(), runID, eff, 0)

	calls := drv.sendsForKey("tk-lazy-1")
	if len(calls) != 1 || calls[0].Target.SessionID != "lazy-dev-session" {
		t.Fatalf("expected SendTurn to lazily provisioned session, got %+v", calls)
	}
	cur, _ := m.GetRun(context.Background(), runID)
	if cur.Nodes["dev"].SessionID != "lazy-dev-session" {
		t.Fatalf("provisioned session not persisted on node: %+v", cur.Nodes["dev"])
	}
}

func TestEffectRunGatesAndInterrupt(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	gr := &wp4GateRunner{pass: false}
	deps.GateRunner = gr
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	ctx := context.Background()
	runID := r.RunID

	wp4PutNodeState(t, store, runID, func(s *DagRunState) {
		s.Nodes["dev"].Status = NodeVerifying
		s.Nodes["dev"].GateRunSeq = 3
		s.Nodes["dev"].ResolvedCwd = "/tmp/resolved-dev"
	})
	st, _ := m.GetRun(ctx, runID)
	eff := Effect{
		Type:       EffectRunGates,
		NodeID:     "dev",
		Iteration:  1,
		Attempt:    1,
		GateRunSeq: 3,
		Gates:      []GateSpec{{ID: "unit", Command: "go test ./...", MustPass: nil}},
	}
	m.executeOneEffect(ctx, st, eff)

	wp4WaitFor(t, 2*time.Second, "gate results applied", func() bool {
		s, _ := m.GetRun(ctx, runID)
		return s.Nodes["dev"].Status == NodeFailed && len(s.Nodes["dev"].GateResults) == 1
	})
	gr.mu.Lock()
	if len(gr.calls) != 1 || gr.calls[0].Cwd != "/tmp/resolved-dev" || gr.calls[0].RunID != runID {
		t.Fatalf("unexpected RunGatesRequest: %+v", gr.calls)
	}
	gr.mu.Unlock()

	// Interrupt effect -> Driver.Interrupt called.
	st, _ = m.GetRun(ctx, runID)
	wp4PutNodeState(t, store, runID, func(s *DagRunState) {
		s.Nodes["rev"].ActiveTurnKey = "tk-int-1"
		s.Nodes["rev"].ActiveTurnID = "tid-int-1"
		s.Nodes["rev"].SessionID = "node-sess-rev"
	})
	m.executeOneEffect(ctx, st, Effect{Type: EffectInterruptNode, NodeID: "rev", Reason: "cancel"})
	drv.mu.Lock()
	foundInt := false
	for _, in := range drv.interrupts {
		if strings.HasPrefix(in, "node-sess-rev:") {
			foundInt = true
		}
	}
	drv.mu.Unlock()
	if !foundInt {
		t.Fatalf("expected Interrupt on node-sess-rev, got %v", drv.interrupts)
	}
}

func TestEffectScheduleTimerDedupAndFiring(t *testing.T) {
	deps, _, _, _, _ := wp4Deps(t)
	var timerEvents atomic.Int32
	base := deps.StepFn
	deps.StepFn = func(st *DagRunState, ev Event) StepResult {
		if ev.Type == EventTimer {
			timerEvents.Add(1)
		}
		return base(st, ev)
	}
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID

	// Two timers with same (runID, timerKey, kind): first cancelled by second.
	m.executeOneEffect(context.Background(), &DagRunState{RunID: runID}, Effect{
		Type: EffectScheduleTimer, TimerKey: "debounce-1", TimerKind: "wake_debounce", DelayMs: 30,
	})
	m.executeOneEffect(context.Background(), &DagRunState{RunID: runID}, Effect{
		Type: EffectScheduleTimer, TimerKey: "debounce-1", TimerKind: "wake_debounce", DelayMs: 80,
	})
	time.Sleep(250 * time.Millisecond)
	if got := timerEvents.Load(); got != 1 {
		t.Fatalf("expected deduplicated timer to fire once, got %d", got)
	}
}

func TestEffectProvisionSessionForNode(t *testing.T) {
	deps, _, _, _, _ := wp4Deps(t)
	deps.ProvisionSession = func(ctx context.Context, req ProvisionRequest) (ResolvedSession, error) {
		return ResolvedSession{SessionID: "prov-node-xyz", ExecutionTrack: "bunny", WorkerID: "bw1"}, nil
	}
	m := wp4NewManager(t, deps, false)
	r := wp4StartBasicRun(t, m)
	runID := r.RunID

	m.executeOneEffect(context.Background(), &DagRunState{RunID: runID, SpecVersion: 1}, Effect{
		Type: EffectProvisionSession, NodeID: "dev", SpecVersion: 1,
	})
	wp4WaitFor(t, 2*time.Second, "provisioned session bound to node", func() bool {
		st, _ := m.GetRun(context.Background(), runID)
		return st.Nodes["dev"].SessionID == "prov-node-xyz" && st.Nodes["dev"].ExecutionTrack == "bunny"
	})
}
