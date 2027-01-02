package sdag

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

func stepHandleToolEvent(state *DagRunState, ev Event, now time.Time) StepResult {
	tool := ev.Tool
	if tool == nil || tool.ToolName == "" {
		return StepResult{Next: state, Skip: true, Err: NewError(400, "invalid_spec", "EventToolAction missing Tool or ToolName")}
	}
	ccid := tool.ClientCallID
	if ccid == "" && tool.Args != nil {
		if s, ok := tool.Args["clientCallId"].(string); ok {
			ccid = s
		}
	}
	if ccid != "" && state.ToolResults != nil {
		if cached, ok := state.ToolResults[ccid]; ok {
			return StepResult{Next: state, Skip: true, Reply: cached.Result}
		}
	}

	next := stepDeepCopyState(state)
	next.UpdatedAt = now
	if next.ToolResults == nil {
		next.ToolResults = map[string]ToolCacheEntry{}
	}
	if next.RecentEventIDs == nil {
		next.RecentEventIDs = map[string]time.Time{}
	}
	if ev.ID != "" {
		next.RecentEventIDs[ev.ID] = now
	}
	stepPruneEventIDs(next, now)

	var effects []Effect
	reply, terr, postAdvance := stepExecuteTool(next, tool.ToolName, tool.Args, &effects, now)
	if terr != nil {
		// Business rejection: do not persist partial changes (actor turns Err into error reply without CAS).
		return StepResult{Next: state, Skip: true, Err: terr}
	}
	if reply == nil {
		reply = map[string]any{}
	}
	if ccid != "" {
		next.ToolResults[ccid] = ToolCacheEntry{Tool: tool.ToolName, Result: reply, At: now}
		stepPruneToolResults(next)
	}
	if postAdvance && next.Status == RunRunning {
		// stepAdvance -> stepWakeCheck respects Coordinator.ActiveTurnKey != "" and PendingOutbox != nil,
		// so a coordinator executing tools inside its own turn never self-wakes.
		stepAdvance(next, &effects, now)
	}
	return StepResult{Next: next, Effects: effects, Reply: reply}
}

func stepPruneToolResults(next *DagRunState) {
	if len(next.ToolResults) <= stepToolCacheMax {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	all := make([]kv, 0, len(next.ToolResults))
	for k, v := range next.ToolResults {
		all = append(all, kv{k, v.At})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].t.Equal(all[j].t) {
			return all[i].k < all[j].k
		}
		return all[i].t.Before(all[j].t)
	})
	for i := 0; i < len(all)-stepToolCacheMax; i++ {
		delete(next.ToolResults, all[i].k)
	}
}

func stepArgsContainModel(v any) bool {
	switch m := v.(type) {
	case map[string]any:
		for k, val := range m {
			if k == "model" {
				return true
			}
			if stepArgsContainModel(val) {
				return true
			}
		}
	case []any:
		for _, item := range m {
			if stepArgsContainModel(item) {
				return true
			}
		}
	case []map[string]any:
		for _, item := range m {
			if stepArgsContainModel(item) {
				return true
			}
		}
	}
	return false
}

func stepExecuteTool(next *DagRunState, name string, args map[string]any, effects *[]Effect, now time.Time) (map[string]any, error, bool) {
	if args == nil {
		args = map[string]any{}
	}
	switch name {
	case ToolDispatch:
		return stepToolDispatch(next, args, effects, now)
	case ToolProposePatch:
		return stepToolProposePatch(next, args, now)
	case ToolRunGate:
		return stepToolRunGate(next, args, effects, now)
	case ToolRequestDecision:
		return stepToolRequestDecision(next, args, now)
	case ToolCheckpoint:
		summary := stepArgString(args, "summary")
		expectedNext := stepArgString(args, "expectedNext")
		next.Coordinator.LastCheckpoint = summary
		next.Coordinator.ExpectedNext = expectedNext
		// Intentionally NO inbox append and NO advance -> never self-wakes on checkpoint.
		return map[string]any{"ok": true}, nil, false
	case ToolReadState:
		return stepToolReadStateSummary(next, args), nil, false
	default:
		return nil, NewError(400, "invalid_spec", fmt.Sprintf("unsupported tool %q routed to Step", name)), false
	}
}

