package goal

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"
)

func TestGoldenEvalArgumentsNativeShape(t *testing.T) {
	req := PrepareEvalRequest{
		Condition: "all tests pass", TurnsWorked: 2, StopHookActive: false,
		LastAssistantMessage: "done", SessionID: "s1", TranscriptPath: "/tmp/t.jsonl",
		Cwd: "/tmp/cwd", PermissionMode: "default", Model: "mock-claude",
		Effort: "high", ContextWindow: 1000000, PromptID: "pid-1",
	}
	got, err := BuildStopHookInput(req)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"session_id":"s1","transcript_path":"/tmp/t.jsonl","cwd":"/tmp/cwd","prompt_id":"pid-1","permission_mode":"default","effort":{"level":"high"},"model":"mock-claude","context_window":{"context_window_size":1000000},"hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"done","background_tasks":[],"session_crons":[]}`
	if got != want {
		t.Fatalf("stop hook JSON drift:\n got=%s\nwant=%s", got, want)
	}
	// Empty prompt_id still yields a valid UUID-shaped prompt_id (never omitted).
	req.PromptID = ""
	got2, _ := BuildStopHookInput(req)
	var m map[string]any
	if err := json.Unmarshal([]byte(got2), &m); err != nil {
		t.Fatal(err)
	}
	if s, _ := m["prompt_id"].(string); len(s) < 32 || strings.Count(s, "-") != 4 {
		t.Fatalf("prompt_id not generated: %q", s)
	}
	// User prompt embeds the exact ARGUMENTS JSON and turns count.
	resp, err := CorePrepareEval(req)
	if err != nil {
		t.Fatal(err)
	}
	last := resp.Messages[len(resp.Messages)-1].Content
	if !strings.Contains(last, "Turns worked since the goal was set: 2.") {
		t.Fatalf("user prompt missing turns: %s", last)
	}
	if !strings.Contains(last, `"effort":{"level":"high"}`) || !strings.Contains(last, `"context_window":{"context_window_size":1000000}`) {
		t.Fatalf("user prompt missing native fields: %s", last)
	}
}

