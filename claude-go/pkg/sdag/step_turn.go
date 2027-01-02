package sdag

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	stepVerdictRegex    = regexp.MustCompile(`"verdict"\s*:\s*"([pP][aA][sS][sS]|[fF][aA][iI][lL])"`)
	stepFenceBlockRegex = regexp.MustCompile("(?s)```(?:json|JSON)?\\s*([\\s\\S]*?)```")
)

func stepHandleTurnSubmitted(next *DagRunState, ev Event, effects *[]Effect, now time.Time) bool {
	// Coordinator match? Explicit node ID for a known node takes precedence (unless wake TurnKey).
	isCoord := false
	if ev.NodeID != "" && next.Nodes[ev.NodeID] != nil && !strings.HasPrefix(ev.TurnKey, "sdag-wake-") {
		isCoord = false
	} else if (next.Coordinator.SessionID != "" && ev.SessionID == next.Coordinator.SessionID) ||
		(next.Coordinator.PendingOutbox != nil && ev.TurnKey != "" && ev.TurnKey == next.Coordinator.PendingOutbox.TurnKey) ||
		strings.HasPrefix(ev.TurnKey, "sdag-wake-") {
		isCoord = true
	} else {
		// No explicit coordinator hint: node by session/turnKey wins; otherwise treat as coordinator.
		if stepFindTurnNode(next, ev, false) != nil {
			isCoord = false
		} else {
			isCoord = true
		}
	}

	if isCoord {
		if ev.Error != "" {
			next.Coordinator.ActiveTurnKey = ""
			next.Coordinator.ActiveTurnID = ""
			next.Coordinator.BusySince = nil
			next.Coordinator.PendingOutbox = nil
			stepAppendInbox(next, "coordinator.wake_submit_failed", "", "coordinator wake turn submit failed: "+renderTruncateBytes(ev.Error, 512, "..."), now)
			return true
		}
		tk := ev.TurnKey
		if tk == "" && next.Coordinator.PendingOutbox != nil {
			tk = next.Coordinator.PendingOutbox.TurnKey
		}
		if tk == "" {
			tk = next.Coordinator.ActiveTurnKey
		}
		next.Coordinator.ActiveTurnKey = tk
		if ev.TurnID != "" {
			next.Coordinator.ActiveTurnID = ev.TurnID
		}
		next.Coordinator.BusySince = &now
		next.Coordinator.PendingOutbox = nil
		next.UpdatedAt = now
		return true
	}

	ns := stepFindTurnNode(next, ev, false)
	if ns == nil {
		return false
	}
	if ev.Error != "" {
		nspec := graphSpecNodeByID(&next.Spec, ns.NodeID)
		stepExecutionFailure(next, ns, nspec, "turn submit failed: "+ev.Error, effects, now)
		return true
	}
	if ns.Status != NodeDispatching && ns.Status != NodeRunning {
		return false
	}
	prevTurnID := ns.ActiveTurnID
	if (ev.TurnID != "" && ev.TurnID != prevTurnID) || (ev.TurnID == "" && ns.StartedAt == nil) {
		next.BudgetUsed.NodeTurns++
	}
	ns.Status = NodeRunning
	if ev.TurnID != "" {
		ns.ActiveTurnID = ev.TurnID
	}
	if ns.ActiveTurnKey == "" && ev.TurnKey != "" {
		ns.ActiveTurnKey = ev.TurnKey
	}
	if ev.WorkerID != "" {
		ns.WorkerID = ev.WorkerID
	}
	if ev.Session != nil {
		if ev.Session.Cwd != "" {
			ns.ResolvedCwd = ev.Session.Cwd
		}
		if ev.Session.WorkerID != "" && ev.WorkerID == "" {
			ns.WorkerID = ev.Session.WorkerID
		}
	}
	if ev.GoalID != "" {
		ns.GoalID = ev.GoalID
	}
	if ns.StartedAt == nil {
		ns.StartedAt = &now
	}
	ns.UpdatedAt = now
	return true
}

