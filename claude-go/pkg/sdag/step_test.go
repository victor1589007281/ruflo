package sdag

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var stepTestT0 = time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

func stepBaseSpec() SessionDagSpec {
	return SessionDagSpec{
		Name:        "base-dag",
		Coordinator: CoordinatorSpec{Model: "m-coord", ExecutionTrack: "bunny"},
		Defaults:    DefaultsSpec{ExecutionTrack: "bunny", Cwd: "/ws", TimeoutMs: 60000},
		Nodes: []NodeSpec{
			{ID: "dev", Kind: "work", Model: "m-dev", ExecutionTrack: "rc", Prompt: "Implement {{params.feature}}"},
			{ID: "rev", Kind: "review", Model: "m-rev", Prompt: "Review work", Acceptance: &AcceptanceSpec{RequireVerdict: true}},
		},
		Edges: []EdgeSpec{{From: "dev", To: "rev"}},
	}
}

func stepNewPendingState(spec SessionDagSpec) *DagRunState {
	nodes := map[string]*NodeState{}
	for _, n := range spec.Nodes {
		nodes[n.ID] = &NodeState{NodeID: n.ID, Status: NodePending, Iteration: 1, Model: n.Model, ExecutionTrack: n.ExecutionTrack}
	}
	return &DagRunState{
		RunID:         "r1",
		Spec:          spec,
		SpecVersion:   1,
		Status:        RunPending,
		Params:        map[string]any{"feature": "login"},
		CreatedAt:     stepTestT0,
		UpdatedAt:     stepTestT0,
		Coordinator:   CoordinatorState{SessionID: "csess", Model: spec.Coordinator.Model, ExecutionTrack: "bunny"},
		Nodes:         nodes,
		FeedbackIters: map[string]int{},
	}
}

var stepTestEvSeq int

func stepEv(typ EventType, offsetSec int, mod func(*Event)) Event {
	e := Event{ID: "ev-" + string(typ) + "-" + stepTestItoa(offsetSec) + "-" + stepTestItoa(stepTestEvSeq), Type: typ, At: stepTestT0.Add(time.Duration(offsetSec) * time.Second)}
	stepTestEvSeq++
	if mod != nil {
		mod(&e)
	}
	return e
}

func stepTestItoa(n int) string {
	if n < 0 {
		return "n" + stepTestItoa(-n)
	}
	if n < 10 {
		return string(rune('0' + n))
	}
	return stepTestItoa(n/10) + string(rune('0'+n%10))
}

