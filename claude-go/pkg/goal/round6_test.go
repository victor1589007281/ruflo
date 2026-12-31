package goal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNoProgressToolDigestCountsAsProgress(t *testing.T) {
	now := t0
	st := baseState(now)
	no := false
	v := &EvalVerdict{Ok: &no, Reason: "still failing", Failing: "none"}
	st.Phase = PhaseEvaluating
	st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, Verdict: v}, DefaultConfig())
	st.LastProgressDigest = "d1"
	st.LastProgressHash = ProgressHash(v)
	// Next turn produced new tool output -> no-progress streak resets even with same reason.
	tk1 := fmt.Sprintf("goal:g1:%d:e%d", st.Seq+1, st.Epoch)
	st.ActiveTurnKey = tk1
	st.Phase = PhaseTurnRunning
	st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk1, Epoch: st.Epoch, Outcome: OutcomeCompleted, ModelCalls: 1, ToolCalls: 2, ToolDigest: "d2"}, DefaultConfig())
	if st.LastTurnToolDigest != "d2" || st.LastTurnToolCalls != 2 {
		t.Fatalf("tool digest not stored on turn settled: %+v", st)
	}
	st.Phase = PhaseEvaluating
	st, _ = Step(st, Event{Type: EventEvalResult, Now: now.Add(time.Second), Epoch: st.Epoch, Verdict: v}, DefaultConfig())
	if st.NoProgressStreak != 0 || st.LastProgressDigest != "d2" {
		t.Fatalf("new tool digest must reset no-progress: streak=%d digest=%q", st.NoProgressStreak, st.LastProgressDigest)
	}
	// Same tool digest repeated -> counts as no-progress.
	st.NoProgressStreak = 2
	tk2 := fmt.Sprintf("goal:g1:%d:e%d", st.Seq+2, st.Epoch)
	st.ActiveTurnKey = tk2
	st.Phase = PhaseTurnRunning
	st, _ = Step(st, Event{Type: EventTurnSettled, Now: now.Add(2 * time.Second), TurnKey: tk2, Epoch: st.Epoch, Outcome: OutcomeCompleted, ModelCalls: 1, ToolCalls: 2, ToolDigest: "d2"}, DefaultConfig())
	st.Phase = PhaseEvaluating
	st, _ = Step(st, Event{Type: EventEvalResult, Now: now.Add(3 * time.Second), Epoch: st.Epoch, Verdict: v}, DefaultConfig())
	if st.NoProgressStreak != 3 {
		t.Fatalf("repeated tool digest must increment streak: got %d", st.NoProgressStreak)
	}
}

func TestContextLimitCompactsOnceThenPauses(t *testing.T) {
	now := t0
	st := baseState(now)
	tk := fmt.Sprintf("goal:g1:%d:e%d", st.Seq+1, st.Epoch)
	st.ActiveTurnKey = tk
	st.Phase = PhaseTurnRunning
	st, eff := Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Epoch: st.Epoch, Outcome: OutcomeError, Failure: &UpstreamFailure{Kind: FailureContextLimit, Message: "prompt too long"}}, DefaultConfig())
	if st.Status != StatusActive || st.Phase != PhaseRetryBackoff || !st.CompactAttempted {
		t.Fatalf("first context_limit should attempt compact+retry: %+v", st)
	}
	foundCompact := false
	for _, e := range eff {
		if e.Type == EffectCompact {
			foundCompact = true
		}
	}
	if !foundCompact {
		t.Fatalf("missing EffectCompact: %+v", eff)
	}
	tk = fmt.Sprintf("goal:g1:%d:e%d", st.Seq+1, st.Epoch)
	st.ActiveTurnKey = tk
	st.Phase = PhaseTurnRunning
	st, _ = Step(st, Event{Type: EventTurnSettled, Now: now.Add(time.Second), TurnKey: tk, Epoch: st.Epoch, Outcome: OutcomeError, Failure: &UpstreamFailure{Kind: FailureContextLimit, Message: "prompt too long"}}, DefaultConfig())
	if st.Status != StatusPaused || st.PauseKind != PauseContextLimit {
		t.Fatalf("second context_limit must pause context_limit: %+v", st)
	}
	// A completed turn clears the compact-attempted flag for the next failure.
	st.Status = StatusActive
	tk = fmt.Sprintf("goal:g1:%d:e%d", st.Seq+2, st.Epoch)
	st.ActiveTurnKey = tk
	st.Phase = PhaseTurnRunning
	st.CompactAttempted = true
	st, _ = Step(st, Event{Type: EventTurnSettled, Now: now.Add(2 * time.Second), TurnKey: tk, Epoch: st.Epoch, Outcome: OutcomeCompleted, ModelCalls: 1}, DefaultConfig())
	if st.CompactAttempted {
		t.Fatalf("completed turn must reset CompactAttempted")
	}
}

