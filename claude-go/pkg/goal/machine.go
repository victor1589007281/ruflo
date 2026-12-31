package goal

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

func newGoalID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "g_" + hex.EncodeToString(b[:])
}

// TurnKeyFor builds the deterministic goal turn key goal:<gid>:<seq>:e<epoch>.
func TurnKeyFor(goalID string, seq uint64, epoch int64) string {
	return fmt.Sprintf("goal:%s:%d:e%d", goalID, seq, epoch)
}

// Step is the pure state machine: given the current state and an event it
// returns the next state and the effects to execute (after CAS persistence).
// It never performs I/O and is safe for exhaustive unit/fuzz testing.
func Step(st GoalState, ev Event, cfg Config) (GoalState, []Effect) {
	now := ev.Now
	if now.IsZero() {
		now = time.Now()
	}
	cfg = cfg.withDefaults()
	var effects []Effect

	// Events that apply to an empty state.
	switch ev.Type {
	case EventSetGoal:
		return stepSetGoal(st, ev, cfg, now, false)
	case EventSetGoalTool:
		return stepSetGoalTool(st, ev, cfg, now)
	case EventClear:
		return stepClear(st, now)
	case EventProposalDecision:
		if st.PendingProposal != nil {
			return stepProposalDecision(st, ev, cfg, now)
		}
		return st, nil
	case EventControllerDisabled:
		if st.GoalID != "" && st.Status == StatusActive {
			st, effects = stepPause(st, PauseControllerDisabled, "goal controller disabled", now, cfg)
			return st, append(effects, statusEffects(st, now)...)
		}
		return st, nil
	}

	if st.GoalID == "" {
		return st, nil
	}

	switch ev.Type {
	case EventProposalDecision:
		return stepProposalDecision(st, ev, cfg, now)
	case EventDispatch:
		return stepDispatch(st, ev, cfg, now)
	case EventTurnSettled:
		return stepTurnSettled(st, ev, cfg, now)
	case EventTurnRejected:
		return stepTurnRejected(st, ev, cfg, now)
	case EventBindWorker:
		if ev.WorkerID != "" && st.BindingWorkerID != ev.WorkerID {
			st.BindingWorkerID = ev.WorkerID
			return st, statusEffects(st, now)
		}
		return st, nil
	case EventBindTurn:
		if st.Status != StatusActive || st.Phase != PhaseTurnRunning {
			return st, nil
		}
		if ev.Epoch != 0 && ev.Epoch != st.Epoch {
			return st, nil
		}
		if ev.TurnKey != "" && ev.TurnKey != st.ActiveTurnKey {
			return st, nil
		}
		if ev.TurnID != "" && st.ActiveTurnID != ev.TurnID {
			st.ActiveTurnID = ev.TurnID
		}
		return st, nil
	case EventUpdateBudget:
		if st.GoalID == "" || st.Status.Terminal() {
			return st, nil
		}
		if ev.SliceBudget != nil {
			st.SliceBudget = ev.SliceBudget
		}
		if ev.TotalBudget != nil || ev.ResetMaxTurns || ev.ResetMaxTokens || ev.ResetMaxWallTime || ev.ResetDeadline {
			if st.TotalBudget == nil {
				st.TotalBudget = &GoalBudget{}
			}
			if ev.TotalBudget != nil {
				if ev.TotalBudget.MaxTurns > 0 {
					st.TotalBudget.MaxTurns = ev.TotalBudget.MaxTurns
				}
				if ev.TotalBudget.MaxTokens > 0 {
					st.TotalBudget.MaxTokens = ev.TotalBudget.MaxTokens
				}
				if ev.TotalBudget.MaxWallTimeSec > 0 {
					st.TotalBudget.MaxWallTimeSec = ev.TotalBudget.MaxWallTimeSec
				}
				if ev.TotalBudget.DeadlineAt != nil {
					st.TotalBudget.DeadlineAt = ev.TotalBudget.DeadlineAt
				}
			}
			if ev.ResetMaxTurns {
				st.TotalBudget.MaxTurns = 0
			}
			if ev.ResetMaxTokens {
				st.TotalBudget.MaxTokens = 0
			}
			if ev.ResetMaxWallTime {
				st.TotalBudget.MaxWallTimeSec = 0
			}
			if ev.ResetDeadline {
				st.TotalBudget.DeadlineAt = nil
			}
			if st.TotalBudget.MaxTurns == 0 && st.TotalBudget.MaxTokens == 0 &&
				st.TotalBudget.MaxWallTimeSec == 0 && st.TotalBudget.DeadlineAt == nil {
				st.TotalBudget = nil
			}
		}
		st.UpdatedAt = now
		return st, statusEffects(st, now)
	case EventEvalResult:
		return stepEvalResult(st, ev, cfg, now)
	case EventTimer:
		return stepTimer(st, ev, cfg, now)
	case EventPause:
		if st.Status == StatusActive || st.Status == StatusPaused {
			kind := ev.PauseKind
			if kind == "" {
				kind = PauseManual
			}
			reason := ev.Reason
			if reason == "" {
				reason = "manual"
			}
			if kind == PauseModelPause && ev.TurnID != "" && st.SetTurnID != "" && ev.TurnID == st.SetTurnID {
				return st, nil
			}
			st, effects = stepPause(st, kind, reason, now, cfg)
			effects = append(effects, statusEffects(st, now)...)
			return st, effects
		}
		return st, nil
	case EventResume:
		if st.Status != StatusPaused {
			return st, nil
		}
		if exceeded, reason := TotalBudgetExceeded(st, now); exceeded {
			st, effects = stepPause(st, PauseBudgetExhausted, reason, now, cfg)
			return st, append(effects, statusEffects(st, now)...)
		}
		st.Epoch++
		st.Status = StatusActive
		st.Phase = PhaseEvaluating
		st.PauseKind = ""
		st.PauseReason = ""
		st.ConsecutiveCheckErrors = 0
		st.RetryCount = 0
		st.RetryKind = ""
		st.RetryAt = nil
		st.QuotaResetAt = nil
		st.QuotaWaits = 0
		st.InsufficientStreak = 0
		st.AwaitUserEval = false
		st.ResumeOnNextUserMsg = false
		st.PendingModelPause = false
		st.PendingPauseReason = ""
		st.TimeoutRetries = 0
		st.EndedAt = nil
		st.HandoffError = ""
		st.PendingHandoff = nil
		effects = append(effects, Effect{Type: EffectCallEvaluator, Epoch: st.Epoch})
		effects = append(effects, statusEffects(st, now)...)
		return st, effects
	case EventUserMessage:
		if !ev.IsPlainUser {
			return st, nil
		}
		if st.PendingHandoff != nil {
			return st, nil
		}
		if st.Status == StatusPaused && st.ResumeOnNextUserMsg && (st.PauseKind == PauseModelPause || st.PauseKind == PauseUserAbort) {
			if exceeded, reason := TotalBudgetExceeded(st, now); exceeded {
				st, effects = stepPause(st, PauseBudgetExhausted, reason, now, cfg)
				return st, append(effects, statusEffects(st, now)...)
			}
			st.Epoch++
			st.Status = StatusActive
			st.Phase = PhaseIdleReady
			st.PauseKind = ""
			st.PauseReason = ""
			st.ResumeOnNextUserMsg = false
			st.AwaitUserEval = true
			st.PendingModelPause = false
			at := now.Add(2 * time.Second)
			effects = append(effects, Effect{Type: EffectScheduleTimer, TimerKind: "dispatch", At: at, Epoch: st.Epoch})
			effects = append(effects, statusEffects(st, now)...)
			return st, effects
		}
		if st.Status == StatusActive && st.Phase == PhaseIdleReady {
			st.AwaitUserEval = true
		}
		return st, effects
	case EventPolicyBlocked:
		if st.Status == StatusActive {
			st, effects = stepPause(st, PausePolicyBlocked, ev.Reason, now, cfg)
			effects = append(effects, statusEffects(st, now)...)
			return st, effects
		}
		return st, nil
	case EventStartHandoff:
		return stepStartHandoff(st, ev, cfg, now)
	case EventHandoffPhase:
		return stepHandoffPhase(st, ev, now)
	case EventHandoffCommit:
		if st.PendingHandoff == nil {
			return st, nil
		}
		st.Plane = ev.ToPlane
		if st.Plane == "" {
			st.Plane = st.PendingHandoff.ToPlane
		}
		if ev.WorkerID != "" {
			st.BindingWorkerID = ev.WorkerID
		}
		st.PendingHandoff.Phase = "migrated"
		effects = append(effects, statusEffects(st, now)...)
		return st, effects
	case EventHandoffComplete:
		hadBrief := st.PendingHandoff != nil
		wasActive := st.Status == StatusActive
		st.PendingHandoff = nil
		if wasActive {
			st.Phase = PhaseIdleReady
			st.AwaitUserEval = true
			if hadBrief && st.ActiveTurnKey == "" {
				// Dispatch with handoff brief on next dispatch.
				st.HandoffError = ""
				st.LastReason = HandoffBrief(st)
			}
			effects = append(effects, Effect{Type: EffectDispatchNow, Epoch: st.Epoch})
		}
		effects = append(effects, statusEffects(st, now)...)
		return st, effects
	case EventHandoffRollback:
		if st.PendingHandoff == nil {
			return st, nil
		}
		plan := st.PendingHandoff
		hadTurn := st.ActiveTurnKey != "" || st.ActiveTurnID != "" || st.Phase == PhaseTurnRunning
		st.Epoch++
		st.PendingHandoff = nil
		st.Plane = plan.FromPlane
		st.BindingWorkerID = plan.FromWorkerID
		st.HandoffError = ev.Reason
		st.ActiveTurnKey = ""
		st.ActiveTurnID = ""
		st.TurnStartedAt = nil
		if st.Status == StatusActive {
			st.Phase = PhaseIdleReady
			if hadTurn {
				// The old plane's turn may still be settling; let the dispatch
				// precheck absorb it on a short timer instead of double-running.
				at := now.Add(5 * time.Second)
				effects = append(effects, Effect{Type: EffectScheduleTimer, TimerKind: "dispatch", At: at, Epoch: st.Epoch})
			} else {
				effects = append(effects, Effect{Type: EffectDispatchNow, Epoch: st.Epoch})
			}
		}
		effects = append(effects, statusEffects(st, now)...)
		return st, effects
	case EventBackgroundCheck:
		if st.Status != StatusActive {
			return st, nil
		}
		if ev.BackgroundTasks > 0 {
			st.Phase = PhaseBgDeferring
			next := now.Add(time.Duration(cfg.BgCheckinMinutes) * time.Minute)
			st.BgCheckInAt = &next
			effects = append(effects, Effect{Type: EffectScheduleTimer, TimerKind: "bg_checkin", At: next, Epoch: st.Epoch})
			return st, effects
		}
		st.Phase = PhaseEvaluating
		st.BgCheckInAt = nil
		effects = append(effects, Effect{Type: EffectCallEvaluator, Epoch: st.Epoch})
		return st, effects
	}

	return st, effects
}

