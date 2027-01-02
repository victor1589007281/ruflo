package sdag

import (
	"fmt"
	"strings"
	"time"
)

func stepFeedbackEnv(next *DagRunState, node *NodeState) map[string]any {
	env := renderExprEnv(next, nil)
	outputs := map[string]any{}
	if node != nil {
		for k, v := range node.Outputs {
			outputs[k] = v
		}
	}
	verdict := ""
	if node != nil {
		verdict = node.Verdict
	}
	outputs["verdict"] = verdict
	env["outputs"] = outputs
	env["verdict"] = verdict
	env["node"] = renderNodeEntryMap(node)
	if node != nil {
		env["iteration"] = node.Iteration
	}
	return env
}

// stepTriggerFeedback evaluates feedback edges from a node that just became succeeded.
// Returns true if any feedback edge matched (triggered reset or exhaustion).
func stepTriggerFeedback(next *DagRunState, node *NodeState, effects *[]Effect, now time.Time) bool {
	if node == nil || len(next.Spec.FeedbackEdges) == 0 {
		return false
	}
	env := stepFeedbackEnv(next, node)
	for i := range next.Spec.FeedbackEdges {
		fe := &next.Spec.FeedbackEdges[i]
		if fe.From != node.NodeID {
			continue
		}
		matched := false
		if strings.TrimSpace(fe.When) == "" {
			matched = node.Verdict == "FAIL"
		} else {
			matched = EvalBoolExpr(fe.When, env)
		}
		if !matched {
			continue
		}
		maxIt := fe.MaxIterations
		if maxIt <= 0 {
			maxIt = 1
		}
		if next.FeedbackIters[fe.ID] < maxIt {
			stepApplyFeedbackReset(next, fe, node, node.LastOutput, effects, now)
			return true
		}
		// Exhausted
		target := stepEnsureNode(next, fe.To, now)
		switch fe.OnExhausted {
		case "fail":
			msg := fmt.Sprintf("feedback_exhausted: feedback edge %s exhausted maxIterations=%d (iter=%d)", fe.ID, maxIt, next.FeedbackIters[fe.ID])
			target.Status = NodeFailed
			target.FinishedAt = &now
			target.LastError = msg
			target.UpdatedAt = now
			next.Status = RunFailed
			next.FinishedAt = &now
			next.ResultSummary = msg
			next.Coordinator.PendingOutbox = nil
			stepAppendInbox(next, "feedback.exhausted", fe.To, msg, now)
		default: // ask_human
			target.Status = NodeWaitingHuman
			target.UpdatedAt = now
			decID := stepUniqueDecisionID(next, fmt.Sprintf("dec-%s-fb-%s-%d", next.RunID, fe.ID, next.FeedbackIters[fe.ID]))
			next.OpenDecisions = append(next.OpenDecisions, OpenDecision{
				ID:     decID,
				RunID:  next.RunID,
				NodeID: fe.To,
				Reason: "feedback_exhausted",
				Question: fmt.Sprintf("feedback edge %s (%s → %s) exhausted maxIterations=%d. Extend limit by 1 or abort?",
					fe.ID, fe.From, fe.To, maxIt),
				Options: []DecisionOption{
					{Value: "extend_once", Label: "再给一次机会（上限+1）"},
					{Value: "abort", Label: "终止运行"},
				},
				Status:    "open",
				CreatedAt: now,
			})
			stepAppendInbox(next, "feedback.exhausted", fe.To, fmt.Sprintf("feedback edge %s exhausted (onExhausted=ask_human); waiting human decision %s", fe.ID, decID), now)
		}
		return true
	}
	return false
}

