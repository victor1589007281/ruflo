package sdag

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	stepRecentEventsMax = 5000
	stepRecentEventsTTL = 24 * time.Hour
	stepToolCacheMax    = 200
	stepInboxMax        = 200
	stepNodeOutputMax   = 64 * 1024
)

// Step is the pure state-machine transition function for a DAG run.
// It never mutates its input state and performs no IO.
func Step(state *DagRunState, ev Event) StepResult {
	if state == nil {
		return StepResult{Err: NewError(400, "invalid_spec", "nil DagRunState")}
	}
	now := stepNow(ev, state)

	if ev.Type == EventToolAction {
		return stepHandleToolEvent(state, ev, now)
	}

	// Event dedup via RecentEventIDs (tools use clientCallId dedup via ToolResults).
	if ev.ID != "" && state.RecentEventIDs != nil {
		if _, seen := state.RecentEventIDs[ev.ID]; seen {
			return StepResult{Next: state, Skip: true}
		}
	}

	next := stepDeepCopyState(state)
	next.UpdatedAt = now
	if next.RecentEventIDs == nil {
		next.RecentEventIDs = map[string]time.Time{}
	}
	if ev.ID != "" {
		next.RecentEventIDs[ev.ID] = now
	}
	stepPruneEventIDs(next, now)

	if next.FeedbackIters == nil {
		next.FeedbackIters = map[string]int{}
	}
	if next.Nodes == nil {
		next.Nodes = map[string]*NodeState{}
	}

	var effects []Effect
	handled := true
	runAdvance := true

	switch ev.Type {
	case EventStarted:
		if state.Status != RunPending {
			return StepResult{Next: state, Skip: true}
		}
		next.Status = RunRunning
		next.StartedAt = &now
		next.BudgetUsed.StartedAtMs = now.UnixMilli()
		next.FinishedAt = nil
		stepApplyCoordinatorSpecDefaults(next)
		stepInitNodes(next, now)
		names := make([]string, 0, len(next.Spec.Nodes))
		for _, ns := range next.Spec.Nodes {
			names = append(names, ns.ID+":"+ns.Kind)
		}
		stepAppendInbox(next, "run.started", "", fmt.Sprintf("run initialized (%s): %d nodes [%s]; review DAG and dispatch ready root nodes", next.Spec.Name, len(names), strings.Join(names, ", ")), now)
		// stepAdvance runs at the end.

	case EventTurnSubmitted:
		handled = stepHandleTurnSubmitted(next, ev, &effects, now)
		if handled {
			// TurnSubmitted shouldn't auto-dispatch new nodes; run wake check only if inbox dirty & idle.
			if next.Status == RunRunning {
				stepWakeCheck(next, &effects, now)
			}
		}
		runAdvance = false

	case EventTurnSettled:
		handled = stepHandleTurnSettled(next, ev, &effects, now)

	case EventGateFinished:
		handled = stepHandleGateFinished(next, ev, &effects, now)

	case EventTimer:
		handled = stepHandleTimer(next, ev, &effects, now)

	case EventGoalStatus:
		handled = stepHandleGoalStatus(next, ev, &effects, now)

	case EventDecisionAnswer:
		preIdx := stepFindDecisionIndex(state, ev.DecisionID)
		if preIdx < 0 && ev.DecisionID == "" {
			// convenience: resolve unique open decision for ev.NodeID
			for i := range state.OpenDecisions {
				if state.OpenDecisions[i].Status == "open" && state.OpenDecisions[i].NodeID == ev.NodeID && ev.NodeID != "" {
					if preIdx >= 0 {
						preIdx = -2
						break
					}
					preIdx = i
				}
			}
			if preIdx >= 0 {
				ev.DecisionID = state.OpenDecisions[preIdx].ID
			}
		}
		if preIdx < 0 {
			return StepResult{Next: state, Skip: true, Err: NewError(404, "decision_not_found", "decision not found: "+ev.DecisionID)}
		}
		if state.OpenDecisions[preIdx].Status == "answered" {
			return StepResult{Next: state, Skip: true}
		}
		handled = stepHandleDecisionAnswer(next, ev, &effects, now)

	case EventPause:
		if next.Status.Terminal() {
			return StepResult{Next: state, Skip: true}
		}
		next.Status = RunPaused
		next.UpdatedAt = now
		runAdvance = false

	case EventResume:
		if next.Status != RunPaused {
			return StepResult{Next: state, Skip: true}
		}
		next.Status = RunRunning
		stepAppendInbox(next, "run.resumed", "", "run resumed by user; coordinator review requested", now)

	case EventCancel:
		if next.Status.Terminal() {
			return StepResult{Next: state, Skip: true}
		}
		stepCancelRun(next, &effects, now)
		runAdvance = false

	case EventRetryNode:
		handled = stepHandleRetryNode(next, ev, &effects, now)

	case EventSessionProvisioned:
		handled = stepHandleSessionProvisioned(next, ev, now)

	case EventUserMessage:
		msg := ev.Instruction
		if msg == "" {
			msg = ev.Note
		}
		if msg == "" {
			msg = ev.Reason
		}
		if msg == "" {
			msg = "user message received"
		}
		stepAppendInbox(next, "user.message", ev.NodeID, renderTruncateBytes(msg, 1024, "..."), now)

	case EventRestored:
		stepAppendInbox(next, "run.restored", "", fmt.Sprintf("run restored from persistence (status=%s, openDecisions=%d); please reconcile", next.Status, stepOpenDecisionCount(next)), now)

	case EventReconcile:
		stepReconcileRetries(next, now)
		// runAdvance nudges readiness/completion/wake.

	default:
		// Unknown event types: dedup record is enough; advance harmless state progression.
	}

	if !handled {
		return StepResult{Next: state, Skip: true}
	}
	if runAdvance {
		stepAdvance(next, &effects, now)
	}
	return StepResult{Next: next, Effects: effects}
}