func stepSetGoal(st GoalState, ev Event, cfg Config, now time.Time, isTool bool) (GoalState, []Effect) {
	// Idempotent set: same condition while active returns existing goal.
	if !isTool && st.GoalID != "" && st.Status == StatusActive && st.Condition == ev.Condition {
		return st, nil
	}
	var effects []Effect
	if st.GoalID != "" && (st.Status == StatusActive || st.Status == StatusPaused) {
		if st.ActiveTurnID != "" || st.ActiveTurnKey != "" {
			effects = append(effects, Effect{Type: EffectCancelTurn, TurnID: st.ActiveTurnID, TurnKey: st.ActiveTurnKey, CancelReason: CancelReplace})
		}
		old := st
		old.Status = StatusCleared
		old.Phase = ""
		old.PauseKind = ""
		old.PauseReason = ""
		old.PendingHandoff = nil
		old.PendingProposal = nil
		old.ActiveTurnKey = ""
		old.ActiveTurnID = ""
		old.TurnStartedAt = nil
		old.LastUnfinished = false
		old.EndedAt = &now
		old.Epoch++
		rec := StatusFromState(old, now)
		rec.Reason = "replaced"
		rec.Cleared = true
		rec.Sentinel = true
		effects = append(effects, Effect{Type: EffectWriteTranscript, StatusRecord: &rec})
	}
	gid := ev.GoalID
	if gid == "" {
		gid = newGoalID()
	}
	nextEpoch := int64(1)
	if st.GoalID != "" {
		nextEpoch = st.Epoch + 1
	}
	plane := st.Plane
	if ev.ToPlane != "" && ev.ToPlane != PlaneAuto {
		plane = ev.ToPlane
	}
	st = GoalState{
		GoalID:      gid,
		SessionID:   st.SessionID,
		Plane:       plane,
		Condition:   ev.Condition,
		Status:      StatusActive,
		Phase:       PhaseIdleReady,
		Epoch:       nextEpoch,
		TurnsWorked: 0,
		SetTurnID:   ev.TurnID,
		CreatedAt:   now,
		UpdatedAt:   now,
		SliceBudget: ev.SliceBudget,
		TotalBudget: ev.TotalBudget,
	}
	if st.Plane == "" {
		st.Plane = PlaneRC
	}
	effects = append(effects, Effect{Type: EffectCancelTimer})
	effects = append(effects, statusEffects(st, now)...)
	// T5 dispatch is scheduled asynchronously so the actor can Inspect first.
	effects = append(effects, Effect{Type: EffectDispatchNow, Epoch: st.Epoch})
	return st, effects
}