func stepFindTurnNode(next *DagRunState, ev Event, settled bool) *NodeState {
	if ev.NodeID != "" {
		if ns, ok := next.Nodes[ev.NodeID]; ok && ns != nil {
			return ns
		}
	}
	if ev.TurnKey != "" {
		for _, ns := range next.Nodes {
			if ns != nil && ns.ActiveTurnKey != "" && ns.ActiveTurnKey == ev.TurnKey {
				return ns
			}
		}
	}
	if ev.SessionID != "" && ev.SessionID != next.Coordinator.SessionID {
		// prefer spec order for determinism
		for i := range next.Spec.Nodes {
			id := next.Spec.Nodes[i].ID
			if ns, ok := next.Nodes[id]; ok && ns != nil && ns.SessionID == ev.SessionID {
				if !settled || ns.Status == NodeRunning || ns.Status == NodeDispatching || ns.Status == NodeVerifying {
					return ns
				}
			}
		}
		for _, ns := range next.Nodes {
			if ns != nil && ns.SessionID == ev.SessionID {
				return ns
			}
		}
	}
	return nil
}

func stepHandleTurnSettled(next *DagRunState, ev Event, effects *[]Effect, now time.Time) bool {
	// Coordinator active turn match
	if next.Coordinator.ActiveTurnKey != "" {
		coordMatch := (ev.TurnKey != "" && ev.TurnKey == next.Coordinator.ActiveTurnKey) ||
			(ev.TurnID != "" && ev.TurnID == next.Coordinator.ActiveTurnID) ||
			(ev.SessionID != "" && ev.SessionID == next.Coordinator.SessionID && ev.NodeID == "")
		if coordMatch {
			next.BudgetUsed.Tokens += ev.Tokens
			next.Coordinator.ActiveTurnKey = ""
			next.Coordinator.ActiveTurnID = ""
			next.Coordinator.BusySince = nil
			if stepTurnFailed(ev) {
				reason := ev.Error
				if reason == "" {
					reason = stepFirstNonEmpty(ev.Outcome, ev.Status, "unknown")
				}
				stepAppendInbox(next, "coordinator.turn_failed", "", "coordinator wake turn ended abnormally: "+renderTruncateBytes(reason, 512, "..."), now)
			}
			return true
		}
	}

	ns := stepFindTurnNode(next, ev, true)
	if ns == nil {
		return false
	}
	// Never settle a node not currently executing (or verifying).
	if ns.Status != NodeRunning && ns.Status != NodeDispatching && ns.Status != NodeVerifying {
		return false
	}
	// Turn identity matching (explicit NodeID without conflicting turn IDs matches;
	// also permissive on session / run-prefixed node TurnKey, strict otherwise).
	if ev.TurnID != "" && ns.ActiveTurnID != "" && ev.TurnID != ns.ActiveTurnID && ev.TurnKey != ns.ActiveTurnKey {
		// Explicitly conflicting active turn ID (and not matching active turn key): stale/foreign settle.
		return false
	}
	turnMatches := false
	if ev.NodeID != "" && ev.NodeID == ns.NodeID &&
		(ev.TurnKey == "" || ns.ActiveTurnKey == "" || ev.TurnKey == ns.ActiveTurnKey) &&
		(ev.TurnID == "" || ns.ActiveTurnID == "" || ev.TurnID == ns.ActiveTurnID) {
		turnMatches = true
	}
	if (ev.TurnKey == "" || ev.TurnKey == ns.ActiveTurnKey) && (ev.TurnID == "" || ns.ActiveTurnID == "" || ev.TurnID == ns.ActiveTurnID) {
		// e.g. caller only gave NodeID/SessionID without turn identifiers
		if ev.TurnKey != "" || ev.TurnID != "" {
			turnMatches = true
		}
	}
	if ev.TurnKey != "" && ev.TurnKey == ns.ActiveTurnKey && ns.ActiveTurnKey != "" {
		turnMatches = true
	}
	if ev.TurnID != "" && ev.TurnID == ns.ActiveTurnID && ns.ActiveTurnID != "" {
		turnMatches = true
	}
	if !turnMatches && (ns.Status == NodeRunning || ns.Status == NodeDispatching) {
		if (ev.SessionID != "" && ev.SessionID == ns.SessionID) || strings.HasPrefix(ev.TurnKey, "sdag-node-"+next.RunID+"-"+ns.NodeID+"-") {
			turnMatches = true
		}
	}
	if !turnMatches {
		return false
	}

	wasVerifying := ns.Status == NodeVerifying
	next.BudgetUsed.Tokens += ev.Tokens
	ns.LastOutput = renderTruncateBytes(ev.OutputText, stepNodeOutputMax, "\n...[output truncated at 64KB]")
	ns.ActiveTurnKey = ""
	ns.ActiveTurnID = ""
	ns.UpdatedAt = now
	if wasVerifying {
		// Late turn settle while acceptance gates are already running: keep verifying for gate result.
		return true
	}

	if stepTurnFailed(ev) {
		nspec := graphSpecNodeByID(&next.Spec, ns.NodeID)
		reason := ev.Error
		if reason == "" {
			reason = fmt.Sprintf("turn ended with outcome=%s status=%s", ev.Outcome, ev.Status)
		}
		stepExecutionFailure(next, ns, nspec, reason, effects, now)
		return true
	}

	verdict, parsed := stepExtractVerdict(ev.OutputText)
	ns.Verdict = verdict
	if parsed != nil {
		out := map[string]any{}
		if om, ok := parsed["outputs"].(map[string]any); ok {
			for k, v := range om {
				out[k] = v
			}
		}
		for k, v := range parsed {
			if k == "outputs" || k == "verdict" {
				continue
			}
			out[k] = v
		}
		if len(out) > 0 {
			if ns.Outputs == nil {
				ns.Outputs = map[string]any{}
			}
			for k, v := range out {
				ns.Outputs[k] = v
			}
		}
	}

	nspec := graphSpecNodeByID(&next.Spec, ns.NodeID)
	if nspec == nil {
		// Node not in spec: treat turn completion as success without gates.
		ns.Status = NodeSucceeded
		ns.FinishedAt = &now
		stepAppendInbox(next, "node.succeeded", ns.NodeID, fmt.Sprintf("node %s succeeded (not in spec snapshot)", ns.NodeID), now)
		return true
	}
	acc := nspec.Acceptance
	if acc != nil && len(acc.Gates) > 0 {
		stepStartNodeGate(next, ns, acc.Gates, effects, now)
		return true
	}
	stepEvaluateAcceptance(next, ns, nspec, effects, now)
	return true
}