func stepApplyFeedbackReset(next *DagRunState, fe *FeedbackEdgeSpec, reviewer *NodeState, findingsText string, effects *[]Effect, now time.Time) {
	closure := ForwardClosure(next.Spec.Edges, fe.To)
	for _, id := range closure {
		ns := stepEnsureNode(next, id, now)
		if ns.ActiveTurnKey != "" || ns.ActiveTurnID != "" {
			if effects != nil {
				*effects = append(*effects, Effect{
					Type:    EffectInterruptNode,
					NodeID:  id,
					Target:  stepTargetForNode(next, ns, graphSpecNodeByID(&next.Spec, id)),
					TurnKey: ns.ActiveTurnKey,
					TurnID:  ns.ActiveTurnID,
					Reason:  "feedback reset",
				})
			}
		}
		if ns.Iteration < 1 {
			ns.Iteration = 1
		}
		ns.Iteration++
		ns.Attempt = 0
		ns.Status = NodePending
		ns.ActiveTurnKey = ""
		ns.ActiveTurnID = ""
		ns.Verdict = ""
		ns.NextRetryAt = nil
		ns.LastError = ""
		ns.FinishedAt = nil
		ns.GateResults = nil
		ns.FeedbackContext = ""
		// Keep SessionID, ExecutionTrack, Model, WorkerID, Cwd, PermMode, Outputs intact.
		ns.UpdatedAt = now
	}
	next.FeedbackIters[fe.ID]++

	verdict := ""
	if reviewer != nil {
		verdict = reviewer.Verdict
	}
	if findingsText == "" && reviewer != nil {
		findingsText = reviewer.LastOutput
	}
	findingsText = renderTruncateBytes(findingsText, 12*1024, "\n...[truncated]")
	fbCtx := fmt.Sprintf("Feedback from node %s (verdict=%s, feedback iteration %d/%d):\n%s\n",
		fe.From, verdict, next.FeedbackIters[fe.ID], fe.MaxIterations, findingsText)
	target := stepEnsureNode(next, fe.To, now)
	target.FeedbackContext = fbCtx
	if reviewer != nil && len(reviewer.Outputs) > 0 {
		if b, err := renderMarshalNoHTML(reviewer.Outputs); err == nil {
			target.FeedbackContext += "Reviewer outputs JSON: " + renderTruncateBytes(string(b), 4096, "...") + "\n"
		}
	}
	stepAppendInbox(next, "feedback.triggered", fe.To, fmt.Sprintf("feedback edge %s (%s→%s) triggered: reset %d nodes, %s iteration=%d", fe.ID, fe.From, fe.To, len(closure), fe.ID, next.FeedbackIters[fe.ID]), now)
}