func stepSetGoalTool(st GoalState, ev Event, cfg Config, now time.Time) (GoalState, []Effect) {
	if cfg.ModelProposedGoals == "disabled" {
		return st, nil
	}
	if st.GoalID != "" && st.Status == StatusActive && st.Condition == CleanCondition(ev.Condition) {
		return st, nil
	}
	ask := ev.AskUser || cfg.ModelProposedGoals == "alwaysAsk"
	if ask {
		prop := &GoalProposal{
			ProposalID: "prop_" + strings.TrimPrefix(newGoalID(), "g_"),
			Condition:  ev.Condition,
			AskUser:    true,
			CreatedAt:  now,
			ExpiresAt:  now.Add(10 * time.Minute),
		}
		st.PendingProposal = prop
		effects := []Effect{
			{Type: EffectScheduleTimer, TimerKind: "proposal", At: prop.ExpiresAt, Epoch: st.Epoch},
			{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)},
		}
		return st, effects
	}
	if ev.GoalID == "" {
		ev.GoalID = newGoalID()
	}
	st, effects := stepSetGoal(st, ev, cfg, now, true)
	st.SetTurnID = ev.TurnID
	st.PendingProposal = nil
	return st, effects
}

func stepProposalDecision(st GoalState, ev Event, cfg Config, now time.Time) (GoalState, []Effect) {
	prop := st.PendingProposal
	if prop == nil {
		return st, nil
	}
	if ev.ProposalID == "" || ev.ProposalID != prop.ProposalID {
		return st, nil
	}
	expired := now.After(prop.ExpiresAt)
	if ev.Decision == "expire" || expired || ev.Decision != "approve" {
		st.PendingProposal = nil
		return st, []Effect{{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)}}
	}
	cond := prop.Condition
	st.PendingProposal = nil
	newSt, effects := stepSetGoal(st, Event{
		Type: EventSetGoal, Now: now, Condition: cond,
		GoalID: ev.GoalID, SliceBudget: ev.SliceBudget, TotalBudget: ev.TotalBudget,
	}, cfg, now, false)
	newSt.PendingNotice = "Goal set: " + cond
	return newSt, effects
}

func stepDispatch(st GoalState, ev Event, cfg Config, now time.Time) (GoalState, []Effect) {
	if st.Status != StatusActive || st.Phase != PhaseIdleReady || st.PendingHandoff != nil {
		return st, nil
	}
	if exceeded, reason := TotalBudgetExceeded(st, now); exceeded {
		n, effects := stepPause(st, PauseBudgetExhausted, reason, now, cfg)
		return n, append(effects, statusEffects(n, now)...)
	}
	st.Seq++
	key := TurnKeyFor(st.GoalID, st.Seq, st.Epoch)
	st.Phase = PhaseTurnRunning
	st.ActiveTurnKey = key
	st.TurnStartedAt = &now
	st.AwaitUserEval = false
	content := nextTurnContent(st, cfg)
	st.PendingNotice = ""
	return st, []Effect{{
		Type:    EffectSubmitTurn,
		TurnKey: key,
		Seq:     st.Seq,
		Epoch:   st.Epoch,
		Content: content,
	}}
}

func nextTurnContent(st GoalState, cfg Config) string {
	prefix := ""
	if st.PendingNotice != "" {
		prefix = st.PendingNotice + "\n\n"
	}
	if st.Seq <= 1 && st.TurnsWorked == 0 && st.LastReason == "" && st.PendingHandoff == nil {
		return prefix + ActivationMessage(st.Condition)
	}
	if strings.HasPrefix(st.LastReason, "Goal handoff brief") {
		return prefix + st.LastReason + "\n\n" + ContinuationMessage(st.Condition, "", st.LastFailing, st.LastParts, false)
	}
	return prefix + ContinuationMessage(st.Condition, st.LastReason, st.LastFailing, st.LastParts, st.NoProgressStreak >= cfg.NoProgressWarn)
}

