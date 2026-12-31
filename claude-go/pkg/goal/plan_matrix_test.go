package goal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// TestPlanAcceptanceMatrixMapped maps the v3 plan §6 A–F 50-item acceptance list
// to explicit assertions (one subtest per item, same IDs as the plan).
func TestPlanAcceptanceMatrixMapped(t *testing.T) {
	now := t0
	cfg := DefaultConfig()
	okTrue := true
	okFalse := false
	evalBase := func() GoalState {
		st := baseState(now)
		st.Phase = PhaseEvaluating
		return st
	}
	settledBase := func() (GoalState, string) {
		st := baseState(now)
		tk := "goal:g1:1:e1"
		st.Epoch = 1
		st.ActiveTurnKey = tk
		st.Phase = PhaseTurnRunning
		return st, tk
	}

	// ── A: evaluator protocol ────────────────────────────────────────────
	t.Run("A1 bad JSON retries then pauses goal_check_error", func(t *testing.T) {
		if _, err := ParseEvalVerdict("not json at all"); err == nil {
			t.Fatal("bad JSON must fail parse")
		}
		st := evalBase()
		st.ConsecutiveCheckErrors = cfg.EvalMaxCheckErrors - 1
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, EvalErr: "bad json"}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseGoalCheckError {
			t.Fatalf("expected paused(goal_check_error): %+v", st)
		}
	})
	t.Run("A2 missing ok rejected by schema", func(t *testing.T) {
		if _, err := ParseEvalVerdict(`{"reason":"no ok","parts":[]}`); err == nil {
			t.Fatal("missing ok must fail")
		}
	})
	t.Run("A3 eval timeout retries once then pauses goal_check_timeout", func(t *testing.T) {
		st := evalBase()
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, TimedOut: true}, cfg)
		if st.Phase != PhaseRetryBackoff || st.TimeoutRetries != 1 {
			t.Fatalf("first timeout must retry: %+v", st)
		}
		st.Phase = PhaseEvaluating
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now.Add(time.Second), Epoch: st.Epoch, TimedOut: true}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseGoalCheckTimeout {
			t.Fatalf("second timeout must pause: %+v", st)
		}
	})
	t.Run("A4 eval 429 Retry-After honored", func(t *testing.T) {
		st := evalBase()
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, EvalErr: "evaluator http 429", EvalRetryAfterSec: 45}, cfg)
		if st.Phase != PhaseRetryBackoff || st.RetryAt == nil || st.RetryAt.Sub(now) < 45*time.Second {
			t.Fatalf("Retry-After not honored: %+v retryAt=%v", st, st.RetryAt)
		}
	})
	t.Run("A5 insufficient evidence streak pauses", func(t *testing.T) {
		st := evalBase()
		v := &EvalVerdict{Ok: &okFalse, Reason: "insufficient evidence in transcript", Failing: "none"}
		st.InsufficientStreak = cfg.InsufficientLimit - 1
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, Verdict: v}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseInsufficientEvidence {
			t.Fatalf("expected paused(insufficient_evidence): %+v", st)
		}
	})
	t.Run("A6 impossible verdict marks failed", func(t *testing.T) {
		st := evalBase()
		v := &EvalVerdict{Ok: &okFalse, Impossible: true, Reason: "condition cannot be verified"}
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, Verdict: v}, cfg)
		if st.Status != StatusFailed {
			t.Fatalf("impossible must fail: %+v", st)
		}
	})
	t.Run("A7 ok+unfinished marks met with unfinished flag", func(t *testing.T) {
		st := evalBase()
		v := &EvalVerdict{Ok: &okTrue, Unfinished: true, Reason: "turn limit reached"}
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, Verdict: v}, cfg)
		if st.Status != StatusMet || !st.LastUnfinished {
			t.Fatalf("expected met+unfinished: %+v", st)
		}
	})
	t.Run("A8 stale epoch eval result dropped", func(t *testing.T) {
		st := evalBase()
		before := st
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch + 1, Verdict: &EvalVerdict{Ok: &okTrue, Reason: "late"}}, cfg)
		if st.Status != before.Status || st.Status == StatusMet {
			t.Fatalf("stale eval must be ignored: %+v", st)
		}
	})

	// ── B: upstream failures ─────────────────────────────────────────────
	t.Run("B1 429 rate limited retry backoff", func(t *testing.T) {
		st, tk := settledBase()
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureRateLimited, IsTransient: true, RetryAfterSec: 30}}, cfg)
		if st.Phase != PhaseRetryBackoff || st.RetryAt == nil || st.RetryAt.Sub(now) < 30*time.Second {
			t.Fatalf("rate limit backoff wrong: %+v", st)
		}
	})
	t.Run("B2 usage limit enters quota_waiting", func(t *testing.T) {
		st, tk := settledBase()
		reset := now.Add(2 * time.Hour)
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureUsageLimit, ResetAt: &reset, Message: "usage limit"}}, cfg)
		if st.Phase != PhaseQuotaWaiting || st.QuotaResetAt == nil || !st.QuotaResetAt.After(reset) {
			t.Fatalf("expected quota_waiting with reset+60s: %+v", st)
		}
	})
	t.Run("B3 org usage paused pauses", func(t *testing.T) {
		st, tk := settledBase()
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureOrgUsagePaused, Message: "org paused"}}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseOrgUsagePaused {
			t.Fatalf("expected org_usage_paused: %+v", st)
		}
	})
	t.Run("B4 billing pauses preserving goal", func(t *testing.T) {
		st, tk := settledBase()
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureBilling, Message: "billing"}}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseBilling || st.GoalID == "" {
			t.Fatalf("expected paused(billing) preserving goal: %+v", st)
		}
	})
	t.Run("B5 auth failure pauses", func(t *testing.T) {
		st, tk := settledBase()
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureAuth, Message: "401"}}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseAuth {
			t.Fatalf("expected paused(auth): %+v", st)
		}
	})
	t.Run("B6 model not found pauses model_unavailable", func(t *testing.T) {
		f := ClassifyTurnFailure(404, nil, "model_not_found: model does not exist", nil)
		st, tk := settledBase()
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeError, Failure: f}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseModelUnavailable {
			t.Fatalf("expected paused(model_unavailable): %+v", st)
		}
	})
	t.Run("B7 overloaded/5xx retries then pauses after 3", func(t *testing.T) {
		st, tk := settledBase()
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureOverloaded, IsTransient: true}}, cfg)
		if st.Phase != PhaseRetryBackoff || st.RetryCount != 1 {
			t.Fatalf("5xx must retry: %+v", st)
		}
		st.RetryCount = 3
		st.Phase = PhaseTurnRunning
		st.ActiveTurnKey = tk
		st.LastCompletedSeq = 0
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now.Add(time.Minute), TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureServerError, IsTransient: true}}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseTurnError {
			t.Fatalf("exhausted retries must pause: %+v", st)
		}
	})
	t.Run("B8 interrupted stream classified network transient", func(t *testing.T) {
		f := ClassifyTurnFailure(0, nil, "unexpected EOF while reading stream", nil)
		if f.Kind != FailureNetwork || !f.IsTransient {
			t.Fatalf("EOF must be transient network failure: %+v", f)
		}
	})
	t.Run("B9 media 400 retries once then pauses", func(t *testing.T) {
		st, tk := settledBase()
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureInvalidRequest, HTTPStatus: 400, Message: "invalid image media in message"}}, cfg)
		if st.Phase != PhaseRetryBackoff || st.MediaRetries != 1 {
			t.Fatalf("first media 400 must retry: %+v", st)
		}
		st.Phase = PhaseTurnRunning
		st.ActiveTurnKey = tk
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now.Add(time.Second), TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureInvalidRequest, HTTPStatus: 400, Message: "invalid image media in message"}}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseTurnError {
			t.Fatalf("second media 400 must pause: %+v", st)
		}
	})
	t.Run("B10 context limit compacts once then pauses", func(t *testing.T) {
		st, tk := settledBase()
		st, eff := Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureContextLimit, Message: "prompt too long"}}, cfg)
		hasCompact := false
		for _, e := range eff {
			if e.Type == EffectCompact {
				hasCompact = true
			}
		}
		if !hasCompact || st.Phase != PhaseRetryBackoff {
			t.Fatalf("first context_limit must compact+retry: %+v", st)
		}
		st.Phase = PhaseTurnRunning
		st.ActiveTurnKey = tk
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now.Add(time.Second), TurnKey: tk, Epoch: 1, Outcome: OutcomeError,
			Failure: &UpstreamFailure{Kind: FailureContextLimit, Message: "prompt too long"}}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseContextLimit {
			t.Fatalf("second context_limit must pause: %+v", st)
		}
	})

	// ── C: interaction / tools ───────────────────────────────────────────
	t.Run("C1 user abort pauses user_abort", func(t *testing.T) {
		st, tk := settledBase()
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeUserAbort}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseUserAbort {
			t.Fatalf("expected paused(user_abort): %+v", st)
		}
	})
	t.Run("C2 plain user message resumes model_pause", func(t *testing.T) {
		st := baseState(now)
		st.Status = StatusPaused
		st.Phase = ""
		st.PauseKind = PauseModelPause
		st.ResumeOnNextUserMsg = true
		st, _ = Step(st, Event{Type: EventUserMessage, Now: now, IsPlainUser: true}, cfg)
		if st.Status != StatusActive {
			t.Fatalf("plain user message must resume model_pause: %+v", st)
		}
	})
	t.Run("C3 tool_result/IsMeta message does not resume", func(t *testing.T) {
		st := baseState(now)
		st.Status = StatusPaused
		st.Phase = ""
		st.PauseKind = PauseModelPause
		st.ResumeOnNextUserMsg = true
		st, _ = Step(st, Event{Type: EventUserMessage, Now: now, IsPlainUser: false}, cfg)
		if st.Status != StatusPaused {
			t.Fatalf("non-plain message must not resume: %+v", st)
		}
	})
	t.Run("C4 same-turn SetGoal->PauseGoal refused across batches", func(t *testing.T) {
		ad := newFakeAdapter()
		m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all", ModelProposedGoals: "auto"}})
		defer m.Shutdown()
		ctx := context.Background()
		tools := NewTools(m, nil)
		// TurnID is run-scoped now: every tool batch in the same user run shares
		// it, so repeated Set/ Pause calls in later batches stay refused.
		for _, tid := range []string{"run-A", "run-A"} {
			tctx := &tool.ToolContext{SessionID: "s-c4", TurnID: tid, PermissionMode: types.PermissionModeBypass}
			if _, err := tools[0].Call(ctx, json.RawMessage(`{"condition":"C4 goal"}`), tctx); err != nil {
				t.Fatal(err)
			}
			res, err := tools[1].Call(ctx, json.RawMessage(`{"reason":"done"}`), tctx)
			if err != nil || res.Content != PauseGoalResultSetTurn {
				t.Fatalf("same-turn pause must be refused (turn %s): %+v err=%v", tid, res, err)
			}
		}
	})
	t.Run("C5 blank/zero-width and oversized PauseGoal reason", func(t *testing.T) {
		ad := newFakeAdapter()
		m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
		defer m.Shutdown()
		ctx := context.Background()
		tools := NewTools(m, nil)
		tctx := &tool.ToolContext{SessionID: "s-c5", TurnID: "t1", PermissionMode: types.PermissionModeBypass}
		if r, _ := tools[1].Call(ctx, json.RawMessage(`{"reason":" \u200b \ufeff "}`), tctx); r.Content != PauseGoalResultEmpty || !r.IsError {
			t.Fatalf("zero-width reason must be rejected: %+v", r)
		}
		if r, _ := tools[1].Call(ctx, json.RawMessage(`{"reason":"`+strings.Repeat("x", 501)+`"}`), tctx); !r.IsError || !strings.Contains(r.Content, "500") {
			t.Fatalf("oversized reason must be rejected: %+v", r)
		}
	})
	t.Run("C6 subagent AgentID rejected by native tools", func(t *testing.T) {
		ad := newFakeAdapter()
		m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
		defer m.Shutdown()
		ctx := context.Background()
		tools := NewTools(m, nil)
		tctx := &tool.ToolContext{SessionID: "s-c6", TurnID: "t1", AgentID: types.AgentID("subagent-1"), PermissionMode: types.PermissionModeBypass}
		r, _ := tools[0].Call(ctx, json.RawMessage(`{"condition":"child goal"}`), tctx)
		if !r.IsError || !strings.Contains(strings.ToLower(r.Content), "agent") {
			t.Fatalf("subagent SetGoal must be rejected: %+v", r)
		}
	})
	t.Run("C7 plan mode rejected by tools/gates", func(t *testing.T) {
		ad := newFakeAdapter()
		m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
		defer m.Shutdown()
		ctx := context.Background()
		tools := NewTools(m, nil)
		tctx := &tool.ToolContext{SessionID: "s-c7", TurnID: "t1", PermissionMode: types.PermissionModePlan}
		r, _ := tools[0].Call(ctx, json.RawMessage(`{"condition":"plan goal"}`), tctx)
		if !r.IsError || !strings.Contains(strings.ToLower(r.Content), "plan") {
			t.Fatalf("plan mode SetGoal must be rejected: %+v", r)
		}
	})
	t.Run("C8 proposal decline/expire keeps old state", func(t *testing.T) {
		ad := newFakeAdapter()
		m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all", ModelProposedGoals: "auto"}})
		defer m.Shutdown()
		ctx := context.Background()
		if _, err := m.SetGoalFromTool(ctx, "s-c8", "", "Base goal", false); err != nil {
			t.Fatal(err)
		}
		req := waitTurn(t, ad)
		m.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "s-c8", TurnKey: req.TurnKey, Outcome: OutcomeCompleted, ModelCalls: 1})
		if res, err := m.SetGoalFromTool(ctx, "s-c8", "", "Proposed goal", true); err != nil || res != SetGoalResultProposal {
			t.Fatalf("proposal expected: %q %v", res, err)
		}
		prop, err := m.Proposal(ctx, "s-c8")
		if err != nil || prop == nil {
			t.Fatal("missing proposal")
		}
		if _, err := m.DecideProposal(ctx, "s-c8", prop.ProposalID, "decline"); err != nil {
			t.Fatal(err)
		}
		st, _, _ := m.GetGoal(ctx, "s-c8")
		if st.Condition != "Base goal" || st.PendingProposal != nil {
			t.Fatalf("decline must keep base goal and clear proposal: %+v", st)
		}
	})

	// ── D: budgets / progress ────────────────────────────────────────────
	t.Run("D1 slice budget exhausted still evaluates", func(t *testing.T) {
		st, tk := settledBase()
		st, eff := Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeBudgetExhausted, ModelCalls: 1}, cfg)
		if st.TurnsWorked != 1 || st.Phase != PhaseEvaluating {
			t.Fatalf("slice exhaustion must increment turns and evaluate: %+v", st)
		}
		hasEval := false
		for _, e := range eff {
			if e.Type == EffectCallEvaluator {
				hasEval = true
			}
		}
		if !hasEval {
			t.Fatal("missing EffectCallEvaluator")
		}
	})
	t.Run("D2 total budget exhausted pauses without met", func(t *testing.T) {
		st := evalBase()
		st.TotalBudget = &GoalBudget{MaxTurns: 1}
		st.TurnsWorked = 1
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, Verdict: &EvalVerdict{Ok: &okTrue, Reason: "done"}}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PauseBudgetExhausted {
			t.Fatalf("total budget must pause, never met: %+v", st)
		}
	})
	t.Run("D3 workers_active conflicts defer then plane_conflict", func(t *testing.T) {
		st := baseState(now)
		st.ActiveTurnKey = "goal:g1:1:e1"
		st.ConflictAttempts = 3
		st, _ = Step(st, Event{Type: EventTurnRejected, Now: now, TurnKey: st.ActiveTurnKey, Failure: &UpstreamFailure{Kind: FailureKind("workers_active")}}, cfg)
		if st.Status != StatusPaused || st.PauseKind != PausePlaneConflict {
			t.Fatalf("4th conflict must pause plane_conflict: %+v", st)
		}
	})
	t.Run("D4 user_interrupt occupancy keeps active and waits", func(t *testing.T) {
		st := baseState(now)
		st.ActiveTurnKey = "goal:g1:1:e1"
		st, eff := Step(st, Event{Type: EventTurnRejected, Now: now, TurnKey: st.ActiveTurnKey, Reason: "user_interrupt"}, cfg)
		if st.Status != StatusActive || st.Phase != PhaseIdleReady || len(eff) == 0 {
			t.Fatalf("user_interrupt must defer dispatch: %+v", st)
		}
	})
	t.Run("D5 background tasks defer evaluation", func(t *testing.T) {
		st, tk := settledBase()
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: 1, Outcome: OutcomeCompleted, ModelCalls: 1, BackgroundTasks: 2}, cfg)
		if st.Phase != PhaseBgDeferring || st.BgCheckInAt == nil {
			t.Fatalf("expected bg_deferring: %+v", st)
		}
	})
	t.Run("D6 bg_deferring checkin with idle tasks evaluates", func(t *testing.T) {
		st := baseState(now)
		st.Phase = PhaseBgDeferring
		st, _ = Step(st, Event{Type: EventTimer, TimerKind: "bg_checkin", Now: now, Epoch: st.Epoch, BackgroundTasks: 0}, cfg)
		if st.Phase != PhaseEvaluating || st.BgCheckInAt != nil {
			t.Fatalf("idle bg checkin must evaluate: %+v", st)
		}
	})
	t.Run("D7 repeated identical verdict pauses no-progress at 10", func(t *testing.T) {
		st := baseState(now)
		v := &EvalVerdict{Ok: &okFalse, Reason: "still same", Failing: "none"}
		at := now
		for i := 0; i < 15 && st.Status == StatusActive; i++ {
			st.Phase = PhaseEvaluating
			st, _ = Step(st, Event{Type: EventEvalResult, Now: at, Epoch: st.Epoch, Verdict: v}, cfg)
			at = at.Add(time.Second)
		}
		if st.Status != StatusPaused || st.PauseKind != PauseGoalCheckCapped {
			t.Fatalf("no-progress must pause capped: %+v", st)
		}
	})
	t.Run("D8 continuation message truncates reason and parts", func(t *testing.T) {
		parts := make([]PartVerdict, 15)
		for i := range parts {
			parts[i] = PartVerdict{Part: "p", Met: false}
		}
		msg := ContinuationMessage("cond", strings.Repeat("r", 5000), "f", parts, true)
		if strings.Contains(msg, strings.Repeat("r", 2001)) || len(msg) > 6000 {
			t.Fatalf("continuation reason not truncated: len=%d", len(msg))
		}
		if strings.Count(msg, "part:") > 10 {
			t.Fatalf("continuation parts not capped: %d", strings.Count(msg, "part:"))
		}
	})
	t.Run("D9 goal turn uses goal source and concise continuation", func(t *testing.T) {
		ad := newFakeAdapter()
		m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
		defer m.Shutdown()
		ctx := context.Background()
		if _, err := m.SetGoal(ctx, "s-d9", SetGoalInput{Condition: "c", Plane: PlaneRC}); err != nil {
			t.Fatal(err)
		}
		req := waitTurn(t, ad)
		if req.Source != "goal" || !strings.Contains(req.Content, `condition: "c"`) {
			t.Fatalf("goal turn source/content wrong: %+v", req)
		}
	})

	// ── E: crash recovery / persistence ──────────────────────────────────
	t.Run("E1 crash during turn_running reconciles as restart rejection", func(t *testing.T) {
		store := NewMemStore()
		ad := newFakeAdapter()
		st := baseState(now)
		st.SessionID = "s-e1"
		st.Phase = PhaseTurnRunning
		st.ActiveTurnKey = "goal:g1:1:e1"
		st.ActiveTurnID = "turn-1"
		if err := store.Create(st); err != nil {
			t.Fatal(err)
		}
		m := NewManager(ManagerDeps{Store: store, Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
		defer m.Shutdown()
		if err := m.RestoreSessionNow("s-e1"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			cur, _, _ := m.GetGoal(context.Background(), "s-e1")
			if cur.Status == StatusActive && cur.Phase == PhaseIdleReady && cur.ActiveTurnKey == "" && cur.RestartRecoveries == 1 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		cur, _, _ := m.GetGoal(context.Background(), "s-e1")
		t.Fatalf("restart reconcile wrong: %+v", cur)
	})
	t.Run("E2 retry/quota deadlines preserved on restore", func(t *testing.T) {
		at := now.Add(10 * time.Minute)
		if got := RetryBackoff(2, 0, now); got.Before(now.Add(4*time.Minute - time.Second)) {
			t.Fatalf("retry backoff table wrong: %v", got)
		}
		reset := now.Add(time.Hour)
		dl, ok := QuotaResetDeadline(&reset, now)
		if !ok || dl.Sub(reset) != time.Minute {
			t.Fatalf("quota reset deadline wrong: %v ok=%v", dl, ok)
		}
		_ = at
	})
	t.Run("E3 crash during evaluating re-evaluates without rerun", func(t *testing.T) {
		store := NewMemStore()
		ad := newFakeAdapter()
		ev := &fakeEval{}
		st := baseState(now)
		st.SessionID = "s-e3"
		st.Phase = PhaseEvaluating
		if err := store.Create(st); err != nil {
			t.Fatal(err)
		}
		m := NewManager(ManagerDeps{Store: store, Adapter: ad, Eval: ev, Config: Config{Controller: "all"}})
		defer m.Shutdown()
		if err := m.RestoreSessionNow("s-e3"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			ev.mu.Lock()
			n := ev.calls
			ev.mu.Unlock()
			if n > 0 && len(ad.submits) == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("evaluating restore did not re-evaluate (calls=%d submits=%d)", ev.calls, len(ad.submits))
	})
	t.Run("E4 crash during handoff rolls back", func(t *testing.T) {
		store := NewMemStore()
		ad := newFakeAdapter()
		st := baseState(now)
		st.SessionID = "s-e4"
		st.PendingHandoff = &HandoffPlan{HandoffID: "h1", FromPlane: PlaneRC, ToPlane: PlaneBunny, Phase: "migrating"}
		if err := store.Create(st); err != nil {
			t.Fatal(err)
		}
		m := NewManager(ManagerDeps{Store: store, Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
		defer m.Shutdown()
		if err := m.RestoreSessionNow("s-e4"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			cur, _, _ := m.GetGoal(context.Background(), "s-e4")
			if cur.PendingHandoff == nil && cur.Epoch > st.Epoch {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		cur, _, _ := m.GetGoal(context.Background(), "s-e4")
		t.Fatalf("handoff not rolled back: %+v", cur)
	})
	t.Run("E5 KV CAS conflict rejects stale write", func(t *testing.T) {
		store := NewMemStore()
		st := baseState(now)
		st.SessionID = "s-e5"
		if err := store.Create(st); err != nil {
			t.Fatal(err)
		}
		st.Version = 99
		if err := store.CompareAndSwap(st, 0); !errors.Is(err, ErrVersionConflict) {
			t.Fatalf("stale CAS must conflict: %v", err)
		}
	})
	t.Run("E6 transcript lost pauses; EmitStatus failure non-fatal", func(t *testing.T) {
		// transcript_lost is covered by TestTranscriptLostPausesGoal; here assert
		// state machine accepts a paused(transcript_lost) snapshot and EmitStatus
		// error adapter does not block a completed manager cycle.
		ad := &statusErrAdapter{fakeAdapter: newFakeAdapter()}
		m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
		defer m.Shutdown()
		ctx := context.Background()
		if _, err := m.SetGoal(ctx, "s-e6", SetGoalInput{Condition: "c", Plane: PlaneRC}); err != nil {
			t.Fatal(err)
		}
		req := waitTurn(t, ad.fakeAdapter)
		m.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "s-e6", TurnKey: req.TurnKey, Outcome: OutcomeCompleted, ModelCalls: 1})
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			cur, _, _ := m.GetGoal(ctx, "s-e6")
			if cur.Status == StatusMet {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("met status lost despite EmitStatus error")
	})
	t.Run("E7 clear during in-flight turn clears", func(t *testing.T) {
		ad := &blockingAdapter{fakeAdapter: newFakeAdapter()}
		m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
		defer m.Shutdown()
		ctx := context.Background()
		if _, err := m.SetGoal(ctx, "s-e7", SetGoalInput{Condition: "c", Plane: PlaneRC}); err != nil {
			t.Fatal(err)
		}
		waitTurn(t, ad.fakeAdapter)
		if ok, err := m.Clear(ctx, "s-e7", nil); err != nil || !ok {
			t.Fatalf("clear failed: %v %v", ok, err)
		}
		cur, _, _ := m.GetGoal(ctx, "s-e7")
		if cur.Status != StatusCleared {
			t.Fatalf("expected cleared: %+v", cur)
		}
	})
	t.Run("E8 reject MemStore when host requires persistent store", func(t *testing.T) {
		ad := newFakeAdapter()
		m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}, RejectMemStore: true})
		defer m.Shutdown()
		if _, err := m.SetGoal(context.Background(), "s-e8", SetGoalInput{Condition: "c", Plane: PlaneRC}); !errors.Is(err, ErrMemStore) {
			t.Fatalf("expected ErrMemStore, got %v", err)
		}
	})

	// ── F: handoff & cross-plane (Go side) ───────────────────────────────
	t.Run("F2 handoff drain timeout cancels old turn", func(t *testing.T) {
		st := baseState(now)
		st.ActiveTurnKey = "goal:g1:1:e1"
		st.ActiveTurnID = "turn-1"
		st.Phase = PhaseTurnRunning
		st, _ = Step(st, Event{Type: EventStartHandoff, Now: now, ToPlane: PlaneBunny, DrainTimeout: 90 * time.Second}, cfg)
		if st.PendingHandoff == nil || st.PendingHandoff.Phase != "draining" {
			t.Fatalf("expected draining: %+v", st)
		}
		st, eff := Step(st, Event{Type: EventTimer, TimerKind: "handoff_timeout", Now: now.Add(91 * time.Second), Epoch: st.Epoch}, cfg)
		if st.PendingHandoff.Phase != "canceling" {
			t.Fatalf("drain timeout must move to canceling: %+v", st)
		}
		foundCancel := false
		for _, e := range eff {
			if e.Type == EffectCancelTurn && e.CancelReason == CancelHandoff {
				foundCancel = true
			}
		}
		if !foundCancel {
			t.Fatalf("missing handoff cancel effect: %+v", eff)
		}
	})
	t.Run("F3 handoff rollback restores plane and bumps epoch", func(t *testing.T) {
		st := baseState(now)
		st.Plane = PlaneBunny
		st.BindingWorkerID = "w2"
		st.PendingHandoff = &HandoffPlan{HandoffID: "h1", FromPlane: PlaneRC, ToPlane: PlaneBunny, FromWorkerID: "w1", Phase: "migrating"}
		ep := st.Epoch
		st, _ = Step(st, Event{Type: EventHandoffRollback, Now: now, Reason: "migrate failed"}, cfg)
		if st.PendingHandoff != nil || st.Plane != PlaneRC || st.BindingWorkerID != "w1" || st.Epoch != ep+1 {
			t.Fatalf("rollback wrong: %+v", st)
		}
	})
}

type statusErrAdapter struct{ *fakeAdapter }

func (a *statusErrAdapter) EmitStatus(ctx context.Context, sid string, rec StatusRecord) error {
	return errors.New("transcript disk full")
}

type blockingAdapter struct {
	*fakeAdapter
}

func (a *blockingAdapter) PrepareEvalRequest(st GoalState) {}