func TestGoalAbnormalMatrix(t *testing.T) {
	now := t0
	base := func() GoalState { return baseState(now) }
	active := func() GoalState {
		st := base()
		st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
		return st
	}
	term := func(s Status) GoalState {
		st := base()
		st.Status = s
		st.Phase = ""
		return st
	}
	okTrue := true
	okFalse := false
	cases := []struct {
		name  string
		st    GoalState
		ev    Event
		check func(t *testing.T, st GoalState, eff []Effect)
	}{
		{"empty_dispatch", GoalState{}, Event{Type: EventDispatch}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 || st.Status != "" {
				t.Fatal("empty state mutated")
			}
		}},
		{"empty_clear", GoalState{}, Event{Type: EventClear}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("empty clear effects")
			}
		}},
		{"empty_turn_settled", GoalState{}, Event{Type: EventTurnSettled, Outcome: OutcomeCompleted}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("empty settle effects")
			}
		}},
		{"empty_resume", GoalState{}, Event{Type: EventResume}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("empty resume effects")
			}
		}},
		{"empty_pause", GoalState{}, Event{Type: EventPause, PauseKind: PauseManual}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("empty pause effects")
			}
		}},
		{"met_dispatch", term(StatusMet), Event{Type: EventDispatch}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusMet || len(eff) != 0 {
				t.Fatal("met mutated on dispatch")
			}
		}},
		{"met_clear", term(StatusMet), Event{Type: EventClear}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusMet {
				t.Fatal("clear overwrote met")
			}
		}},
		{"failed_clear", term(StatusFailed), Event{Type: EventClear}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusFailed {
				t.Fatal("clear overwrote failed")
			}
		}},
		{"cleared_dispatch", term(StatusCleared), Event{Type: EventDispatch}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusCleared || len(eff) != 0 {
				t.Fatal("cleared mutated")
			}
		}},
		{"met_pause", term(StatusMet), Event{Type: EventPause, PauseKind: PauseManual}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusMet {
				t.Fatal("pause overwrote met")
			}
		}},
		{"met_resume", term(StatusMet), Event{Type: EventResume}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusMet {
				t.Fatal("resume overwrote met")
			}
		}},
		{"failed_dispatch", term(StatusFailed), Event{Type: EventDispatch}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusFailed || len(eff) != 0 {
				t.Fatal("failed mutated")
			}
		}},
		{"cleared_user_msg", term(StatusCleared), Event{Type: EventUserMessage, IsPlainUser: true}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusCleared {
				t.Fatal("cleared resumed")
			}
		}},
		{"dispatch_wrong_phase", func() GoalState { st := base(); st.Phase = PhaseEvaluating; return st }(), Event{Type: EventDispatch}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("dispatch ran in evaluating")
			}
		}},
		{"dispatch_paused", func() GoalState { st := base(); st.Status = StatusPaused; return st }(), Event{Type: EventDispatch}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("dispatch ran paused")
			}
		}},
		{"dispatch_handoff", func() GoalState {
			st := base()
			st.PendingHandoff = &HandoffPlan{FromPlane: PlaneRC, ToPlane: PlaneBunny}
			return st
		}(), Event{Type: EventDispatch}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("dispatch ran during handoff")
			}
		}},
		{"settle_wrong_turn", active(), Event{Type: EventTurnSettled, TurnKey: "goal:other:1:e1", Outcome: OutcomeCompleted, Epoch: 1}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("foreign turn settled")
			}
		}},
		{"settle_wrong_epoch", active(), Event{Type: EventTurnSettled, Outcome: OutcomeCompleted}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("stale epoch settled")
			}
		}},
		{"timer_wrong_epoch", active(), Event{Type: EventTimer, TimerKind: "retry", Epoch: 99}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("stale timer fired")
			}
		}},
		{"timer_retry_wrong_phase", base(), Event{Type: EventTimer, TimerKind: "retry", Epoch: 1}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("retry timer ran wrong phase")
			}
		}},
		{"timer_quota_wrong_phase", base(), Event{Type: EventTimer, TimerKind: "quota", Epoch: 1}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("quota timer ran wrong phase")
			}
		}},
		{"timer_bg_wrong_phase", base(), Event{Type: EventTimer, TimerKind: "bg_checkin", Epoch: 1}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("bg timer ran wrong phase")
			}
		}},
		{"timer_dispatch_wrong_phase", active(), Event{Type: EventTimer, TimerKind: "dispatch", Epoch: 1}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("dispatch timer ran wrong phase")
			}
		}},
		{"timer_handoff_wrong_phase", base(), Event{Type: EventTimer, TimerKind: "handoff_timeout", Epoch: 1}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("handoff timer ran")
			}
		}},
		{"proposal_none", base(), Event{Type: EventProposalDecision, ProposalID: "p", Decision: "approve"}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("proposal decision on none")
			}
		}},
		{"proposal_bad_id", func() GoalState {
			st := base()
			st.PendingProposal = &GoalProposal{ProposalID: "p1", Condition: "c", ExpiresAt: now.Add(time.Minute)}
			return st
		}(), Event{Type: EventProposalDecision, ProposalID: "p2", Decision: "approve"}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.PendingProposal == nil || len(eff) != 0 {
				t.Fatal("bad proposal id accepted")
			}
		}},
		{"proposal_empty_id", func() GoalState {
			st := base()
			st.PendingProposal = &GoalProposal{ProposalID: "p1", Condition: "c", ExpiresAt: now.Add(time.Minute)}
			return st
		}(), Event{Type: EventProposalDecision, Decision: "approve"}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.PendingProposal == nil || len(eff) != 0 {
				t.Fatal("empty proposal id accepted")
			}
		}},
		{"proposal_expired_approve", func() GoalState {
			st := base()
			st.PendingProposal = &GoalProposal{ProposalID: "p1", Condition: "c", ExpiresAt: now.Add(-time.Second)}
			return st
		}(), Event{Type: EventProposalDecision, ProposalID: "p1", Decision: "approve"}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.PendingProposal != nil || st.Condition == "c" {
				t.Fatal("expired proposal approved")
			}
		}},
		{"proposal_decline", func() GoalState {
			st := base()
			st.PendingProposal = &GoalProposal{ProposalID: "p1", Condition: "c", ExpiresAt: now.Add(time.Minute)}
			return st
		}(), Event{Type: EventProposalDecision, ProposalID: "p1", Decision: "decline"}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.PendingProposal != nil || st.GoalID != "g1" {
				t.Fatal("decline mutated goal")
			}
		}},
		{"eval_ok_true_with_budget_exhausted", func() GoalState {
			st := base()
			st.Phase = PhaseEvaluating
			st.TotalBudget = &GoalBudget{MaxTurns: 1}
			st.TurnsWorked = 1
			return st
		}(), Event{Type: EventEvalResult, Epoch: 1, Verdict: &EvalVerdict{Ok: &okTrue, Reason: "done"}}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusPaused || st.PauseKind != PauseBudgetExhausted {
				t.Fatalf("budget exhausted still met: %+v", st)
			}
		}},
		{"eval_ok_false", func() GoalState { st := active(); st.Phase = PhaseEvaluating; return st }(), Event{Type: EventEvalResult, Epoch: 1, Verdict: &EvalVerdict{Ok: &okFalse, Reason: "missing"}}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusActive {
				t.Fatalf("ok false broke active: %+v", st)
			}
		}},
		{"eval_nil_verdict", func() GoalState { st := active(); st.Phase = PhaseEvaluating; return st }(), Event{Type: EventEvalResult, Epoch: 1}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) == 0 {
				t.Fatal("nil verdict produced no retry/error effect")
			}
		}},
		{"eval_wrong_epoch", func() GoalState { st := active(); st.Phase = PhaseEvaluating; return st }(), Event{Type: EventEvalResult, Epoch: 99, Verdict: &EvalVerdict{Ok: &okTrue}}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 || st.Status == StatusMet {
				t.Fatal("stale eval applied")
			}
		}},
		{"handoff_invalid_to", base(), Event{Type: EventStartHandoff, ToPlane: "mars"}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.PendingHandoff != nil {
				t.Fatal("invalid plane handoff")
			}
		}},
		{"handoff_same_plane", base(), Event{Type: EventStartHandoff, ToPlane: PlaneRC}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.PendingHandoff != nil {
				t.Fatal("same-plane handoff")
			}
		}},
		{"handoff_repeat", func() GoalState {
			st := base()
			st.PendingHandoff = &HandoffPlan{FromPlane: PlaneRC, ToPlane: PlaneBunny, Phase: "draining"}
			return st
		}(), Event{Type: EventStartHandoff, ToPlane: PlaneBunny}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("duplicate handoff started")
			}
		}},
		{"handoff_phase_migrating_twice", func() GoalState {
			st := base()
			st.PendingHandoff = &HandoffPlan{FromPlane: PlaneRC, ToPlane: PlaneBunny, Phase: "migrating"}
			return st
		}(), Event{Type: EventHandoffPhase, HandoffPhase: "migrating"}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("duplicate migrate effect")
			}
		}},
		{"handoff_phase_bad", func() GoalState {
			st := base()
			st.PendingHandoff = &HandoffPlan{FromPlane: PlaneRC, ToPlane: PlaneBunny, Phase: "draining"}
			return st
		}(), Event{Type: EventHandoffPhase, HandoffPhase: "bogus"}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("bogus handoff phase")
			}
		}},
		{"resume_not_paused", base(), Event{Type: EventResume}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("resume on active")
			}
		}},
		{"user_msg_not_plain", func() GoalState {
			st := base()
			st.Status = StatusPaused
			st.PauseKind = PauseModelPause
			st.ResumeOnNextUserMsg = true
			return st
		}(), Event{Type: EventUserMessage, IsPlainUser: false}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusPaused {
				t.Fatal("tool result resumed model pause")
			}
		}},
		{"model_pause_repeat", func() GoalState {
			st := base()
			st.Status = StatusPaused
			st.PauseKind = PauseModelPause
			st.ResumeOnNextUserMsg = true
			return st
		}(), Event{Type: EventPause, PauseKind: PauseModelPause}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusPaused {
				t.Fatal("pause repeat changed state")
			}
		}},
		{"settings_clear_idempotent", term(StatusCleared), Event{Type: EventClear}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusCleared || len(eff) != 0 {
				t.Fatal("clear repeat effects")
			}
		}},
		{"turn_rejected_foreign_key", active(), Event{Type: EventTurnRejected, TurnKey: "goal:other:1:e1", Epoch: 1, Failure: &UpstreamFailure{Kind: FailureNetwork, IsTransient: true}}, func(t *testing.T, st GoalState, eff []Effect) {
			if len(eff) != 0 {
				t.Fatal("foreign reject applied")
			}
		}},
		{"turn_rejected_stale_epoch", active(), Event{Type: EventTurnRejected, TurnKey: active().ActiveTurnKey, Epoch: 99, Failure: &UpstreamFailure{Kind: FailureNetwork, IsTransient: true}}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusActive {
				t.Fatal("stale reject paused")
			}
		}},
		{"error_no_failure", active(), Event{Type: EventTurnSettled, TurnKey: active().ActiveTurnKey, Outcome: OutcomeError, Epoch: 1}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status == "" {
				t.Fatal("no state")
			}
		}},
		{"pause_tool_same_turn", func() GoalState { st := base(); st.SetTurnID = "run-1"; st.LastCompletedSeq = 3; return st }(), Event{Type: EventPause, PauseKind: PauseModelPause, TurnID: "run-1"}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusActive {
				t.Fatal("same-turn pause applied")
			}
		}},
		{"pause_model_during_turn_deferred", active(), Event{Type: EventPause, PauseKind: PauseModelPause, Reason: "need input"}, func(t *testing.T, st GoalState, eff []Effect) {
			if !st.PendingModelPause || st.Status != StatusActive {
				t.Fatal("model pause not deferred")
			}
		}},
		{"clear_during_handoff", func() GoalState {
			st := active()
			st.PendingHandoff = &HandoffPlan{FromPlane: PlaneRC, ToPlane: PlaneBunny, Phase: "draining"}
			return st
		}(), Event{Type: EventClear}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusCleared || st.PendingHandoff != nil {
				t.Fatal("clear during handoff failed")
			}
		}},
		{"bg_checkin_still_tasks", func() GoalState { st := base(); st.Phase = PhaseBgDeferring; return st }(), Event{Type: EventTimer, TimerKind: "bg_checkin", Epoch: 1, BackgroundTasks: 2}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Phase != PhaseBgDeferring || st.BgIdleChecks != 1 {
				t.Fatalf("bg checkin progression wrong: %+v", st)
			}
		}},
		{"bg_checkin_idle", func() GoalState { st := base(); st.Phase = PhaseBgDeferring; return st }(), Event{Type: EventTimer, TimerKind: "bg_checkin", Epoch: 1, BackgroundTasks: 0}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Phase != PhaseEvaluating {
				t.Fatalf("bg idle should evaluate: %+v", st)
			}
		}},
		{"bind_turn_wrong_phase", base(), Event{Type: EventBindTurn, TurnID: "t", TurnKey: baseState(now).ActiveTurnKey, Epoch: 1}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.ActiveTurnID != "" {
				t.Fatal("bind outside turn_running applied")
			}
		}},
		{"controller_disabled_noop_terminal", term(StatusMet), Event{Type: EventControllerDisabled}, func(t *testing.T, st GoalState, eff []Effect) {
			if st.Status != StatusMet {
				t.Fatal("controller disabled changed met")
			}
		}},
	}
	if len(cases) < 50 {
		t.Fatalf("matrix too small: %d", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, eff := Step(tc.st, tc.ev, DefaultConfig())
			tc.check(t, st, eff)
		})
	}
}

func TestGoalRandomPropertyInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(20261230))
	events := []Event{
		{Type: EventDispatch}, {Type: EventPause, PauseKind: PauseManual}, {Type: EventResume},
		{Type: EventClear}, {Type: EventTimer, TimerKind: "retry"}, {Type: EventTimer, TimerKind: "quota"},
		{Type: EventTimer, TimerKind: "bg_checkin"}, {Type: EventUserMessage, IsPlainUser: true},
		{Type: EventEvalResult, Verdict: &EvalVerdict{Ok: boolPtr(rng.Intn(2) == 0)}},
		{Type: EventTurnRejected, Failure: &UpstreamFailure{Kind: FailureNetwork, IsTransient: true}},
	}
	now := t0
	for iter := 0; iter < 500; iter++ {
		st := baseState(now)
		for step := 0; step < 40; step++ {
			ev := events[rng.Intn(len(events))]
			ev.Now = now.Add(time.Duration(step) * time.Second)
			ev.Epoch = st.Epoch
			if ev.Type == EventTurnSettled || ev.Type == EventTurnRejected {
				ev.TurnKey = st.ActiveTurnKey
			}
			if ev.Type == EventTimer && ev.TimerKind == "bg_checkin" {
				ev.BackgroundTasks = rng.Intn(2)
			}
			if ev.Type == EventTurnSettled {
				ev.Outcome = OutcomeCompleted
				ev.ModelCalls = 1
			}
			prev := st
			st, _ = Step(st, ev, DefaultConfig())
			if st.Status.Terminal() && prev.Status.Terminal() && st.Status != prev.Status {
				t.Fatalf("terminal state mutated: %s -> %s", prev.Status, st.Status)
			}
			if st.Status == StatusMet && st.TotalBudget != nil {
				if ex, _ := TotalBudgetExceeded(st, now); ex {
					t.Fatalf("met with exhausted budget")
				}
			}
			if st.TotalTokensUsed < prev.TotalTokensUsed {
				t.Fatalf("tokens decreased")
			}
			if st.Epoch < prev.Epoch {
				t.Fatalf("epoch decreased")
			}
		}
	}
}