func TestHTTPPauseKindPolicyBlocked(t *testing.T) {
	ctx := context.Background()
	ad := newFakeAdapter()
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
	defer m.Shutdown()
	if _, err := m.SetGoal(ctx, "s-policy", SetGoalInput{Condition: "c", Plane: PlaneRC}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/sessions/s-policy/goal/pause", strings.NewReader(`{"reason":"Plan mode is active","kind":"policy_blocked"}`))
	rec := httptest.NewRecorder()
	m.HTTPHandler(rec, req, "s-policy", []string{"pause"})
	if rec.Code != http.StatusOK {
		t.Fatalf("pause status=%d body=%s", rec.Code, rec.Body.String())
	}
	st, _, _ := m.GetGoal(ctx, "s-policy")
	if st.Status != StatusPaused || st.PauseKind != PausePolicyBlocked {
		t.Fatalf("expected paused(policy_blocked), got %+v", st)
	}
}

func TestTranscriptLostPausesGoal(t *testing.T) {
	ctx := context.Background()
	ad := &transcriptErrAdapter{fakeAdapter: newFakeAdapter()}
	ready := make(chan struct{}, 1)
	ev := &blockingEval{ready: ready}
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: ev, Config: Config{Controller: "all"}})
	defer m.Shutdown()
	st, err := m.SetGoal(ctx, "s-lost", SetGoalInput{Condition: "c", Plane: PlaneRC})
	if err != nil {
		t.Fatal(err)
	}
	req := waitTurn(t, ad.fakeAdapter)
	m.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "s-lost", TurnKey: req.TurnKey, Outcome: OutcomeCompleted, ModelCalls: 1})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur, _, _ := m.GetGoal(ctx, "s-lost")
		if cur.Status == StatusPaused && cur.PauseKind == PauseTranscriptLost {
			if cur.GoalID != st.GoalID {
				t.Fatalf("unexpected goal id")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	cur, _, _ := m.GetGoal(ctx, "s-lost")
	t.Fatalf("expected paused(transcript_lost), got %+v", cur)
}

type transcriptErrAdapter struct{ *fakeAdapter }

func (a *transcriptErrAdapter) Transcript(ctx context.Context, sid string, opts TranscriptOpts) ([]Message, error) {
	return nil, errors.New("transcript file missing")
}

type blockingEval struct{ ready chan struct{} }

func (e *blockingEval) Evaluate(ctx context.Context, req PrepareEvalRequest, timeout time.Duration) (EvalHTTPResult, error) {
	select {
	case e.ready <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return EvalHTTPResult{}, ctx.Err()
}

func TestRestoreBgDeferringInspectsImmediately(t *testing.T) {
	store := NewMemStore()
	ad := newFakeAdapter()
	st := baseState(t0)
	st.SessionID = "s-bg"
	st.Status = StatusActive
	st.Phase = PhaseBgDeferring
	future := time.Now().Add(time.Hour)
	st.BgCheckInAt = &future
	if err := store.Create(st); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ManagerDeps{Store: store, Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
	defer m.Shutdown()
	if err := m.RestoreSessionNow("s-bg"); err != nil {
		t.Fatal(err)
	}
	// In ImmediateInspect, background tasks are gone -> evaluator runs right away
	// (fakeEval returns ok) instead of waiting an hour for BgCheckInAt.
	start := time.Now()
	rec := waitStatus(t, ad, func(r StatusRecord) bool { return r.State == "met" })
	if !rec.Met || time.Since(start) > 2*time.Second {
		t.Fatalf("bg restore did not reconcile immediately: %+v", rec)
	}
}

func TestActorPlanModePausesWithPolicyBlocked(t *testing.T) {
	ctx := context.Background()
	ad := &planPermAdapter{fakeAdapter: newFakeAdapter()}
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: &fakeEval{}, Config: Config{Controller: "all"}})
	defer m.Shutdown()
	if _, err := m.SetGoal(ctx, "s-plan", SetGoalInput{Condition: "c", Plane: PlaneRC}); err != nil {
		t.Fatal(err)
	}
	req := waitTurn(t, ad.fakeAdapter)
	ad.plan = true
	m.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "s-plan", TurnKey: req.TurnKey, Outcome: OutcomeCompleted, ModelCalls: 1})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		cur, _, _ := m.GetGoal(ctx, "s-plan")
		if cur.Status == StatusPaused && cur.PauseKind == PausePolicyBlocked {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	cur, _, _ := m.GetGoal(ctx, "s-plan")
	t.Fatalf("expected paused(policy_blocked), got %+v", cur)
}

type planPermAdapter struct {
	*fakeAdapter
	plan bool
}

func (a *planPermAdapter) Inspect(ctx context.Context, sid string) (SessionSnapshot, error) {
	pm := "default"
	if a.plan {
		pm = "plan"
	}
	return SessionSnapshot{Plane: PlaneRC, PermMode: pm}, nil
}
