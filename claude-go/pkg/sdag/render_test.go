package sdag

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func renderTestSpec() SessionDagSpec {
	return SessionDagSpec{
		Name:        "render-demo",
		Coordinator: CoordinatorSpec{Model: "coord-model", ExecutionTrack: "bunny", Charter: "ship safely"},
		Nodes: []NodeSpec{
			{ID: "dev", Kind: "work", Model: "dev-model", ExecutionTrack: "rc", Prompt: "Build {{params.feature}} using {{ inputs.summary }} and {{inputs.dev.verdict}}; fb={{feedback.block}} iter={{feedback.iteration}} findings={{feedback.findings}} unknown={{missing.var}}"},
			{ID: "rev", Kind: "review", Model: "rev-model", Prompt: "Review {{inputs.dev.verdict}} / {{inputs.dev.outputs.summary}}"},
		},
		Edges: []EdgeSpec{
			{From: "dev", To: "rev", InputMapping: map[string]string{"summary": "nodes.dev.outputs.summary"}},
		},
	}
}

func TestRenderWakeContents(t *testing.T) {
	sp := renderTestSpec()
	st := &DagRunState{
		RunID:       "run-render-1",
		Spec:        sp,
		SpecVersion: 3,
		Status:      RunRunning,
		UpdatedAt:   time.Now(),
		Coordinator: CoordinatorState{Model: "coord-model", ExecutionTrack: "bunny", LastCheckpoint: "ckpt-abc", ExpectedNext: "dispatch rev"},
		Nodes: map[string]*NodeState{
			"dev": {NodeID: "dev", Status: NodeSucceeded, Iteration: 1, Attempt: 1, Model: "dev-model", ExecutionTrack: "rc", Verdict: "PASS"},
			"rev": {NodeID: "rev", Status: NodeReady, Iteration: 1, Attempt: 0, Model: "rev-model"},
		},
		Inbox:         []InboxItem{{Seq: 1, Type: "run.started", Summary: "run initialized"}, {Seq: 2, Type: "node.succeeded", NodeID: "dev", Summary: "dev succeeded"}},
		InboxSeq:      2,
		FeedbackIters: map[string]int{"fb1": 1},
		ToolsBaseURL:  "http://127.0.0.1:18089/sdag-tools/",
	}
	w := RenderWake(st, st.ToolsBaseURL)
	if len(w) >= 16*1024 {
		t.Fatalf("RenderWake too large: %d bytes", len(w))
	}
	if len(w) >= 8*1024 {
		t.Fatalf("RenderWake should be concise (<8KB for 2 nodes), got %d bytes", len(w))
	}
	for _, tool := range []string{ToolReadState, ToolInspect, ToolDispatch, ToolProposePatch, ToolRunGate, ToolRequestDecision, ToolCheckpoint} {
		if !strings.Contains(w, tool) {
			t.Fatalf("RenderWake missing tool %s", tool)
		}
	}
	if !strings.Contains(w, WakeTokenPlaceholder) {
		t.Fatal("RenderWake missing WakeTokenPlaceholder")
	}
	// Placeholder only inside _auth bodies (not header bare token field)
	if strings.Count(w, WakeTokenPlaceholder) != 7 {
		t.Fatalf("expected WakeTokenPlaceholder 7 times (one per curl example), got %d", strings.Count(w, WakeTokenPlaceholder))
	}
	if !strings.Contains(w, "http://127.0.0.1:18089/sdag-tools/dag_dispatch") {
		t.Fatal("RenderWake should trim trailing slash and append tool name cleanly")
	}
	for _, s := range []string{"dev-model", "rev-model", "succeeded", "ready", "ckpt-abc", "expectedNext", "fb1=1", "run-render-1"} {
		if !strings.Contains(w, s) {
			t.Fatalf("RenderWake missing content %q", s)
		}
	}
	if !strings.Contains(w, `"clientCallId":"c-run-render-1-`) {
		t.Fatal("RenderWake curl examples missing clientCallId")
	}
	if strings.Contains(w, "runTokenHash") {
		t.Fatal("RenderWake must not leak runTokenHash")
	}
}

func TestRenderWakeLargeGraphBounded(t *testing.T) {
	sp := renderTestSpec()
	sp.Nodes = sp.Nodes[:1]
	for i := 0; i < 99; i++ {
		sp.Nodes = append(sp.Nodes, NodeSpec{ID: fmt.Sprintf("node-%d", i), Kind: "review", Model: "very-long-model-alias-kimi-k2", Prompt: "x"})
	}
	st := &DagRunState{RunID: "r", Spec: sp, Status: RunRunning, Nodes: map[string]*NodeState{}}
	for _, n := range sp.Nodes {
		st.Nodes[n.ID] = &NodeState{NodeID: n.ID, Status: NodeRunning, Model: n.Model, LastError: strings.Repeat("err detail ", 40)}
	}
	w := RenderWake(st, "http://localhost:1/sdag-tools")
	if len(w) >= 16*1024 {
		t.Fatalf("RenderWake on 100 nodes exceeds 16KB: %d bytes", len(w))
	}
}

func TestRenderNodePrompt(t *testing.T) {
	sp := renderTestSpec()
	node := &NodeState{
		NodeID:    "dev",
		Status:    NodeReady,
		Iteration: 2,
		Verdict:   "FAIL",
		Outputs:   map[string]any{"summary": "did things"},
		InputContext: map[string]any{
			"summary": "mapped summary text",
			"params":  map[string]any{"feature": "auth-v2"},
		},
		FeedbackContext: "reviewer says fix auth",
	}
	all := map[string]*NodeState{
		"dev": {NodeID: "dev", Status: NodeSucceeded, Verdict: "PASS", Outputs: map[string]any{"summary": "up sum"}, LastOutput: "up last"},
	}
	p := RenderNodePrompt(&sp, node, all, "extra instruction here")
	for _, want := range []string{"Build auth-v2", "mapped summary text", "reviewer says fix auth", "iter=2", "extra instruction here", "Upstream handoff context"} {
		if !strings.Contains(p, want) {
			t.Fatalf("RenderNodePrompt missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "{{") {
		t.Fatalf("RenderNodePrompt left unreplaced placeholder:\n%s", p)
	}

	// nil spec, nil node, nil all must not panic
	if got := RenderNodePrompt(nil, nil, nil, ""); got != "" {
		t.Fatalf("nil node should return empty string, got %q", got)
	}
	_ = RenderNodePrompt(nil, &NodeState{NodeID: "n"}, nil, "e")

	// Template referencing inputs.<fromID>.verdict / lastOutput via review node
	revPrompt := RenderNodePrompt(&sp, &NodeState{NodeID: "rev", Status: NodeReady, Iteration: 1, InputContext: map[string]any{}}, all, "")
	if !strings.Contains(revPrompt, "PASS") {
		t.Fatalf("expected upstream verdict in review prompt, got:\n%s", revPrompt)
	}

	// 24KB truncation of single injected value
	big := strings.Repeat("a", 30*1024)
	sp.Nodes[0].Prompt = "{{inputs.big}}"
	p2 := RenderNodePrompt(&sp, &NodeState{NodeID: "dev", InputContext: map[string]any{"big": big}}, all, "")
	if len(p2) > 26*1024 {
		t.Fatalf("expected injected value truncated to ~24KB, got prompt length %d", len(p2))
	}
	if !strings.Contains(p2, "truncated") {
		t.Fatal("expected truncation note")
	}
}