func stepHandleDecisionAnswer(next *DagRunState, ev Event, effects *[]Effect, now time.Time) bool {
	decID := ev.DecisionID
	idx := stepFindDecisionIndex(next, decID)
	if idx < 0 {
		return false
	}
	d := &next.OpenDecisions[idx]
	d.Status = "answered"
	d.SelectedOption = ev.Option
	d.AnswerNote = ev.Note
	d.AnsweredBy = ev.AnsweredBy
	d.AnsweredAt = &now
	opt := ev.Option

	switch d.Reason {
	case "approval_node":
		ns := next.Nodes[d.NodeID]
		switch opt {
		case "approve":
			if ns != nil {
				ns.Status = NodeSucceeded
				ns.FinishedAt = &now
				ns.LastError = ""
				ns.UpdatedAt = now
				stepTriggerFeedback(next, ns, effects, now)
			}
		case "abort":
			stepCancelRun(next, effects, now)
		default: // reject etc.
			if ns != nil {
				ns.Status = NodeFailed
				ns.FinishedAt = &now
				ns.LastError = fmt.Sprintf("approval rejected (%s): %s", opt, ev.Note)
				ns.UpdatedAt = now
			}
			next.Status = RunFailed
			next.FinishedAt = &now
			next.ResultSummary = fmt.Sprintf("approval node %s rejected (%s): %s", d.NodeID, opt, ev.Note)
			next.Coordinator.PendingOutbox = nil
		}

	case "feedback_exhausted":
		switch opt {
		case "extend_once":
			feIdx := -1
			for i := range next.Spec.FeedbackEdges {
				fe := next.Spec.FeedbackEdges[i]
				if fe.To != d.NodeID {
					continue
				}
				if next.FeedbackIters[fe.ID] >= fe.MaxIterations {
					feIdx = i
					break
				}
				if feIdx < 0 {
					feIdx = i
				}
			}
			if feIdx >= 0 {
				fe := &next.Spec.FeedbackEdges[feIdx]
				fe.MaxIterations += 1
				next.SpecVersion++
				reviewer := next.Nodes[fe.From]
				findings := ev.Note
				if findings == "" && reviewer != nil {
					findings = reviewer.LastOutput
				}
				stepApplyFeedbackReset(next, fe, reviewer, findings, effects, now)
				target := stepEnsureNode(next, fe.To, now)
				if ev.Note != "" {
					target.FeedbackContext += "\nHuman note on extend_once: " + ev.Note
				}
			} else if ns, ok := next.Nodes[d.NodeID]; ok && ns != nil {
				ns.Status = NodePending
				ns.NextRetryAt = nil
			}
		case "abort":
			stepCancelRun(next, effects, now)
		default:
			if ns, ok := next.Nodes[d.NodeID]; ok && ns != nil {
				ns.Status = NodeFailed
				ns.FinishedAt = &now
				ns.LastError = "feedback_exhausted unresolved (" + opt + ")"
			}
			next.Status = RunFailed
			next.FinishedAt = &now
			next.ResultSummary = "feedback_exhausted: failed after decision (" + opt + ")"
			next.Coordinator.PendingOutbox = nil
		}

	case "budget_exceeded":
		switch opt {
		case "continue":
			next.Spec.Budget.MaxCoordinatorWakes += 50
			if next.Spec.Budget.MaxCoordinatorWakes == 0 {
				next.Spec.Budget.MaxCoordinatorWakes = 50
			}
			next.Status = RunRunning
		case "abort":
			stepCancelRun(next, effects, now)
		default:
			// keep paused, still record inbox below
		}

	default: // on_failure, coordinator, etc.
		if ns, ok := next.Nodes[d.NodeID]; d.NodeID != "" && ok && ns != nil {
			if ev.Note != "" {
				ns.FeedbackContext = strings.TrimSpace(ns.FeedbackContext + fmt.Sprintf("\nHuman answer (%s): %s", opt, ev.Note))
			}
			switch opt {
			case "skip":
				ns.Status = NodeSkipped
				ns.FinishedAt = &now
				ns.NextRetryAt = nil
				ns.ActiveTurnKey = ""
				ns.ActiveTurnID = ""
				ns.UpdatedAt = now
			case "abort":
				stepCancelRun(next, effects, now)
			case "reject":
				ns.Status = NodeFailed
				ns.FinishedAt = &now
				ns.LastError = "rejected by decision: " + ev.Note
				ns.UpdatedAt = now
			default: // retry, continue, approve, or any other non-terminal choice
				if ns.Status != NodeSucceeded {
					ns.Status = NodePending
					ns.NextRetryAt = nil
					ns.LastError = ""
					ns.Verdict = ""
					ns.GateResults = nil
					ns.FinishedAt = nil
					ns.ActiveTurnKey = ""
					ns.ActiveTurnID = ""
					ns.UpdatedAt = now
				}
			}
		}
	}

	stepAppendInbox(next, "decision.answered", d.NodeID, fmt.Sprintf("decision %s (reason=%s) answered: %s by %s%s",
		d.ID, d.Reason, opt, d.AnsweredBy, func() string {
			if d.AnswerNote != "" {
				return " note=" + renderTruncateBytes(d.AnswerNote, 400, "...")
			}
			return ""
		}()), now)

	// On cancel/fail no advance runs (stepAdvance returns early on non-running runs anyway).
	return true
}
