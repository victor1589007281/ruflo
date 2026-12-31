package goal

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// CoreDecide is the stateless pure-compute RPC used by both the claude-go
// controller and the webapp local RC bridge (mode B). It receives the current
// state and an event, and returns the next state plus the effect list. It is
// idempotent: calling it twice with the same input yields the same output.
func CoreDecide(req DecideRequest) DecideResponse {
	cfg := DefaultConfig()
	if req.Config != nil {
		cfg = *req.Config
	}
	now := time.Now()
	if req.Now != nil && !req.Now.IsZero() {
		now = *req.Now
	}
	ev := goalEventFromCore(req.State, req.Event, now, cfg)
	if ev.GoalID == "" && (ev.Type == EventSetGoal || ev.Type == EventSetGoalTool) {
		h := sha256.Sum256([]byte(req.State.SessionID + "|" + ev.Condition + "|" + itoa(int(req.State.Epoch))))
		ev.GoalID = "g_" + hex.EncodeToString(h[:8])
	}
	next, effects := Step(req.State, ev, cfg)
	changed := len(effects) > 0 || !reflect.DeepEqual(next, req.State)
	if changed {
		next.Version = req.State.Version + 1
	} else {
		next.Version = req.State.Version
	}
	// Fill in defaults the pure machine may not know (SessionID).
	if next.SessionID == "" {
		next.SessionID = req.State.SessionID
	}
	resp := DecideResponse{NextState: next, Effects: effects, Changed: changed}
	for i := range effects {
		if effects[i].Type == EffectEmitStatus && effects[i].StatusRecord != nil {
			rec := *effects[i].StatusRecord
			// Re-project with the final state to ensure latest version/epoch.
			rec = StatusFromState(next, now)
			resp.GoalStatusRecord = &rec
			break
		}
	}
	if next.RetryAt != nil && !next.RetryAt.Before(now) {
		resp.RetryAfterMs = next.RetryAt.Sub(now).Milliseconds()
	}
	if next.QuotaResetAt != nil && next.Phase == PhaseQuotaWaiting && !next.QuotaResetAt.Before(now) {
		resp.RetryAfterMs = next.QuotaResetAt.Sub(now).Milliseconds()
	}
	return resp
}