func stepTurnSettled(st GoalState, ev Event, cfg Config, now time.Time) (GoalState, []Effect) {
	var effects []Effect
	// Non-goal (user/interactive) turn settled: wake evaluation/scheduling.
	isGoalTurn := ev.TurnKey != "" && ev.TurnKey == st.ActiveTurnKey
	if !isGoalTurn {
		isOtherGoal := strings.HasPrefix(ev.TurnKey, "goal:")
		if !isOtherGoal && st.Status == StatusActive && st.PendingHandoff == nil {
			if st.AwaitUserEval || st.Phase == PhaseIdleReady {
				st.AwaitUserEval = false
				st.Phase = PhaseEvaluating
				effects = append(effects, Effect{Type: EffectCallEvaluator, Epoch: st.Epoch})
				return st, effects
			}
		}
		return st, nil
	}
	handoffDrain := st.PendingHandoff != nil && st.ActiveTurnKey != "" && ev.TurnKey == st.ActiveTurnKey
	if ev.Epoch != st.Epoch && !handoffDrain {
		return st, nil
	}
	seq := ev.Seq
	if seq == 0 {
		seq = st.Seq
	}
	if seq <= st.LastCompletedSeq && st.LastCompletedSeq > 0 {
		return st, nil // high-water dedupe
	}
	st.LastCompletedSeq = seq
	st.ActiveTurnKey = ""
	st.ActiveTurnID = ""
	st.TurnStartedAt = nil
	st.ActiveTurnKey = ""
	if ev.ToolDigest != "" || ev.ToolCalls > 0 {
		st.LastTurnToolCalls = ev.ToolCalls
		st.LastTurnToolDigest = ev.ToolDigest
	} else {
		st.LastTurnToolCalls = 0
		st.LastTurnToolDigest = ""
	}

	// Handoff drain: freeze goal evaluation; once the in-flight turn settles
	// (or was cancelled as handoff_cancel) advance straight to migration.
	if st.PendingHandoff != nil {
		if ev.Outcome == OutcomeCompleted && ev.ModelCalls > 0 {
			st.TurnsWorked++
		}
		st.TotalTokensUsed += uint64(maxInt64(ev.Tokens, 0))
		st.Phase = PhaseIdleReady
		st.PendingHandoff.Phase = "migrating"
		effects = append(effects, Effect{Type: EffectCancelTimer})
		effects = append(effects, Effect{Type: EffectHandoffMigrate, ToPlane: st.PendingHandoff.ToPlane, Epoch: st.Epoch})
		effects = append(effects, Effect{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)})
		return st, effects
	}

	switch ev.Outcome {
	case OutcomeCompleted, OutcomeBudgetExhausted:
		if ev.ModelCalls > 0 {
			st.TurnsWorked++
			st.RetryCount = 0
			st.RetryKind = ""
			st.QuotaWaits = 0
			st.TimeoutRetries = 0
			st.RestartRecoveries = 0
			st.MediaRetries = 0
			st.CompactAttempted = false
		}
		st.TotalTokensUsed += uint64(maxInt64(ev.Tokens, 0))
		if st.PendingModelPause {
			reason := st.PendingPauseReason
			st.PendingModelPause = false
			st.PendingPauseReason = ""
			st.Phase = PhaseIdleReady
			n, pe := stepPause(st, PauseModelPause, reason, now, cfg)
			return n, append(pe, statusEffects(n, now)...)
		}
		if ev.BackgroundTasks > 0 {
			st.Phase = PhaseBgDeferring
			next := now.Add(time.Duration(cfg.BgCheckinMinutes) * time.Minute)
			st.BgCheckInAt = &next
			effects = append(effects, Effect{Type: EffectScheduleTimer, TimerKind: "bg_checkin", At: next, Epoch: st.Epoch})
			effects = append(effects, Effect{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)})
			return st, effects
		}
		if exceeded, reason := TotalBudgetExceeded(st, now); exceeded {
			n, pe := stepPause(st, PauseBudgetExhausted, reason, now, cfg)
			return n, append(pe, statusEffects(n, now)...)
		}
		st.Phase = PhaseEvaluating
		effects = append(effects, Effect{Type: EffectCallEvaluator, Epoch: st.Epoch})
		return st, effects
	case OutcomeUserAbort:
		st.Phase = PhaseIdleReady
		st.PendingModelPause = false
		st.PendingPauseReason = ""
		n, pe := stepPause(st, PauseUserAbort, "user aborted the goal turn", now, cfg)
		if cfg.ResumeOnUserMsgAfterAbort {
			n.ResumeOnNextUserMsg = true
		}
		return n, append(pe, statusEffects(n, now)...)
	case OutcomeGoalCancel, OutcomeHandoffCancel:
		// Cancellation initiated by the controller/handoff: state already
		// transitioned or handoff coordinator owns the transition.
		return st, nil
	case OutcomeError, OutcomeAdmissionFailed:
		st.TotalTokensUsed += uint64(maxInt64(ev.Tokens, 0))
		st.PendingModelPause = false
		st.PendingPauseReason = ""
		return handleTurnFailure(st, ev.Failure, cfg, now)
	}
	return st, effects
}

