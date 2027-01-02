package sdag

// ForwardClosure returns start plus all node IDs transitively reachable from start
// via forward edges (BFS discovery order, deduplicated).
func ForwardClosure(edges []EdgeSpec, start string) []string {
	if start == "" {
		return nil
	}
	adj := map[string][]string{}
	for _, e := range edges {
		adj[e.From] = append(adj[e.From], e.To)
	}
	seen := map[string]bool{start: true}
	out := []string{start}
	queue := []string{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range adj[cur] {
			if nxt != "" && !seen[nxt] {
				seen[nxt] = true
				out = append(out, nxt)
				queue = append(queue, nxt)
			}
		}
	}
	return out
}

// GraphHasCycle runs Kahn's algorithm over nodeIDs using forward edges.
// Edges with endpoints outside nodeIDs are ignored.
func GraphHasCycle(nodeIDs []string, edges []EdgeSpec) bool {
	_, ok := GraphTopologicalSort(nodeIDs, edges)
	return !ok
}

// GraphTopologicalSort returns a topological ordering of nodeIDs (Kahn's algorithm)
// and whether the forward edge set is acyclic.
func GraphTopologicalSort(nodeIDs []string, edges []EdgeSpec) ([]string, bool) {
	inSet := make(map[string]bool, len(nodeIDs))
	indeg := map[string]int{}
	adj := map[string][]string{}
	for _, id := range nodeIDs {
		if !inSet[id] {
			inSet[id] = true
			indeg[id] = 0
		}
	}
	for _, e := range edges {
		if inSet[e.From] && inSet[e.To] {
			adj[e.From] = append(adj[e.From], e.To)
			indeg[e.To]++
		}
	}
	queue := make([]string, 0, len(indeg))
	seenQ := map[string]bool{}
	for _, id := range nodeIDs {
		if indeg[id] == 0 && !seenQ[id] {
			seenQ[id] = true
			queue = append(queue, id)
		}
	}
	order := make([]string, 0, len(indeg))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		order = append(order, cur)
		for _, nxt := range adj[cur] {
			indeg[nxt]--
			if indeg[nxt] == 0 && !seenQ[nxt] {
				seenQ[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	// guard duplicate roots queueing (indeg==0 checked once, fine)
	return order, len(order) == len(indeg)
}

func graphSpecNodeByID(spec *SessionDagSpec, id string) *NodeSpec {
	if spec == nil || id == "" {
		return nil
	}
	for i := range spec.Nodes {
		if spec.Nodes[i].ID == id {
			return &spec.Nodes[i]
		}
	}
	return nil
}

func graphIncomingEdges(edges []EdgeSpec, to string) []EdgeSpec {
	var out []EdgeSpec
	for _, e := range edges {
		if e.To == to {
			out = append(out, e)
		}
	}
	return out
}