func stepSnapshot(t *testing.T, st *DagRunState) string {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func stepMustNotMutate(t *testing.T, st *DagRunState, before string, fn func()) {
	t.Helper()
	fn()
	if after := stepSnapshot(t, st); after != before {
		t.Fatal("Step mutated input state!")
	}
}

func countEffects(effects []Effect, typ EffectType) int {
	c := 0
	for _, e := range effects {
		if e.Type == typ {
			c++
		}
	}
	return c
}

func findDispatchEffect(effects []Effect, nodeID string) *Effect {
	for i := range effects {
		if effects[i].Type == EffectDispatchNode && effects[i].NodeID == nodeID {
			return &effects[i]
		}
	}
	return nil
}

func findGateEffect(effects []Effect, nodeID string) *Effect {
	for i := range effects {
		if effects[i].Type == EffectRunGates && effects[i].NodeID == nodeID {
			return &effects[i]
		}
	}
	return nil
}

func openDecisionsByReason(st *DagRunState, reason string) []OpenDecision {
	var out []OpenDecision
	for _, d := range st.OpenDecisions {
		if d.Reason == reason && d.Status == "open" {
			out = append(out, d)
		}
	}
	return out
}

func TestStepStartupAndReadiness(t *testing.T) {
	cases := []struct {
		name string
		spec SessionDagSpec
		fn   func(t *testing.T, st *DagRunState)
	}{
		{
			name: "EventStarted sets running, init nodes, root ready and initial wake",
			spec: func() SessionDagSpec { s := stepBaseSpec(); s.Nodes[0].AutoDispatch = false; return s }(),
			fn: func(t *testing.T, st *DagRunState) {
				before := stepSnapshot(t, st)
				res := Step(st, stepEv(EventStarted, 0, nil))
				stepMustNotMutate(t, st, before, func() {})
				n := res.Next
				if n.Status != RunRunning || n.StartedAt == nil || n.BudgetUsed.StartedAtMs != stepTestT0.UnixMilli() {
					t.Fatalf("expected running with StartedAt set, got %+v", n.Status)
				}
				if n.Nodes["dev"].Status != NodeReady || n.Nodes["rev"].Status != NodePending {
					t.Fatalf("expected dev ready, rev pending: %+v %+v", n.Nodes["dev"].Status, n.Nodes["rev"].Status)
				}
				if n.Coordinator.PendingOutbox == nil || n.WakeSeq != 1 || n.BudgetUsed.CoordinatorWakes != 1 || countEffects(res.Effects, EffectDeliverCoordinatorWake) != 1 {
					t.Fatalf("expected initial wake outbox, got %+v", n.Coordinator.PendingOutbox)
				}
				if n.Coordinator.PendingOutbox.TurnKey != "sdag-wake-r1-1" {
					t.Fatalf("bad wake TurnKey %s", n.Coordinator.PendingOutbox.TurnKey)
				}
				if !strings.Contains(n.Coordinator.PendingOutbox.MessageText, "run-render") && len(n.Coordinator.PendingOutbox.MessageText) == 0 {
					t.Fatal("expected wake message rendered")
				}
				if n.Nodes["dev"].Iteration != 1 {
					t.Fatal("Iteration should init to 1")
				}
				if n.Nodes["dev"].Model != "m-dev" || n.Nodes["dev"].ExecutionTrack != "rc" {
					t.Fatalf("node defaults not applied: %+v", n.Nodes["dev"])
				}
			},
		},
		{
			name: "autoDispatch true dispatches root immediately on start",
			spec: func() SessionDagSpec {
				s := stepBaseSpec()
				s.Nodes[0].AutoDispatch = true
				s.Nodes[0].Driver = "goal"
				s.Nodes[0].GoalCondition = "tests pass"
				s.Nodes[0].MaxRunTokens = 1234
				return s
			}(),
			fn: func(t *testing.T, st *DagRunState) {
				res := Step(st, stepEv(EventStarted, 0, nil))
				n := res.Next
				d := findDispatchEffect(res.Effects, "dev")
				if d == nil {
					t.Fatal("expected EffectDispatchNode for autoDispatch root")
				}
				if n.Nodes["dev"].Status != NodeDispatching || n.Nodes["dev"].Attempt != 1 {
					t.Fatalf("expected dev dispatching attempt=1, got %s/%d", n.Nodes["dev"].Status, n.Nodes["dev"].Attempt)
				}
				wantTK := "sdag-node-r1-dev-1-1"
				if d.TurnKey != wantTK || n.Nodes["dev"].ActiveTurnKey != wantTK || d.Target.ExecutionTrack != "rc" || d.Target.Model != "m-dev" {
					t.Fatalf("bad dispatch effect: %+v", d)
				}
				if d.Driver != "goal" || d.GoalCondition != "tests pass" || d.MaxRunTokens != 1234 || d.TimeoutMs != 60000 {
					t.Fatalf("dispatch fields not populated from spec/defaults: %+v", d)
				}
				if !strings.Contains(n.Nodes["dev"].LastRenderedPrompt, "Implement login") {
					t.Fatalf("prompt params not rendered: %s", n.Nodes["dev"].LastRenderedPrompt)
				}
			},
		},
		{
			name: "gate kind auto-runs on ready with command gate",
			spec: SessionDagSpec{
				Coordinator: CoordinatorSpec{Model: "cm"},
				Nodes:       []NodeSpec{{ID: "g", Kind: "gate", Gate: &NodeGateSpec{Command: "go test ./...", Cwd: "/g", TimeoutMs: 2000}}},
			},
			fn: func(t *testing.T, st *DagRunState) {
				res := Step(st, stepEv(EventStarted, 0, nil))
				n := res.Next
				ge := findGateEffect(res.Effects, "g")
				if ge == nil || n.Nodes["g"].Status != NodeVerifying || n.Nodes["g"].GateRunSeq != 1 {
					t.Fatalf("expected gate auto-run verifying seq=1, got %+v", n.Nodes["g"])
				}
				if len(ge.Gates) != 1 || ge.Gates[0].ID != "command" || ge.Gates[0].Command != "go test ./..." || ge.Gates[0].Cwd != "/g" || ge.Gates[0].TimeoutMs != 2000 || !ge.Gates[0].Required() {
					t.Fatalf("unexpected gate specs: %+v", ge.Gates)
				}
				// Gate passing -> gate node succeeded -> run succeeded
				res2 := Step(n, stepEv(EventGateFinished, 1, func(e *Event) {
					e.NodeID = "g"
					e.GateResults = []GateResult{{GateID: "command", Passed: true, ExitCode: 0}}
				}))
				if res2.Next.Nodes["g"].Status != NodeSucceeded || res2.Next.Status != RunSucceeded || res2.Next.FinishedAt == nil {
					t.Fatalf("expected run succeeded after gate pass, got %s/%s", res2.Next.Nodes["g"].Status, res2.Next.Status)
				}
			},
		},
		{
			name: "gate kind failure goes through onFailure fail_fast",
			spec: SessionDagSpec{
				Coordinator: CoordinatorSpec{Model: "cm"},
				Nodes:       []NodeSpec{{ID: "g", Kind: "gate", OnFailure: "fail_fast", Gate: &NodeGateSpec{Command: "false"}}},
			},
			fn: func(t *testing.T, st *DagRunState) {
				res := Step(st, stepEv(EventStarted, 0, nil))
				res2 := Step(res.Next, stepEv(EventGateFinished, 1, func(e *Event) {
					e.NodeID = "g"
					e.GateResults = []GateResult{{GateID: "command", Passed: false, ExitCode: 1, StderrTail: "boom"}}
				}))
				if res2.Next.Status != RunFailed || res2.Next.Nodes["g"].Status != NodeFailed {
					t.Fatalf("expected fail_fast on gate failure, got run=%s node=%s", res2.Next.Status, res2.Next.Nodes["g"].Status)
				}
			},
		},
		{
			name: "approval kind immediately waiting_human with deterministic OpenDecision, never dispatched",
			spec: SessionDagSpec{
				Coordinator: CoordinatorSpec{Model: "cm"},
				Nodes:       []NodeSpec{{ID: "ap", Kind: "approval"}},
			},
			fn: func(t *testing.T, st *DagRunState) {
				res := Step(st, stepEv(EventStarted, 0, nil))
				n := res.Next
				if n.Nodes["ap"].Status != NodeWaitingHuman {
					t.Fatalf("expected waiting_human, got %s", n.Nodes["ap"].Status)
				}
				if countEffects(res.Effects, EffectDispatchNode) != 0 {
					t.Fatal("approval node must never emit EffectDispatchNode")
				}
				if len(n.OpenDecisions) != 1 {
					t.Fatalf("expected 1 OpenDecision, got %d", len(n.OpenDecisions))
				}
				d := n.OpenDecisions[0]
				if d.ID != "dec-r1-ap-1" || d.Reason != "approval_node" || len(d.Options) != 3 {
					t.Fatalf("bad approval decision: %+v", d)
				}
				// Approve -> node succeeded, run succeeded
				res2 := Step(n, stepEv(EventDecisionAnswer, 2, func(e *Event) { e.DecisionID = d.ID; e.Option = "approve" }))
				if res2.Next.Nodes["ap"].Status != NodeSucceeded || res2.Next.Status != RunSucceeded {
					t.Fatalf("approve should succeed node & run: %s/%s", res2.Next.Nodes["ap"].Status, res2.Next.Status)
				}
				// Idempotent second answer returns unchanged
				res3 := Step(res2.Next, stepEv(EventDecisionAnswer, 3, func(e *Event) { e.DecisionID = d.ID; e.Option = "reject" }))
				if !res3.Skip || res3.Next != res2.Next || res3.Next.OpenDecisions[0].SelectedOption != "approve" {
					t.Fatal("answering already-answered decision must be idempotent no-op")
				}
			},
		},
		{
			name: "approval reject fails run and abort cancels run",
			spec: SessionDagSpec{
				Coordinator: CoordinatorSpec{Model: "cm"},
				Nodes:       []NodeSpec{{ID: "ap", Kind: "approval"}},
			},
			fn: func(t *testing.T, st *DagRunState) {
				n0 := Step(st, stepEv(EventStarted, 0, nil)).Next
				rj := Step(n0, stepEv(EventDecisionAnswer, 1, func(e *Event) { e.DecisionID = "dec-r1-ap-1"; e.Option = "reject"; e.Note = "no" }))
				if rj.Next.Status != RunFailed || rj.Next.Nodes["ap"].Status != NodeFailed {
					t.Fatalf("reject should fail: %s", rj.Next.Status)
				}
				n1 := Step(st, stepEv(EventStarted, 0, func(e *Event) { e.ID = "start-2" })).Next
				ab := Step(n1, stepEv(EventDecisionAnswer, 2, func(e *Event) { e.DecisionID = "dec-r1-ap-1"; e.Option = "abort" }))
				if ab.Next.Status != RunCancelled || ab.Next.FinishedAt == nil {
					t.Fatalf("abort should cancel run: %s", ab.Next.Status)
				}
			},
		},
		{
			name: "started event ignored when not pending",
			spec: stepBaseSpec(),
			fn: func(t *testing.T, st *DagRunState) {
				st.Status = RunRunning
				res := Step(st, stepEv(EventStarted, 0, nil))
				if !res.Skip || res.Next != st {
					t.Fatal("duplicate start should Skip")
				}
			},
		},
		{
			name: "maxConcurrentNodes budget limits simultaneous autoDispatches",
			spec: SessionDagSpec{
				Coordinator: CoordinatorSpec{Model: "cm"},
				Budget:      BudgetSpec{MaxConcurrentNodes: 1},
				Nodes: []NodeSpec{
					{ID: "a", Kind: "work", Model: "m", Prompt: "p", AutoDispatch: true},
					{ID: "b", Kind: "work", Model: "m", Prompt: "p", AutoDispatch: true},
				},
			},
			fn: func(t *testing.T, st *DagRunState) {
				res := Step(st, stepEv(EventStarted, 0, nil))
				if res.Next.Nodes["a"].Status != NodeDispatching || res.Next.Nodes["b"].Status != NodeReady {
					t.Fatalf("expected only 1 concurrent dispatch: %s / %s", res.Next.Nodes["a"].Status, res.Next.Nodes["b"].Status)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := stepNewPendingState(tc.spec)
			tc.fn(t, st)
		})
	}
}

func TestStepJoinPolicyAndSkipPropagation(t *testing.T) {
	mk := func(join string, cond string) SessionDagSpec {
		nodes := []NodeSpec{
			{ID: "a", Kind: "work", Model: "m", Prompt: "p", AutoDispatch: true},
			{ID: "b", Kind: "work", Model: "m", Prompt: "p"},
			{ID: "c", Kind: "work", Model: "m", Prompt: "p", JoinPolicy: &JoinPolicySpec{Type: join}},
			{ID: "d", Kind: "work", Model: "m", Prompt: "p"},
		}
		return SessionDagSpec{
			Coordinator: CoordinatorSpec{Model: "cm"},
			Nodes:       nodes,
			Edges: []EdgeSpec{
				{From: "a", To: "c", Condition: cond},
				{From: "b", To: "c"},
				{From: "c", To: "d"},
			},
		}
	}

	t.Run("joinPolicy all waits for both upstreams", func(t *testing.T) {
		st := Step(stepNewPendingState(mk("all", "")), stepEv(EventStarted, 0, nil)).Next
		// a completes -> c must still be pending because b not finished
		st = Step(st, stepEv(EventTurnSubmitted, 1, func(e *Event) { e.NodeID = "a"; e.TurnID = "t-a"; e.TurnKey = st.Nodes["a"].ActiveTurnKey })).Next
		st = Step(st, stepEv(EventTurnSettled, 2, func(e *Event) { e.NodeID = "a"; e.TurnKey = "sdag-node-r1-a-1-1" })).Next
		if st.Nodes["c"].Status != NodePending {
			t.Fatalf("join all: c should stay pending, got %s", st.Nodes["c"].Status)
		}
	})

	t.Run("joinPolicy any becomes ready on first satisfied upstream", func(t *testing.T) {
		st := Step(stepNewPendingState(mk("any", "")), stepEv(EventStarted, 0, nil)).Next
		st = Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "a" })).Next
		if st.Nodes["c"].Status != NodeReady {
			t.Fatalf("join any: c should be ready after a succeeded, got %s", st.Nodes["c"].Status)
		}
	})

	t.Run("condition false on all succeeded edges leads to skipped propagation", func(t *testing.T) {
		// Only edge a->c with condition false: simpler graph a->c(cond), c->d; b not involved
		sp := SessionDagSpec{
			Coordinator: CoordinatorSpec{Model: "cm"},
			Nodes: []NodeSpec{
				{ID: "a", Kind: "work", Model: "m", Prompt: "p"},
				{ID: "c", Kind: "work", Model: "m", Prompt: "p"},
				{ID: "d", Kind: "work", Model: "m", Prompt: "p"},
			},
			Edges: []EdgeSpec{{From: "a", To: "c", Condition: `outputs.flag == true`}, {From: "c", To: "d"}},
		}
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		st = Step(st, stepEv(EventToolAction, 1, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "cd1", Args: map[string]any{"nodeIds": []any{"a"}}}
		})).Next
		st = Step(st, stepEv(EventTurnSubmitted, 2, func(e *Event) { e.NodeID = "a"; e.TurnID = "t1" })).Next
		res := Step(st, stepEv(EventTurnSettled, 3, func(e *Event) {
			e.NodeID = "a"
			e.TurnID = "t1"
			e.OutputText = `{"outputs":{"flag":false},"summary":"done"}`
		}))
		n := res.Next
		if n.Nodes["a"].Status != NodeSucceeded {
			t.Fatalf("a should succeed: %s err=%s", n.Nodes["a"].Status, n.Nodes["a"].LastError)
		}
		if n.Nodes["c"].Status != NodeSkipped || n.Nodes["d"].Status != NodeSkipped {
			t.Fatalf("expected transitive skipped for c and d, got %s / %s", n.Nodes["c"].Status, n.Nodes["d"].Status)
		}
		if n.Status != RunSucceeded {
			t.Fatalf("run should succeed when all nodes succeeded/skipped, got %s", n.Status)
		}
	})

	t.Run("condition true expression on outputs routes downstream ready", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Edges[0].Condition = `outputs.score >= 8 && verdict == 'PASS'`
		sp.Nodes[0].AutoDispatch = true
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		res := Step(st, stepEv(EventTurnSettled, 1, func(e *Event) {
			e.NodeID = "dev"
			e.OutputText = "done\n```json\n{\"verdict\":\"pass\",\"outputs\":{\"score\":9}}\n```"
		}))
		if res.Next.Nodes["dev"].Verdict != "PASS" || res.Next.Nodes["dev"].Status != NodeSucceeded {
			t.Fatalf("dev should succeed with PASS verdict: %+v", res.Next.Nodes["dev"])
		}
		if res.Next.Nodes["rev"].Status != NodeReady {
			t.Fatalf("rev should be ready when condition true, got %s", res.Next.Nodes["rev"].Status)
		}
	})

	t.Run("condition false but alternative any join upstream true", func(t *testing.T) {
		sp := mk("any", `verdict == 'PASS'`)
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		st = Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "a"; e.OutputText = `{"verdict":"FAIL"}` })).Next
		// a succeeded without requireVerdict; condition false so c not ready yet; b still pending so not skipped
		if st.Nodes["c"].Status != NodePending {
			t.Fatalf("c should stay pending when one condition false and b still pending, got %s", st.Nodes["c"].Status)
		}
		// b runs and succeeds -> satisfied via b
		st = Step(st, stepEv(EventToolAction, 2, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "cd-b", Args: map[string]any{"nodeIds": []string{"b"}}}
		})).Next
		st = Step(st, stepEv(EventTurnSettled, 3, func(e *Event) { e.NodeID = "b" })).Next
		if st.Nodes["c"].Status != NodeReady {
			t.Fatalf("c should become ready via b, got %s", st.Nodes["c"].Status)
		}
	})
}