func stepTurnFailed(ev Event) bool {
	if ev.Error != "" {
		return true
	}
	bad := func(s string) bool {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "failed", "failure", "error", "aborted", "timeout", "timed_out", "cancelled", "canceled":
			return true
		}
		return false
	}
	return bad(ev.Outcome) || bad(ev.Status)
}

func stepHandleGateFinished(next *DagRunState, ev Event, effects *[]Effect, now time.Time) bool {
	ids := stepEventNodeIDs(ev)
	if len(ids) == 0 {
		return false
	}
	touched := false
	for _, id := range ids {
		ns, ok := next.Nodes[id]
		if !ok || ns == nil || ns.Status != NodeVerifying {
			continue
		}
		ns.GateResults = append([]GateResult(nil), ev.GateResults...)
		ns.UpdatedAt = now
		nspec := graphSpecNodeByID(&next.Spec, id)
		stepEvaluateAcceptance(next, ns, nspec, effects, now)
		touched = true
	}
	return touched
}

func stepEvaluateAcceptance(next *DagRunState, ns *NodeState, nspec *NodeSpec, effects *[]Effect, now time.Time) {
	pass := true
	var failReasons []string

	acc := nspec.Acceptance
	if acc == nil && nspec.Kind == "gate" {
		// Pure gate node without AcceptanceSpec: all gate results must pass.
		pass = len(ns.GateResults) > 0
		for _, gr := range ns.GateResults {
			if !gr.Passed {
				pass = false
				failReasons = append(failReasons, fmt.Sprintf("gate %s failed (exit=%d): %s", gr.GateID, gr.ExitCode, renderTruncateBytes(stepFirstNonEmpty(gr.StderrTail, gr.Error, gr.StdoutTail), 300, "...")))
			}
		}
	} else if acc != nil {
		gatesPass := true
		for _, g := range acc.Gates {
			if !g.Required() {
				continue
			}
			found := false
			grPassed := false
			for _, gr := range ns.GateResults {
				if gr.GateID == g.ID {
					found = true
					grPassed = gr.Passed
					break
				}
			}
			if !found || !grPassed {
				gatesPass = false
				gid := g.ID
				for _, gr := range ns.GateResults {
					if gr.GateID == g.ID && (gr.StderrTail != "" || gr.Error != "") {
						tail := stepFirstNonEmpty(gr.StderrTail, gr.Error, gr.StdoutTail)
						gid += " (" + renderTruncateBytes(tail, 300, "...") + ")"
						break
					}
				}
				failReasons = append(failReasons, "required gate failed/missing: "+gid)
			}
		}
		verdictValid := ns.Verdict == "PASS" || ns.Verdict == "FAIL"
		verdictPass := verdictValid

		switch acc.SuccessWhen {
		case "gates_only":
			pass = gatesPass
		case "verdict_only":
			pass = verdictPass
		default:
			// all_gates_pass_and_verdict_pass / empty: requireVerdict controls verdict requirement.
			pass = gatesPass
			if acc.RequireVerdict && !verdictValid {
				pass = false
				failReasons = append(failReasons, fmt.Sprintf("requireVerdict=true but parsed verdict=%q (missing/invalid)", ns.Verdict))
			}
		}
	}

	if pass {
		ns.Status = NodeSucceeded
		ns.FinishedAt = &now
		ns.LastError = ""
		ns.UpdatedAt = now
		stepAppendInbox(next, "node.succeeded", ns.NodeID, fmt.Sprintf("node %s succeeded (verdict=%s, iter=%d, attempt=%d)", ns.NodeID, ns.Verdict, ns.Iteration, ns.Attempt), now)
		// Feedback edges evaluated BEFORE forward readiness / completion (advance runs after).
		stepTriggerFeedback(next, ns, effects, now)
		return
	}

	reason := strings.Join(failReasons, "; ")
	if reason == "" {
		reason = "acceptance failed"
	}
	stepExecutionFailure(next, ns, nspec, reason, effects, now)
}

