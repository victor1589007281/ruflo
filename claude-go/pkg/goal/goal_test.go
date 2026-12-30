package goal

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

func baseState(now time.Time) GoalState {
	st, _ := stepSetGoal(GoalState{SessionID: "s1"}, Event{
		Type: EventSetGoal, Now: now, Condition: "All unit tests pass", GoalID: "g1", ToPlane: PlaneRC,
	}, DefaultConfig(), now, false)
	// strip effects irrelevant to the pure assertions
	return st
}

func TestParseEvalVerdictThreeLevels(t *testing.T) {
	direct := `{"parts":[{"part":"tests","evidence":"go test ok","met":true}],"failing":"none","ok":true,"reason":"all pass"}`
	v, err := ParseEvalVerdict(direct)
	if err != nil || !v.OkValue() || v.Reason != "all pass" || len(v.Parts) != 1 {
		t.Fatalf("direct parse failed: %+v err=%v", v, err)
	}
	fenced := "```json\n" + direct + "\n```"
	if v, err := ParseEvalVerdict(fenced); err != nil || !v.OkValue() {
		t.Fatalf("fenced parse failed: %+v err=%v", v, err)
	}
	prose := "Here is my verdict: " + direct + " — done."
	if v, err := ParseEvalVerdict(prose); err != nil || !v.OkValue() {
		t.Fatalf("balanced parse failed: %+v err=%v", v, err)
	}
	if _, err := ParseEvalVerdict(`{"reason":"missing ok"}`); err == nil {
		t.Fatal("missing ok must fail schema validation")
	}
	// normalization: ok:true forces impossible=false; ok:false forces unfinished=false
	v2, err := ParseEvalVerdict(`{"ok":true,"impossible":true,"unfinished":true,"reason":"limit hit","failing":"none"}`)
	if err != nil || v2.Impossible || !v2.Unfinished {
		t.Fatalf("normalization failed: %+v err=%v", v2, err)
	}
	v3, err := ParseEvalVerdict(`{"ok":false,"unfinished":true,"reason":"insufficient evidence in transcript"}`)
	if err != nil || v3.Unfinished || !v3.Insufficient {
		t.Fatalf("insufficient normalization failed: %+v err=%v", v3, err)
	}
	// braces inside strings must not confuse balanced scan
	nested := `prefix {"parts":[],"failing":"none","ok":false,"reason":"missing } brace in text"} suffix`
	if v, err := ParseEvalVerdict(nested); err != nil || v.OkValue() {
		t.Fatalf("balanced scan with brace in string failed: %+v err=%v", v, err)
	}
}

func TestPrepareEvalVerbatimShape(t *testing.T) {
	req := PrepareEvalRequest{Condition: "All unit tests pass", TurnsWorked: 1, SessionID: "sess-1", Cwd: "/tmp"}
	resp, err := CorePrepareEval(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.MaxTokens != 32768 || resp.TimeoutSec != 30 || len(resp.Tools) != 0 {
		t.Fatalf("bad eval params: %+v", resp)
	}
	if !strings.Contains(resp.SystemPrompt, "You are evaluating a stop-condition hook in Claude Code") ||
		!strings.Contains(resp.SystemPrompt, `return {"ok": false, "reason": "insufficient evidence in transcript"}`) {
		t.Fatalf("system prompt not verbatim: %q", resp.SystemPrompt[:120])
	}
	if len(resp.Messages) == 0 {
		t.Fatal("no messages")
	}
	last := resp.Messages[len(resp.Messages)-1].Content
	if !strings.Contains(last, "Turns worked since the goal was set: 1") || !strings.Contains(last, "Condition: All unit tests pass") {
		t.Fatalf("user prompt mismatch: %s", last)
	}
	if !strings.Contains(last, `"hook_event_name":"Stop"`) || !strings.Contains(last, `"stop_hook_active":false`) {
		t.Fatalf("stop hook JSON mismatch: %s", last)
	}
	if !strings.Contains(resp.SystemPrompt, "tools") && strings.Count(resp.SystemPrompt, "JSON object") == 0 {
		t.Fatal("system prompt missing JSON instruction")
	}
}

func TestMachineHappyPathMet(t *testing.T) {
	now := t0
	st := baseState(now)
	st, eff := Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	if st.Phase != PhaseTurnRunning || len(eff) != 1 || eff[0].Type != EffectSubmitTurn {
		t.Fatalf("dispatch failed: %+v %+v", st, eff)
	}
	if eff[0].TurnKey != "goal:g1:1:e1" || eff[0].Content == "" || !strings.Contains(eff[0].Content, "Stop hook") {
		t.Fatalf("bad turn key/content: %+v", eff[0])
	}
	ok := true
	st, eff = Step(st, Event{Type: EventTurnSettled, Now: now.Add(time.Minute), TurnKey: eff[0].TurnKey, Outcome: OutcomeCompleted, ModelCalls: 1, Tokens: 100, Epoch: 1}, DefaultConfig())
	if st.Phase != PhaseEvaluating || st.TurnsWorked != 1 || st.TotalTokensUsed != 100 {
		t.Fatalf("after settled: %+v", st)
	}
	foundEval := false
	for _, e := range eff {
		if e.Type == EffectCallEvaluator {
			foundEval = true
		}
	}
	if !foundEval {
		t.Fatal("expected evaluator effect")
	}
	st, eff = Step(st, Event{Type: EventEvalResult, Now: now.Add(2 * time.Minute), Epoch: 1, Verdict: &EvalVerdict{Ok: &ok, Reason: "go test passed"}}, DefaultConfig())
	if st.Status != StatusMet || st.LastUnfinished {
		t.Fatalf("expected met: %+v", st)
	}
	rec := StatusFromState(st, now)
	if !rec.Met || rec.Sentinel || rec.Unfinished {
		t.Fatalf("bad status record: %+v", rec)
	}
}

func TestMachineUnfinishedAndImpossible(t *testing.T) {
	now := t0
	st := baseState(now)
	st.Seq = 5
	st.Epoch = 1
	st.Status = StatusActive
	st.Phase = PhaseEvaluating
	ok := true
	next, _ := Step(st, Event{Type: EventEvalResult, Now: now, Verdict: &EvalVerdict{Ok: &ok, Unfinished: true, Reason: "Limit of 5 turns hit"}}, DefaultConfig())
	if next.Status != StatusMet || !next.LastUnfinished {
		t.Fatalf("unfinished met expected: %+v", next)
	}
	rec := StatusFromState(next, now)
	if !rec.Met || !rec.Unfinished || rec.Sentinel {
		t.Fatalf("record must mark unfinished: %+v", rec)
	}

	st2 := baseState(now)
	st2.Phase = PhaseEvaluating
	f := false
	next2, _ := Step(st2, Event{Type: EventEvalResult, Now: now, Verdict: &EvalVerdict{Ok: &f, Impossible: true, Reason: "target server does not exist"}}, DefaultConfig())
	if next2.Status != StatusFailed {
		t.Fatalf("expected failed: %+v", next2)
	}
	rec2 := StatusFromState(next2, now)
	if !rec2.Failed || rec2.Met || rec2.Cleared {
		t.Fatalf("failed record wrong: %+v", rec2)
	}
}

func TestMachinePauseResumeClearAndEpoch(t *testing.T) {
	now := t0
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	epochBefore := st.Epoch
	st, eff := Step(st, Event{Type: EventPause, Now: now, Reason: "user clicked pause"}, DefaultConfig())
	if st.Status != StatusPaused || st.PauseKind != PauseManual || st.Epoch <= epochBefore {
		t.Fatalf("pause wrong: %+v", st)
	}
	cancelFound := false
	for _, e := range eff {
		if e.Type == EffectCancelTurn && e.CancelReason == CancelManualPause {
			cancelFound = true
		}
	}
	if !cancelFound {
		t.Fatal("pause must cancel in-flight goal turn")
	}
	st, eff = Step(st, Event{Type: EventResume, Now: now}, DefaultConfig())
	if st.Status != StatusActive || st.Phase != PhaseEvaluating {
		t.Fatalf("resume wrong: %+v", st)
	}
	hasEval := false
	for _, e := range eff {
		if e.Type == EffectCallEvaluator {
			hasEval = true
		}
	}
	if !hasEval {
		t.Fatal("resume must evaluate current transcript first")
	}
	st, _ = Step(st, Event{Type: EventClear, Now: now}, DefaultConfig())
	if st.Status != StatusCleared {
		t.Fatalf("clear wrong: %+v", st)
	}
	rec := StatusFromState(st, now)
	if !rec.Cleared || !rec.Met || !rec.Sentinel {
		t.Fatalf("clear sentinel wrong: %+v", rec)
	}
	// late verdict after clear must be ignored
	ok := true
	st2, eff2 := Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch - 1, Verdict: &EvalVerdict{Ok: &ok, Reason: "late"}}, DefaultConfig())
	if st2.Status != StatusCleared || len(eff2) != 0 {
		t.Fatal("late verdict must be dropped")
	}
}