func handleTurnFailure(st GoalState, f *UpstreamFailure, cfg Config, now time.Time) (GoalState, []Effect) {
	if f == nil {
		f = &UpstreamFailure{Kind: FailureUnknown, IsTransient: false}
	}
	if f.Kind == FailureKind("goal_check_capped") {
		n, pe := stepPause(st, PauseGoalCheckCapped, firstNonEmpty(f.Message, "stop hook block cap reached"), now, cfg)
		return n, append(pe, statusEffects(n, now)...)
	}
	if f.Kind == FailureContextLimit && !st.CompactAttempted {
		// B10: try one forced compact + re-dispatch before pausing context_limit.
		st.CompactAttempted = true
		st.RetryCount++
		st.RetryKind = "turn"
		at := now.Add(5 * time.Second)
		st.RetryAt = &at
		st.Phase = PhaseRetryBackoff
		return st, []Effect{
			{Type: EffectCompact},
			{Type: EffectScheduleTimer, TimerKind: "retry", At: at, Epoch: st.Epoch},
			{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)},
		}
	}
	if kind, fatal := f.FatalPauseKind(); fatal && cfg.KeepOnFatalError {
		// PTL surfaced after the engine's own reactive compact failed/declined;
		// never send a literal "/compact" message to the model.
		n, pe := stepPause(st, kind, f.Message, now, cfg)
		return n, append(pe, statusEffects(n, now)...)
	}
	if f.Kind == FailureInvalidRequest && f.HTTPStatus == 400 && isMediaOrCacheError(f.Message) && st.MediaRetries < 1 {
		st.MediaRetries++
		st.RetryCount++
		st.RetryKind = "turn"
		at := now.Add(5 * time.Second)
		st.RetryAt = &at
		st.Phase = PhaseRetryBackoff
		return st, []Effect{
			{Type: EffectScheduleTimer, TimerKind: "retry", At: at, Epoch: st.Epoch},
			{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)},
		}
	}
	if f.Kind == FailureUsageLimit {
		if deadline, ok := QuotaResetDeadline(f.ResetAt, now); ok {
			st.Phase = PhaseQuotaWaiting
			st.QuotaResetAt = &deadline
			st.QuotaWaits++
			if st.QuotaWaits >= 2 {
				n, pe := stepPause(st, PauseTurnError, "repeated quota waits without progress", now, cfg)
				return n, append(pe, statusEffects(n, now)...)
			}
			effects := []Effect{
				{Type: EffectScheduleTimer, TimerKind: "quota", At: deadline, Epoch: st.Epoch},
				{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)},
			}
			return st, effects
		}
		// No trustworthy reset window: fall through as an ordinary transient retry.
	}
	if f.IsTransient && st.RetryCount < 3 {
		st.RetryCount++
		st.RetryKind = "turn"
		at := RetryBackoff(st.RetryCount, f.RetryAfterSec, now)
		st.RetryAt = &at
		st.Phase = PhaseRetryBackoff
		return st, []Effect{
			{Type: EffectScheduleTimer, TimerKind: "retry", At: at, Epoch: st.Epoch},
			{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)},
		}
	}
	n, pe := stepPause(st, PauseTurnError, f.Message, now, cfg)
	return n, append(pe, statusEffects(n, now)...)
}