// stepExecutionFailure applies retry with backoff timer or onFailure policy.
// Note: effects slice may be nil ONLY when caller passes &effects; pass non-nil where timer effects needed.
func stepExecutionFailure(next *DagRunState, ns *NodeState, nspec *NodeSpec, reason string, effects *[]Effect, now time.Time) {
	ns.LastError = renderTruncateBytes(reason, 4096, "...")
	ns.UpdatedAt = now

	maxAttempts := 1
	backoffMs := int64(5000)
	if nspec != nil && nspec.Retry != nil {
		if nspec.Retry.MaxAttempts > 0 {
			maxAttempts = nspec.Retry.MaxAttempts
			if maxAttempts > 10 {
				maxAttempts = 10
			}
		}
		if nspec.Retry.BackoffMs >= 0 {
			backoffMs = nspec.Retry.BackoffMs
		}
	}
	attemptsDone := ns.Attempt
	if attemptsDone < 1 {
		attemptsDone = 1
	}

	if attemptsDone < maxAttempts {
		retryAt := now.Add(time.Duration(backoffMs) * time.Millisecond)
		ns.Status = NodePending
		ns.NextRetryAt = &retryAt
		ns.ActiveTurnKey = ""
		ns.ActiveTurnID = ""
		ns.FinishedAt = nil
		if effects != nil {
			*effects = append(*effects, Effect{
				Type:      EffectScheduleTimer,
				TimerKey:  ns.NodeID,
				TimerKind: "retry",
				DelayMs:   backoffMs,
				NodeID:    ns.NodeID,
			})
		}
		return
	}

	// Retries exhausted -> onFailure
	onFailure := "ask_coordinator"
	if nspec != nil && nspec.OnFailure != "" {
		onFailure = nspec.OnFailure
	}
	ns.NextRetryAt = nil
	ns.ActiveTurnKey = ""
	ns.ActiveTurnID = ""
	switch onFailure {
	case "fail_fast":
		ns.Status = NodeFailed
		ns.FinishedAt = &now
		next.Status = RunFailed
		next.FinishedAt = &now
		next.ResultSummary = fmt.Sprintf("node %s failed (fail_fast): %s", ns.NodeID, ns.LastError)
		stepAppendInbox(next, "node.failed", ns.NodeID, next.ResultSummary, now)
		// Interrupt other active running nodes
		for _, other := range next.Nodes {
			if other == nil || other.NodeID == ns.NodeID {
				continue
			}
			if (other.Status == NodeRunning || other.Status == NodeDispatching) && (other.ActiveTurnKey != "" || other.ActiveTurnID != "") {
				if effects != nil {
					*effects = append(*effects, Effect{
						Type:    EffectInterruptNode,
						NodeID:  other.NodeID,
						Target:  stepTargetForNode(next, other, graphSpecNodeByID(&next.Spec, other.NodeID)),
						TurnKey: other.ActiveTurnKey,
						TurnID:  other.ActiveTurnID,
						Reason:  "fail_fast",
					})
				}
			}
		}
	case "ask_human":
		ns.Status = NodeWaitingHuman
		ns.FinishedAt = nil
		decID := stepUniqueDecisionID(next, fmt.Sprintf("dec-%s-fail-%s-%d-%d", next.RunID, ns.NodeID, ns.Iteration, ns.Attempt))
		next.OpenDecisions = append(next.OpenDecisions, OpenDecision{
			ID:       decID,
			RunID:    next.RunID,
			NodeID:   ns.NodeID,
			Reason:   "on_failure",
			Question: fmt.Sprintf("Node %s failed after %d attempt(s): %s", ns.NodeID, attemptsDone, ns.LastError),
			Options: []DecisionOption{
				{Value: "retry", Label: "重试（补充指令）"},
				{Value: "skip", Label: "跳过该节点"},
				{Value: "abort", Label: "终止运行"},
			},
			Status:    "open",
			CreatedAt: now,
		})
		stepAppendInbox(next, "node.waiting_human", ns.NodeID, fmt.Sprintf("node %s failed and needs human decision (%s): %s", ns.NodeID, decID, ns.LastError), now)
	default: // ask_coordinator
		ns.Status = NodeFailed
		ns.FinishedAt = &now
		stepAppendInbox(next, "node.failed", ns.NodeID, fmt.Sprintf("node %s failed after %d attempt(s) (ask_coordinator): %s — inspect with dag_inspect or dispatch via dag_dispatch", ns.NodeID, attemptsDone, ns.LastError), now)
	}
}