func stepNow(ev Event, state *DagRunState) time.Time {
	if !ev.At.IsZero() {
		return ev.At
	}
	if state != nil && !state.UpdatedAt.IsZero() {
		return state.UpdatedAt
	}
	return time.Now()
}

func stepDeepCopyState(state *DagRunState) *DagRunState {
	b, err := json.Marshal(state)
	if err == nil {
		var out DagRunState
		if json.Unmarshal(b, &out) == nil {
			return &out
		}
	}
	// Fallback shallow copy with independent top-level maps.
	out := *state
	out.Nodes = make(map[string]*NodeState, len(state.Nodes))
	for k, v := range state.Nodes {
		if v != nil {
			cp := *v
			out.Nodes[k] = &cp
		}
	}
	out.OpenDecisions = append([]OpenDecision(nil), state.OpenDecisions...)
	out.Inbox = append([]InboxItem(nil), state.Inbox...)
	return &out
}

func stepBoolPtr(b bool) *bool { return &b }

func stepPruneEventIDs(next *DagRunState, now time.Time) {
	for k, t := range next.RecentEventIDs {
		if now.Sub(t) > stepRecentEventsTTL {
			delete(next.RecentEventIDs, k)
		}
	}
	if len(next.RecentEventIDs) <= stepRecentEventsMax {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	all := make([]kv, 0, len(next.RecentEventIDs))
	for k, t := range next.RecentEventIDs {
		all = append(all, kv{k, t})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	for i := 0; i < len(all)-stepRecentEventsMax; i++ {
		delete(next.RecentEventIDs, all[i].k)
	}
}

func stepAppendInbox(next *DagRunState, typ, nodeID, summary string, now time.Time) {
	next.InboxSeq++
	next.Inbox = append(next.Inbox, InboxItem{Seq: next.InboxSeq, Type: typ, NodeID: nodeID, Summary: summary, At: now})
	if len(next.Inbox) > stepInboxMax {
		next.Inbox = append([]InboxItem(nil), next.Inbox[len(next.Inbox)-stepInboxMax:]...)
	}
}

func stepOpenDecisionCount(next *DagRunState) int {
	n := 0
	for _, d := range next.OpenDecisions {
		if d.Status == "open" {
			n++
		}
	}
	return n
}

func stepEnsureNode(next *DagRunState, id string, now time.Time) *NodeState {
	if next.Nodes == nil {
		next.Nodes = map[string]*NodeState{}
	}
	if ns, ok := next.Nodes[id]; ok && ns != nil {
		return ns
	}
	ns := &NodeState{NodeID: id, Status: NodePending, Iteration: 1, UpdatedAt: now}
	next.Nodes[id] = ns
	return ns
}

func stepApplyCoordinatorSpecDefaults(next *DagRunState) {
	c := &next.Spec.Coordinator
	if next.Coordinator.Model == "" {
		next.Coordinator.Model = c.Model
	}
	if next.Coordinator.ExecutionTrack == "" {
		next.Coordinator.ExecutionTrack = c.ExecutionTrack
	}
	if next.Coordinator.ExecutionTrack == "" {
		next.Coordinator.ExecutionTrack = next.Spec.Defaults.ExecutionTrack
	}
	if next.Coordinator.Cwd == "" {
		next.Coordinator.Cwd = c.Cwd
	}
	if next.Coordinator.PermMode == "" {
		next.Coordinator.PermMode = c.PermMode
	}
}

func stepApplyNodeDefaults(next *DagRunState, ns *NodeState, nspec *NodeSpec) {
	if nspec == nil {
		return
	}
	d := next.Spec.Defaults
	if ns.Model == "" {
		ns.Model = nspec.Model
	}
	if ns.ExecutionTrack == "" {
		ns.ExecutionTrack = nspec.ExecutionTrack
	}
	if ns.ExecutionTrack == "" {
		ns.ExecutionTrack = d.ExecutionTrack
	}
	if ns.Cwd == "" {
		ns.Cwd = nspec.Cwd
	}
	if ns.Cwd == "" {
		ns.Cwd = d.Cwd
	}
	if ns.Cwd == "" {
		ns.Cwd = next.Spec.Workspace.Cwd
	}
	if ns.PermMode == "" {
		ns.PermMode = nspec.PermMode
	}
	if ns.PermMode == "" {
		ns.PermMode = d.PermMode
	}
	if ns.SessionID == "" && nspec.ReuseSessionID != "" {
		ns.SessionID = nspec.ReuseSessionID
	}
}

func stepInitNodes(next *DagRunState, now time.Time) {
	for i := range next.Spec.Nodes {
		nspec := &next.Spec.Nodes[i]
		ns := stepEnsureNode(next, nspec.ID, now)
		if ns.Iteration < 1 {
			ns.Iteration = 1
		}
		if ns.Status == "" {
			ns.Status = NodePending
		}
		stepApplyNodeDefaults(next, ns, nspec)
	}
}

// stepAdvance evaluates readiness, auto rules (approval/gate/autoDispatch), run completion, and wake.
// No-op when run is pending, paused, or terminal.
func stepAdvance(next *DagRunState, effects *[]Effect, now time.Time) {
	if next.Status != RunRunning {
		return
	}
	for pass := 0; pass < 50; pass++ {
		changed := stepEvaluatePendingReadiness(next, now)
		if stepAutoProgress(next, effects, now) {
			changed = true
		}
		if !changed {
			break
		}
	}
	stepCheckCompletion(next, now)
	stepWakeCheck(next, effects, now)
}

func stepEvalEdgeCondition(cond string, next *DagRunState, upstream *NodeState) bool {
	if strings.TrimSpace(cond) == "" {
		return true
	}
	env := renderEdgeConditionEnv(next, upstream)
	return EvalBoolExpr(cond, env)
}

func stepEvaluatePendingReadiness(next *DagRunState, now time.Time) bool {
	changed := false
	for i := range next.Spec.Nodes {
		nspec := &next.Spec.Nodes[i]
		ns := stepEnsureNode(next, nspec.ID, now)
		if ns.Status != NodePending {
			continue
		}
		if ns.NextRetryAt != nil && now.Before(*ns.NextRetryAt) {
			continue
		}
		inEdges := graphIncomingEdges(next.Spec.Edges, nspec.ID)
		if len(inEdges) == 0 {
			ns.Status = NodeReady
			ns.NextRetryAt = nil
			ns.UpdatedAt = now
			changed = true
			continue
		}
		joinAny := nspec.JoinPolicy != nil && nspec.JoinPolicy.Type == "any"
		satisfied := 0
		allUpTerminal := true
		for _, e := range inEdges {
			un := next.Nodes[e.From]
			if un == nil || !un.Status.Terminal() {
				allUpTerminal = false
			}
			if un != nil && un.Status == NodeSucceeded && stepEvalEdgeCondition(e.Condition, next, un) {
				satisfied++
			}
		}
		if joinAny {
			if satisfied > 0 {
				ns.Status = NodeReady
				ns.NextRetryAt = nil
				ns.UpdatedAt = now
				changed = true
			} else if allUpTerminal {
				ns.Status = NodeSkipped
				ns.NextRetryAt = nil
				ns.FinishedAt = &now
				ns.UpdatedAt = now
				changed = true
			}
		} else {
			if satisfied == len(inEdges) {
				ns.Status = NodeReady
				ns.NextRetryAt = nil
				ns.UpdatedAt = now
				changed = true
			} else if allUpTerminal {
				ns.Status = NodeSkipped
				ns.NextRetryAt = nil
				ns.FinishedAt = &now
				ns.UpdatedAt = now
				changed = true
			}
		}
	}
	return changed
}

func stepAutoProgress(next *DagRunState, effects *[]Effect, now time.Time) bool {
	changed := false
	activeCount := 0
	for _, ns := range next.Nodes {
		if ns != nil && (ns.Status == NodeDispatching || ns.Status == NodeRunning) {
			activeCount++
		}
	}
	maxConc := next.Spec.Budget.MaxConcurrentNodes
	for i := range next.Spec.Nodes {
		nspec := &next.Spec.Nodes[i]
		ns, ok := next.Nodes[nspec.ID]
		if !ok || ns == nil || ns.Status != NodeReady {
			continue
		}
		switch nspec.Kind {
		case "approval":
			ns.Status = NodeWaitingHuman
			ns.UpdatedAt = now
			decID := fmt.Sprintf("dec-%s-%s-%d", next.RunID, ns.NodeID, ns.Iteration)
			if stepFindDecisionIndex(next, decID) < 0 {
				next.OpenDecisions = append(next.OpenDecisions, OpenDecision{
					ID:       decID,
					RunID:    next.RunID,
					NodeID:   ns.NodeID,
					Reason:   "approval_node",
					Question: fmt.Sprintf("节点 %s (%s) 请求批准：是否批准继续？", nspec.ID, stepFirstNonEmpty(nspec.Title, nspec.ID)),
					Options: []DecisionOption{
						{Value: "approve", Label: "批准"},
						{Value: "reject", Label: "拒绝"},
						{Value: "abort", Label: "终止运行"},
					},
					Status:    "open",
					CreatedAt: now,
				})
			}
			stepAppendInbox(next, "node.waiting_human", ns.NodeID, fmt.Sprintf("approval node %s waiting for human decision (%s)", ns.NodeID, decID), now)
			changed = true
		case "gate":
			stepStartNodeGate(next, ns, stepNodeGateCommandGates(nspec), effects, now)
			changed = true
		case "work", "review":
			if nspec.AutoDispatch {
				if maxConc > 0 && activeCount >= maxConc {
					continue
				}
				stepDispatchNode(next, ns, nspec, effects, now, "")
				activeCount++
				changed = true
			}
		}
	}
	return changed
}

func stepCheckCompletion(next *DagRunState, now time.Time) {
	if next.Status != RunRunning {
		return
	}
	if stepOpenDecisionCount(next) > 0 {
		return
	}
	var ids []string
	for i := range next.Spec.Nodes {
		ids = append(ids, next.Spec.Nodes[i].ID)
	}
	if len(ids) == 0 {
		for id := range next.Nodes {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	succeeded, skipped := 0, 0
	for _, id := range ids {
		ns, ok := next.Nodes[id]
		if !ok || ns == nil {
			return
		}
		switch ns.Status {
		case NodeSucceeded:
			succeeded++
		case NodeSkipped:
			skipped++
		default:
			return
		}
	}
	next.Status = RunSucceeded
	next.FinishedAt = &now
	next.ResultSummary = fmt.Sprintf("run succeeded: %d nodes completed (%d succeeded, %d skipped)", len(ids), succeeded, skipped)
}

func stepWakeCheck(next *DagRunState, effects *[]Effect, now time.Time) {
	if next.Status != RunRunning {
		return
	}
	if next.Coordinator.PendingOutbox != nil {
		return
	}
	if next.Coordinator.ActiveTurnKey != "" {
		// Coordinator busy: coalesce until coordinator turn settles.
		return
	}
	if next.InboxSeq <= next.LastWokenInboxSeq {
		return
	}
	maxW := next.Spec.Budget.MaxCoordinatorWakes
	if maxW > 0 && next.BudgetUsed.CoordinatorWakes >= maxW {
		hasOpenBudget := false
		for _, d := range next.OpenDecisions {
			if d.Status == "open" && d.Reason == "budget_exceeded" {
				hasOpenBudget = true
				break
			}
		}
		next.Status = RunPaused
		if !hasOpenBudget {
			next.OpenDecisions = append(next.OpenDecisions, OpenDecision{
				ID:       stepUniqueDecisionID(next, fmt.Sprintf("dec-%s-budget-%d", next.RunID, next.WakeSeq+1)),
				RunID:    next.RunID,
				Reason:   "budget_exceeded",
				Question: fmt.Sprintf("Coordinator wake budget exceeded (%d/%d). Relax limit and continue?", next.BudgetUsed.CoordinatorWakes, maxW),
				Options: []DecisionOption{
					{Value: "continue", Label: "放宽上限并继续（+50次唤醒）"},
					{Value: "abort", Label: "终止"},
				},
				Status:    "open",
				CreatedAt: now,
			})
		}
		return
	}
	next.WakeSeq++
	turnKey := fmt.Sprintf("sdag-wake-%s-%d", next.RunID, next.WakeSeq)
	outbox := &WakeOutboxItem{
		WakeKey:     fmt.Sprintf("wake:%s:%d", next.RunID, next.WakeSeq),
		TurnKey:     turnKey,
		MessageText: RenderWake(next, next.ToolsBaseURL),
		CreatedAt:   now,
	}
	next.BudgetUsed.CoordinatorWakes++
	next.LastWokenInboxSeq = next.InboxSeq
	next.Coordinator.PendingOutbox = outbox
	wakeCopy := *outbox
	*effects = append(*effects, Effect{Type: EffectDeliverCoordinatorWake, Wake: &wakeCopy})
}

func stepTargetForNode(next *DagRunState, ns *NodeState, nspec *NodeSpec) SessionTarget {
	if ns == nil {
		return SessionTarget{}
	}
	track := ns.ExecutionTrack
	if track == "" {
		track = next.Spec.Defaults.ExecutionTrack
	}
	cwd := ns.ResolvedCwd
	if cwd == "" {
		cwd = ns.Cwd
	}
	perm := ns.PermMode
	if perm == "" && nspec != nil {
		perm = nspec.PermMode
	}
	if perm == "" {
		perm = next.Spec.Defaults.PermMode
	}
	return SessionTarget{
		SessionID:      ns.SessionID,
		ExecutionTrack: track,
		Model:          ns.Model,
		WorkerID:       ns.WorkerID,
		Cwd:            cwd,
		PermMode:       perm,
	}
}

func stepBuildInputContext(next *DagRunState, nodeID string) map[string]any {
	ic := map[string]any{}
	if next.Params != nil {
		ic["params"] = next.Params
	}
	for _, e := range next.Spec.Edges {
		if e.To != nodeID {
			continue
		}
		up := next.Nodes[e.From]
		for k, refExpr := range e.InputMapping {
			ic[k] = renderResolveInputMappingRef(refExpr, next, up)
		}
	}
	return ic
}

func stepDispatchNode(next *DagRunState, ns *NodeState, nspec *NodeSpec, effects *[]Effect, now time.Time, extra string) {
	if ns.Iteration < 1 {
		ns.Iteration = 1
	}
	ns.Attempt++
	ns.Status = NodeDispatching
	ns.NextRetryAt = nil
	ns.LastError = ""
	ns.Verdict = ""
	ns.GateResults = nil
	ns.FinishedAt = nil
	ns.ActiveTurnID = ""
	ns.ActiveTurnKey = fmt.Sprintf("sdag-node-%s-%s-%d-%d", next.RunID, ns.NodeID, ns.Iteration, ns.Attempt)
	stepApplyNodeDefaults(next, ns, nspec)
	ns.InputContext = stepBuildInputContext(next, ns.NodeID)
	prompt := RenderNodePrompt(&next.Spec, ns, next.Nodes, extra)
	ns.LastRenderedPrompt = prompt
	ns.UpdatedAt = now

	timeoutMs := int64(0)
	maxRunTokens := int64(0)
	driver := "turns"
	goalCond := ""
	if nspec != nil {
		timeoutMs = nspec.TimeoutMs
		maxRunTokens = nspec.MaxRunTokens
		if nspec.Driver != "" {
			driver = nspec.Driver
		}
		goalCond = nspec.GoalCondition
	}
	if timeoutMs == 0 {
		timeoutMs = next.Spec.Defaults.TimeoutMs
	}
	if maxRunTokens == 0 {
		maxRunTokens = next.Spec.Defaults.MaxRunTokens
	}

	if ns.SessionID == "" {
		*effects = append(*effects, Effect{Type: EffectProvisionSession, NodeID: ns.NodeID, SpecVersion: next.SpecVersion})
	}
	*effects = append(*effects, Effect{
		Type:          EffectDispatchNode,
		NodeID:        ns.NodeID,
		Target:        stepTargetForNode(next, ns, nspec),
		TurnKey:       ns.ActiveTurnKey,
		Prompt:        prompt,
		Driver:        driver,
		GoalCondition: goalCond,
		TimeoutMs:     timeoutMs,
		MaxRunTokens:  maxRunTokens,
		Iteration:     ns.Iteration,
		Attempt:       ns.Attempt,
	})
}

func stepNodeGateCommandGates(nspec *NodeSpec) []GateSpec {
	if nspec == nil || nspec.Gate == nil {
		return nil
	}
	return []GateSpec{{
		ID:        "command",
		Command:   nspec.Gate.Command,
		Cwd:       nspec.Gate.Cwd,
		TimeoutMs: nspec.Gate.TimeoutMs,
		MustPass:  stepBoolPtr(true),
	}}
}

func stepStartNodeGate(next *DagRunState, ns *NodeState, gates []GateSpec, effects *[]Effect, now time.Time) {
	ns.Status = NodeVerifying
	ns.GateRunSeq++
	ns.UpdatedAt = now
	cwd := ns.ResolvedCwd
	if cwd == "" {
		cwd = ns.Cwd
	}
	if cwd == "" {
		cwd = next.Spec.Workspace.Cwd
	}
	*effects = append(*effects, Effect{
		Type:       EffectRunGates,
		NodeID:     ns.NodeID,
		GatesCwd:   cwd,
		Gates:      gates,
		GateRunSeq: ns.GateRunSeq,
		Iteration:  ns.Iteration,
		Attempt:    ns.Attempt,
	})
}

func stepCancelRun(next *DagRunState, effects *[]Effect, now time.Time) {
	next.Status = RunCancelled
	next.FinishedAt = &now
	if next.ResultSummary == "" {
		next.ResultSummary = "run cancelled"
	}
	ids := stepOrderedNodeIDs(next)
	for _, id := range ids {
		ns := next.Nodes[id]
		if ns == nil || ns.Status.Terminal() {
			continue
		}
		if ns.ActiveTurnKey != "" || ns.ActiveTurnID != "" {
			nspec := graphSpecNodeByID(&next.Spec, id)
			*effects = append(*effects, Effect{
				Type:    EffectInterruptNode,
				NodeID:  id,
				Target:  stepTargetForNode(next, ns, nspec),
				TurnKey: ns.ActiveTurnKey,
				TurnID:  ns.ActiveTurnID,
				Reason:  "run cancelled",
			})
		}
		ns.Status = NodeCancelled
		ns.FinishedAt = &now
		ns.ActiveTurnKey = ""
		ns.ActiveTurnID = ""
		ns.UpdatedAt = now
	}
	for i := range next.OpenDecisions {
		if next.OpenDecisions[i].Status == "open" {
			next.OpenDecisions[i].Status = "cancelled"
			next.OpenDecisions[i].AnsweredAt = &now
		}
	}
	next.Coordinator.PendingOutbox = nil
}

func stepOrderedNodeIDs(next *DagRunState) []string {
	var out []string
	seen := map[string]bool{}
	for _, nspec := range next.Spec.Nodes {
		if !seen[nspec.ID] {
			seen[nspec.ID] = true
			out = append(out, nspec.ID)
		}
	}
	var rest []string
	for id := range next.Nodes {
		if !seen[id] {
			rest = append(rest, id)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

func stepHandleTimer(next *DagRunState, ev Event, effects *[]Effect, now time.Time) bool {
	kind := ev.Reason
	if kind == "" {
		kind = "reconcile"
	}
	switch kind {
	case "retry":
		ids := stepEventNodeIDs(ev)
		if len(ids) == 0 {
			return false
		}
		touched := false
		for _, id := range ids {
			ns := next.Nodes[id]
			if ns == nil {
				continue
			}
			if ns.Status != NodePending && ns.Status != NodeReady {
				continue
			}
			if ns.NextRetryAt != nil && now.Before(*ns.NextRetryAt) {
				delay := int64((*ns.NextRetryAt).Sub(now) / time.Millisecond)
				if delay < 0 {
					delay = 0
				}
				*effects = append(*effects, Effect{Type: EffectScheduleTimer, TimerKey: ns.NodeID, TimerKind: "retry", DelayMs: delay, NodeID: ns.NodeID})
				touched = true
				continue
			}
			ns.NextRetryAt = nil
			if ns.Status == NodePending {
				ns.Status = NodeReady
			}
			ns.UpdatedAt = now
			nspec := graphSpecNodeByID(&next.Spec, id)
			if nspec != nil && !nspec.AutoDispatch && ns.Status == NodeReady {
				stepAppendInbox(next, "node.retry_ready", ns.NodeID, fmt.Sprintf("node %s backoff complete and ready for dispatch (attempt %d)", ns.NodeID, ns.Attempt), now)
			}
			touched = true
		}
		return touched
	case "node_timeout":
		ids := stepEventNodeIDs(ev)
		touched := false
		for _, id := range ids {
			ns := next.Nodes[id]
			if ns == nil {
				continue
			}
			if ns.Status == NodeRunning || ns.Status == NodeDispatching || ns.Status == NodeVerifying {
				if ns.ActiveTurnKey != "" || ns.ActiveTurnID != "" {
					nspec := graphSpecNodeByID(&next.Spec, id)
					*effects = append(*effects, Effect{Type: EffectInterruptNode, NodeID: id, Target: stepTargetForNode(next, ns, nspec), TurnKey: ns.ActiveTurnKey, TurnID: ns.ActiveTurnID, Reason: "node_timeout"})
				}
				nspec := graphSpecNodeByID(&next.Spec, id)
				stepExecutionFailure(next, ns, nspec, "node timeout", effects, now)
				touched = true
			}
		}
		return touched
	default:
		// wake_debounce / reconcile: nudge advance (handles retry timers too)
		stepReconcileRetries(next, now)
		return true
	}
}

func stepReconcileRetries(next *DagRunState, now time.Time) {
	for i := range next.Spec.Nodes {
		nspec := &next.Spec.Nodes[i]
		ns, ok := next.Nodes[nspec.ID]
		if !ok || ns == nil || ns.Status != NodePending {
			continue
		}
		if ns.NextRetryAt != nil && !now.Before(*ns.NextRetryAt) {
			ns.NextRetryAt = nil
			ns.Status = NodeReady
			ns.UpdatedAt = now
			if !nspec.AutoDispatch {
				stepAppendInbox(next, "node.retry_ready", ns.NodeID, fmt.Sprintf("node %s retry ready after backoff", ns.NodeID), now)
			}
		}
	}
}

func stepHandleGoalStatus(next *DagRunState, ev Event, effects *[]Effect, now time.Time) bool {
	ids := stepEventNodeIDs(ev)
	if len(ids) == 0 {
		return false
	}
	touched := false
	for _, id := range ids {
		ns := next.Nodes[id]
		if ns == nil {
			continue
		}
		switch ev.Status {
		case "met", "paused", "failed":
			stepAppendInbox(next, "goal."+ev.Status, id, fmt.Sprintf("node %s goal status=%s (%s)", id, ev.Status, ev.Reason), now)
			touched = true
		}
		if ev.Status == "failed" && (ns.Status == NodeRunning || ns.Status == NodeDispatching) {
			nspec := graphSpecNodeByID(&next.Spec, id)
			stepExecutionFailure(next, ns, nspec, "goal failed: "+ev.Reason, effects, now)
			touched = true
		}
	}
	return touched
}

func stepHandleRetryNode(next *DagRunState, ev Event, effects *[]Effect, now time.Time) bool {
	ids := stepEventNodeIDs(ev)
	if len(ids) == 0 || next.Status.Terminal() {
		return false
	}
	for _, id := range ids {
		ns, ok := next.Nodes[id]
		if !ok || ns == nil {
			continue
		}
		nspec := graphSpecNodeByID(&next.Spec, id)
		if ns.ActiveTurnKey != "" || ns.ActiveTurnID != "" {
			*effects = append(*effects, Effect{Type: EffectInterruptNode, NodeID: id, Target: stepTargetForNode(next, ns, nspec), TurnKey: ns.ActiveTurnKey, TurnID: ns.ActiveTurnID, Reason: "manual retry"})
		}
		ns.Status = NodeReady
		ns.NextRetryAt = nil
		ns.LastError = ""
		ns.Verdict = ""
		ns.GateResults = nil
		ns.FinishedAt = nil
		ns.ActiveTurnKey = ""
		ns.ActiveTurnID = ""
		ns.UpdatedAt = now
		if ev.Instruction != "" {
			ns.FeedbackContext = strings.TrimSpace(ns.FeedbackContext + "\nUser retry instruction: " + ev.Instruction)
		}
		if next.Status == RunRunning && nspec != nil {
			switch nspec.Kind {
			case "work", "review":
				stepDispatchNode(next, ns, nspec, effects, now, ev.Instruction)
			case "gate":
				stepStartNodeGate(next, ns, stepNodeGateCommandGates(nspec), effects, now)
			}
		}
	}
	return true
}

func stepHandleSessionProvisioned(next *DagRunState, ev Event, now time.Time) bool {
	if ev.Session == nil {
		return false
	}
	s := ev.Session
	if ev.NodeID == "" || ev.NodeID == "coordinator" {
		if s.SessionID != "" {
			next.Coordinator.SessionID = s.SessionID
		}
		if s.ExecutionTrack != "" {
			next.Coordinator.ExecutionTrack = s.ExecutionTrack
		}
		if s.WorkerID != "" {
			next.Coordinator.WorkerID = s.WorkerID
		}
		if s.Cwd != "" {
			next.Coordinator.Cwd = s.Cwd
		}
		if s.PermMode != "" {
			next.Coordinator.PermMode = s.PermMode
		}
		return true
	}
	ns := stepEnsureNode(next, ev.NodeID, now)
	if s.SessionID != "" {
		ns.SessionID = s.SessionID
	}
	if s.ExecutionTrack != "" {
		ns.ExecutionTrack = s.ExecutionTrack
	}
	if s.Model != "" {
		ns.Model = s.Model
	}
	if s.WorkerID != "" {
		ns.WorkerID = s.WorkerID
	}
	if s.Cwd != "" {
		ns.Cwd = s.Cwd
	}
	if s.PermMode != "" {
		ns.PermMode = s.PermMode
	}
	ns.UpdatedAt = now
	return true
}

func stepEventNodeIDs(ev Event) []string {
	var out []string
	if ev.NodeID != "" {
		out = append(out, ev.NodeID)
	}
	for _, id := range ev.NodeIDs {
		if id != "" {
			found := false
			for _, x := range out {
				if x == id {
					found = true
					break
				}
			}
			if !found {
				out = append(out, id)
			}
		}
	}
	return out
}

func stepFirstNonEmpty(vals ...string) string {
	for _, s := range vals {
		if s != "" {
			return s
		}
	}
	return ""
}

func stepFindDecisionIndex(next *DagRunState, id string) int {
	for i := range next.OpenDecisions {
		if next.OpenDecisions[i].ID == id {
			return i
		}
	}
	return -1
}

func stepUniqueDecisionID(next *DagRunState, base string) string {
	id := base
	for n := 1; stepFindDecisionIndex(next, id) >= 0; n++ {
		id = fmt.Sprintf("%s-%d", base, n+1)
	}
	return id
}