func TestStepTurnLifecycleAndVerdicts(t *testing.T) {
	t.Run("dispatch -> turn_submitted updates fields and NodeTurns once -> turn_settled completes", func(t *testing.T) {
		sp := stepBaseSpec()
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		st = Step(st, stepEv(EventToolAction, 1, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "c1", Args: map[string]any{"nodeIds": []string{"dev"}}}
		})).Next
		tk := st.Nodes["dev"].ActiveTurnKey
		resSub := Step(st, stepEv(EventTurnSubmitted, 2, func(e *Event) {
			e.NodeID = "dev"
			e.TurnID = "turn-100"
			e.TurnKey = tk
			e.WorkerID = "w-42"
			e.Session = &ResolvedSession{Cwd: "/wt/dev-42", SessionID: "dev-sess"}
			e.GoalID = "goal-9"
		}))
		n := resSub.Next
		if n.Nodes["dev"].Status != NodeRunning || n.Nodes["dev"].ActiveTurnID != "turn-100" || n.Nodes["dev"].WorkerID != "w-42" || n.Nodes["dev"].ResolvedCwd != "/wt/dev-42" || n.Nodes["dev"].GoalID != "goal-9" || n.Nodes["dev"].StartedAt == nil {
			t.Fatalf("turn_submitted fields wrong: %+v", n.Nodes["dev"])
		}
		if n.BudgetUsed.NodeTurns != 1 {
			t.Fatalf("NodeTurns should be 1, got %d", n.BudgetUsed.NodeTurns)
		}
		// duplicate submission same TurnID shouldn't double count
		n2 := Step(n, stepEv(EventTurnSubmitted, 3, func(e *Event) { e.ID = "sub-dup"; e.NodeID = "dev"; e.TurnID = "turn-100" })).Next
		if n2.BudgetUsed.NodeTurns != 1 {
			t.Fatalf("duplicate TurnID should not double count NodeTurns: %d", n2.BudgetUsed.NodeTurns)
		}
		// non-matching session TurnKey settled ignored
		n3 := Step(n2, stepEv(EventTurnSettled, 4, func(e *Event) {
			e.ID = "stale-1"
			e.TurnKey = "other-key"
			e.SessionID = "other-session"
			e.OutputText = "bad"
		})).Next
		if n3.Nodes["dev"].Status != NodeRunning || n3.Nodes["dev"].LastOutput != "" {
			t.Fatal("non-matching turn settled must not settle running node")
		}
		// matching TurnKey settles node (Acceptance nil on dev -> succeeded immediately without gates)
		resSet := Step(n2, stepEv(EventTurnSettled, 5, func(e *Event) { e.TurnKey = tk; e.Tokens = 321; e.OutputText = "final answer text" }))
		n4 := resSet.Next
		if n4.Nodes["dev"].Status != NodeSucceeded || n4.Nodes["dev"].LastOutput != "final answer text" || n4.Nodes["dev"].ActiveTurnKey != "" || n4.BudgetUsed.Tokens != 321 {
			t.Fatalf("node turn settled state wrong: %+v", n4.Nodes["dev"])
		}
		// late duplicate settle on already succeeded node ignored
		n5 := Step(n4, stepEv(EventTurnSettled, 6, func(e *Event) { e.ID = "stale-2"; e.NodeID = "dev"; e.Tokens = 999 })).Next
		if n5.Nodes["dev"].Status != NodeSucceeded || n5.BudgetUsed.Tokens != 321 {
			t.Fatal("late duplicate node settle must not double count tokens")
		}
	})

	t.Run("turn submit error triggers retry/onFailure", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Nodes[0].Retry = &RetrySpec{MaxAttempts: 2, BackoffMs: 2000}
		sp.Nodes[0].OnFailure = "ask_human"
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		st = Step(st, stepEv(EventToolAction, 1, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "c-sub-err", Args: map[string]any{"nodeIds": []string{"dev"}}}
		})).Next
		res := Step(st, stepEv(EventTurnSubmitted, 2, func(e *Event) { e.NodeID = "dev"; e.Error = "session unreachable" }))
		if res.Next.Nodes["dev"].Status != NodePending || res.Next.Nodes["dev"].NextRetryAt == nil || countEffects(res.Effects, EffectScheduleTimer) != 1 {
			t.Fatalf("submit error with retries left should schedule retry: %+v", res.Next.Nodes["dev"])
		}
		// fire retry timer early -> re-schedules timer
		early := Step(res.Next, stepEv(EventTimer, 3, func(e *Event) { e.Reason = "retry"; e.NodeID = "dev" }))
		if early.Next.Nodes["dev"].Status != NodePending {
			t.Fatal("early retry timer must not clear backoff early")
		}
		// fire retry timer at due time (t0+1s dispatch +2s = t0+3s)
		due := Step(res.Next, stepEv(EventTimer, 5, func(e *Event) { e.Reason = "retry"; e.NodeID = "dev" }))
		if due.Next.Nodes["dev"].Status != NodeReady {
			t.Fatalf("retry timer due should make node ready (autoDispatch false), got %s", due.Next.Nodes["dev"].Status)
		}
		// dispatch attempt 2 and fail -> ask_human OpenDecision
		n2 := due.Next
		n2.Nodes["dev"].Status = NodeReady // explicit ready state
		res2 := Step(n2, stepEv(EventToolAction, 4, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "c-try2", Args: map[string]any{"nodeIds": []string{"dev"}}}
		}))
		if res2.Next.Nodes["dev"].Attempt != 2 {
			t.Fatalf("attempt should be 2, got %d", res2.Next.Nodes["dev"].Attempt)
		}
		res3 := Step(res2.Next, stepEv(EventTurnSettled, 5, func(e *Event) { e.NodeID = "dev"; e.Outcome = "failed"; e.Error = "still broken" }))
		if res3.Next.Nodes["dev"].Status != NodeWaitingHuman || len(openDecisionsByReason(res3.Next, "on_failure")) != 1 {
			t.Fatalf("expected onFailure ask_human waiting_human + decision, got %+v", res3.Next.Nodes["dev"])
		}
		// decision retry -> back to pending -> ready
		decID := openDecisionsByReason(res3.Next, "on_failure")[0].ID
		res4 := Step(res3.Next, stepEv(EventDecisionAnswer, 6, func(e *Event) { e.DecisionID = decID; e.Option = "retry"; e.Note = "try again with smaller diff" }))
		if res4.Next.Nodes["dev"].Status != NodeReady || res4.Next.OpenDecisions[0].Status != "answered" {
			t.Fatalf("decision retry should make node ready again: %s", res4.Next.Nodes["dev"].Status)
		}
		// decision skip path
		nh := res3.Next
		resSkip := Step(nh, stepEv(EventDecisionAnswer, 7, func(e *Event) {
			e.ID = "skip-1"
			e.DecisionID = openDecisionsByReason(nh, "on_failure")[0].ID
			e.Option = "skip"
		}))
		if resSkip.Next.Nodes["dev"].Status != NodeSkipped {
			t.Fatalf("decision skip should skip node, got %s", resSkip.Next.Nodes["dev"].Status)
		}
	})

	t.Run("onFailure fail_fast marks run failed and interrupts running nodes", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Nodes[0].OnFailure = "fail_fast"
		sp.Nodes[1] = NodeSpec{ID: "side", Kind: "work", Model: "m", Prompt: "p"}
		sp.Edges = nil
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		d := Step(st, stepEv(EventToolAction, 1, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "cd2", Args: map[string]any{"nodeIds": []string{"dev", "side"}}}
		})).Next
		d.Nodes["side"].ActiveTurnID = "side-turn-1"
		d.Nodes["side"].Status = NodeRunning
		res := Step(d, stepEv(EventTurnSettled, 2, func(e *Event) { e.NodeID = "dev"; e.Outcome = "error"; e.Error = "panic" }))
		if res.Next.Status != RunFailed || res.Next.Nodes["dev"].Status != NodeFailed {
			t.Fatalf("expected fail_fast run failed, got %s", res.Next.Status)
		}
		if countEffects(res.Effects, EffectInterruptNode) != 1 {
			t.Fatalf("expected 1 interrupt for other running node, got %+v", res.Effects)
		}
	})

	t.Run("requireVerdict true with missing verdict fails/retries and FAIL verdict succeeds", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Nodes[0] = NodeSpec{ID: "rev", Kind: "review", Model: "m", Prompt: "review", Acceptance: &AcceptanceSpec{RequireVerdict: true}, Retry: &RetrySpec{MaxAttempts: 2, BackoffMs: 5000}}
		sp.Nodes = sp.Nodes[:1]
		sp.Edges = nil
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		st = Step(st, stepEv(EventToolAction, 1, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "rv1", Args: map[string]any{"nodeIds": []string{"rev"}}}
		})).Next
		// missing verdict -> failure (retry scheduled with maxAttempts 2)
		r1 := Step(st, stepEv(EventTurnSettled, 2, func(e *Event) { e.NodeID = "rev"; e.OutputText = "no json here" }))
		if r1.Next.Nodes["rev"].Status != NodePending || countEffects(r1.Effects, EffectScheduleTimer) != 1 {
			t.Fatalf("missing required verdict should retry, got %s effects=%+v", r1.Next.Nodes["rev"].Status, r1.Effects)
		}
		// FAIL verdict is valid verdict -> review node succeeds
		sp2 := stepBaseSpec() // rev node is index 1
		n2 := stepNewPendingState(sp2)
		n2.Nodes["rev"].Status = NodeRunning
		r2 := Step(n2, stepEv(EventTurnSettled, 3, func(e *Event) {
			e.NodeID = "rev"
			e.OutputText = `prefix {"verdict":"FAIL","outputs":{"issues":["a"]}} suffix`
		}))
		if r2.Next.Nodes["rev"].Status != NodeSucceeded || r2.Next.Nodes["rev"].Verdict != "FAIL" || r2.Next.Nodes["rev"].Outputs["summary"] == "x" {
			t.Fatalf("FAIL verdict should mark review node succeeded, got %s verdict=%s", r2.Next.Nodes["rev"].Status, r2.Next.Nodes["rev"].Verdict)
		}
		if r2.Next.Nodes["rev"].Outputs["issues"] == nil {
			t.Fatalf("expected outputs extracted from verdict JSON: %+v", r2.Next.Nodes["rev"].Outputs)
		}
	})

	t.Run("acceptance gates run via EffectRunGates then mustPass decides", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Nodes[0].Acceptance = &AcceptanceSpec{Gates: []GateSpec{
			{ID: "unit", Command: "go test", MustPass: stepBoolPtr(true)},
			{ID: "lint", Command: "golangci-lint", MustPass: stepBoolPtr(false)},
		}}
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		st = Step(st, stepEv(EventToolAction, 1, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "ag1", Args: map[string]any{"nodeIds": []string{"dev"}}}
		})).Next
		r := Step(st, stepEv(EventTurnSettled, 2, func(e *Event) { e.NodeID = "dev"; e.OutputText = `{"verdict":"PASS"}` }))
		if r.Next.Nodes["dev"].Status != NodeVerifying || r.Next.Nodes["dev"].GateRunSeq != 1 {
			t.Fatalf("expected verifying after turn settled with gates, got %s", r.Next.Nodes["dev"].Status)
		}
		ge := findGateEffect(r.Effects, "dev")
		if ge == nil || len(ge.Gates) != 2 {
			t.Fatalf("expected 2 acceptance gates in effect, got %+v", ge)
		}
		// non-mustPass lint fails, mustPass unit passes -> node succeeds
		r2 := Step(r.Next, stepEv(EventGateFinished, 3, func(e *Event) {
			e.NodeID = "dev"
			e.GateResults = []GateResult{{GateID: "unit", MustPass: true, Passed: true}, {GateID: "lint", MustPass: false, Passed: false}}
		}))
		if r2.Next.Nodes["dev"].Status != NodeSucceeded {
			t.Fatalf("non-mustPass failure should still succeed: %s err=%s", r2.Next.Nodes["dev"].Status, r2.Next.Nodes["dev"].LastError)
		}
		// now mustPass failure with retries configured -> retry
		sp.Nodes[0].Retry = &RetrySpec{MaxAttempts: 3, BackoffMs: 1500}
		st2 := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, func(e *Event) { e.ID = "s2" })).Next
		st2 = Step(st2, stepEv(EventToolAction, 1, func(e *Event) {
			e.ID = "d2"
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "ag2", Args: map[string]any{"nodeIds": []string{"dev"}}}
		})).Next
		r3 := Step(st2, stepEv(EventTurnSettled, 2, func(e *Event) { e.ID = "t2"; e.NodeID = "dev"; e.OutputText = "ok" })).Next
		r4 := Step(r3, stepEv(EventGateFinished, 3, func(e *Event) {
			e.ID = "gf2"
			e.NodeID = "dev"
			e.GateResults = []GateResult{{GateID: "unit", Passed: false, StderrTail: "FAIL TestFoo"}}
		}))
		if r4.Next.Nodes["dev"].Status != NodePending || r4.Next.Nodes["dev"].NextRetryAt == nil {
			t.Fatalf("mustPass failure with maxAttempts=3 should schedule retry, got %s", r4.Next.Nodes["dev"].Status)
		}
		if r4.Next.Nodes["dev"].NextRetryAt.UnixMilli() != stepTestT0.Add(3*time.Second+1500*time.Millisecond).UnixMilli() {
			t.Fatalf("backoff time wrong: %v", r4.Next.Nodes["dev"].NextRetryAt)
		}
	})

	t.Run("verdict extraction variants fenced, raw, multiple take last, case-insensitive", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{`{"verdict":"PASS"}`, "PASS"},
			{"text\n```json\n{\"verdict\": \"fail\", \"reason\": \"bad\"}\n```\ntrailing", "FAIL"},
			{`{"verdict":"FAIL"} later {"verdict":"PASS"}`, "PASS"},
			{`"verdict" : "pAsS" plain text`, "PASS"},
			{`no verdict here`, ""},
			{"braces inside string \"{\" not broken {\"verdict\":\"pass\"}", "PASS"},
		}
		for i, tc := range cases {
			v, _ := stepExtractVerdict(tc.in)
			if v != tc.want {
				t.Fatalf("case %d: extractVerdict(%q) = %q, want %q", i, tc.in, v, tc.want)
			}
		}
	})
}