func stepEvalResult(st GoalState, ev Event, cfg Config, now time.Time) (GoalState, []Effect) {
	if st.Status != StatusActive || st.PendingHandoff != nil {
		return st, nil
	}
	if ev.Epoch != 0 && ev.Epoch != st.Epoch {
		return st, nil
	}
	if st.Phase != PhaseEvaluating && !(st.Phase == PhaseRetryBackoff && st.RetryKind == "eval") {
		return st, nil
	}
	var effects []Effect

	if ev.TimedOut {
		if st.TimeoutRetries < cfg.EvalTimeoutRetries {
			st.TimeoutRetries++
			st.RetryKind = "eval"
			at := now.Add(EvalRetryDelay(2))
			st.RetryAt = &at
			st.Phase = PhaseRetryBackoff
			return st, []Effect{
				{Type: EffectScheduleTimer, TimerKind: "retry", At: at, Epoch: st.Epoch},
				{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)},
			}
		}
		n, pe := stepPause(st, PauseGoalCheckTimeout, "goal check timed out", now, cfg)
		return n, append(pe, statusEffects(n, now)...)
	}
	if ev.EvalErr != "" || ev.Verdict == nil {
		st.ConsecutiveCheckErrors++
		if st.ConsecutiveCheckErrors >= cfg.EvalMaxCheckErrors {
			n, pe := stepPause(st, PauseGoalCheckError, firstNonEmpty(ev.EvalErr, "goal check failed repeatedly"), now, cfg)
			return n, append(pe, statusEffects(n, now)...)
		}
		st.RetryKind = "eval"
		delay := EvalRetryDelay(st.ConsecutiveCheckErrors)
		if ev.EvalRetryAfterSec > 0 {
			if ra := time.Duration(ev.EvalRetryAfterSec) * time.Second; ra > delay {
				delay = ra
			}
		}
		at := now.Add(delay)
		st.RetryAt = &at
		st.Phase = PhaseRetryBackoff
		return st, []Effect{
			{Type: EffectScheduleTimer, TimerKind: "retry", At: at, Epoch: st.Epoch},
			{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)},
		}
	}

	v := ev.Verdict
	prevReason := st.LastReason
	prevHash := st.LastProgressHash
	st.ConsecutiveCheckErrors = 0
	st.RetryKind = ""
	st.RetryAt = nil
	st.LastReason = v.Reason
	st.LastFailing = v.Failing
	parts := make([]PartVerdict, 0, len(v.Parts))
	for _, p := range v.Parts {
		parts = append(parts, PartVerdict{Part: p.Part, Evidence: p.Evidence, Met: p.Met})
	}
	st.LastParts = parts
	st.AwaitUserEval = false
	st.SetTurnID = ""
	st.TimeoutRetries = 0

	if exceeded, reason := TotalBudgetExceeded(st, now); exceeded {
		n, pe := stepPause(st, PauseBudgetExhausted, reason, now, cfg)
		return n, append(pe, statusEffects(n, now)...)
	}
	if v.OkValue() {
		st.Epoch++
		st.Status = StatusMet
		st.Phase = ""
		st.EndedAt = &now
		st.LastUnfinished = v.Unfinished
		st.PendingHandoff = nil
		st.ResumeOnNextUserMsg = false
		st.ConsecutiveBlocks = 0
		st.NoProgressStreak = 0
		st.PendingModelPause = false
		effects = append(effects, Effect{Type: EffectCancelTimer})
		effects = append(effects, statusEffects(st, now)...)
		return st, effects
	}
	if v.Impossible {
		st.Epoch++
		st.Status = StatusFailed
		st.Phase = ""
		st.EndedAt = &now
		st.PendingHandoff = nil
		effects = append(effects, Effect{Type: EffectCancelTimer})
		effects = append(effects, statusEffects(st, now)...)
		return st, effects
	}
	st.ConsecutiveBlocks++

	// ok == false, keep working.
	if IsInsufficientReason(v.Reason) {
		st.InsufficientStreak++
		if cfg.InsufficientLimit > 0 && st.InsufficientStreak >= cfg.InsufficientLimit {
			n, pe := stepPause(st, PauseInsufficientEvidence, "连续 3 次证据不足，建议把条件改为可命令验证的形式或补充验证环境", now, cfg)
			return n, append(pe, statusEffects(n, now)...)
		}
	} else {
		st.InsufficientStreak = 0
	}

	// No-progress detection (fingerprint + reason similarity + tool output digest).
	hash := ProgressHash(v)
	toolProgress := st.LastTurnToolDigest != "" && st.LastTurnToolCalls > 0 &&
		st.LastTurnToolDigest != st.LastProgressDigest
	if toolProgress {
		st.NoProgressStreak = 0
	} else if prevHash == "" {
		st.NoProgressStreak = 0
	} else if hash == prevHash {
		st.NoProgressStreak++
	} else if prevReason != "" && JaccardSimilarity(prevReason, v.Reason) >= 0.9 {
		st.NoProgressStreak++
	} else {
		st.NoProgressStreak = 0
	}
	st.LastProgressHash = hash
	if st.LastTurnToolDigest != "" {
		st.LastProgressDigest = st.LastTurnToolDigest
	}
	if cfg.StrictCap8 && st.ConsecutiveBlocks >= 9 {
		n, pe := stepPause(st, PauseGoalCheckCapped, "strict cap: blocked 9 consecutive times", now, cfg)
		return n, append(pe, statusEffects(n, now)...)
	}
	if st.NoProgressStreak >= cfg.NoProgressPause {
		n, pe := stepPause(st, PauseGoalCheckCapped, "no substantial progress across repeated checks", now, cfg)
		return n, append(pe, statusEffects(n, now)...)
	}

	if exceeded, reason := TotalBudgetExceeded(st, now); exceeded {
		n, pe := stepPause(st, PauseBudgetExhausted, reason, now, cfg)
		return n, append(pe, statusEffects(n, now)...)
	}

	st.Phase = PhaseIdleReady
	effects = append(effects, Effect{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)})
	effects = append(effects, Effect{Type: EffectDispatchNow, Epoch: st.Epoch})
	return st, effects
}

func stepTimer(st GoalState, ev Event, cfg Config, now time.Time) (GoalState, []Effect) {
	if ev.TimerKind != "proposal" && ev.Epoch != st.Epoch {
		return st, nil
	}
	var effects []Effect
	switch ev.TimerKind {
	case "proposal":
		if st.PendingProposal != nil && !now.Before(st.PendingProposal.ExpiresAt) {
			st.PendingProposal = nil
			effects = append(effects, Effect{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)})
		}
		return st, effects
	case "eval_now":
		if st.Status == StatusActive && st.PendingHandoff == nil {
			st.Phase = PhaseEvaluating
			effects = append(effects, Effect{Type: EffectCallEvaluator, Epoch: st.Epoch})
		}
		return st, effects
	case "retry":
		if st.Status != StatusActive {
			return st, nil
		}
		if st.Phase == PhaseRetryBackoff && st.RetryKind == "eval" {
			st.RetryAt = nil
			st.Phase = PhaseEvaluating
			effects = append(effects, Effect{Type: EffectCallEvaluator, Epoch: st.Epoch})
			return st, effects
		}
		if st.Phase == PhaseRetryBackoff && st.RetryKind == "turn" {
			st.RetryAt = nil
			st.Phase = PhaseIdleReady
			effects = append(effects, Effect{Type: EffectDispatchNow, Epoch: st.Epoch})
			return st, effects
		}
		return st, nil
	case "quota":
		if st.Status == StatusActive && st.Phase == PhaseQuotaWaiting {
			st.QuotaResetAt = nil
			st.Phase = PhaseIdleReady
			effects = append(effects, Effect{Type: EffectDispatchNow, Epoch: st.Epoch})
		}
		return st, effects
	case "bg_checkin":
		if st.Status == StatusActive && st.Phase == PhaseBgDeferring {
			if ev.BackgroundTasks > 0 {
				st.BgIdleChecks++
				if st.BgIdleChecks >= 3 {
					n, pe := stepPause(st, PauseGoalCheckCapped, "background tasks still running after check-ins", now, cfg)
					return n, append(pe, statusEffects(n, now)...)
				}
				next := now.Add(time.Duration(cfg.BgCheckinMinutes) * time.Minute)
				st.BgCheckInAt = &next
				effects = append(effects, Effect{Type: EffectScheduleTimer, TimerKind: "bg_checkin", At: next, Epoch: st.Epoch})
				return st, effects
			}
			st.BgIdleChecks = 0
			st.BgCheckInAt = nil
			st.Phase = PhaseEvaluating
			effects = append(effects, Effect{Type: EffectCallEvaluator, Epoch: st.Epoch})
		}
		return st, effects
	case "dispatch":
		if st.Status == StatusActive && st.Phase == PhaseIdleReady {
			effects = append(effects, Effect{Type: EffectDispatchNow, Epoch: st.Epoch})
		}
		return st, effects
	case "handoff_timeout":
		if st.PendingHandoff != nil && st.PendingHandoff.Phase == "draining" && st.Status == StatusActive && st.Phase == PhaseTurnRunning && st.ActiveTurnKey != "" {
			st.PendingHandoff.Phase = "canceling"
			cancelAt := now.Add(5 * time.Second)
			st.PendingHandoff.DeadlineAt = cancelAt
			effects = append(effects, Effect{Type: EffectCancelTurn, TurnID: st.ActiveTurnID, TurnKey: st.ActiveTurnKey, CancelReason: CancelHandoff})
			effects = append(effects, Effect{Type: EffectScheduleTimer, TimerKind: "handoff_cancel_timeout", At: cancelAt, Epoch: st.Epoch})
			effects = append(effects, Effect{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)})
		}
		return st, effects
	case "handoff_cancel_timeout":
		if st.PendingHandoff != nil && st.PendingHandoff.Phase == "canceling" && st.ActiveTurnKey != "" {
			plan := st.PendingHandoff
			st.Epoch++
			st.PendingHandoff = nil
			st.Plane = plan.FromPlane
			st.BindingWorkerID = plan.FromWorkerID
			st.HandoffError = "handoff cancelled: old plane turn did not stop in time"
			st.ActiveTurnKey = ""
			st.ActiveTurnID = ""
			st.TurnStartedAt = nil
			effects = append(effects, Effect{Type: EffectCancelTimer})
			if st.Status == StatusActive {
				st.Phase = PhaseIdleReady
				effects = append(effects, Effect{Type: EffectDispatchNow, Epoch: st.Epoch})
			}
			effects = append(effects, statusEffects(st, now)...)
			return st, effects
		}
		return st, effects
	}
	return st, nil
}

