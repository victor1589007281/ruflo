package sdag

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func toolCallEv(offset int, toolName, ccid string, args map[string]any) Event {
	return stepEv(EventToolAction, offset, func(e *Event) {
		e.ID = fmt.Sprintf("tool-ev-%d", offset)
		e.Tool = &ToolCall{ToolName: toolName, ClientCallID: ccid, Args: args}
	})
}

func TestStepTools(t *testing.T) {
	baseReady := func() *DagRunState {
		st := Step(stepNewPendingState(stepBaseSpec()), stepEv(EventStarted, 0, nil)).Next
		// clear initial outbox so wake assertions are explicit
		st.Coordinator.PendingOutbox = nil
		st.LastWokenInboxSeq = st.InboxSeq
		return st
	}

	t.Run("dag_dispatch model_locked top-level and nested", func(t *testing.T) {
		st := baseReady()
		for mi, args := range []map[string]any{
			{"nodeIds": []string{"dev"}, "model": "other"},
			{"nodeIds": []string{"dev"}, "options": map[string]any{"model": "other"}},
			{"nodeIds": []string{"dev"}, "list": []any{map[string]any{"model": "other"}}},
		} {
			res := Step(st, toolCallEv(1, ToolDispatch, fmt.Sprintf("mc-%d-%s", mi, resKey(args)), args))
			if res.Err == nil || !res.Skip || res.Next != st {
				t.Fatalf("expected model_locked Err and Skip, got %+v", res)
			}
			se, ok := res.Err.(*SDagError)
			if !ok || se.Code != "model_locked" {
				t.Fatalf("expected SDagError code model_locked, got %v", res.Err)
			}
		}
	})

	t.Run("dag_dispatch clientCallId idempotent replay returns cached reply without re-dispatch", func(t *testing.T) {
		st := baseReady()
		res1 := Step(st, toolCallEv(1, ToolDispatch, "call-dup-1", map[string]any{"nodeIds": []string{"dev"}}))
		if res1.Skip || res1.Reply == nil || res1.Next.Nodes["dev"].Status != NodeDispatching {
			t.Fatalf("first dispatch should execute: %+v", res1)
		}
		if _, ok := res1.Next.ToolResults["call-dup-1"]; !ok {
			t.Fatal("ToolResults cache entry not stored for clientCallId")
		}
		before := stepSnapshot(t, res1.Next)
		// Replay with different ev.ID but same clientCallId
		res2 := Step(res1.Next, toolCallEv(2, ToolDispatch, "call-dup-1", map[string]any{"nodeIds": []string{"dev"}}))
		stepMustNotMutate(t, res1.Next, before, func() {})
		if !res2.Skip || res2.Next != res1.Next || len(res2.Effects) != 0 {
			t.Fatalf("replay should Skip and produce no effects: %+v", res2)
		}
		if fmt.Sprint(res2.Reply) != fmt.Sprint(res1.Reply) {
			t.Fatalf("replay reply mismatch: %v vs %v", res2.Reply, res1.Reply)
		}
	})

	t.Run("dag_dispatch failed node with onFailure ask_coordinator allowed, fail_fast rejected", func(t *testing.T) {
		st := baseReady()
		st.Nodes["dev"].Status = NodeFailed
		res := Step(st, toolCallEv(1, ToolDispatch, "retry-failed-1", map[string]any{"nodeIds": []string{"dev"}}))
		rs := res.Reply["results"].([]map[string]any)
		if rs[0]["accepted"] != true || res.Next.Nodes["dev"].Status != NodeDispatching {
			t.Fatalf("dag_dispatch on failed node (ask_coordinator default) should accept: %+v", res.Reply)
		}
		st.Spec.Nodes[0].OnFailure = "fail_fast"
		st.Nodes["dev"].Status = NodeFailed
		res2 := Step(st, toolCallEv(2, ToolDispatch, "retry-failed-2", map[string]any{"nodeIds": []string{"dev"}}))
		rs2 := res2.Reply["results"].([]map[string]any)
		if rs2[0]["accepted"] != false {
			t.Fatalf("dag_dispatch on failed node with fail_fast should reject: %+v", rs2)
		}
	})

	t.Run("clientCallId via args[clientCallId] and ToolResults cap 200", func(t *testing.T) {
		st := baseReady()
		st.ToolResults = map[string]ToolCacheEntry{}
		for i := 0; i < 205; i++ {
			st.ToolResults[fmt.Sprintf("old-%03d", i)] = ToolCacheEntry{Tool: ToolCheckpoint, Result: map[string]any{"ok": true}, At: stepTestT0.Add(time.Duration(i) * time.Second)}
		}
		res := Step(st, stepEv(EventToolAction, 300, func(e *Event) {
			e.Tool = &ToolCall{ToolName: ToolCheckpoint, Args: map[string]any{"summary": "s", "expectedNext": "n", "clientCallId": "args-ccid-1"}}
		}))
		if len(res.Next.ToolResults) > 200 {
			t.Fatalf("ToolResults should be pruned to <=200, got %d", len(res.Next.ToolResults))
		}
		if _, ok := res.Next.ToolResults["args-ccid-1"]; !ok {
			t.Fatal("clientCallId from args map should also be cached")
		}
		// replay via Tool.ClientCallID matches args-stored ccid
		res2 := Step(res.Next, toolCallEv(301, ToolCheckpoint, "args-ccid-1", map[string]any{"summary": "DIFFERENT"}))
		if !res2.Skip || res2.Reply["ok"] != true {
			t.Fatal("replay after args-key caching should hit ToolResults")
		}
	})

	t.Run("dag_propose_patch safe paths applied atomically by index and nodeID", func(t *testing.T) {
		st := baseReady()
		st.SpecVersion = 4
		modelBefore := st.Spec.Nodes[0].Model
		res := Step(st, toolCallEv(1, ToolProposePatch, "patch-safe-1", map[string]any{
			"reason": "refine prompts and retry",
			"patch": []any{
				map[string]any{"op": "replace", "path": "/nodes/0/prompt", "value": "new prompt for {{params.feature}}"},
				map[string]any{"op": "replace", "path": "/nodes/dev/retry/maxAttempts", "value": float64(4)},
				map[string]any{"op": "add", "path": "/nodes/dev/retry/backoffMs", "value": float64(2500)},
				map[string]any{"op": "replace", "path": "/coordinator/charter", "value": "updated charter"},
			},
		}))
		if res.Err != nil {
			t.Fatalf("unexpected error: %v", res.Err)
		}
		n := res.Next
		if res.Reply["applied"] != true || res.Reply["requiresApproval"] != false || res.Reply["specVersion"] != 5 {
			t.Fatalf("bad patch reply: %+v", res.Reply)
		}
		if n.Spec.Nodes[0].Prompt != "new prompt for {{params.feature}}" || n.Spec.Nodes[0].Retry == nil || n.Spec.Nodes[0].Retry.MaxAttempts != 4 || n.Spec.Nodes[0].Retry.BackoffMs != 2500 || n.Spec.Coordinator.Charter != "updated charter" {
			t.Fatalf("safe patch not applied to spec: %+v", n.Spec.Nodes[0])
		}
		if n.Spec.Nodes[0].Model != modelBefore {
			t.Fatal("patch must not touch node model snapshot")
		}
		// original state untouched
		if st.Spec.Nodes[0].Prompt == "new prompt for {{params.feature}}" {
			t.Fatal("input spec mutated")
		}
	})

	t.Run("dag_propose_patch sensitive paths require approval and apply nothing", func(t *testing.T) {
		st := baseReady()
		st.Spec.FeedbackEdges = []FeedbackEdgeSpec{{ID: "fb", From: "rev", To: "dev", MaxIterations: 3, OnExhausted: "fail"}}
		st.Spec.Nodes = append(st.Spec.Nodes, NodeSpec{ID: "ap", Kind: "approval"})
		sensitivePaths := []string{"/nodes/0/model", "/coordinator/model", "/budget/maxTotalTokens", "/feedbackEdges/0/maxIterations"}
		for i, p := range sensitivePaths {
			res := Step(st, toolCallEv(10+i, ToolProposePatch, fmt.Sprintf("sp-%d", i), map[string]any{
				"reason": "try sneaking model change",
				"patch": []any{
					map[string]any{"op": "replace", "path": "/nodes/0/prompt", "value": "should NOT be applied"},
					map[string]any{"op": "replace", "path": p, "value": "evil"},
				},
			}))
			n := res.Next
			if res.Err != nil {
				t.Fatalf("path %s returned unexpected Err: %v", p, res.Err)
			}
			if res.Reply["applied"] != false || res.Reply["requiresApproval"] != true || res.Reply["decisionId"] == nil {
				t.Fatalf("path %s expected approval response, got %+v", p, res.Reply)
			}
			if n.Spec.Nodes[0].Prompt == "should NOT be applied" {
				t.Fatalf("sensitive patch on %s partially applied safe prompt change!", p)
			}
			if n.SpecVersion != st.SpecVersion {
				t.Fatal("sensitive patch must not bump SpecVersion")
			}
			decs := openDecisionsByReason(n, "coordinator")
			if len(decs) != 1 || decs[0].Options[0].Value != "approve" || decs[0].Options[1].Value != "reject" {
				t.Fatalf("expected OpenDecision reason=coordinator approve/reject, got %+v", decs)
			}
		}
		// deleting approval node via remove op
		resDel := Step(st, toolCallEv(30, ToolProposePatch, "sp-del-ap", map[string]any{
			"patch": []any{map[string]any{"op": "remove", "path": "/nodes/ap"}},
		}))
		if resDel.Reply["requiresApproval"] != true || resDel.Reply["applied"] != false {
			t.Fatalf("removing approval node must require approval: %+v", resDel.Reply)
		}
		// retry whole retry object path & invalid maxAttempts value rejected with error
		resInv := Step(st, toolCallEv(31, ToolProposePatch, "sp-bad-val", map[string]any{
			"patch": []any{map[string]any{"op": "replace", "path": "/nodes/dev/retry", "value": map[string]any{"maxAttempts": float64(99)}}},
		}))
		if resInv.Err == nil {
			t.Fatal("retry.maxAttempts=99 patch should be rejected with 400 invalid_spec")
		}
	})

	t.Run("dag_run_gate declared gates only and gateId filtering", func(t *testing.T) {
		sp := stepBaseSpec()
		sp.Nodes[0].Acceptance = &AcceptanceSpec{Gates: []GateSpec{
			{ID: "unit", Command: "go test ./..."},
			{ID: "build", Command: "go build ./..."},
		}}
		st := Step(stepNewPendingState(sp), stepEv(EventStarted, 0, nil)).Next
		st.Coordinator.PendingOutbox = nil
		st.LastWokenInboxSeq = st.InboxSeq

		// specific gateId
		r1 := Step(st, toolCallEv(1, ToolRunGate, "g-1", map[string]any{"nodeId": "dev", "gateId": "build"}))
		if r1.Reply["accepted"] != true || r1.Next.Nodes["dev"].GateRunSeq != 1 || r1.Next.Nodes["dev"].Status != NodeVerifying {
			t.Fatalf("dag_run_gate failed: %+v", r1.Reply)
		}
		ge := findGateEffect(r1.Effects, "dev")
		if ge == nil || len(ge.Gates) != 1 || ge.Gates[0].ID != "build" {
			t.Fatalf("expected only build gate, got %+v", ge)
		}
		// no gateId -> all declared
		r2 := Step(st, toolCallEv(2, ToolRunGate, "g-2", map[string]any{"nodeId": "dev"}))
		ge2 := findGateEffect(r2.Effects, "dev")
		if ge2 == nil || len(ge2.Gates) != 2 || r2.Reply["gateRunSeq"] != 1 {
			t.Fatalf("dag_run_gate all declared gates wrong: %+v", r2.Reply)
		}
		// no matching gateId -> accepted:false no_matching_gate
		r3 := Step(st, toolCallEv(3, ToolRunGate, "g-3", map[string]any{"nodeId": "dev", "gateId": "rm-rf"}))
		if r3.Reply["accepted"] != false || r3.Reply["reason"] != "no_matching_gate" {
			t.Fatalf("unknown gateId must not run arbitrary command: %+v", r3.Reply)
		}
		// kind=gate node uses node.gate with id command
		spG := SessionDagSpec{Coordinator: CoordinatorSpec{Model: "cm"}, Nodes: []NodeSpec{{ID: "cg", Kind: "gate", Gate: &NodeGateSpec{Command: "make"}}}}
		// keep cg non-ready so auto-run doesn't consume gateRunSeq (edge from missing? use manual init state)
		stG := stepNewPendingState(spG)
		stG.Status = RunRunning
		stG.Nodes["cg"].Status = NodeReady
		stG.Nodes["cg"].NextRetryAt = nil
		rg := Step(stG, toolCallEv(4, ToolRunGate, "g-4", map[string]any{"nodeId": "cg", "gateId": "command"}))
		if rg.Reply["accepted"] != true || countEffects(rg.Effects, EffectRunGates) != 1 {
			t.Fatalf("dag_run_gate on node.gate command failed: %+v effects=%+v", rg.Reply, rg.Effects)
		}
		// missing nodeId -> Err
		rErr := Step(st, toolCallEv(5, ToolRunGate, "g-5", map[string]any{}))
		if rErr.Err == nil {
			t.Fatal("missing nodeId should return error")
		}
	})

	t.Run("dag_request_decision blocking vs non-blocking and no self-wake when coordinator busy", func(t *testing.T) {
		st := baseReady()
		st.Coordinator.ActiveTurnKey = "sdag-wake-r1-active"
		res := Step(st, toolCallEv(1, ToolRequestDecision, "rd-1", map[string]any{
			"question":     "Which API version should I target?",
			"blocking":     true,
			"nodeId":       "dev",
			"options":      []any{map[string]any{"value": "v1", "label": "V1"}, map[string]any{"value": "v2", "label": "V2"}},
			"clientCallId": "rd-1",
		}))
		n := res.Next
		if n.Nodes["dev"].Status != NodeWaitingHuman {
			t.Fatalf("blocking decision should set node waiting_human: %s", n.Nodes["dev"].Status)
		}
		if res.Reply["status"] != "open" || res.Reply["decisionId"] == "" || res.Reply["decisionId"] == nil {
			t.Fatalf("bad request_decision reply: %+v", res.Reply)
		}
		if n.Coordinator.PendingOutbox != nil {
			t.Fatal("tool action during coordinator active turn must NOT create self-wake PendingOutbox")
		}
		// non-blocking on fresh state does not change node status
		st2 := baseReady()
		st2.Coordinator.ActiveTurnKey = "busy-turn"
		r2 := Step(st2, toolCallEv(2, ToolRequestDecision, "rd-2", map[string]any{"question": "fyi?", "blocking": false}))
		if r2.Next.Nodes["dev"].Status != NodeReady || len(r2.Next.OpenDecisions) != 1 || len(r2.Next.OpenDecisions[0].Options) != 2 {
			t.Fatalf("non-blocking request_decision wrong: %+v", r2.Next.OpenDecisions)
		}
	})

	t.Run("dag_read_state routed to Step omits runTokenHash and returns node summary", func(t *testing.T) {
		st := baseReady()
		st.Coordinator.RunTokenHash = "super-secret-hash"
		res := Step(st, toolCallEv(1, ToolReadState, "rs-1", map[string]any{"includeOutputs": true}))
		if res.Err != nil || res.Reply["runId"] != "r1" {
			t.Fatalf("dag_read_state failed: %v %+v", res.Err, res.Reply)
		}
		s := fmt.Sprint(res.Reply)
		if strings.Contains(s, "super-secret-hash") {
			t.Fatal("dag_read_state must not leak runTokenHash")
		}
	})

	t.Run("unknown tool returns error and invalid ToolCall rejected", func(t *testing.T) {
		st := baseReady()
		r := Step(st, toolCallEv(1, "dag_bogus", "u-1", map[string]any{}))
		if r.Err == nil {
			t.Fatal("unknown tool should return error")
		}
		r2 := Step(st, Event{Type: EventToolAction, At: stepTestT0})
		if r2.Err == nil {
			t.Fatal("missing ToolCall should return error")
		}
	})
}

func resKey(m map[string]any) string {
	for k := range m {
		if k != "nodeIds" {
			return k
		}
	}
	return "plain"
}