func TestStepCoordinatorWakeCoalescingAndControl(t *testing.T) {
	t.Run("coalescing while coordinator busy and wake after coordinator turn settled", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Nodes[0].AutoDispatch = false
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		// deliver wake -> coordinator starts turn
		wakeTK := st.Coordinator.PendingOutbox.TurnKey
		st = Step(st, stepEv(EventTurnSubmitted, 1, func(e *Event) { e.TurnKey = wakeTK; e.TurnID = "ct-1" })).Next
		if st.Coordinator.ActiveTurnKey != wakeTK || st.Coordinator.PendingOutbox != nil || st.Coordinator.BusySince == nil {
			t.Fatalf("coordinator active turn state wrong: %+v", st.Coordinator)
		}
		// dispatch dev via dag_dispatch during coordinator turn -> no self wake outbox
		st = Step(st, stepEv(EventToolAction, 2, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "cd-busy", Args: map[string]any{"nodeIds": []string{"dev"}}}
		})).Next
		if st.Coordinator.PendingOutbox != nil {
			t.Fatal("dag_dispatch during coordinator turn must not create self-wake PendingOutbox")
		}
		// dev settles while coordinator busy -> inbox seq advances, still no outbox
		st = Step(st, stepEv(EventTurnSettled, 3, func(e *Event) { e.NodeID = "dev"; e.Tokens = 50 })).Next
		if st.InboxSeq <= st.LastWokenInboxSeq {
			t.Fatal("inbox seq should advance on noteworthy node success")
		}
		if st.Coordinator.PendingOutbox != nil {
			t.Fatal("outbox must not be created while coordinator busy")
		}
		// unrelated settled event for coordinator session when not active ignored
		// settle coordinator turn -> creates outbox now
		res := Step(st, stepEv(EventTurnSettled, 4, func(e *Event) { e.TurnKey = wakeTK; e.Tokens = 200 }))
		n := res.Next
		if n.Coordinator.ActiveTurnKey != "" || n.Coordinator.BusySince != nil || n.BudgetUsed.Tokens != 250 {
			t.Fatalf("coordinator turn settled cleanup wrong: %+v budget=%d", n.Coordinator, n.BudgetUsed.Tokens)
		}
		if n.Coordinator.PendingOutbox == nil || n.WakeSeq != 2 || n.LastWokenInboxSeq != n.InboxSeq || countEffects(res.Effects, EffectDeliverCoordinatorWake) != 1 {
			t.Fatalf("expected new coalesced wake on coordinator turn settle: %+v", n.Coordinator.PendingOutbox)
		}
		// non-matching coordinator TurnKey with unknown node should not clear active turn
		n2 := Step(n, stepEv(EventTurnSubmitted, 5, func(e *Event) { e.ID = "csub2"; e.TurnKey = "sdag-wake-r1-2" })).Next
		n3 := Step(n2, stepEv(EventTurnSettled, 6, func(e *Event) { e.ID = "cst2"; e.TurnKey = "sdag-wake-other-run" })).Next
		if n3.Coordinator.ActiveTurnKey != "sdag-wake-r1-2" {
			t.Fatal("non-matching coordinator TurnKey settled should not clear active turn")
		}
	})

	t.Run("dag_dispatch on ready gate runs gates and partial acceptance batch", func(t *testing.T) {
		sp := SessionDagSpec{
			Coordinator: CoordinatorSpec{Model: "cm"},
			Nodes: []NodeSpec{
				{ID: "w", Kind: "work", Model: "m", Prompt: "p"},
				{ID: "g", Kind: "gate", Gate: &NodeGateSpec{Command: "echo ok"}},
				{ID: "down", Kind: "work", Model: "m", Prompt: "p"},
			},
			Edges: []EdgeSpec{{From: "w", To: "down"}},
		}
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		res := Step(st, stepEv(EventToolAction, 1, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolDispatch, ClientCallID: "batch-1", Args: map[string]any{"nodeIds": []string{"w", "down", "g"}}}
		}))
		n := res.Next
		if n.Nodes["w"].Status != NodeDispatching || n.Nodes["down"].Status != NodePending || n.Nodes["g"].Status != NodeVerifying {
			t.Fatalf("batch partial dispatch states wrong: %s %s %s", n.Nodes["w"].Status, n.Nodes["down"].Status, n.Nodes["g"].Status)
		}
		results, ok := res.Reply["results"].([]map[string]any)
		if !ok || len(results) != 3 || results[0]["accepted"] != true || results[1]["accepted"] != false || results[2]["accepted"] != false {
			t.Fatalf("unexpected dag_dispatch results: %+v", res.Reply)
		}
	})

	t.Run("RecentEventIDs dedup returns Skip true and input not mutated", func(t *testing.T) {
		st := stepNewPendingState(stepBaseSpec())
		st.Status = RunRunning
		ev := stepEv(EventPause, 1, func(e *Event) { e.ID = "dup-ev-1" })
		before := stepSnapshot(t, st)
		res1 := Step(st, ev)
		stepMustNotMutate(t, st, before, func() {})
		if res1.Next.Status != RunPaused || res1.Skip {
			t.Fatalf("first pause should apply, got %+v", res1)
		}
		before2 := stepSnapshot(t, res1.Next)
		res2 := Step(res1.Next, ev)
		stepMustNotMutate(t, res1.Next, before2, func() {})
		if !res2.Skip || res2.Next != res1.Next || len(res2.Effects) != 0 {
			t.Fatal("duplicate event ID should return Skip:true and same pointer")
		}
	})

	t.Run("EventTurnSubmitted Error field does not wipe coordinator turn on node error", func(t *testing.T) {
		st := stepNewPendingState(stepBaseSpec())
		st.Status = RunRunning
		st.Coordinator.ActiveTurnKey = "sdag-wake-r1-9"
		st.Nodes["dev"].Status = NodeDispatching
		st.Nodes["dev"].ActiveTurnKey = "sdag-node-r1-dev-1-1"
		res := Step(st, stepEv(EventTurnSubmitted, 2, func(e *Event) { e.NodeID = "dev"; e.Error = "submit failed" }))
		if res.Next.Coordinator.ActiveTurnKey != "sdag-wake-r1-9" {
			t.Fatal("node TurnSubmitted must never clear Coordinator.ActiveTurnKey")
		}
	})

	t.Run("pause blocks autoDispatch and wakes, resume resumes readiness and wake, cancel cleans up", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Nodes[0].AutoDispatch = true
		st := Step(stepNewPendingState(sp), stepEv(EventPause, 1, nil))
		// pause on pending run -> paused
		if st.Next.Status != RunPaused {
			t.Fatalf("pause should set paused: %s", st.Next.Status)
		}
		r := Step(st.Next, stepEv(EventResume, 2, nil))
		if r.Next.Status != RunRunning {
			t.Fatalf("resume from paused should set running, got %s", r.Next.Status)
		}
		// now pause running autoDispatch run and ensure no dispatch on resume-blocked events
		sp2 := stepBaseSpec()
		sp2.Nodes[0].AutoDispatch = true
		running := Step(stepNewPendingState(sp2), stepEv(EventStarted, 0, func(e *Event) { e.ID = "st1" })).Next
		running = Step(running, stepEv(EventPause, 1, func(e *Event) { e.ID = "p1" })).Next
		if running.Status != RunPaused || running.Coordinator.PendingOutbox == nil {
			t.Fatalf("expected paused run: %s", running.Status)
		}
		// ready another node manually while paused and send reconcile -> must NOT dispatch or wake new outbox
		resumeBefore := running.WakeSeq
		rec := Step(running, stepEv(EventReconcile, 2, func(e *Event) { e.ID = "rec-paused" }))
		if countEffects(rec.Effects, EffectDispatchNode) != 0 || rec.Next.Coordinator.PendingOutbox == nil && rec.Next.WakeSeq != resumeBefore {
			t.Fatal("paused run must not auto-dispatch or emit new wake")
		}
		// cancel: running node gets interrupt, nodes cancelled, open decisions cancelled, outbox cleared
		running.Nodes["dev"].Status = NodeRunning
		running.Nodes["dev"].ActiveTurnKey = "tk-dev"
		running.Nodes["dev"].ActiveTurnID = "tid-dev"
		running.OpenDecisions = append(running.OpenDecisions, OpenDecision{ID: "od1", Status: "open"})
		can := Step(running, stepEv(EventCancel, 3, func(e *Event) { e.ID = "c1" }))
		if can.Next.Status != RunCancelled || can.Next.FinishedAt == nil || can.Next.Coordinator.PendingOutbox != nil {
			t.Fatalf("cancel state wrong: %s", can.Next.Status)
		}
		if can.Next.Nodes["dev"].Status != NodeCancelled || can.Next.OpenDecisions[0].Status != "cancelled" || countEffects(can.Effects, EffectInterruptNode) != 1 {
			t.Fatalf("cancel cleanup wrong: %+v effects=%+v", can.Next.Nodes["dev"], can.Effects)
		}
	})

	t.Run("maxCoordinatorWakes budget exceeded pauses with decision and continue relaxes +50", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Budget.MaxCoordinatorWakes = 1
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		if st.BudgetUsed.CoordinatorWakes != 1 || st.Coordinator.PendingOutbox == nil {
			t.Fatalf("expected 1st wake, got %d", st.BudgetUsed.CoordinatorWakes)
		}
		// coordinator begins turn
		tk := st.Coordinator.PendingOutbox.TurnKey
		st = Step(st, stepEv(EventTurnSubmitted, 1, func(e *Event) { e.TurnKey = tk })).Next
		// new inbox event arrives (user message)
		st = Step(st, stepEv(EventUserMessage, 2, func(e *Event) { e.Instruction = "please hurry up" })).Next
		if st.Coordinator.PendingOutbox != nil {
			t.Fatal("coordinator busy: should coalesce")
		}
		// coordinator settles -> wake check hits budget -> paused + decision
		res := Step(st, stepEv(EventTurnSettled, 3, func(e *Event) { e.TurnKey = tk }))
		n := res.Next
		if n.Status != RunPaused || len(openDecisionsByReason(n, "budget_exceeded")) != 1 {
			t.Fatalf("expected paused + budget_exceeded decision, got %s decs=%+v", n.Status, n.OpenDecisions)
		}
		bd := openDecisionsByReason(n, "budget_exceeded")[0]
		// continue -> relax +50 and resume
		r2 := Step(n, stepEv(EventDecisionAnswer, 4, func(e *Event) { e.DecisionID = bd.ID; e.Option = "continue" }))
		if r2.Next.Status != RunRunning || r2.Next.Spec.Budget.MaxCoordinatorWakes != 51 || r2.Next.BudgetUsed.CoordinatorWakes != 2 || r2.Next.Coordinator.PendingOutbox == nil {
			t.Fatalf("continue should relax budget and resume with fresh wake: status=%s maxW=%d wakes=%d",
				r2.Next.Status, r2.Next.Spec.Budget.MaxCoordinatorWakes, r2.Next.BudgetUsed.CoordinatorWakes)
		}
	})

	t.Run("checkpoint tool updates LastCheckpoint without self-wake", func(t *testing.T) {
		st := stepNewPendingState(stepBaseSpec())
		st.Status = RunRunning
		st.Coordinator.ActiveTurnKey = "sdag-wake-r1-1"
		st.InboxSeq = 5
		st.LastWokenInboxSeq = 1
		res := Step(st, stepEv(EventToolAction, 1, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolCheckpoint, ClientCallID: "ck1", Args: map[string]any{"summary": "did X", "expectedNext": "do Y"}}
		}))
		if res.Reply["ok"] != true || res.Next.Coordinator.LastCheckpoint != "did X" || res.Next.Coordinator.ExpectedNext != "do Y" || res.Next.Coordinator.PendingOutbox != nil {
			t.Fatalf("checkpoint wrong: %+v reply=%v", res.Next.Coordinator, res.Reply)
		}
	})
}

