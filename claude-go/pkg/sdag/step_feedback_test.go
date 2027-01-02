package sdag

import (
	"strings"
	"testing"
	"time"
)

func feedbackSpec(onExhausted string, maxIt int) SessionDagSpec {
	return SessionDagSpec{
		Name:        "fb-dag",
		Coordinator: CoordinatorSpec{Model: "cm"},
		Nodes: []NodeSpec{
			{ID: "dev", Kind: "work", Model: "m-dev", Prompt: "code {{feedback.block}}", AutoDispatch: true},
			{ID: "rev", Kind: "review", Model: "m-rev", Prompt: "review", AutoDispatch: true, Acceptance: &AcceptanceSpec{RequireVerdict: true}},
			{ID: "end", Kind: "work", Model: "m-end", Prompt: "ship"},
		},
		Edges: []EdgeSpec{{From: "dev", To: "rev"}, {From: "rev", To: "end"}},
		FeedbackEdges: []FeedbackEdgeSpec{
			{ID: "fb1", From: "rev", To: "dev", MaxIterations: maxIt, OnExhausted: onExhausted},
		},
	}
}

func TestStepFeedbackLoopsAndDecisions(t *testing.T) {
	t.Run("FAIL verdict triggers feedback reset closure preserving session/model/worker and holds downstream", func(t *testing.T) {
		sp := feedbackSpec("ask_human", 2)
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		// dev auto-dispatched on start; set session/worker metadata on nodes
		st.Nodes["dev"].SessionID = "sess-dev-1"
		st.Nodes["dev"].WorkerID = "wk-7"
		st.Nodes["rev"].SessionID = "sess-rev-1"

		// dev turn completes with summary -> rev becomes ready & auto-dispatched
		rDev := Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "dev"; e.OutputText = "implemented v1" }))
		if rDev.Next.Nodes["dev"].Status != NodeSucceeded || rDev.Next.Nodes["rev"].Status != NodeDispatching {
			t.Fatalf("dev should succeed and rev auto-dispatch: %s / %s", rDev.Next.Nodes["dev"].Status, rDev.Next.Nodes["rev"].Status)
		}
		// rev turn settles with FAIL verdict
		rRev := Step(rDev.Next, stepEv(EventTurnSettled, 2, func(e *Event) {
			e.NodeID = "rev"
			e.OutputText = "```json\n{\"verdict\":\"FAIL\",\"outputs\":{\"issues\":[\"missing nil check\"]}}\n```\nNeeds nil guard in login"
		}))
		n := rRev.Next
		if n.FeedbackIters["fb1"] != 1 {
			t.Fatalf("FeedbackIters[fb1] should be 1, got %d", n.FeedbackIters["fb1"])
		}
		if n.Nodes["dev"].Iteration != 2 || n.Nodes["dev"].Attempt != 1 { // reset to attempt 0 then autoDispatch increments to 1
			t.Fatalf("dev should be iteration=2 redispatched attempt=1, got iter=%d att=%d status=%s", n.Nodes["dev"].Iteration, n.Nodes["dev"].Attempt, n.Nodes["dev"].Status)
		}
		if n.Nodes["rev"].Iteration != 2 || n.Nodes["rev"].Status != NodePending {
			t.Fatalf("rev in closure S should be reset to pending iter=2 (dev not succeeded yet), got iter=%d status=%s", n.Nodes["rev"].Iteration, n.Nodes["rev"].Status)
		}
		// downstream end must stay pending (never ready prematurely on feedback FAIL)
		if n.Nodes["end"].Status != NodePending {
			t.Fatalf("downstream end must not be marked ready prematurely on feedback FAIL: %+v", n.Nodes["end"])
		}
		// session/model/worker preserved
		if n.Nodes["dev"].SessionID != "sess-dev-1" || n.Nodes["dev"].WorkerID != "wk-7" || n.Nodes["dev"].Model != "m-dev" {
			t.Fatalf("feedback reset lost session/worker/model affinity: %+v", n.Nodes["dev"])
		}
		if n.Nodes["dev"].Verdict != "" || n.Nodes["rev"].Verdict != "" {
			t.Fatal("feedback reset should clear stale Verdict")
		}
		if !strings.Contains(n.Nodes["dev"].FeedbackContext, "nil guard") || !strings.Contains(n.Nodes["dev"].LastRenderedPrompt, "nil guard") {
			t.Fatalf("FeedbackContext / rendered prompt missing reviewer findings: ctx=%s prompt=%s", n.Nodes["dev"].FeedbackContext, n.Nodes["dev"].LastRenderedPrompt)
		}
		// feedback triggered inbox item present
		foundInbox := false
		for _, it := range n.Inbox {
			if it.Type == "feedback.triggered" {
				foundInbox = true
			}
		}
		if !foundInbox {
			t.Fatal("expected feedback.triggered inbox item")
		}
	})

	t.Run("feedback default when with PASS verdict does not trigger, run progresses to succeeded", func(t *testing.T) {
		sp := feedbackSpec("fail", 3)
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		st = Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "dev" })).Next
		st = Step(st, stepEv(EventTurnSettled, 2, func(e *Event) { e.NodeID = "rev"; e.OutputText = `{"verdict":"PASS"}` })).Next
		if st.FeedbackIters["fb1"] != 0 {
			t.Fatal("PASS verdict must not trigger default feedback when")
		}
		if st.Nodes["end"].Status != NodeReady {
			t.Fatalf("end should be ready after rev PASS, got %s", st.Nodes["end"].Status)
		}
		st = Step(st, stepEv(EventTurnSettled, 3, func(e *Event) { e.NodeID = "end" })).Next
		// end is manual dispatch so ready->running? Force via TurnSubmitted
		st.Nodes["end"].Status = NodeRunning
		st = Step(st, stepEv(EventTurnSettled, 4, func(e *Event) { e.ID = "end-settle"; e.NodeID = "end" })).Next
		if st.Status != RunSucceeded {
			t.Fatalf("run should complete once all nodes succeeded, got %s", st.Status)
		}
	})

	t.Run("feedback custom when expression on outputs", func(t *testing.T) {
		sp := feedbackSpec("fail", 2)
		sp.FeedbackEdges[0].When = `outputs.score < 5`
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		// rev with requireVerdict true requires verdict; set RequireVerdict false so output score alone drives
		sp.FeedbackEdges[0].When = `verdict == 'PASS' && outputs.score < 5`
		st.Spec = sp
		st.Nodes["rev"].Status = NodeRunning
		res := Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "rev"; e.OutputText = `{"verdict":"PASS","outputs":{"score":3}}` }))
		if res.Next.FeedbackIters["fb1"] != 1 {
			t.Fatalf("custom when expr should trigger feedback on low score, got %+v", res.Next.FeedbackIters)
		}
	})

	t.Run("feedback exhausted onExhausted=fail marks run failed", func(t *testing.T) {
		sp := feedbackSpec("fail", 1)
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		// First FAIL consumes 1 iteration (max 1) -> reset
		st = Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "dev" })).Next
		st = Step(st, stepEv(EventTurnSettled, 2, func(e *Event) { e.NodeID = "rev"; e.OutputText = `{"verdict":"FAIL"}` })).Next
		if st.Status != RunRunning || st.FeedbackIters["fb1"] != 1 {
			t.Fatalf("first feedback within maxIterations=1 should stay running: %s", st.Status)
		}
		// Second round -> rev FAIL again -> exhausted fail
		st = Step(st, stepEv(EventTurnSettled, 3, func(e *Event) { e.ID = "d2-settle"; e.NodeID = "dev" })).Next
		res := Step(st, stepEv(EventTurnSettled, 4, func(e *Event) { e.ID = "r2-fail"; e.NodeID = "rev"; e.OutputText = `{"verdict":"FAIL"}` }))
		if res.Next.Status != RunFailed || res.Next.Nodes["dev"].Status != NodeFailed || !strings.Contains(res.Next.ResultSummary, "feedback_exhausted") {
			t.Fatalf("expected feedback_exhausted fail: status=%s node=%s summary=%s", res.Next.Status, res.Next.Nodes["dev"].Status, res.Next.ResultSummary)
		}
	})

	t.Run("feedback exhausted ask_human + extend_once raises MaxIterations and resets closure", func(t *testing.T) {
		sp := feedbackSpec("ask_human", 1)
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		st = Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "dev" })).Next
		st = Step(st, stepEv(EventTurnSettled, 2, func(e *Event) { e.NodeID = "rev"; e.OutputText = `{"verdict":"FAIL"}` })).Next
		// exhaust immediately with maxIterations=1? First FAIL is allowed (0 < 1); now second FAIL exhausts
		st = Step(st, stepEv(EventTurnSettled, 3, func(e *Event) { e.ID = "dev2"; e.NodeID = "dev" })).Next
		res := Step(st, stepEv(EventTurnSettled, 4, func(e *Event) {
			e.ID = "rev2"
			e.NodeID = "rev"
			e.OutputText = `{"verdict":"FAIL","outputs":{"reason":"still wrong"}}`
		}))
		n := res.Next
		if n.Status != RunRunning || n.Nodes["dev"].Status != NodeWaitingHuman {
			t.Fatalf("ask_human exhaustion should keep run running and dev waiting_human: run=%s dev=%s", n.Status, n.Nodes["dev"].Status)
		}
		decs := openDecisionsByReason(n, "feedback_exhausted")
		if len(decs) != 1 || len(decs[0].Options) != 2 || decs[0].Options[0].Value != "extend_once" {
			t.Fatalf("bad feedback_exhausted options: %+v", decs)
		}
		// extend_once -> MaxIterations 2, SpecVersion+1, dev reset & auto dispatched
		specVerBefore := n.SpecVersion
		maxBefore := n.Spec.FeedbackEdges[0].MaxIterations
		rExt := Step(n, stepEv(EventDecisionAnswer, 5, func(e *Event) { e.DecisionID = decs[0].ID; e.Option = "extend_once"; e.Note = "please fix nil check" }))
		en := rExt.Next
		if en.Spec.FeedbackEdges[0].MaxIterations != maxBefore+1 || en.SpecVersion != specVerBefore+1 {
			t.Fatalf("extend_once should bump MaxIterations & SpecVersion: %d -> %d", maxBefore, en.Spec.FeedbackEdges[0].MaxIterations)
		}
		if en.Nodes["dev"].Status != NodeDispatching || en.Nodes["dev"].Iteration != 3 {
			t.Fatalf("extend_once should run feedback reset & autoDispatch dev: status=%s iter=%d", en.Nodes["dev"].Status, en.Nodes["dev"].Iteration)
		}
		// abort option on a fresh exhaustion decision -> run cancelled
		ra := Step(n, stepEv(EventDecisionAnswer, 6, func(e *Event) { e.ID = "ans-abort"; e.DecisionID = decs[0].ID; e.Option = "abort" }))
		if ra.Next.Status != RunCancelled {
			t.Fatalf("abort on feedback_exhausted should cancel run, got %s", ra.Next.Status)
		}
	})

	t.Run("decision not found returns 404 SDagError and Skip", func(t *testing.T) {
		st := stepNewPendingState(stepBaseSpec())
		st.Status = RunRunning
		res := Step(st, stepEv(EventDecisionAnswer, 1, func(e *Event) { e.DecisionID = "does-not-exist"; e.Option = "approve" }))
		if res.Err == nil || !res.Skip {
			t.Fatalf("expected Err and Skip on missing decision: %+v", res)
		}
		if se, ok := res.Err.(*SDagError); !ok || se.Code != "decision_not_found" || se.Status != 404 {
			t.Fatalf("expected 404 decision_not_found SDagError, got %v", res.Err)
		}
	})

	t.Run("feedback closure interrupt running nodes with active turns", func(t *testing.T) {
		// dev -> rev -> helper (helper reachable from dev via dev->rev->helper, plus dev->helper; S from fe.To=dev includes all reachable)
		sp := SessionDagSpec{
			Coordinator: CoordinatorSpec{Model: "cm"},
			Nodes: []NodeSpec{
				{ID: "dev", Kind: "work", Model: "m", Prompt: "p"},
				{ID: "rev", Kind: "review", Model: "m", Prompt: "p", Acceptance: &AcceptanceSpec{RequireVerdict: true}},
				{ID: "sub", Kind: "work", Model: "m", Prompt: "p"},
			},
			Edges:         []EdgeSpec{{From: "dev", To: "rev"}, {From: "dev", To: "sub"}},
			FeedbackEdges: []FeedbackEdgeSpec{{ID: "fb", From: "rev", To: "dev", When: `verdict == 'FAIL'`, MaxIterations: 2, OnExhausted: "fail"}},
		}
		st := stepNewPendingState(sp)
		st.Status = RunRunning
		st.Nodes["dev"].Status = NodeSucceeded
		st.Nodes["rev"].Status = NodeRunning
		st.Nodes["sub"].Status = NodeRunning
		st.Nodes["sub"].ActiveTurnKey = "tk-sub"
		st.Nodes["sub"].ActiveTurnID = "tid-sub"
		res := Step(st, stepEv(EventTurnSettled, 1, func(e *Event) { e.NodeID = "rev"; e.TurnKey = ""; e.OutputText = `{"verdict":"FAIL"}` }))
		if countEffects(res.Effects, EffectInterruptNode) != 1 {
			t.Fatalf("expected interrupt for running node sub in reset closure, got %+v", res.Effects)
		}
		if res.Next.Nodes["sub"].Iteration != 2 || res.Next.Nodes["sub"].Status != NodePending {
			t.Fatalf("sub should be reset to pending iter=2: %+v", res.Next.Nodes["sub"])
		}
	})

	t.Run("EventSessionProvisioned, EventRestored, EventGoalStatus, EventRetryNode, node_timeout timer", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Nodes[0].TimeoutMs = 1000
		sp.Nodes[0].OnFailure = "ask_coordinator"
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		// provision node session
		rp := Step(st, stepEv(EventSessionProvisioned, 1, func(e *Event) {
			e.NodeID = "dev"
			e.Session = &ResolvedSession{SessionID: "prov-sess-1", WorkerID: "pw-1", ExecutionTrack: "bunny", Model: "m-dev"}
		}))
		if rp.Next.Nodes["dev"].SessionID != "prov-sess-1" || rp.Next.Nodes["dev"].WorkerID != "pw-1" {
			t.Fatalf("session provision not applied: %+v", rp.Next.Nodes["dev"])
		}
		// restore appends inbox
		rr := Step(rp.Next, stepEv(EventRestored, 2, nil))
		if rr.Next.InboxSeq != rp.Next.InboxSeq+1 {
			t.Fatal("EventRestored should append inbox item")
		}
		// goal status failed on running node -> onFailure
		rgBase := rr.Next
		rgBase.Nodes["dev"].Status = NodeRunning
		rg := Step(rgBase, stepEv(EventGoalStatus, 3, func(e *Event) { e.NodeID = "dev"; e.Status = "failed"; e.Reason = "goal unmet" }))
		if rg.Next.Nodes["dev"].Status != NodeFailed {
			t.Fatalf("goal failed should apply ask_coordinator -> node failed: %s", rg.Next.Nodes["dev"].Status)
		}
		// EventRetryNode redispatches failed node with instruction
		rRetry := Step(rg.Next, stepEv(EventRetryNode, 4, func(e *Event) { e.NodeID = "dev"; e.Instruction = "use smaller steps" }))
		if rRetry.Next.Nodes["dev"].Status != NodeDispatching || !strings.Contains(rRetry.Next.Nodes["dev"].LastRenderedPrompt, "use smaller steps") {
			t.Fatalf("EventRetryNode should dispatch with instruction: %+v", rRetry.Next.Nodes["dev"])
		}
		// node_timeout timer interrupts and fails (maxAttempts default 1, onFailure ask_coordinator)
		rt := Step(rRetry.Next, stepEv(EventTimer, 5, func(e *Event) { e.Reason = "node_timeout"; e.NodeID = "dev" }))
		if rt.Next.Nodes["dev"].Status != NodeFailed || countEffects(rt.Effects, EffectInterruptNode) != 1 {
			t.Fatalf("node_timeout timer should interrupt and fail node: %+v", rt.Next.Nodes["dev"])
		}
		// retry node on terminal run skipped
		rtNext := rt.Next
		rtNext.Status = RunFailed
		rSkip := Step(rtNext, stepEv(EventRetryNode, 6, func(e *Event) { e.ID = "rt-term"; e.NodeID = "dev" }))
		if !rSkip.Skip {
			t.Fatal("EventRetryNode on terminal run must skip")
		}
		_ = time.Second
	})
}