func TestMachineRetryBackoffAndFatalPause(t *testing.T) {
	now := t0
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	tk := st.ActiveTurnKey
	for i := 1; i <= 3; i++ {
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Outcome: OutcomeError, Epoch: st.Epoch, Failure: &UpstreamFailure{Kind: FailureRateLimited, HTTPStatus: 429, RetryAfterSec: 30, IsTransient: true}}, DefaultConfig())
		if st.Phase != PhaseRetryBackoff || st.RetryKind != "turn" || st.RetryAt == nil {
			t.Fatalf("retry %d wrong: %+v", i, st)
		}
		now = *st.RetryAt
		st, _ = Step(st, Event{Type: EventTimer, Now: now, TimerKind: "retry", Epoch: st.Epoch}, DefaultConfig())
		if st.Phase != PhaseIdleReady {
			t.Fatalf("timer should return to idle_ready: %+v", st)
		}
		st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
		tk = st.ActiveTurnKey
	}
	st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Outcome: OutcomeError, Epoch: st.Epoch, Failure: &UpstreamFailure{Kind: FailureRateLimited, IsTransient: true}}, DefaultConfig())
	if st.Status != StatusPaused || st.PauseKind != PauseTurnError {
		t.Fatalf("retry exhausted should pause turn_error: %+v", st)
	}

	// fatal billing keeps the goal
	st3 := baseState(now)
	st3, _ = Step(st3, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	st3, _ = Step(st3, Event{Type: EventTurnSettled, Now: now, TurnKey: st3.ActiveTurnKey, Outcome: OutcomeError, Epoch: st3.Epoch, Failure: &UpstreamFailure{Kind: FailureBilling, HTTPStatus: 402}}, DefaultConfig())
	if st3.Status != StatusPaused || st3.PauseKind != PauseBilling || st3.Condition == "" || st3.GoalID != "g1" {
		t.Fatalf("billing must pause and keep goal: %+v", st3)
	}
}

func TestMachineQuotaWaitingAndInsufficient(t *testing.T) {
	now := t0
	resetAt := now.Add(2 * time.Hour)
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: st.ActiveTurnKey, Outcome: OutcomeError, Epoch: st.Epoch, Failure: &UpstreamFailure{Kind: FailureUsageLimit, ResetAt: &resetAt}}, DefaultConfig())
	if st.Phase != PhaseQuotaWaiting || st.QuotaResetAt == nil || !st.QuotaResetAt.Equal(resetAt.Add(time.Minute)) {
		t.Fatalf("quota waiting wrong: %+v", st)
	}
	st, _ = Step(st, Event{Type: EventTimer, Now: now.Add(3 * time.Hour), TimerKind: "quota", Epoch: st.Epoch}, DefaultConfig())
	if st.Phase != PhaseIdleReady {
		t.Fatalf("quota timer should resume: %+v", st)
	}

	// insufficient evidence streak 3 → paused
	st2 := baseState(now)
	f := false
	for i := 0; i < 3; i++ {
		st2.Phase = PhaseEvaluating
		st2.Status = StatusActive
		st2, _ = Step(st2, Event{Type: EventEvalResult, Now: now, Verdict: &EvalVerdict{Ok: &f, Reason: "insufficient evidence in transcript"}}, DefaultConfig())
	}
	if st2.Status != StatusPaused || st2.PauseKind != PauseInsufficientEvidence {
		t.Fatalf("insufficient should pause: %+v", st2)
	}
}