func TestStepPurityAndNilHandling(t *testing.T) {
	st := stepNewPendingState(stepBaseSpec())
	before := stepSnapshot(t, st)
	res := Step(st, stepEv(EventStarted, 0, nil))
	if res.Next == st {
		t.Fatal("real transition must return a distinct deep-copied Next pointer")
	}
	stepMustNotMutate(t, st, before, func() {})

	// mutating next.Nodes / slices / Spec does not affect input st
	res.Next.Nodes["dev"].Status = NodeFailed
	res.Next.Spec.Nodes[0].Prompt = "mutated"
	res.Next.Inbox = append(res.Next.Inbox, InboxItem{Summary: "x"})
	if st.Nodes["dev"].Status == NodeFailed || st.Spec.Nodes[0].Prompt == "mutated" {
		t.Fatal("deep copy failed: mutation leaked into input state")
	}
	if Step(nil, Event{Type: EventStarted}).Err == nil {
		t.Fatal("nil state should return error")
	}
	// RecentEventIDs pruning keeps bounded
	big := stepNewPendingState(stepBaseSpec())
	big.Status = RunRunning
	big.RecentEventIDs = map[string]time.Time{}
	for i := 0; i < 5100; i++ {
		big.RecentEventIDs[strings.Repeat("x", 1)+stepTestItoa(i)+string(rune('a'+i%26))+stepTestItoa(i*7)] = stepTestT0.Add(time.Duration(i) * time.Second)
	}
	r := Step(big, stepEv(EventReconcile, 500, nil))
	if len(r.Next.RecentEventIDs) > 5000 {
		t.Fatalf("RecentEventIDs should be capped at 5000, got %d", len(r.Next.RecentEventIDs))
	}
}