func TestApplyControllerOffPausesActiveGoals(t *testing.T) {
	ctx := context.Background()
	store := NewMemStore()
	ad := newFakeAdapter()
	m := NewManager(ManagerDeps{Store: store, Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
	defer m.Shutdown()
	for _, sid := range []string{"off1", "off2"} {
		if _, err := m.SetGoal(ctx, sid, SetGoalInput{Condition: "c"}); err != nil {
			t.Fatal(err)
		}
	}
	n := m.ApplyControllerOff(ctx)
	if n != 2 {
		t.Fatalf("expected 2 active paused, got %d", n)
	}
	for _, sid := range []string{"off1", "off2"} {
		st, has, _ := m.GetGoal(ctx, sid)
		if !has || st.Status != StatusPaused || st.PauseKind != PauseControllerDisabled {
			t.Fatalf("goal %s not paused by controller off: %+v", sid, st)
		}
	}
}

// TestGoalSoak is the configurable soak harness: GOAL_SOAK_SECONDS=86400 runs 24h.
func TestGoalSoak(t *testing.T) {
	secs := 0
	fmt.Sscanf(strings.TrimSpace(os.Getenv("GOAL_SOAK_SECONDS")), "%d", &secs)
	if secs <= 0 {
		t.Skip("set GOAL_SOAK_SECONDS to run soak")
	}
	deadline := time.Now().Add(time.Duration(secs) * time.Second)
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	events := []Event{
		{Type: EventDispatch}, {Type: EventPause, PauseKind: PauseManual}, {Type: EventResume},
		{Type: EventClear}, {Type: EventTimer, TimerKind: "retry"}, {Type: EventTimer, TimerKind: "quota"},
		{Type: EventTimer, TimerKind: "bg_checkin"}, {Type: EventUserMessage, IsPlainUser: true},
	}
	iters, steps := 0, 0
	for time.Now().Before(deadline) {
		iters++
		st := baseState(t0)
		for i := 0; i < 60; i++ {
			ev := events[rng.Intn(len(events))]
			ev.Epoch = st.Epoch
			ev.Now = t0.Add(time.Duration(i) * time.Second)
			if ev.Type == EventTimer && ev.TimerKind == "bg_checkin" {
				ev.BackgroundTasks = rng.Intn(2)
			}
			prev := st
			st, _ = Step(st, ev, DefaultConfig())
			steps++
			if prev.Status.Terminal() && st.Status != prev.Status {
				t.Fatalf("soak terminal mutation %s -> %s", prev.Status, st.Status)
			}
		}
	}
	t.Logf("goal soak completed: %d sessions, %d steps over %ds", iters, steps, secs)
}