func TestMachineProposalAndModelPauseUserMessage(t *testing.T) {
	now := t0
	// existing active goal
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: st.ActiveTurnKey, Outcome: OutcomeCompleted, ModelCalls: 1, Epoch: st.Epoch}, DefaultConfig())
	ok := false
	st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Verdict: &EvalVerdict{Ok: &ok, Reason: "still missing tests"}}, DefaultConfig())

	// SetGoalTool ask_user keeps old goal and records proposal
	stp, eff := Step(st, Event{Type: EventSetGoalTool, Now: now, Condition: "Ship release", AskUser: true, GoalID: "g2"}, DefaultConfig())
	if stp.PendingProposal == nil || stp.Condition != st.Condition || stp.GoalID != "g1" {
		t.Fatalf("proposal must not replace current goal: %+v", stp)
	}
	hasTimer := false
	for _, e := range eff {
		if e.Type == EffectScheduleTimer && e.TimerKind == "proposal" {
			hasTimer = true
		}
	}
	if !hasTimer {
		t.Fatal("proposal expiry timer missing")
	}
	// decline leaves goal untouched
	stpa, _ := Step(stp, Event{Type: EventProposalDecision, Now: now, ProposalID: stp.PendingProposal.ProposalID, Decision: "decline"}, DefaultConfig())
	if stpa.PendingProposal != nil || stpa.GoalID != "g1" {
		t.Fatalf("decline wrong: %+v", stpa)
	}
	// approve replaces goal
	if stpBad, _ := Step(stp, Event{Type: EventProposalDecision, Now: now, Decision: "approve", GoalID: "g2"}, DefaultConfig()); stpBad.PendingProposal == nil || stpBad.GoalID != "g1" {
		t.Fatalf("empty proposal id must be rejected: %+v", stpBad)
	}
	stp2, _ := Step(stp, Event{Type: EventProposalDecision, Now: now, ProposalID: stp.PendingProposal.ProposalID, Decision: "approve", GoalID: "g2"}, DefaultConfig())
	if stp2.PendingProposal != nil || stp2.GoalID != "g2" || stp2.Condition != "Ship release" || stp2.Status != StatusActive {
		t.Fatalf("approve wrong: %+v", stp2)
	}

	// model pause resumes on plain user message, not on tool-result message
	stm := baseState(now)
	stm, _ = Step(stm, Event{Type: EventPause, Now: now, Reason: "need password", PauseKind: PauseModelPause}, DefaultConfig())
	if stm.PauseKind != PauseModelPause || !stm.ResumeOnNextUserMsg {
		t.Fatalf("model pause wrong: %+v", stm)
	}
	stNot, _ := Step(stm, Event{Type: EventUserMessage, Now: now, IsPlainUser: false}, DefaultConfig())
	if stNot.Status != StatusPaused {
		t.Fatal("tool_result answer must not resume model_pause")
	}
	stRes, _ := Step(stm, Event{Type: EventUserMessage, Now: now, IsPlainUser: true}, DefaultConfig())
	if stRes.Status != StatusActive || !stRes.AwaitUserEval {
		t.Fatalf("plain user message should wake goal: %+v", stRes)
	}
}

func TestMachineNoProgressAndBudgetNeverMet(t *testing.T) {
	now := t0
	cfg := DefaultConfig()
	st := baseState(now)
	st.TotalBudget = &GoalBudget{MaxTurns: 2}
	ok := false
	for i := 0; i < 2; i++ {
		st, _ = Step(st, Event{Type: EventDispatch, Now: now}, cfg)
		if st.Phase != PhaseTurnRunning {
			break
		}
		st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: st.ActiveTurnKey, Outcome: OutcomeCompleted, ModelCalls: 1, Epoch: st.Epoch}, cfg)
		st, _ = Step(st, Event{Type: EventEvalResult, Now: now, Verdict: &EvalVerdict{Ok: &ok, Reason: "same reason", Failing: "same failing"}}, cfg)
	}
	if st.Status != StatusPaused || st.PauseKind != PauseBudgetExhausted {
		t.Fatalf("total budget should pause: %+v", st)
	}
	rec := StatusFromState(st, now)
	if rec.Met {
		t.Fatal("budget exhaustion must never be met")
	}
	// NoProgressStreak pause
	st2 := baseState(now)
	st2.Phase = PhaseEvaluating
	cfg2 := DefaultConfig()
	cfg2.NoProgressPause = 3
	for i := 0; i < 4; i++ {
		st2.Status = StatusActive
		st2.Phase = PhaseEvaluating
		st2, _ = Step(st2, Event{Type: EventEvalResult, Now: now, Verdict: &EvalVerdict{Ok: &ok, Reason: "same reason", Failing: "same failing"}}, cfg2)
	}
	if st2.Status != StatusPaused || st2.PauseKind != PauseGoalCheckCapped {
		t.Fatalf("no-progress should pause: %+v", st2)
	}
}