func TestStepEdgeCasesExtra(t *testing.T) {
	t.Run("requireVerdict missing verdict on final attempt fail_fast fails run without timer", func(t *testing.T) {
		sp := SessionDagSpec{
			Coordinator: CoordinatorSpec{Model: "cm"},
			Nodes: []NodeSpec{{
				ID: "r1", Kind: "review", Model: "m", Prompt: "p",
				Acceptance: &AcceptanceSpec{RequireVerdict: true},
				Retry:      &RetrySpec{MaxAttempts: 1, BackoffMs: 1000},
				OnFailure:  "fail_fast",
			}},
		}
		st := stepNewPendingState(sp)
		st.Status = RunRunning
		st.Nodes["r1"].Status = NodeRunning
		st.Nodes["r1"].Attempt = 1
		res := Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "r1"; e.OutputText = "no verdict" }))
		if res.Next.Status != RunFailed || res.Next.Nodes["r1"].Status != NodeFailed || countEffects(res.Effects, EffectScheduleTimer) != 0 {
			t.Fatalf("expected fail_fast on final attempt: status=%s node=%s effects=%+v", res.Next.Status, res.Next.Nodes["r1"].Status, res.Effects)
		}
	})

	t.Run("mustPass gate failure backoff timer then ask_coordinator on exhaustion", func(t *testing.T) {
		sp := SessionDagSpec{
			Coordinator: CoordinatorSpec{Model: "cm"},
			Nodes: []NodeSpec{{
				ID: "w", Kind: "work", Model: "m", Prompt: "p",
				Acceptance: &AcceptanceSpec{Gates: []GateSpec{{ID: "lint", Command: "lint", MustPass: stepBoolPtr(true)}}},
				Retry:      &RetrySpec{MaxAttempts: 2, BackoffMs: 3000},
				OnFailure:  "ask_coordinator",
			}},
		}
		st := stepNewPendingState(sp)
		st.Status = RunRunning
		st.Nodes["w"].Status = NodeVerifying
		st.Nodes["w"].Attempt = 1
		r1 := Step(st, stepEv(EventGateFinished, 1, func(e *Event) {
			e.NodeID = "w"
			e.GateResults = []GateResult{{GateID: "lint", Passed: false, ExitCode: 1, StderrTail: "lint errors"}}
		}))
		n := r1.Next.Nodes["w"]
		if n.Status != NodePending || n.NextRetryAt == nil || countEffects(r1.Effects, EffectScheduleTimer) != 1 {
			t.Fatalf("expected retry pending + timer: status=%s", n.Status)
		}
		wantRetryAt := stepTestT0.Add(1 * time.Second).Add(3 * time.Second)
		if !n.NextRetryAt.Equal(wantRetryAt) || r1.Effects[0].DelayMs != 3000 {
			t.Fatalf("backoff NextRetryAt/DelayMs wrong: %v delay=%d", n.NextRetryAt, r1.Effects[0].DelayMs)
		}
		// second attempt fails -> exhausted onFailure ask_coordinator -> node failed, run still running
		n.Status = NodeVerifying
		n.Attempt = 2
		r2 := Step(r1.Next, stepEv(EventGateFinished, 10, func(e *Event) {
			e.NodeID = "w"
			e.GateResults = []GateResult{{GateID: "lint", Passed: false, ExitCode: 1}}
		}))
		if r2.Next.Nodes["w"].Status != NodeFailed || r2.Next.Status != RunRunning {
			t.Fatalf("expected node failed & run running (ask_coordinator): node=%s run=%s", r2.Next.Nodes["w"].Status, r2.Next.Status)
		}
	})

	t.Run("onFailure ask_human decision abort cancels run and open decisions", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Nodes[0].OnFailure = "ask_human"
		st := stepNewPendingState(sp)
		st.Status = RunRunning
		st.Nodes["dev"].Status = NodeRunning
		st.Nodes["dev"].Attempt = 1
		r1 := Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "dev"; e.Error = "boom" }))
		decs := openDecisionsByReason(r1.Next, "on_failure")
		if len(decs) != 1 {
			t.Fatalf("expected on_failure decision: %+v", r1.Next.OpenDecisions)
		}
		r2 := Step(r1.Next, stepEv(EventDecisionAnswer, 2, func(e *Event) { e.DecisionID = decs[0].ID; e.Option = "abort" }))
		if r2.Next.Status != RunCancelled || r2.Next.Nodes["dev"].Status != NodeCancelled {
			t.Fatalf("abort on on_failure should cancel run and node: %s %s", r2.Next.Status, r2.Next.Nodes["dev"].Status)
		}
	})

	t.Run("EventCancel interrupts active nodes and clears outbox", func(t *testing.T) {
		st := Step(stepNewPendingState(stepBaseSpec()), stepEv(EventStarted, 0, nil)).Next
		st.Nodes["dev"].Status = NodeRunning
		st.Nodes["dev"].ActiveTurnKey = "tk-active"
		st.Coordinator.PendingOutbox = &WakeOutboxItem{WakeKey: "wk", TurnKey: "sdag-wake-r1-9"}
		res := Step(st, stepEv(EventCancel, 1, func(e *Event) { e.Reason = "user requested cancel" }))
		if res.Next.Status != RunCancelled || res.Next.Coordinator.PendingOutbox != nil {
			t.Fatalf("cancel state wrong: %+v", res.Next)
		}
		if countEffects(res.Effects, EffectInterruptNode) < 1 {
			t.Fatalf("cancel should interrupt active node turns: %+v", res.Effects)
		}
	})

	t.Run("pre-seeded RecentEventIDs dedup skips with same state pointer", func(t *testing.T) {
		st := stepNewPendingState(stepBaseSpec())
		st.RecentEventIDs = map[string]time.Time{"dup-pre": stepTestT0}
		res := Step(st, stepEv(EventStarted, 1, func(e *Event) { e.ID = "dup-pre" }))
		if !res.Skip || res.Next != st || len(res.Effects) != 0 {
			t.Fatalf("RecentEventIDs hit must return Skip true and unchanged state: %+v", res)
		}
	})

	t.Run("EventGateFinished on non-verifying node ignored", func(t *testing.T) {
		st := stepNewPendingState(stepBaseSpec())
		st.Status = RunRunning
		st.Nodes["dev"].Status = NodeRunning
		res := Step(st, stepEv(EventGateFinished, 1, func(e *Event) {
			e.NodeID = "dev"
			e.GateResults = []GateResult{{GateID: "unit", Passed: true}}
		}))
		if res.Next.Nodes["dev"].Status != NodeRunning {
			t.Fatalf("gate finished on running node should not change status: %s", res.Next.Nodes["dev"].Status)
		}
	})

	t.Run("non-matching turn settled session or turnKey does not settle node", func(t *testing.T) {
		st := stepNewPendingState(stepBaseSpec())
		st.Status = RunRunning
		st.Nodes["dev"].Status = NodeRunning
		st.Nodes["dev"].SessionID = "sess-dev"
		st.Nodes["dev"].ActiveTurnKey = "sdag-node-r1-dev-1-1"
		st.Nodes["dev"].ActiveTurnID = "tid-real"
		res := Step(st, stepEv(EventTurnSettled, 1, func(e *Event) {
			e.NodeID = "dev"
			e.TurnKey = "sdag-node-r1-dev-1-1-other"
			e.TurnID = "tid-other"
			e.SessionID = "sess-unrelated"
			e.OutputText = `{"verdict":"PASS"}`
		}))
		if res.Next.Nodes["dev"].Status != NodeRunning {
			t.Fatalf("mismatched TurnID/TurnKey/session must not settle running node: %s", res.Next.Nodes["dev"].Status)
		}
	})
}