func stepPause(st GoalState, kind PauseKind, reason string, now time.Time, cfg Config) (GoalState, []Effect) {
	var effects []Effect
	if kind == PauseModelPause && st.Status == StatusActive && st.Phase == PhaseTurnRunning && st.ActiveTurnKey != "" {
		// T26: defer until the current turn ends (do not interrupt tools).
		st.PendingModelPause = true
		st.PendingPauseReason = reason
		st.ResumeOnNextUserMsg = true
		return st, effects
	}
	if !(kind == PauseModelPause && st.Phase == PhaseTurnRunning && st.ActiveTurnKey != "") && (st.ActiveTurnID != "" || st.ActiveTurnKey != "") && st.Phase == PhaseTurnRunning {
		cr := CancelManualPause
		switch kind {
		case PauseUserAbort:
			cr = CancelUserAbort
		case PauseGoalCheckTimeout, PauseGoalCheckError, PausePolicyBlocked:
			cr = CancelManualPause
		}
		effects = append(effects, Effect{Type: EffectCancelTurn, TurnID: st.ActiveTurnID, TurnKey: st.ActiveTurnKey, CancelReason: cr})
	}
	effects = append(effects, Effect{Type: EffectCancelTimer})
	if st.PendingHandoff != nil {
		// User pause during handoff aborts the in-flight handoff: keep identity
		// but restore the source plane so resume can evaluate/dispatch cleanly.
		plan := st.PendingHandoff
		st.Plane = plan.FromPlane
		st.BindingWorkerID = plan.FromWorkerID
		st.HandoffError = "handoff aborted: paused"
		st.PendingHandoff = nil
	}
	st.Epoch++
	st.Status = StatusPaused
	st.Phase = ""
	st.PauseKind = kind
	st.PauseReason = reason
	st.ActiveTurnKey = ""
	st.ActiveTurnID = ""
	st.TurnStartedAt = nil
	st.ResumeOnNextUserMsg = kind == PauseModelPause
	st.AwaitUserEval = false
	st.PendingModelPause = false
	st.PendingPauseReason = ""
	if kind == PauseWorkerRemoved {
		st.BindingWorkerID = ""
	}
	st.UpdatedAt = now
	return st, effects
}

func stepClear(st GoalState, now time.Time) (GoalState, []Effect) {
	if st.GoalID == "" || st.Status == StatusMet || st.Status == StatusFailed || st.Status == StatusCleared {
		return st, nil
	}
	var effects []Effect
	if st.ActiveTurnID != "" || st.ActiveTurnKey != "" {
		effects = append(effects, Effect{Type: EffectCancelTurn, TurnID: st.ActiveTurnID, TurnKey: st.ActiveTurnKey, CancelReason: CancelClear})
	}
	effects = append(effects, Effect{Type: EffectCancelTimer})
	st.Epoch++
	st.Status = StatusCleared
	st.Phase = ""
	st.PauseKind = ""
	st.PauseReason = ""
	st.ActiveTurnKey = ""
	st.ActiveTurnID = ""
	st.TurnStartedAt = nil
	st.PendingProposal = nil
	st.PendingHandoff = nil
	st.ResumeOnNextUserMsg = false
	st.AwaitUserEval = false
	st.LastUnfinished = false
	st.PendingModelPause = false
	st.PendingPauseReason = ""
	st.PendingNotice = ""
	st.EndedAt = &now
	effects = append(effects, statusEffects(st, now)...)
	return st, effects
}

func statusPtr(st GoalState, now time.Time) *StatusRecord {
	rec := StatusFromState(st, now)
	return &rec
}