func stepToolDispatch(next *DagRunState, args map[string]any, effects *[]Effect, now time.Time) (map[string]any, error, bool) {
	if stepArgsContainModel(args) {
		return nil, NewError(400, "model_locked", "model is locked by user spec and cannot be overridden in dag_dispatch"), false
	}
	if next.Status.Terminal() {
		return nil, NewError(409, "run_terminal", "cannot dispatch on a terminal run"), false
	}
	nodeIDs := stepArgStringSlice(args["nodeIds"])
	if len(nodeIDs) == 0 {
		if single := stepArgString(args, "nodeId"); single != "" {
			nodeIDs = []string{single}
		}
	}
	extras := map[string]string{}
	switch em := args["extraInstructions"].(type) {
	case map[string]any:
		for k, v := range em {
			if s, ok := v.(string); ok {
				extras[k] = s
			}
		}
	case map[string]string:
		for k, v := range em {
			extras[k] = v
		}
	}

	results := make([]map[string]any, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		ns, ok := next.Nodes[id]
		nspec := graphSpecNodeByID(&next.Spec, id)
		if !ok || ns == nil || nspec == nil {
			results = append(results, map[string]any{"nodeId": id, "accepted": false, "reason": "node_not_found"})
			continue
		}
		onFailure := nspec.OnFailure
		if onFailure == "" {
			onFailure = "ask_coordinator"
		}
		accept := false
		reason := ""
		switch {
		case ns.Status == NodeReady:
			if nspec.Kind == "approval" {
				reason = "approval_node_requires_decision"
			} else {
				accept = true
			}
		case ns.Status == NodeFailed:
			if onFailure == "fail_fast" {
				reason = "on_failure_fail_fast_no_manual_dispatch"
			} else if nspec.Kind == "work" || nspec.Kind == "review" {
				accept = true
			} else {
				reason = "node_failed"
			}
		default:
			reason = "node_not_ready:" + string(ns.Status)
		}

		if !accept {
			results = append(results, map[string]any{"nodeId": id, "accepted": false, "reason": reason})
			continue
		}
		if nspec.Kind == "gate" {
			ns.NextRetryAt = nil
			stepStartNodeGate(next, ns, stepNodeGateCommandGates(nspec), effects, now)
			results = append(results, map[string]any{
				"nodeId":     id,
				"accepted":   true,
				"gateRunSeq": ns.GateRunSeq,
			})
		} else {
			ns.NextRetryAt = nil // manual dispatch overrides pending backoff
			stepDispatchNode(next, ns, nspec, effects, now, extras[id])
			results = append(results, map[string]any{
				"nodeId":   id,
				"accepted": true,
				"turnKey":  ns.ActiveTurnKey,
			})
		}
	}
	// Do NOT emit a new PendingOutbox wake from dispatch itself.
	return map[string]any{"results": results}, nil, false
}

type stepPatchOp struct {
	Op    string
	Path  string
	Value any
}