// stepExtractVerdict finds the last JSON object (raw or ```json fenced) with
// "verdict": "PASS"|"FAIL" (case-insensitive), with regex fallback.
func stepExtractVerdict(text string) (string, map[string]any) {
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	// 1. Fenced blocks from end
	blocks := stepFenceBlockRegex.FindAllStringSubmatch(text, -1)
	for i := len(blocks) - 1; i >= 0; i-- {
		body := strings.TrimSpace(blocks[i][1])
		if m := stepParseJSONObject(body); m != nil {
			if v := stepVerdictFromMap(m); v != "" {
				return v, m
			}
		}
	}
	// 2. Balanced JSON objects from end
	spans := stepJSONBraceSpans(text)
	for i := len(spans) - 1; i >= 0; i-- {
		sub := text[spans[i][0]:spans[i][1]]
		if m := stepParseJSONObject(sub); m != nil {
			if v := stepVerdictFromMap(m); v != "" {
				return v, m
			}
		}
	}
	// 3. Regex fallback (last match)
	matches := stepVerdictRegex.FindAllStringSubmatch(text, -1)
	if len(matches) > 0 {
		last := strings.ToUpper(matches[len(matches)-1][1])
		return last, nil
	}
	return "", nil
}

func stepVerdictFromMap(m map[string]any) string {
	v, ok := m["verdict"].(string)
	if !ok {
		return ""
	}
	up := strings.ToUpper(strings.TrimSpace(v))
	if up == "PASS" || up == "FAIL" {
		return up
	}
	return ""
}

func stepParseJSONObject(s string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		// try slicing outer braces
		a := strings.IndexByte(s, '{')
		b := strings.LastIndexByte(s, '}')
		if a >= 0 && b > a {
			if err2 := json.Unmarshal([]byte(s[a:b+1]), &m); err2 != nil {
				return nil
			}
		} else {
			return nil
		}
	}
	return m
}

// stepJSONBraceSpans returns balanced top-level-ish {...} spans (byte indices) ignoring braces inside strings.
func stepJSONBraceSpans(s string) [][2]int {
	var spans [][2]int
	var stack []int
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			stack = append(stack, i)
		case '}':
			if len(stack) > 0 {
				start := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					spans = append(spans, [2]int{start, i + 1})
				}
			}
		}
	}
	return spans
}