func statusEffects(st GoalState, now time.Time) []Effect {
	rec := StatusFromState(st, now)
	return []Effect{{Type: EffectEmitStatus, StatusRecord: &rec}}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// stepStartHandoff implements P0: freeze new dispatches behind PendingHandoff,
// bump Epoch to fence late callbacks and keep the goal identity unchanged.
func stepStartHandoff(st GoalState, ev Event, cfg Config, now time.Time) (GoalState, []Effect) {
	if st.GoalID == "" || st.Status.Terminal() {
		return st, nil
	}
	if st.PendingHandoff != nil {
		return st, nil
	}
	to := ev.ToPlane
	if to == "" {
		to = PlaneBunny
		if st.Plane == PlaneBunny {
			to = PlaneRC
		}
	}
	if to != PlaneRC && to != PlaneBunny {
		return st, nil
	}
	if to == st.Plane {
		return st, nil
	}
	drain := ev.DrainTimeout
	if drain <= 0 {
		drain = 90 * time.Second
	}
	st.Epoch++
	handoffID := ev.HandoffPhase
	if handoffID == "" || strings.HasPrefix(handoffID, "handoff:") {
		handoffID = "ho_" + strings.TrimPrefix(newGoalID(), "g_")
	}
	plan := &HandoffPlan{
		HandoffID:      handoffID,
		FromPlane:      st.Plane,
		ToPlane:        to,
		FromWorkerID:   st.BindingWorkerID,
		TargetWorkerID: ev.WorkerID,
		Phase:          "draining",
		StartedAt:      now,
		DeadlineAt:     now.Add(drain),
		DrainTimeoutMs: int(drain.Milliseconds()),
	}
	st.PendingHandoff = plan
	st.HandoffError = ""
	effects := []Effect{
		{Type: EffectCancelTimer},
		{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)},
	}
	// If nothing is running, immediately proceed to migration; otherwise arm
	// the drain deadline timer.
	if !(st.Status == StatusActive && st.Phase == PhaseTurnRunning && st.ActiveTurnKey != "") {
		plan.Phase = "migrating"
		effects = append(effects, Effect{Type: EffectHandoffMigrate, ToPlane: to, Epoch: st.Epoch})
	} else {
		effects = append(effects, Effect{Type: EffectScheduleTimer, TimerKind: "handoff_timeout", At: plan.DeadlineAt, Epoch: st.Epoch})
	}
	return st, effects
}

// stepHandoffPhase advances the pending handoff phase (draining/canceling/migrating).
func stepHandoffPhase(st GoalState, ev Event, now time.Time) (GoalState, []Effect) {
	if st.PendingHandoff == nil || st.Status != StatusActive {
		return st, nil
	}
	switch ev.HandoffPhase {
	case "draining":
		if st.PendingHandoff.Phase != "draining" {
			return st, nil
		}
	case "canceling":
		if st.PendingHandoff.Phase != "draining" && st.PendingHandoff.Phase != "canceling" {
			return st, nil
		}
		st.PendingHandoff.Phase = "canceling"
		st.PendingHandoff.DeadlineAt = now.Add(5 * time.Second)
	case "migrating":
		if st.PendingHandoff.Phase == "migrating" || st.PendingHandoff.Phase == "migrated" {
			return st, nil
		}
		st.PendingHandoff.Phase = "migrating"
		st.ActiveTurnKey = ""
		st.ActiveTurnID = ""
		st.TurnStartedAt = nil
		st.Phase = PhaseIdleReady
		return st, []Effect{{Type: EffectHandoffMigrate, ToPlane: st.PendingHandoff.ToPlane, Epoch: st.Epoch}}
	default:
		return st, nil
	}
	return st, []Effect{{Type: EffectEmitStatus, StatusRecord: statusPtr(st, now)}}
}

// stepTurnRejected handles a synchronous SubmitGoalTurn failure.
func stepTurnRejected(st GoalState, ev Event, cfg Config, now time.Time) (GoalState, []Effect) {
	if st.Status != StatusActive || st.PendingHandoff != nil {
		return st, nil
	}
	// Only the active goal turn may be rejected.
	if ev.TurnKey != "" && ev.TurnKey != st.ActiveTurnKey {
		return st, nil
	}
	st.ActiveTurnKey = ""
	st.ActiveTurnID = ""
	st.TurnStartedAt = nil
	if ev.Failure != nil && ev.Failure.Kind == FailureKind("workers_active") {
		st.ConflictAttempts++
		if st.ConflictAttempts >= 4 {
			n, pe := stepPause(st, PausePlaneConflict, "session execution plane conflict (workers active)", now, cfg)
			return n, append(pe, statusEffects(n, now)...)
		}
		st.Phase = PhaseIdleReady
		at := now.Add(30 * time.Second)
		return st, []Effect{{Type: EffectScheduleTimer, TimerKind: "dispatch", At: at, Epoch: st.Epoch}}
	}
	if strings.Contains(ev.Reason, "user_interrupt") {
		st.Phase = PhaseIdleReady
		at := now.Add(15 * time.Second)
		return st, []Effect{{Type: EffectScheduleTimer, TimerKind: "dispatch", At: at, Epoch: st.Epoch}}
	}
	if strings.Contains(ev.Reason, "server_restart") {
		st.RestartRecoveries++
		if st.RestartRecoveries > 5 {
			n, pe := stepPause(st, PauseTurnError, "repeated crashes during goal turn", now, cfg)
			return n, append(pe, statusEffects(n, now)...)
		}
		st.Phase = PhaseIdleReady
		st.ActiveTurnID = ""
		at := now.Add(5 * time.Second)
		return st, append([]Effect{{Type: EffectScheduleTimer, TimerKind: "dispatch", At: at, Epoch: st.Epoch}}, statusEffects(st, now)...)
	}
	st.Phase = PhaseIdleReady
	st.ConflictAttempts = 0
	if ev.Failure != nil {
		return handleTurnFailure(st, ev.Failure, cfg, now)
	}
	n, pe := stepPause(st, PauseTurnError, firstNonEmpty(ev.Reason, "goal turn rejected"), now, cfg)
	return n, append(pe, statusEffects(n, now)...)
}
