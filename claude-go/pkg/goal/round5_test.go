package goal

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
)

func TestResumeBlockedWhenControllerOff(t *testing.T) {
	ctx := context.Background()
	var off atomic.Bool
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: newFakeAdapter(), Eval: &fakeEval{}, ConfigFn: func() Config {
		if off.Load() {
			return Config{Controller: "off"}
		}
		return Config{Controller: "all"}
	}})
	defer m.Shutdown()
	if _, err := m.SetGoal(ctx, "off-r", SetGoalInput{Condition: "c"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Pause(ctx, "off-r", "manual", PauseManual); err != nil {
		t.Fatal(err)
	}
	off.Store(true)
	if _, err := m.Resume(ctx, "off-r", "user"); !errors.Is(err, ErrControllerOff) {
		t.Fatalf("resume must be blocked when controller=off, got %v", err)
	}
	st, _, _ := m.GetGoal(ctx, "off-r")
	if st.Status != StatusPaused {
		t.Fatalf("goal resumed under controller=off: %+v", st)
	}
}

func TestCleanConditionRejectsZeroWidthOnly(t *testing.T) {
	if got := CleanCondition("  \u200b\u200c\ufeff "); got != "" {
		t.Fatalf("zero-width-only condition not cleaned: %q", got)
	}
	if got := CleanCondition("\u200b修复登录缺陷 "); got != "修复登录缺陷" {
		t.Fatalf("condition clean wrong: %q", got)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	if got := parseRetryAfterHeader("120"); got != 120 {
		t.Fatalf("seconds header: %d", got)
	}
	if got := parseRetryAfterText(`{"error":{"retry_after": 45}}`); got != 45 {
		t.Fatalf("body retry_after: %d", got)
	}
	if got := parseRetryAfterText(`API 429: retry-after: 30`); got != 30 {
		t.Fatalf("text retry-after: %d", got)
	}
}

func TestCoreHandoffFieldsMapping(t *testing.T) {
	st := baseState(t0)
	st.PendingHandoff = &HandoffPlan{HandoffID: "h1", FromPlane: PlaneRC, ToPlane: PlaneBunny, Phase: "draining"}
	now := t0
	resp := CoreDecide(DecideRequest{State: st, Event: CoreEvent{Type: "handoff_phase", HandoffPhase: "migrating"}, Now: &now})
	if resp.NextState.PendingHandoff == nil || resp.NextState.PendingHandoff.Phase != "migrating" {
		t.Fatalf("handoff_phase field not mapped: %+v", resp.NextState.PendingHandoff)
	}
	resp2 := CoreDecide(DecideRequest{State: st, Event: CoreEvent{Type: "bind_worker", TargetWorkerID: "w9"}, Now: &now})
	if resp2.NextState.BindingWorkerID != "w9" {
		t.Fatalf("bind_worker field not mapped: %+v", resp2.NextState.BindingWorkerID)
	}
}

func TestSetGoalToolSameConditionIdempotent(t *testing.T) {
	now := t0
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventSetGoalTool, Now: now, Condition: "All unit tests pass", GoalID: "g2"}, DefaultConfig())
	if st.GoalID != "g1" || st.Condition != "All unit tests pass" || st.Status != StatusActive {
		t.Fatalf("same-condition SetGoalTool must be idempotent: %+v", st)
	}
}

func TestNoProgressBaselineFirstCheckZero(t *testing.T) {
	now := t0
	st := baseState(now)
	st.Phase = PhaseEvaluating
	ok := false
	st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, Verdict: &EvalVerdict{Ok: &ok, Reason: "same", Failing: "none"}}, DefaultConfig())
	if st.NoProgressStreak != 0 {
		t.Fatalf("first unmet eval must not count as no-progress: %d", st.NoProgressStreak)
	}
	st.Phase = PhaseEvaluating
	st, _ = Step(st, Event{Type: EventEvalResult, Now: now.Add(time.Second), Epoch: st.Epoch, Verdict: &EvalVerdict{Ok: &ok, Reason: "same", Failing: "none"}}, DefaultConfig())
	if st.NoProgressStreak != 1 {
		t.Fatalf("second identical unmet eval streak want 1 got %d", st.NoProgressStreak)
	}
}

type fakeBunnyWorkers struct {
	workers []sessionapi.WorkerInfo
	ensured int
	nextID  string
}