func goalEventFromCore(st GoalState, ce CoreEvent, now time.Time, cfg Config) Event {
	ev := Event{Now: now}
	switch strings.ToLower(strings.TrimSpace(ce.Type)) {
	case "set_goal", "setgoal":
		ev.Type = EventSetGoal
		ev.Condition = strings.TrimSpace(ce.Condition)
		ev.Source = "cmd"
		ev.GoalID = ce.GoalID
		ev.SliceBudget = ce.SliceBudget
		ev.TotalBudget = ce.TotalBudget
	case "set_goal_tool":
		ev.Type = EventSetGoalTool
		ev.Condition = strings.TrimSpace(ce.Condition)
		ev.Source = "tool"
		ev.AskUser = ce.AskUser
		ev.GoalID = ce.GoalID
		ev.TurnID = ce.TurnID
	case "proposal_decision":
		ev.Type = EventProposalDecision
		ev.ProposalID = ce.ProposalID
		ev.Decision = ce.Decision
	case "pause":
		ev.Type = EventPause
		ev.Reason = ce.Reason
		ev.TurnID = ce.TurnID
		ev.PauseKind = PauseManual
		if ce.PauseKind != "" {
			ev.PauseKind = PauseKind(ce.PauseKind)
		}
	case "dispatch":
		ev.Type = EventDispatch
		ev.Epoch = ce.Epoch
	case "update_budget":
		ev.Type = EventUpdateBudget
		ev.SliceBudget = ce.SliceBudget
		ev.TotalBudget = ce.TotalBudget
		ev.ResetMaxTurns = ce.ResetMaxTurns
		ev.ResetMaxTokens = ce.ResetMaxTokens
		ev.ResetMaxWallTime = ce.ResetMaxWallTime
		ev.ResetDeadline = ce.ResetDeadline
	case "resume":
		ev.Type = EventResume
	case "clear":
		ev.Type = EventClear
	case "user_message":
		ev.Type = EventUserMessage
		ev.IsPlainUser = ce.IsPlainUser
	case "turn_settled":
		ev.Type = EventTurnSettled
		ev.Outcome = TurnOutcome(ce.Outcome)
		ev.TurnKey = ce.TurnKey
		ev.Seq = ce.Seq
		ev.Epoch = ce.Epoch
		if tkEpoch, tkSeq, ok := parseCoreGoalTurnKey(ce.TurnKey); ok {
			if ev.Epoch == 0 {
				ev.Epoch = tkEpoch
			}
			if ev.Seq == 0 {
				ev.Seq = tkSeq
			}
		}
		ev.Failure = ce.Failure
		ev.ModelCalls = ce.ModelCalls
		ev.Tokens = ce.Tokens
		ev.BackgroundTasks = ce.BackgroundTasks
		ev.ToolCalls = ce.ToolCalls
		ev.ToolDigest = ce.ToolDigest
	case "turn_rejected":
		ev.Type = EventTurnRejected
		ev.TurnKey = ce.TurnKey
		ev.Epoch = ce.Epoch
		ev.Failure = ce.Failure
		ev.Reason = ce.Reason
	case "eval_result":
		ev.Type = EventEvalResult
		ev.TurnKey = ce.TurnKey
		ev.Seq = ce.Seq
		ev.Epoch = ce.Epoch
		if ce.EvalRes == nil {
			ev.EvalErr = "missing eval result"
			break
		}
		switch {
		case ce.EvalRes.TimedOut:
			ev.TimedOut = true
		case ce.EvalRes.HTTPStatus != 0 && (ce.EvalRes.HTTPStatus < 200 || ce.EvalRes.HTTPStatus >= 300):
			ev.EvalErr = "evaluator http " + itoa(ce.EvalRes.HTTPStatus)
			ev.EvalRetryAfterSec = ce.EvalRes.RetryAfterSec
		default:
			v, err := ParseEvalVerdict(ce.EvalRes.RawBody)
			if err != nil {
				ev.EvalErr = err.Error()
			} else {
				ev.Verdict = &v
			}
		}
	case "timer":
		ev.Type = EventTimer
		ev.TimerKind = ce.TimerKind
		ev.Epoch = ce.Epoch
		ev.BackgroundTasks = ce.BackgroundTasks
	case "handoff_start":
		ev.Type = EventStartHandoff
		ev.ToPlane = Plane(ce.ToPlane)
		if ev.ToPlane == "" {
			ev.ToPlane = PlaneBunny
			if st.Plane == PlaneBunny {
				ev.ToPlane = PlaneRC
			}
		}
		ev.DrainTimeout = 90 * time.Second
	case "handoff_phase":
		ev.Type = EventHandoffPhase
		ev.HandoffPhase = firstNonEmpty(ce.HandoffPhase, ce.Reason)
	case "handoff_commit":
		ev.Type = EventHandoffCommit
		ev.ToPlane = Plane(ce.ToPlane)
		ev.WorkerID = ce.TargetWorkerID
		ev.Epoch = ce.Epoch
	case "bind_worker":
		ev.Type = EventBindWorker
		ev.WorkerID = firstNonEmpty(ce.TargetWorkerID, ce.Reason)
	case "bind_turn":
		ev.Type = EventBindTurn
		ev.TurnID = ce.TurnID
		ev.TurnKey = ce.TurnKey
		ev.Epoch = ce.Epoch
	case "handoff_complete":
		ev.Type = EventHandoffComplete
	case "handoff_rollback":
		ev.Type = EventHandoffRollback
		ev.Reason = ce.Reason
	case "background_check":
		ev.Type = EventBackgroundCheck
		ev.BackgroundTasks = ce.BackgroundTasks
	case "policy_blocked":
		ev.Type = EventPolicyBlocked
		ev.Reason = ce.Reason
	case "controller_disabled":
		ev.Type = EventControllerDisabled
	default:
		ev.Type = EventType(ce.Type)
	}
	return ev
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// parseCoreGoalTurnKey parses goal:<gid>:<seq>:e<epoch> for CoreEvent fallback.
func parseCoreGoalTurnKey(tk string) (epoch int64, seq uint64, ok bool) {
	if !strings.HasPrefix(tk, "goal:") {
		return 0, 0, false
	}
	parts := strings.Split(tk, ":")
	if len(parts) < 4 {
		return 0, 0, false
	}
	if n, err := strconv.ParseUint(parts[2], 10, 64); err == nil {
		seq = n
	}
	if strings.HasPrefix(parts[len(parts)-1], "e") {
		if n, err := strconv.ParseInt(strings.TrimPrefix(parts[len(parts)-1], "e"), 10, 64); err == nil {
			epoch = n
		}
	}
	return epoch, seq, true
}