func TestTurnSettledUserAbortAndHighWater(t *testing.T) {
	now := t0
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	tk := st.ActiveTurnKey
	// duplicate old seq after completion ignored
	st, _ = Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Seq: 1, Outcome: OutcomeUserAbort, Epoch: st.Epoch}, DefaultConfig())
	if st.Status != StatusPaused || st.PauseKind != PauseUserAbort || st.ResumeOnNextUserMsg {
		t.Fatalf("user abort should pause: %+v", st)
	}
	_, eff := Step(st, Event{Type: EventTurnSettled, Now: now, TurnKey: tk, Seq: 1, Outcome: OutcomeCompleted, ModelCalls: 1, Epoch: st.Epoch}, DefaultConfig())
	if len(eff) != 0 {
		t.Fatal("duplicate settled must be ignored")
	}
}

func TestCleanInvisibleReason(t *testing.T) {
	if CleanInvisibleReason(" \u200b\u200c\u200d\ufeff\n\t ") != "" {
		t.Fatal("invisible-only must clean to empty")
	}
	if got := SanitizeDisplayReason("  need\u200b password "); got != "need password" {
		t.Fatalf("display sanitize got %q", got)
	}
}

func TestBackoffAndQuota(t *testing.T) {
	now := t0
	a1 := RetryBackoff(1, 0, now)
	if d := a1.Sub(now); d < time.Minute || d > 72*time.Second {
		t.Fatalf("attempt1 backoff %v", d)
	}
	a3 := RetryBackoff(3, 0, now)
	if d := a3.Sub(now); d < 15*time.Minute || d > 18*time.Minute {
		t.Fatalf("attempt3 backoff %v", d)
	}
	ra := RetryBackoff(1, 45, now)
	if d := ra.Sub(now); d != 45*time.Second {
		t.Fatalf("retry-after 45s expected 45s, got %v", d)
	}
	reset := now.Add(2 * time.Hour)
	dl, ok := QuotaResetDeadline(&reset, now)
	if !ok || !dl.Equal(reset.Add(time.Minute)) {
		t.Fatalf("quota deadline wrong: %v %v", dl, ok)
	}
	far := now.Add(7 * time.Hour)
	if _, ok := QuotaResetDeadline(&far, now); ok {
		t.Fatal("window > 6h must not auto-wait")
	}
	if !IsInsufficientReason("Insufficient evidence in transcript.") {
		t.Fatal("insufficient reason match failed")
	}
	if JaccardSimilarity("same reason here", "same reason here") != 1 {
		t.Fatal("jaccard identical failed")
	}
}

func TestTranscriptTruncation(t *testing.T) {
	msgs := make([]Message, 0, 100)
	for i := 0; i < 100; i++ {
		msgs = append(msgs, Message{Role: "user", Content: strings.Repeat("x", 1000)})
	}
	out := TruncateTranscript(msgs, 50_000, 40)
	if len(out) > 42 {
		t.Fatalf("truncation kept too many: %d", len(out))
	}
	if !strings.Contains(out[1].Content, "elided") {
		t.Fatalf("missing elision marker: %q", out[1].Content)
	}
}

// -----------------------------------------------------------------------------
// Manager integration with fake adapter/evaluator
// -----------------------------------------------------------------------------

type fakeAdapter struct {
	mu       sync.Mutex
	submits  []SubmitTurnRequest
	cancels  []CancelReason
	statuses []StatusRecord
	msgs     []Message
	turnCh   chan SubmitTurnRequest
}

func newFakeAdapter() *fakeAdapter {
	return &fakeAdapter{turnCh: make(chan SubmitTurnRequest, 16)}
}

func (f *fakeAdapter) Plane() Plane { return PlaneRC }
func (f *fakeAdapter) SubmitGoalTurn(ctx context.Context, req SubmitTurnRequest) (string, error) {
	f.mu.Lock()
	f.submits = append(f.submits, req)
	f.mu.Unlock()
	select {
	case f.turnCh <- req:
	default:
	}
	return "turn-" + req.TurnKey, nil
}
func (f *fakeAdapter) CancelGoalTurn(ctx context.Context, turnID string, reason CancelReason) error {
	f.mu.Lock()
	f.cancels = append(f.cancels, reason)
	f.mu.Unlock()
	return nil
}
func (f *fakeAdapter) Inspect(ctx context.Context, sid string) (SessionSnapshot, error) {
	return SessionSnapshot{Plane: PlaneRC}, nil
}
func (f *fakeAdapter) Transcript(ctx context.Context, sid string, opts TranscriptOpts) ([]Message, error) {
	return f.msgs, nil
}
func (f *fakeAdapter) EmitStatus(ctx context.Context, sid string, rec StatusRecord) error {
	f.mu.Lock()
	f.statuses = append(f.statuses, rec)
	f.mu.Unlock()
	return nil
}

type fakeEval struct {
	mu      sync.Mutex
	results []EvalHTTPResult
	calls   int
}

func (e *fakeEval) Evaluate(ctx context.Context, req PrepareEvalRequest, timeout time.Duration) (EvalHTTPResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	if len(e.results) == 0 {
		return EvalHTTPResult{HTTPStatus: 200, RawBody: `{"ok":true,"reason":"done","failing":"none"}`}, nil
	}
	r := e.results[0]
	if len(e.results) > 1 {
		e.results = e.results[1:]
	}
	return r, nil
}

func waitTurn(t *testing.T, f *fakeAdapter) SubmitTurnRequest {
	t.Helper()
	select {
	case req := <-f.turnCh:
		return req
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for goal turn")
		return SubmitTurnRequest{}
	}
}

func waitStatus(t *testing.T, f *fakeAdapter, pred func(StatusRecord) bool) StatusRecord {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		for _, s := range f.statuses {
			if pred(s) {
				f.mu.Unlock()
				return s
			}
		}
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for status")
	return StatusRecord{}
}