func (f *fakeBunnyWorkers) ListWorkers(string) ([]sessionapi.WorkerInfo, error) {
	return f.workers, nil
}
func (f *fakeBunnyWorkers) SubmitWorkerMessage(*http.Request, string, sessionapi.WorkerIncoming) (*sessionapi.WorkerSubmission, error) {
	return &sessionapi.WorkerSubmission{}, nil
}
func (f *fakeBunnyWorkers) CancelWorkerTurn(string, string, string) error { return nil }
func (f *fakeBunnyWorkers) HandoffWorkersToRC(string) (*sessionapi.WorkerHandoffResult, error) {
	return &sessionapi.WorkerHandoffResult{}, nil
}
func (f *fakeBunnyWorkers) EnsureWorker(sessionID, modelAlias string) (string, error) {
	f.ensured++
	if f.nextID == "" {
		f.nextID = "w-new"
	}
	f.workers = append(f.workers, sessionapi.WorkerInfo{WorkerID: f.nextID, State: "idle"})
	return f.nextID, nil
}

func TestBunnyMigrateToBunnyEnsuresWorkerWhenMissing(t *testing.T) {
	fw := &fakeBunnyWorkers{}
	a := NewBunnyAdapter(fw, nil, nil)
	// RC→Bunny default path with no targetWorkerID creates/selects a worker.
	wid, err := a.MigratePlane(context.Background(), "s-handoff", PlaneRC, PlaneBunny, "")
	if err != nil || wid == "" || fw.ensured != 1 {
		t.Fatalf("default RC→Bunny must ensure worker: wid=%q ensured=%d err=%v", wid, fw.ensured, err)
	}
	// Deleted target worker (compensation path) must not bind a dead id.
	fw.workers = nil
	fw.nextID = "w-new2"
	wid2, err := a.MigratePlane(context.Background(), "s-handoff", PlaneRC, PlaneBunny, "w-deleted")
	if err != nil || wid2 != "w-new2" || fw.ensured != 2 {
		t.Fatalf("deleted target worker must be re-ensured: wid=%q ensured=%d err=%v", wid2, fw.ensured, err)
	}
}

func TestUpdateBudgetResetClearsLimits(t *testing.T) {
	ctx := context.Background()
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: newFakeAdapter(), Eval: &fakeEval{}, Config: Config{Controller: "all"}})
	defer m.Shutdown()
	st, err := m.SetGoal(ctx, "br1", SetGoalInput{Condition: "c", TotalBudget: &GoalBudget{MaxTurns: 2, MaxTokens: 100}})
	if err != nil {
		t.Fatal(err)
	}
	if st.TotalBudget == nil || st.TotalBudget.MaxTurns != 2 {
		t.Fatalf("budget not set: %+v", st.TotalBudget)
	}
	got, err := m.UpdateBudget(ctx, "br1", nil, nil, BudgetResets{ResetMaxTurns: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalBudget == nil || got.TotalBudget.MaxTurns != 0 || got.TotalBudget.MaxTokens != 100 {
		t.Fatalf("reset max turns wrong: %+v", got.TotalBudget)
	}
	got2, err := m.UpdateBudget(ctx, "br1", nil, nil, BudgetResets{ResetMaxTokens: true})
	if err != nil {
		t.Fatal(err)
	}
	if got2.TotalBudget != nil {
		t.Fatalf("all-zero budget should clear pointer: %+v", got2.TotalBudget)
	}
}

func TestMedia400RetriesOnceThenPauses(t *testing.T) {
	now := t0
	f := &UpstreamFailure{Kind: FailureInvalidRequest, HTTPStatus: 400, Message: "invalid image media attachment"}
	st := baseState(now)
	st.Phase = PhaseTurnRunning
	st.ActiveTurnKey = "goal:g1:1:e1"
	st, eff := handleTurnFailure(st, f, DefaultConfig(), now)
	if st.Phase != PhaseRetryBackoff || st.MediaRetries != 1 || len(eff) == 0 {
		t.Fatalf("first media 400 must retry once: %+v", st)
	}
	st.Phase = PhaseTurnRunning
	st, _ = handleTurnFailure(st, f, DefaultConfig(), now.Add(time.Second))
	if st.Status != StatusPaused || st.PauseKind != PauseTurnError {
		t.Fatalf("second media 400 must pause: %+v", st)
	}
}

func TestPromptIDDeterministicPerEvaluationTurn(t *testing.T) {
	st := baseState(t0)
	req1 := PrepareEvalRequestFromState(st, nil, "m", "s1", "/tmp", "default", "/tmp/t", "")
	req2 := PrepareEvalRequestFromState(st, nil, "m", "s1", "/tmp", "default", "/tmp/t", "")
	if req1.PromptID == "" || req1.PromptID != req2.PromptID {
		t.Fatalf("prompt id not deterministic: %q vs %q", req1.PromptID, req2.PromptID)
	}
	st.TurnsWorked++
	req3 := PrepareEvalRequestFromState(st, nil, "m", "s1", "/tmp", "default", "/tmp/t", "")
	if req3.PromptID == req1.PromptID {
		t.Fatalf("prompt id must change across evaluation turns")
	}
}
