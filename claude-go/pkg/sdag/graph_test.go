package sdag

import "testing"

func TestGraphForwardClosure(t *testing.T) {
	edges := []EdgeSpec{
		{From: "a", To: "b"},
		{From: "b", To: "c"},
		{From: "a", To: "d"},
		{From: "c", To: "a"}, // cycle
		{From: "d", To: "d"}, // self-loop
	}
	got := ForwardClosure(edges, "b")
	want := map[string]bool{"a": true, "b": true, "c": true, "d": true}
	if len(got) != len(want) {
		t.Fatalf("closure = %v, want 4 items", got)
	}
	for _, id := range got {
		if !want[id] {
			t.Fatalf("unexpected id %q in %v", id, got)
		}
	}
	// starts from fe.To and includes fe.From if reachable
	closureFromReview := ForwardClosure([]EdgeSpec{{From: "dev", To: "rev"}, {From: "rev", To: "end"}}, "dev")
	if len(closureFromReview) != 3 {
		t.Fatalf("expected dev, rev, end closure, got %v", closureFromReview)
	}
	if g := ForwardClosure(edges, ""); len(g) != 0 {
		t.Fatalf("empty start should give empty closure, got %v", g)
	}
}

func TestGraphTopologicalSortAndCycle(t *testing.T) {
	nodes := []string{"a", "b", "c", "d"}
	dagEdges := []EdgeSpec{{From: "a", To: "b"}, {From: "b", To: "c"}, {From: "a", To: "c"}}
	order, ok := GraphTopologicalSort(nodes, dagEdges)
	if !ok || len(order) != 4 {
		t.Fatalf("expected DAG topological order, got %v ok=%v", order, ok)
	}
	pos := map[string]int{}
	for i, id := range order {
		pos[id] = i
	}
	for _, e := range dagEdges {
		if pos[e.From] >= pos[e.To] {
			t.Fatalf("topological violation: %v order %v", e, order)
		}
	}
	cyc := append(append([]EdgeSpec{}, dagEdges...), EdgeSpec{From: "c", To: "a"})
	if !GraphHasCycle(nodes, cyc) {
		t.Fatal("expected cycle detected")
	}
	selfLoop := []EdgeSpec{{From: "a", To: "a"}}
	if !GraphHasCycle([]string{"a"}, selfLoop) {
		t.Fatal("expected self-loop cycle")
	}
	// Edges referencing nodes outside nodeIDs must not create fake cycles
	if GraphHasCycle(nodes, []EdgeSpec{{From: "external", To: "a"}, {From: "a", To: "external"}}) {
		t.Fatal("external endpoints should be ignored by cycle check")
	}
}