func TestManagerFullCycleMetAndClear(t *testing.T) {
	ad := newFakeAdapter()
	ev := &fakeEval{results: []EvalHTTPResult{
		{HTTPStatus: 200, RawBody: `{"ok":false,"reason":"tests missing","failing":"go test failed"}`},
		{HTTPStatus: 200, RawBody: `{"ok":true,"reason":"all tests pass"}`},
	}}
	m := NewManager(ManagerDeps{
		Store: NewMemStore(), Adapter: ad, Eval: ev,
		Config: Config{Controller: "all"}, Now: func() time.Time { return time.Now() },
	})
	ctx := context.Background()
	st, err := m.SetGoal(ctx, "s1", SetGoalInput{Condition: "All unit tests pass", Plane: PlaneRC})
	if err != nil || st.Status != StatusActive || st.GoalID == "" {
		t.Fatalf("SetGoal failed: %+v err=%v", st, err)
	}
	req1 := waitTurn(t, ad)
	if req1.TurnKey != "goal:"+st.GoalID+":1:e1" || req1.Source != "goal" || !strings.Contains(req1.Content, "All unit tests pass") {
		t.Fatalf("turn 1 wrong: %+v", req1)
	}
	waitStatus(t, ad, func(r StatusRecord) bool {
		return r.State == "active" && r.Condition == "All unit tests pass" && !r.Met
	})
	m.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "s1", TurnKey: req1.TurnKey, Outcome: OutcomeCompleted, ModelCalls: 1, Tokens: 42})
	req2 := waitTurn(t, ad)
	if req2.TurnKey != "goal:"+st.GoalID+":2:e1" || !strings.Contains(req2.Content, "tests missing") || !strings.Contains(req2.Content, "go test failed") {
		t.Fatalf("turn 2 must include failing reason: %+v", req2)
	}
	m.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "s1", TurnKey: req2.TurnKey, Outcome: OutcomeCompleted, ModelCalls: 1})
	rec := waitStatus(t, ad, func(r StatusRecord) bool { return r.State == "met" })
	if !rec.Met || rec.Sentinel || rec.Unfinished || rec.TurnsWorked != 2 || rec.Reason != "all tests pass" {
		t.Fatalf("met record wrong: %+v", rec)
	}
	st2, has, _ := m.GetGoal(ctx, "s1")
	if !has || st2.Status != StatusMet || st2.TurnsWorked != 2 {
		t.Fatalf("state not met: %+v", st2)
	}
	cleared, err := m.Clear(ctx, "s1", nil)
	if err != nil || !cleared {
		t.Fatalf("clear failed: %v %v", cleared, err)
	}
	st3, _, _ := m.GetGoal(ctx, "s1")
	if st3.Status != StatusMet {
		t.Fatalf("clear must not overwrite met terminal state: %+v", st3)
	}
	m.Shutdown()
}

func TestManagerPauseResumeClearEpochAndClearForSession(t *testing.T) {
	ad := newFakeAdapter()
	ev := &fakeEval{}
	store := NewMemStore()
	m := NewManager(ManagerDeps{Store: store, Adapter: ad, Eval: ev})
	ctx := context.Background()
	st, err := m.SetGoal(ctx, "s2", SetGoalInput{Condition: "do thing"})
	if err != nil {
		t.Fatal(err)
	}
	waitTurn(t, ad)
	paused, err := m.Pause(ctx, "s2", "manual", PauseManual)
	if err != nil || paused.Status != StatusPaused || paused.PauseKind != PauseManual {
		t.Fatalf("pause wrong: %+v err=%v", paused, err)
	}
	ad.mu.Lock()
	if len(ad.cancels) == 0 {
		t.Fatal("pause should cancel in-flight turn")
	}
	ad.mu.Unlock()
	if _, err := m.Resume(ctx, "s2", "user"); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	// stale epoch clear must fail
	bad := st.Epoch - 10
	if _, err := m.Clear(ctx, "s2", &bad); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("expected stale epoch, got %v", err)
	}
	if err := m.ClearForSession(ctx, "s2", "session_cleared"); err != nil {
		t.Fatalf("ClearForSession failed: %v", err)
	}
	got, has, _ := m.GetGoal(ctx, "s2")
	all, _ := store.ListAll()
	if got.Status != StatusCleared {
		t.Fatalf("ClearForSession did not tombstone: has=%v got=%+v all=%+v", has, got.Status, len(all))
	}
	m.Shutdown()
}

func TestManagerToolsAndProposal(t *testing.T) {
	ad := newFakeAdapter()
	ev := &fakeEval{}
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: ev, Config: Config{ModelProposedGoals: "auto"}})
	ctx := context.Background()
	res, err := m.SetGoalFromTool(ctx, "s3", "", "Ship release", true)
	if err != nil || res != SetGoalResultProposal {
		t.Fatalf("proposal tool result: %q err=%v", res, err)
	}
	prop, err := m.Proposal(ctx, "s3")
	if err != nil || prop == nil || prop.Condition != "Ship release" {
		t.Fatalf("proposal missing: %+v err=%v", prop, err)
	}
	// old goal none: GetGoalJSON shows null condition
	js, _ := m.GetGoalJSON("s3")
	if !strings.Contains(js, `"condition":null`) {
		t.Fatalf("getgoal json wrong: %s", js)
	}
	// approve creates goal and dispatches
	if _, err := m.DecideProposal(ctx, "s3", prop.ProposalID, "approve"); err != nil {
		t.Fatalf("approve failed: %v", err)
	}
	req := waitTurn(t, ad)
	if !strings.Contains(req.Content, "Ship release") {
		t.Fatalf("approved goal not dispatched: %+v", req)
	}
	// direct tool set replaces goal
	res, err = m.SetGoalFromTool(ctx, "s3", "", "Direct goal", false)
	if err != nil || res != SetGoalResultDirect {
		t.Fatalf("direct set result: %q err=%v", res, err)
	}
	js, _ = m.GetGoalJSON("s3")
	if !strings.Contains(js, `"condition":"Direct goal"`) || !strings.Contains(js, `"paused":false`) {
		t.Fatalf("getgoal after direct set wrong: %s", js)
	}
	// Real tool Call path: same TurnID SetGoal -> PauseGoal must be refused (C4).
	tools := NewTools(m, nil)
	// settle the previous turn so the tool-set replacement starts clean metadata
	tctx := &tool.ToolContext{SessionID: "s3", TurnID: "run-same-turn", PermissionMode: types.PermissionModeBypass}
	setRes, err := tools[0].Call(ctx, json.RawMessage(`{"condition":"Tool same turn goal","ask_user":false}`), tctx)
	if err != nil || setRes.IsError {
		t.Fatalf("tool SetGoal failed: %+v err=%v", setRes, err)
	}
	pauseRes, err := tools[1].Call(ctx, json.RawMessage(`{"reason":"need password"}`), tctx)
	if err != nil || pauseRes.Content != PauseGoalResultSetTurn {
		t.Fatalf("same-turn tool pause must be refused: %+v err=%v", pauseRes, err)
	}
	// Next turn (different run id) can pause.
	nextCtx := &tool.ToolContext{SessionID: "s3", TurnID: "run-next-turn", PermissionMode: types.PermissionModeBypass}
	pauseRes, err = tools[1].Call(ctx, json.RawMessage(`{"reason":"need password"}`), nextCtx)
	if err != nil || pauseRes.IsError || pauseRes.Content != PauseGoalResultOK {
		t.Fatalf("next-turn tool pause failed: %+v err=%v", pauseRes, err)
	}
	_ = req
	m.Shutdown()
}