func stepToolProposePatch(next *DagRunState, args map[string]any, now time.Time) (map[string]any, error, bool) {
	var ops []stepPatchOp
	switch raw := args["patch"].(type) {
	case []any:
		for _, item := range raw {
			if m, ok := item.(map[string]any); ok {
				ops = append(ops, stepPatchOp{Op: stepArgString(m, "op"), Path: stepArgString(m, "path"), Value: m["value"]})
			}
		}
	case []map[string]any:
		for _, m := range raw {
			ops = append(ops, stepPatchOp{Op: stepArgString(m, "op"), Path: stepArgString(m, "path"), Value: m["value"]})
		}
	}
	if len(ops) == 0 && stepArgString(args, "path") != "" {
		ops = append(ops, stepPatchOp{Op: stepArgString(args, "op"), Path: stepArgString(args, "path"), Value: args["value"]})
	}
	if len(ops) == 0 {
		return nil, NewError(400, "invalid_spec", "patch must be a non-empty array of operations"), false
	}

	// Stage patch on a deep copy of Spec first; only commit if every op is safe & valid.
	tmpSpec := stepCopySpec(next.Spec)
	needsApproval := false
	sensitive := false
	var paths []string

	for _, op := range ops {
		paths = append(paths, op.Op+" "+op.Path)
		if stepIsSensitivePatchPath(op.Path) {
			needsApproval = true
			sensitive = true
			continue
		}
		applied, needApp, err := stepApplySafePatchOp(&tmpSpec, op)
		if err != nil {
			return nil, err, false
		}
		if needApp || !applied {
			needsApproval = true
		}
	}

	if !needsApproval {
		next.Spec = tmpSpec
		next.SpecVersion++
		return map[string]any{
			"applied":          true,
			"requiresApproval": false,
			"specVersion":      next.SpecVersion,
		}, nil, false
	}

	reason := stepArgString(args, "reason")
	kindNote := "unsupported or protected spec paths"
	if sensitive {
		kindNote = "sensitive model/budget/maxIterations/approval-node change"
	}
	decID := stepUniqueDecisionID(next, fmt.Sprintf("dec-%s-patch-%d", next.RunID, next.SpecVersion+len(next.OpenDecisions)+1))
	q := fmt.Sprintf("Approve coordinator spec patch? (%s). Reason: %s. Ops: %s", kindNote, reason, strings.Join(paths, "; "))
	next.OpenDecisions = append(next.OpenDecisions, OpenDecision{
		ID:       decID,
		RunID:    next.RunID,
		Reason:   "coordinator",
		Question: q,
		Options: []DecisionOption{
			{Value: "approve", Label: "批准"},
			{Value: "reject", Label: "拒绝"},
		},
		Status:    "open",
		CreatedAt: now,
	})
	return map[string]any{
		"applied":          false,
		"requiresApproval": true,
		"decisionId":       decID,
	}, nil, false
}

func stepIsSensitivePatchPath(path string) bool {
	return strings.Contains(path, "/model") ||
		strings.Contains(path, "maxIterations") ||
		strings.Contains(path, "/budget")
}

func stepApplySafePatchOp(spec *SessionDagSpec, op stepPatchOp) (applied bool, needApproval bool, err error) {
	parts := strings.Split(strings.TrimPrefix(op.Path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return false, true, nil
	}
	if parts[0] == "coordinator" && len(parts) == 2 && parts[1] == "charter" && (op.Op == "replace" || op.Op == "add") {
		s, ok := op.Value.(string)
		if !ok {
			return false, false, NewError(400, "invalid_spec", "coordinator.charter patch value must be string")
		}
		spec.Coordinator.Charter = s
		return true, false, nil
	}
	if parts[0] == "nodes" && len(parts) >= 3 {
		seg := parts[1]
		idx := -1
		for i := range spec.Nodes {
			if spec.Nodes[i].ID == seg {
				idx = i
				break
			}
		}
		if idx < 0 {
			// numeric index
			if n, ok := stepToInt(seg); ok && n >= 0 && n < len(spec.Nodes) {
				idx = n
			}
		}
		if idx < 0 {
			return false, false, NewError(400, "invalid_spec", fmt.Sprintf("patch node segment %q not found", seg))
		}
		// Deleting an approval node is a sensitive change requiring approval.
		if op.Op == "remove" {
			if spec.Nodes[idx].Kind == "approval" {
				return false, true, nil
			}
			return false, true, nil
		}
		if len(parts) == 3 && parts[2] == "prompt" && (op.Op == "replace" || op.Op == "add") {
			s, ok := op.Value.(string)
			if !ok {
				return false, false, NewError(400, "invalid_spec", "node prompt patch value must be string")
			}
			spec.Nodes[idx].Prompt = s
			return true, false, nil
		}
		if len(parts) == 3 && parts[2] == "retry" && (op.Op == "replace" || op.Op == "add") {
			m, ok := op.Value.(map[string]any)
			if !ok {
				return false, false, NewError(400, "invalid_spec", "retry patch value must be object {maxAttempts?, backoffMs?}")
			}
			rs := RetrySpec{}
			if spec.Nodes[idx].Retry != nil {
				rs = *spec.Nodes[idx].Retry
			}
			if v, exists := m["maxAttempts"]; exists {
				n, ok := stepToInt(v)
				if !ok || n < 1 || n > 10 {
					return false, false, NewError(400, "invalid_spec", "retry.maxAttempts must be integer 1..10")
				}
				rs.MaxAttempts = n
			}
			if v, exists := m["backoffMs"]; exists {
				n64, ok := stepToInt64(v)
				if !ok || n64 < 0 {
					return false, false, NewError(400, "invalid_spec", "retry.backoffMs must be integer >= 0")
				}
				rs.BackoffMs = n64
			}
			spec.Nodes[idx].Retry = &rs
			return true, false, nil
		}
		if len(parts) == 4 && parts[2] == "retry" && (op.Op == "replace" || op.Op == "add") {
			rs := RetrySpec{}
			if spec.Nodes[idx].Retry != nil {
				rs = *spec.Nodes[idx].Retry
			}
			switch parts[3] {
			case "maxAttempts":
				n, ok := stepToInt(op.Value)
				if !ok || n < 1 || n > 10 {
					return false, false, NewError(400, "invalid_spec", "retry.maxAttempts must be integer 1..10")
				}
				rs.MaxAttempts = n
			case "backoffMs":
				n64, ok := stepToInt64(op.Value)
				if !ok || n64 < 0 {
					return false, false, NewError(400, "invalid_spec", "retry.backoffMs must be integer >= 0")
				}
				rs.BackoffMs = n64
			default:
				return false, true, nil
			}
			spec.Nodes[idx].Retry = &rs
			return true, false, nil
		}
	}
	// Any other path is not in the safe whitelist -> ask human approval rather than failing.
	return false, true, nil
}

func stepToolRunGate(next *DagRunState, args map[string]any, effects *[]Effect, now time.Time) (map[string]any, error, bool) {
	nodeID := stepArgString(args, "nodeId")
	if nodeID == "" {
		return nil, NewError(400, "invalid_spec", "nodeId is required for dag_run_gate"), false
	}
	gateID := stepArgString(args, "gateId")
	ns, ok := next.Nodes[nodeID]
	nspec := graphSpecNodeByID(&next.Spec, nodeID)
	if !ok || ns == nil || nspec == nil {
		return map[string]any{"accepted": false, "reason": "node_not_found"}, nil, false
	}
	var gates []GateSpec
	if nspec.Acceptance != nil {
		for _, g := range nspec.Acceptance.Gates {
			if gateID == "" || g.ID == gateID {
				gates = append(gates, g)
			}
		}
	}
	if len(gates) == 0 && nspec.Gate != nil && (gateID == "" || gateID == "command") {
		gates = stepNodeGateCommandGates(nspec)
	}
	if len(gates) == 0 {
		return map[string]any{"accepted": false, "reason": "no_matching_gate"}, nil, false
	}
	// Interrupt/supersede any active turn if coordinator explicitly triggers gate run on running node?
	// Keep ActiveTurnID cleared so late settle doesn't confuse verifying status.
	stepStartNodeGate(next, ns, gates, effects, now)
	return map[string]any{"accepted": true, "gateRunSeq": ns.GateRunSeq}, nil, false
}

func stepToolRequestDecision(next *DagRunState, args map[string]any, now time.Time) (map[string]any, error, bool) {
	question := stepArgString(args, "question")
	if strings.TrimSpace(question) == "" {
		return nil, NewError(400, "invalid_spec", "question is required for dag_request_decision"), false
	}
	var opts []DecisionOption
	switch raw := args["options"].(type) {
	case []any:
		for _, item := range raw {
			switch v := item.(type) {
			case map[string]any:
				val := stepArgString(v, "value")
				lbl := stepArgString(v, "label")
				if lbl == "" {
					lbl = val
				}
				opts = append(opts, DecisionOption{Value: val, Label: lbl, Description: stepArgString(v, "description")})
			case string:
				opts = append(opts, DecisionOption{Value: v, Label: v})
			}
		}
	case []DecisionOption:
		opts = append(opts, raw...)
	}
	if len(opts) == 0 {
		opts = []DecisionOption{{Value: "approve", Label: "批准"}, {Value: "reject", Label: "拒绝"}}
	}
	nodeID := stepArgString(args, "nodeId")
	blocking := stepArgBool(args, "blocking")
	decID := stepUniqueDecisionID(next, fmt.Sprintf("dec-%s-coord-%d", next.RunID, len(next.OpenDecisions)+1))
	next.OpenDecisions = append(next.OpenDecisions, OpenDecision{
		ID:        decID,
		RunID:     next.RunID,
		NodeID:    nodeID,
		Reason:    "coordinator",
		Question:  question,
		Options:   opts,
		Status:    "open",
		CreatedAt: now,
	})
	postAdvance := false
	if blocking && nodeID != "" {
		if ns, ok := next.Nodes[nodeID]; ok && ns != nil {
			ns.Status = NodeWaitingHuman
			ns.UpdatedAt = now
			stepAppendInbox(next, "node.waiting_human", nodeID, fmt.Sprintf("node %s blocked on coordinator decision %s: %s", nodeID, decID, question), now)
			postAdvance = true // advance wake-check skips when Coordinator.ActiveTurnKey != ""
		}
	}
	return map[string]any{"decisionId": decID, "status": "open"}, nil, postAdvance
}

func stepToolReadStateSummary(next *DagRunState, args map[string]any) map[string]any {
	includeOutputs := stepArgBool(args, "includeOutputs")
	coord := map[string]any{
		"sessionId":      next.Coordinator.SessionID,
		"model":          next.Coordinator.Model,
		"executionTrack": next.Coordinator.ExecutionTrack,
		"lastCheckpoint": next.Coordinator.LastCheckpoint,
		"expectedNext":   next.Coordinator.ExpectedNext,
		// runTokenHash intentionally omitted
	}
	var nodes []map[string]any
	for i := range next.Spec.Nodes {
		id := next.Spec.Nodes[i].ID
		if ns, ok := next.Nodes[id]; ok && ns != nil {
			m := map[string]any{
				"nodeId":         id,
				"kind":           next.Spec.Nodes[i].Kind,
				"status":         string(ns.Status),
				"iteration":      ns.Iteration,
				"attempt":        ns.Attempt,
				"model":          ns.Model,
				"executionTrack": ns.ExecutionTrack,
				"sessionId":      ns.SessionID,
				"workerId":       ns.WorkerID,
				"verdict":        ns.Verdict,
				"lastError":      ns.LastError,
			}
			if includeOutputs {
				m["outputs"] = ns.Outputs
			}
			nodes = append(nodes, m)
		}
	}
	var openDecs []OpenDecision
	for _, d := range next.OpenDecisions {
		if d.Status == "open" {
			openDecs = append(openDecs, d)
		}
	}
	return map[string]any{
		"runId":          next.RunID,
		"status":         string(next.Status),
		"specVersion":    next.SpecVersion,
		"coordinator":    coord,
		"nodes":          nodes,
		"openDecisions":  openDecs,
		"budgetUsed":     next.BudgetUsed,
		"feedbackIters":  next.FeedbackIters,
		"lastCheckpoint": next.Coordinator.LastCheckpoint,
		"expectedNext":   next.Coordinator.ExpectedNext,
	}
}

func stepCopySpec(in SessionDagSpec) SessionDagSpec {
	b, err := json.Marshal(in)
	if err != nil {
		return in
	}
	var out SessionDagSpec
	if err := json.Unmarshal(b, &out); err != nil {
		return in
	}
	return out
}

func stepArgString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func stepArgBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	switch v := m[key].(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1"
	}
	return false
}

func stepArgStringSlice(v any) []string {
	var out []string
	switch arr := v.(type) {
	case []string:
		out = append(out, arr...)
	case []any:
		for _, item := range arr {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func stepToInt(v any) (int, bool) {
	switch n := v.(type) {
	case string:
		iv, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return 0, false
		}
		return iv, true
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	}
	return 0, false
}

func stepToInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		if n == float64(int64(n)) {
			return int64(n), true
		}
	}
	return 0, false
}