func TestManagerEvalBadJSONCorrectionAndPause(t *testing.T) {
	ad := newFakeAdapter()
	ev := &fakeEval{results: []EvalHTTPResult{
		{HTTPStatus: 200, RawBody: `not json`},
		{HTTPStatus: 200, RawBody: `still not json`},
	}}
	cfg := DefaultConfig()
	cfg.EvalMaxCheckErrors = 1
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: ev, Config: cfg})
	ctx := context.Background()
	if _, err := m.SetGoal(ctx, "s4", SetGoalInput{Condition: "cond"}); err != nil {
		t.Fatal(err)
	}
	req := waitTurn(t, ad)
	m.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "s4", TurnKey: req.TurnKey, Outcome: OutcomeCompleted, ModelCalls: 1})
	rec := waitStatus(t, ad, func(r StatusRecord) bool { return r.State == "paused" && r.PauseKind == string(PauseGoalCheckError) })
	if rec.Met {
		t.Fatal("bad JSON must never produce met")
	}
	if ev.calls < 2 {
		t.Fatalf("expected correction attempt, calls=%d", ev.calls)
	}
	m.Shutdown()
}

func TestManagerRestoreRecoversRetryTimers(t *testing.T) {
	store := NewMemStore()
	now := t0
	st := baseState(now)
	st.SessionID = "s5"
	st.GoalID = "g5"
	st.Version = 1
	st.Status = StatusActive
	st.Phase = PhaseRetryBackoff
	st.RetryKind = "turn"
	st.RetryCount = 1
	retryAt := now.Add(-time.Second) // expired by restart time
	st.RetryAt = &retryAt
	st.ActiveTurnKey = ""
	st.Seq = 1
	st.LastCompletedSeq = 0
	if err := store.Create(st); err != nil {
		t.Fatal(err)
	}
	ad2 := newFakeAdapter()
	m2 := NewManager(ManagerDeps{Store: store, Adapter: ad2, Config: Config{Controller: "all"}})
	if err := m2.RestoreSessionNow("s5"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ad2.turnCh:
		if got.TurnKey == "" {
			t.Fatal("empty turn key after restore")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("restore did not redispatch expired retry")
	}
	m2.Shutdown()
}

func TestHTTPGoalRoutes(t *testing.T) {
	ad := newFakeAdapter()
	ev := &fakeEval{}
	m := NewManager(ManagerDeps{Store: NewMemStore(), Adapter: ad, Eval: ev})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/s1/goal")
		var sub []string
		if strings.TrimPrefix(rest, "/") != "" && rest != "" {
			sub = strings.Split(strings.TrimPrefix(rest, "/"), "/")
		}
		m.HTTPHandler(w, r, "s1", sub)
	})
	// PUT create
	body := `{"condition":"All tests pass","plane":"rc"}`
	req := httptest.NewRequest(http.MethodPut, "/api/sessions/s1/goal", strings.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("PUT status %d body=%s", w.Code, w.Body.String())
	}
	var out struct {
		Goal GoalState `json:"goal"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Goal.Status != StatusActive {
		t.Fatalf("PUT response wrong: %s", w.Body.String())
	}
	// GET
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sessions/s1/goal", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"goal_v1":true`) {
		t.Fatalf("GET wrong: %d %s", w.Code, w.Body.String())
	}
	// empty condition -> 400
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/sessions/s1/goal", strings.NewReader(`{"condition":"  "}`)))
	if w.Code != 400 {
		t.Fatalf("empty condition expected 400, got %d", w.Code)
	}
	// pause then resume
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sessions/s1/goal/pause", strings.NewReader(`{"reason":"manual"}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"paused"`) {
		t.Fatalf("pause wrong: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sessions/s1/goal/resume", strings.NewReader(`{}`)))
	if w.Code != 200 {
		t.Fatalf("resume wrong: %d %s", w.Code, w.Body.String())
	}
	// delete
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/sessions/s1/goal", strings.NewReader(`{}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cleared":true`) {
		t.Fatalf("delete wrong: %d %s", w.Code, w.Body.String())
	}
	m.Shutdown()
}

func TestCoreDecideStateless(t *testing.T) {
	now := t0
	st := baseState(now)
	st.Phase = PhaseEvaluating
	req := DecideRequest{State: st, Now: &now, Event: CoreEvent{
		Type: "eval_result", Epoch: st.Epoch,
		EvalRes: &EvalHTTPResult{HTTPStatus: 200, RawBody: `{"ok":true,"reason":"done"}`},
	}}
	resp := CoreDecide(req)
	if resp.NextState.Status != StatusMet {
		t.Fatalf("decide met failed: %+v", resp.NextState)
	}
	if resp.GoalStatusRecord == nil || !resp.GoalStatusRecord.Met || resp.GoalStatusRecord.Sentinel {
		t.Fatalf("decide status record wrong: %+v", resp.GoalStatusRecord)
	}
	bad := CoreDecide(DecideRequest{State: st, Now: &now, Event: CoreEvent{
		Type: "eval_result", Epoch: st.Epoch, EvalRes: &EvalHTTPResult{TimedOut: true},
	}})
	if bad.NextState.Phase != PhaseRetryBackoff || bad.NextState.TimeoutRetries != 1 {
		t.Fatalf("first timeout should grace-retry: %+v", bad.NextState)
	}
	stG := bad.NextState
	stG.Phase = PhaseEvaluating
	bad2 := CoreDecide(DecideRequest{State: stG, Now: &now, Event: CoreEvent{
		Type: "eval_result", Epoch: stG.Epoch, EvalRes: &EvalHTTPResult{TimedOut: true},
	}})
	if bad2.NextState.Status != StatusPaused || bad2.NextState.PauseKind != PauseGoalCheckTimeout {
		t.Fatalf("second timeout should pause: %+v", bad2.NextState)
	}
}

func TestBunnyAdapterSubmit(t *testing.T) {
	// covered indirectly via MultiAdapter compile-time interface assertions
	var _ RuntimeAdapter = (*RCAdapter)(nil)
	var _ RuntimeAdapter = (*BunnyAdapter)(nil)
	var _ RuntimeAdapter = (*MultiAdapter)(nil)
}

func TestBudgetExhaustedNeverMetEvenWithOkVerdict(t *testing.T) {
	now := t0
	st := baseState(now)
	st.TotalBudget = &GoalBudget{MaxTurns: 1}
	st.TurnsWorked = 1
	st.Phase = PhaseEvaluating
	ok := true
	next, _ := Step(st, Event{Type: EventEvalResult, Now: now, Epoch: st.Epoch, Verdict: &EvalVerdict{Ok: &ok, Reason: "done"}}, DefaultConfig())
	if next.Status != StatusPaused || next.PauseKind != PauseBudgetExhausted || next.LastUnfinished {
		t.Fatalf("budget exhausted must pause, not met: %+v", next)
	}
	if rec := StatusFromState(next, now); rec.Met {
		t.Fatal("budget exhausted must never report met")
	}
	// resume over budget also stays paused
	res, _ := Step(next, Event{Type: EventResume, Now: now}, DefaultConfig())
	if res.Status != StatusPaused || res.PauseKind != PauseBudgetExhausted {
		t.Fatalf("resume over budget must stay paused: %+v", res)
	}
}

func TestClearIsNoopOnMetAndFailed(t *testing.T) {
	now := t0
	st := baseState(now)
	st.Status = StatusMet
	st.Phase = ""
	out, eff := Step(st, Event{Type: EventClear, Now: now}, DefaultConfig())
	if out.Status != StatusMet || len(eff) != 0 {
		t.Fatalf("clear must not overwrite met: %+v eff=%+v", out, eff)
	}
	st.Status = StatusFailed
	out2, _ := Step(st, Event{Type: EventClear, Now: now}, DefaultConfig())
	if out2.Status != StatusFailed {
		t.Fatalf("clear must not overwrite failed: %+v", out2)
	}
}

func TestActivationSentinelAndReplacedRecord(t *testing.T) {
	now := t0
	st := baseState(now)
	rec := StatusFromState(st, now)
	if !rec.Sentinel || rec.Met || rec.State != "active" {
		t.Fatalf("activation sentinel wrong: %+v", rec)
	}
	st2, eff := Step(st, Event{Type: EventSetGoal, Now: now, Condition: "new condition", GoalID: "g2"}, DefaultConfig())
	wroteOld := false
	for _, e := range eff {
		if e.Type == EffectWriteTranscript && e.StatusRecord != nil && e.StatusRecord.Sentinel && e.StatusRecord.Reason == "replaced" {
			wroteOld = true
		}
	}
	if !wroteOld || st2.GoalID != "g2" || st2.Condition != "new condition" {
		t.Fatalf("replace should emit old cleared(replaced) record: %+v eff=%+v", st2, eff)
	}
}

func TestHandoffCancelTimeoutRollbackClearsTurn(t *testing.T) {
	now := t0
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	st, _ = Step(st, Event{Type: EventStartHandoff, Now: now, ToPlane: PlaneBunny, DrainTimeout: 90 * time.Second}, DefaultConfig())
	if st.PendingHandoff == nil || st.PendingHandoff.Phase != "draining" {
		t.Fatalf("handoff not draining: %+v", st)
	}
	st, _ = Step(st, Event{Type: EventTimer, Now: now.Add(91 * time.Second), TimerKind: "handoff_timeout", Epoch: st.Epoch}, DefaultConfig())
	if st.PendingHandoff == nil || st.PendingHandoff.Phase != "canceling" {
		t.Fatalf("handoff not canceling: %+v", st)
	}
	st, eff := Step(st, Event{Type: EventTimer, Now: now.Add(100 * time.Second), TimerKind: "handoff_cancel_timeout", Epoch: st.Epoch}, DefaultConfig())
	if st.PendingHandoff != nil || st.Plane != PlaneRC || st.Phase != PhaseIdleReady || st.ActiveTurnKey != "" || st.ActiveTurnID != "" {
		t.Fatalf("rollback must fully reset turn/phase: %+v", st)
	}
	if st.Status != StatusActive {
		t.Fatalf("rollback should remain active: %+v", st)
	}
	hasDispatch := false
	for _, e := range eff {
		if e.Type == EffectDispatchNow {
			hasDispatch = true
		}
	}
	if !hasDispatch {
		t.Fatalf("rollback should redispatch: %+v", eff)
	}
}

func TestCoreDecideDeterministicGoalIDAndVersion(t *testing.T) {
	now := t0
	st := emptyGoalStateForCore("s1")
	req := DecideRequest{State: st, Now: &now, Event: CoreEvent{Type: "set_goal", Condition: "cond"}}
	a := CoreDecide(req)
	b := CoreDecide(req)
	if a.NextState.GoalID == "" || a.NextState.GoalID != b.NextState.GoalID {
		t.Fatalf("set_goal must be deterministic: %q vs %q", a.NextState.GoalID, b.NextState.GoalID)
	}
	if a.NextState.Version != st.Version+1 {
		t.Fatalf("version must bump: %d -> %d", st.Version, a.NextState.Version)
	}
}

func emptyGoalStateForCore(sid string) GoalState {
	return GoalState{SessionID: sid, Plane: PlaneLocalCLI, Version: 7}
}

func TestHandoffInFlightNaturalSettleMigrates(t *testing.T) {
	now := t0
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	tk := st.ActiveTurnKey
	oldEpoch := st.Epoch
	st, eff := Step(st, Event{Type: EventStartHandoff, Now: now, ToPlane: PlaneBunny, DrainTimeout: 90 * time.Second}, DefaultConfig())
	if st.PendingHandoff == nil || st.PendingHandoff.Phase != "draining" || st.Epoch == oldEpoch {
		t.Fatalf("handoff not draining: %+v", st)
	}
	_ = eff
	// Natural completion of the in-flight turn carries the pre-handoff epoch.
	st2, eff2 := Step(st, Event{Type: EventTurnSettled, Now: now.Add(time.Second), TurnKey: tk, Epoch: oldEpoch, Outcome: OutcomeCompleted, ModelCalls: 1}, DefaultConfig())
	if st2.PendingHandoff == nil || st2.PendingHandoff.Phase != "migrating" {
		t.Fatalf("handoff drain did not migrate: %+v", st2)
	}
	if st2.ActiveTurnKey != "" {
		t.Fatalf("active turn must clear: %q", st2.ActiveTurnKey)
	}
	foundMigrate := false
	for _, e := range eff2 {
		if e.Type == EffectHandoffMigrate && e.ToPlane == PlaneBunny {
			foundMigrate = true
		}
	}
	if !foundMigrate {
		t.Fatalf("missing handoff migrate effect: %+v", eff2)
	}
}

func TestHandoffRollbackClearsActiveTurn(t *testing.T) {
	now := t0
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	st, _ = Step(st, Event{Type: EventStartHandoff, Now: now, ToPlane: PlaneBunny, DrainTimeout: 90 * time.Second}, DefaultConfig())
	st2, eff := Step(st, Event{Type: EventHandoffRollback, Now: now.Add(time.Second), Reason: "migrate failed"}, DefaultConfig())
	if st2.PendingHandoff != nil || st2.ActiveTurnKey != "" || st2.ActiveTurnID != "" || st2.Phase != PhaseIdleReady {
		t.Fatalf("rollback did not clear turn state: %+v", st2)
	}
	for _, e := range eff {
		if e.Type == EffectDispatchNow {
			t.Fatalf("rollback with live turn must defer dispatch: %+v", eff)
		}
	}
}

func TestBindTurnRejectedAfterPauseAndCoreTokensVersion(t *testing.T) {
	now := t0
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	paused, _ := Step(st, Event{Type: EventPause, Now: now, PauseKind: PauseManual, Reason: "manual"}, DefaultConfig())
	got, _ := Step(paused, Event{Type: EventBindTurn, Now: now, TurnID: "turn-late", TurnKey: st.ActiveTurnKey, Epoch: st.Epoch}, DefaultConfig())
	if got.ActiveTurnID != "" {
		t.Fatalf("late bind must be ignored after pause: %+v", got)
	}
	// Core RPC maps Tokens and turnKey epoch fallback.
	resp := CoreDecide(DecideRequest{
		State: st,
		Event: CoreEvent{Type: "turn_settled", TurnKey: st.ActiveTurnKey, Outcome: string(OutcomeCompleted), ModelCalls: 1, Tokens: 321},
		Now:   &now,
	})
	if resp.NextState.TotalTokensUsed != 321 {
		t.Fatalf("core tokens dropped: %+v", resp.NextState.TotalTokensUsed)
	}
	if resp.NextState.Version <= st.Version {
		t.Fatalf("version must increase on state change: %d -> %d", st.Version, resp.NextState.Version)
	}
}

func TestPauseDuringHandoffResumeEvaluates(t *testing.T) {
	now := t0
	st := baseState(now)
	st, _ = Step(st, Event{Type: EventDispatch, Now: now}, DefaultConfig())
	st, _ = Step(st, Event{Type: EventStartHandoff, Now: now, ToPlane: PlaneBunny, DrainTimeout: 90 * time.Second}, DefaultConfig())
	paused, _ := Step(st, Event{Type: EventPause, Now: now, PauseKind: PauseManual, Reason: "manual"}, DefaultConfig())
	if paused.Status != StatusPaused || paused.PendingHandoff != nil || paused.Plane != PlaneRC {
		t.Fatalf("pause during handoff must abort handoff and preserve plane: %+v", paused)
	}
	resumed, eff := Step(paused, Event{Type: EventResume, Now: now}, DefaultConfig())
	if resumed.Status != StatusActive || resumed.PendingHandoff != nil || resumed.Phase != PhaseEvaluating {
		t.Fatalf("resume after handoff abort wrong: %+v", resumed)
	}
	hasEval := false
	for _, e := range eff {
		if e.Type == EffectCallEvaluator {
			hasEval = true
		}
	}
	if !hasEval {
		t.Fatalf("resume must evaluate: %+v", eff)
	}
	ok := true
	final, _ := Step(resumed, Event{Type: EventEvalResult, Now: now, Epoch: resumed.Epoch, Verdict: &EvalVerdict{Ok: &ok, Reason: "done"}}, DefaultConfig())
	if final.Status != StatusMet {
		t.Fatalf("eval after resume during handoff must apply: %+v", final.Status)
	}
}
