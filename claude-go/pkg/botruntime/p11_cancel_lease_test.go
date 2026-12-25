package botruntime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/termreason"
)

type recordedCancel struct {
	sessionID string
	runID     string
	reason    string
	source    string
}

type cancelRecordingExec struct {
	*fakeExecutor
	mu          sync.Mutex
	cancelCalls []recordedCancel
	cancelFn    func(ctx context.Context, sessionID, runID, reason, source string) error
}

func (c *cancelRecordingExec) CancelRun(ctx context.Context, sessionID, runID, reason, source string) error {
	c.mu.Lock()
	c.cancelCalls = append(c.cancelCalls, recordedCancel{sessionID: sessionID, runID: runID, reason: reason, source: source})
	fn := c.cancelFn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, sessionID, runID, reason, source)
	}
	return nil
}

func (c *cancelRecordingExec) cancels() []recordedCancel {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]recordedCancel(nil), c.cancelCalls...)
}

func newCancelRT(t *testing.T, exec *cancelRecordingExec, grace time.Duration) (*Runtime, *botstore.Store) {
	t.Helper()
	st := openTestStore(t)
	rt, err := New(st, exec, Config{Cwd: t.TempDir(), MaxConcurrentRuns: 2, MaxTurnSlots: 2})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	rt.cancelGracePeriod = grace
	t.Cleanup(func() { _ = rt.Close() })
	return rt, st
}

func seedRunningRun(t *testing.T, st *botstore.Store, uid, runID, sessionID string) {
	t.Helper()
	now := nowStr()
	r := &botcontract.Run{
		ID: runID, UserID: uid, SubjectKey: "subj_p11", SessionID: sessionID,
		State: botcontract.RunStateRunning, Prompt: "p11", CreatedAt: now, UpdatedAt: now,
		StartedAt: now, LeaseUntil: time.Now().UTC().Add(runLeaseDuration).Format(time.RFC3339Nano), FenceToken: 1,
	}
	if err := st.CreateRun(context.Background(), uid, r); err != nil {
		t.Fatalf("CreateRun %s: %v", runID, err)
	}
}

func TestPollAndWaitCancelInsteadOfBareSQLCAS(t *testing.T) {
	ctx := context.Background()
	uid := "u_p11"

	t.Run("pollRunUntilTerminal converges via CancelRun to cancelled", func(t *testing.T) {
		exec := &cancelRecordingExec{fakeExecutor: newFakeExecutor()}
		rt, st := newCancelRT(t, exec, 300*time.Millisecond)
		seedRunningRun(t, st, uid, "run_c1", "sess_c1")
		exec.cancelFn = func(_ context.Context, _, runID, reason, source string) error {
			// 模拟远端/owner 收到取消后自行把 run 写成 cancelled（而非 failed）。
			_, err := st.UpdateRunState(context.Background(), uid, runID, botcontract.RunStateRunning, botcontract.RunStateCancelled, "", "remote cancelled")
			return err
		}
		wctx, wcancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer wcancel()
		cur, timedOut := rt.pollRunUntilTerminal(wctx, uid, "run_c1", 1)
		if !timedOut {
			t.Fatal("expected timedOut=true")
		}
		if cur == nil || cur.State != botcontract.RunStateCancelled {
			t.Fatalf("expected cancelled run, got %+v", cur)
		}
		calls := exec.cancels()
		if len(calls) == 0 {
			t.Fatal("CancelRun not called")
		}
		if calls[0].reason != string(termreason.TurnTimeout) || calls[0].source != "schedule" {
			t.Fatalf("CancelRun reason/source = %q/%q, want turn_timeout/schedule", calls[0].reason, calls[0].source)
		}
		if calls[0].sessionID != "sess_c1" {
			t.Fatalf("CancelRun sessionID = %q, want sess_c1", calls[0].sessionID)
		}
	})

	t.Run("pollRunUntilTerminal grace expiry leaves DB running (never bare CAS failed)", func(t *testing.T) {
		exec := &cancelRecordingExec{fakeExecutor: newFakeExecutor()}
		rt, st := newCancelRT(t, exec, 150*time.Millisecond)
		seedRunningRun(t, st, uid, "run_c2", "sess_c2")
		exec.cancelFn = func(context.Context, string, string, string, string) error {
			return errors.New("remote unreachable")
		}
		wctx, wcancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer wcancel()
		cur, timedOut := rt.pollRunUntilTerminal(wctx, uid, "run_c2", 1)
		if !timedOut || cur == nil {
			t.Fatalf("expected timedOut and non-nil snapshot, got %v %+v", timedOut, cur)
		}
		got, err := st.GetRun(ctx, uid, "run_c2")
		if err != nil || got.State != botcontract.RunStateRunning {
			t.Fatalf("DB run state must stay running after grace expiry, got %+v err=%v", got, err)
		}
		if cur.State != botcontract.RunStateRunning {
			t.Fatalf("returned snapshot must reflect DB running state, got %s", cur.State)
		}
	})

	t.Run("drain vs user vs bare cancel distinct cancelEndInfo and no legacy generic message", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			cause     error
			wantCode  string
			wantSrc   string
			wantInMsg string
		}{
			{"drain", &termreason.Cause{Code: termreason.ShutdownDrain, Source: "drain_handler"}, "shutdown_drain", "drain_handler", "shutdown_drain"},
			{"user", &termreason.Cause{Code: termreason.UserCancel, Source: "webapp"}, "user_cancel", "webapp", "user_cancel"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				exec := &cancelRecordingExec{fakeExecutor: newFakeExecutor()}
				rt, st := newCancelRT(t, exec, 60*time.Millisecond)
				runID := "run_" + tc.name
				seedRunningRun(t, st, uid, runID, "sess_"+tc.name)
				wctx, wcancel := context.WithCancelCause(context.Background())
				wcancel(tc.cause)
				cur, timedOut := rt.pollRunUntilTerminal(wctx, uid, runID, 10)
				wcancel(nil)
				if !timedOut || cur == nil {
					t.Fatal("expected timedOut and cur")
				}
				if cur.CancelReason != tc.wantCode || cur.CancelSource != tc.wantSrc {
					t.Fatalf("cancel fields = %q/%q, want %s/%s", cur.CancelReason, cur.CancelSource, tc.wantCode, tc.wantSrc)
				}
				if !strings.Contains(cur.Error, tc.wantInMsg) || strings.Contains(cur.Error, "定时执行上下文已取消") {
					t.Fatalf("cancel msg wrong: %q", cur.Error)
				}
				calls := exec.cancels()
				if len(calls) == 0 || calls[0].reason != tc.wantCode {
					t.Fatalf("CancelRun calls = %+v, want reason %s", calls, tc.wantCode)
				}
				got, _ := st.GetRun(ctx, uid, runID)
				if got.State != botcontract.RunStateRunning {
					t.Fatalf("DB state must stay running, got %s", got.State)
				}
			})
		}

		// 裸 cancel（无自定义 cause）→ parent_cancel，不冒充 user_cancel/drain。
		exec := &cancelRecordingExec{fakeExecutor: newFakeExecutor()}
		rt, st := newCancelRT(t, exec, 50*time.Millisecond)
		seedRunningRun(t, st, uid, "run_bare", "sess_bare")
		bare, bareCancel := context.WithCancel(context.Background())
		bareCancel()
		cur, _ := rt.pollRunUntilTerminal(bare, uid, "run_bare", 10)
		if cur == nil || cur.CancelReason != string(termreason.ParentCancel) || strings.Contains(cur.Error, "定时执行上下文已取消") {
			t.Fatalf("bare cancel info wrong: %+v", cur)
		}

		// 超时文案保持 timeout 描述。
		toCtx, toCancel := context.WithTimeout(context.Background(), time.Millisecond)
		defer toCancel()
		<-toCtx.Done()
		cr, cs, msg := cancelEndInfo(toCtx, 10, "schedule")
		if cr != string(termreason.TurnTimeout) || cs != "schedule" || !strings.Contains(msg, "10") {
			t.Fatalf("timeout cancelEndInfo = %q/%q/%q", cr, cs, msg)
		}
	})

	t.Run("waitRunTerminal never CAS failed and reports drain accurately", func(t *testing.T) {
		exec := &cancelRecordingExec{fakeExecutor: newFakeExecutor()}
		rt, st := newCancelRT(t, exec, 60*time.Millisecond)
		seedRunningRun(t, st, uid, "run_wait_drain", "sess_wait_drain")
		wctx, wcancel := context.WithCancelCause(context.Background())
		wcancel(&termreason.Cause{Code: termreason.ShutdownDrain, Source: "drain_handler"})
		out := rt.waitRunTerminal(wctx, uid, "run_wait_drain", 10, time.Now())
		wcancel(nil)
		if out["ok"] != false {
			t.Fatalf("expected ok=false, got %v", out["ok"])
		}
		errStr, _ := out["error"].(string)
		if !strings.Contains(errStr, "shutdown_drain") || strings.Contains(errStr, "调用已取消") {
			t.Fatalf("waitRunTerminal error text wrong: %q", errStr)
		}
		got, _ := st.GetRun(ctx, uid, "run_wait_drain")
		if got.State != botcontract.RunStateRunning {
			t.Fatalf("DB state must remain running, got %s", got.State)
		}
	})

	t.Run("requestCancelRun terminal-first protection does not cancel completed run", func(t *testing.T) {
		exec := &cancelRecordingExec{fakeExecutor: newFakeExecutor()}
		rt, st := newCancelRT(t, exec, 100*time.Millisecond)
		rt.noteUser(uid)
		seedRunningRun(t, st, uid, "run_done", "sess_done")
		_, _ = st.UpdateRunState(ctx, uid, "run_done", botcontract.RunStateRunning, botcontract.RunStateCompleted, "ok", "")
		if err := rt.requestCancelRun("run_done", "user_cancel", "user"); err != nil {
			t.Fatalf("requestCancelRun: %v", err)
		}
		if calls := exec.cancels(); len(calls) != 0 {
			t.Fatalf("must not call remote CancelRun for already completed run: %+v", calls)
		}
		got, _ := st.GetRun(ctx, uid, "run_done")
		if got.State != botcontract.RunStateCompleted {
			t.Fatalf("completed run mutated: %s", got.State)
		}
	})
}

func TestClassifyRunErrorWithReasonAndLegacyCompatibility(t *testing.T) {
	fe := newFakeExecutor() // 不支持 RunStateReader 恢复（LookupRun 恒 false）

	t.Run("legacy flag off preserves classifyRunError triple", func(t *testing.T) {
		t.Setenv("CANCEL_REASON_V1", "false")
		cases := []error{
			termreason.NewReasonError(termreason.UserCancel, "user", "user cancelled", nil),
			context.DeadlineExceeded,
			context.Canceled,
			errors.New("max_turns_exhausted: 40"),
			errors.New("business validation failed"),
		}
		for _, err := range cases {
			ls, lr, le := classifyRunError(err, fe, "s1", "h1")
			s, r, e, reason, src := classifyRunErrorWithReason(context.Background(), err, fe, "s1", "h1")
			if s != ls || r != lr || e != le || reason != "" || src != "" {
				t.Fatalf("legacy mismatch for %v: (%q,%q,%q,%q,%q) vs legacy (%q,%q,%q)", err, s, r, e, reason, src, ls, lr, le)
			}
		}
		// 保持 classifyRunError 原三返回值签名可赋值。
		var fn func(error, sessionapi.SessionExecutor, string, string) (string, string, string) = classifyRunError
		_ = fn
	})

	t.Run("flag on typed reasons, RunCancelledError, strict status map and NULL boundary", func(t *testing.T) {
		t.Setenv("CANCEL_REASON_V1", "true")
		t.Setenv("CANCEL_REASON_STRICT_STATUS_MAP", "false")

		s, _, _, reason, src := classifyRunErrorWithReason(context.Background(),
			termreason.NewReasonError(termreason.UserCancel, "webapp", "cancelled by user", nil), fe, "s1", "h1")
		if s != botcontract.RunStateCancelled || reason != "user_cancel" || src != "webapp" {
			t.Fatalf("user_cancel -> state=%q reason=%q src=%q", s, reason, src)
		}

		s, _, _, reason, src = classifyRunErrorWithReason(context.Background(),
			termreason.NewReasonError(termreason.MaxTurns, "", "max_turns: 40", nil), fe, "s1", "h1")
		if s != botcontract.RunStateFailed || reason != "max_turns" || src != "engine" {
			t.Fatalf("max_turns -> state=%q reason=%q src=%q", s, reason, src)
		}

		rcErr := &sessionapi.RunCancelledError{ReasonError: termreason.NewReasonError(termreason.UserCancel, "webapp_session", "cancelled", nil)}
		if !errors.Is(rcErr, sessionapi.ErrRunCancelled) {
			t.Fatal("RunCancelledError must satisfy errors.Is ErrRunCancelled")
		}
		s, _, _, reason, src = classifyRunErrorWithReason(context.Background(), rcErr, fe, "s1", "h1")
		if s != botcontract.RunStateCancelled || reason != "user_cancel" || src != "webapp_session" {
			t.Fatalf("RunCancelledError -> state=%q reason=%q src=%q", s, reason, src)
		}

		// turn_timeout：兼容期状态为 cancelled 但 reason='turn_timeout'；严格映射开启后为 failed。
		s, _, _, reason, _ = classifyRunErrorWithReason(context.Background(), context.DeadlineExceeded, fe, "s1", "h1")
		if s != botcontract.RunStateCancelled || reason != "turn_timeout" {
			t.Fatalf("turn_timeout non-strict -> state=%q reason=%q", s, reason)
		}
		t.Setenv("CANCEL_REASON_STRICT_STATUS_MAP", "true")
		s, _, _, reason, _ = classifyRunErrorWithReason(context.Background(), context.DeadlineExceeded, fe, "s1", "h1")
		if s != botcontract.RunStateFailed || reason != "turn_timeout" {
			t.Fatalf("turn_timeout strict -> state=%q reason=%q", s, reason)
		}
		t.Setenv("CANCEL_REASON_STRICT_STATUS_MAP", "false")

		// ctx cause 优先于返回的错误文本。
		cctx, ccancel := context.WithCancelCause(context.Background())
		ccancel(&termreason.Cause{Code: termreason.ShutdownDrain, Source: "drain_handler"})
		s, _, _, reason, src = classifyRunErrorWithReason(cctx, context.Canceled, fe, "s1", "h1")
		ccancel(nil)
		if s != botcontract.RunStateCancelled || reason != "shutdown_drain" || src != "drain_handler" {
			t.Fatalf("drain ctx -> state=%q reason=%q src=%q", s, reason, src)
		}

		// 普通业务错误（即使文本含 503/stream）reason/source 必须为空。
		for _, msg := range []string{"business validation failed", "订单 503 校验失败，stream 参数非法"} {
			s, _, _, reason, src := classifyRunErrorWithReason(context.Background(), errors.New(msg), fe, "s1", "h1")
			if s != botcontract.RunStateFailed || reason != "" || src != "" {
				t.Fatalf("business error %q got state=%q reason=%q src=%q, want failed + empty reason/source", msg, s, reason, src)
			}
		}

		// 网络异常且未查到确定终态 → ambiguous，不贴 reason/source。
		s, _, _, reason, src = classifyRunErrorWithReason(context.Background(),
			errors.New("dial tcp 127.0.0.1:1: connect: connection refused"), fe, "s1", "h1")
		if s != botcontract.RunStateAmbiguous || reason != "" || src != "" {
			t.Fatalf("ambiguous network -> state=%q reason=%q src=%q", s, reason, src)
		}

		// TimeoutCause 直接作为错误返回（外层 ctx 未到期）→ turn_timeout。
		s, _, _, reason, _ = classifyRunErrorWithReason(context.Background(),
			&budget.TimeoutCause{Kind: budget.TimeoutKindTurn, LimitSec: 120, Source: "api_request"}, fe, "s1", "h1")
		if reason != "turn_timeout" || (s != botcontract.RunStateCancelled && s != botcontract.RunStateFailed) {
			t.Fatalf("TimeoutCause err -> state=%q reason=%q", s, reason)
		}
	})

	t.Run("worker turn persists cancel_reason on timeout and completed clears it", func(t *testing.T) {
		t.Setenv("CANCEL_REASON_V1", "true")
		t.Setenv("CANCEL_REASON_STRICT_STATUS_MAP", "false")

		exec := newFakeExecutor()
		st := openTestStore(t)
		rt, err := New(st, exec, Config{Cwd: t.TempDir(), MaxConcurrentRuns: 2, MaxTurnSlots: 2})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		rt.turnTimeout = 100 * time.Millisecond
		uid := "u_wt"
		exec.setHook(func(ctx context.Context, _, _, _ string) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})

		run, _, err := rt.Dispatch(context.Background(), uid, botcontract.DispatchRequest{
			SubjectKey: "subj_p11_to", Prompt: "timeout me", // 非 native executorType，使 turnTimeout 取 r.turnTimeout
		})
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		waitCond(t, 3*time.Second, "turn timeout run terminal", func() bool {
			cur, gerr := st.GetRun(context.Background(), uid, run.ID)
			return gerr == nil && cur != nil && cur.State != botcontract.RunStateRunning && cur.State != botcontract.RunStateQueued
		})
		cur, _ := st.GetRun(context.Background(), uid, run.ID)
		if cur.State != botcontract.RunStateCancelled || cur.CancelReason != string(termreason.TurnTimeout) || cur.CancelSource == "" {
			t.Fatalf("timeout persisted wrong: state=%s reason=%q source=%q err=%q", cur.State, cur.CancelReason, cur.CancelSource, cur.Error)
		}

		// strict=true 时同一超时应落 failed + turn_timeout。
		t.Setenv("CANCEL_REASON_STRICT_STATUS_MAP", "true")
		run2, _, err := rt.Dispatch(context.Background(), uid, botcontract.DispatchRequest{
			SubjectKey: "subj_p11_to_strict", Prompt: "timeout me strict",
		})
		if err != nil {
			t.Fatalf("Dispatch 2: %v", err)
		}
		waitCond(t, 3*time.Second, "strict timeout run terminal", func() bool {
			c, gerr := st.GetRun(context.Background(), uid, run2.ID)
			return gerr == nil && c != nil && (c.State == botcontract.RunStateFailed || c.State == botcontract.RunStateCancelled)
		})
		cur2, _ := st.GetRun(context.Background(), uid, run2.ID)
		if cur2.State != botcontract.RunStateFailed || cur2.CancelReason != string(termreason.TurnTimeout) {
			t.Fatalf("strict timeout persisted wrong: state=%s reason=%q", cur2.State, cur2.CancelReason)
		}
		t.Setenv("CANCEL_REASON_STRICT_STATUS_MAP", "false")

		// completed 强制清空 cancel_reason/source（模拟中途写过原因、最终成功的 run）。
		exec.setHook(func(_ context.Context, _, _, _ string) (string, error) {
			return "all done", nil
		})
		run3, _, err := rt.Dispatch(context.Background(), uid, botcontract.DispatchRequest{
			SubjectKey: "subj_p11_ok", Prompt: "complete me",
		})
		if err != nil {
			t.Fatalf("Dispatch 3: %v", err)
		}
		reason, src := "turn_timeout", "botruntime"
		_, _ = st.UpdateRun(context.Background(), uid, run3.ID, botcontract.RunPatch{CancelReason: &reason, CancelSource: &src})
		waitCond(t, 3*time.Second, "completed run", func() bool {
			c, gerr := st.GetRun(context.Background(), uid, run3.ID)
			return gerr == nil && c != nil && c.State == botcontract.RunStateCompleted
		})
		cur3, _ := st.GetRun(context.Background(), uid, run3.ID)
		if cur3.CancelReason != "" || cur3.CancelSource != "" {
			t.Fatalf("completed run must clear cancel_reason/source, got %q/%q", cur3.CancelReason, cur3.CancelSource)
		}
	})
}

func TestTouchRunLeaseAtomicAndPeriodicRenewalNoClobber(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rt, err := New(st, newFakeExecutor(), Config{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	rt.leaseRenewInterval = 25 * time.Millisecond

	uid := "u_lease"
	initialLease := time.Now().UTC().Add(2 * time.Minute).Format(time.RFC3339Nano)
	now := nowStr()
	r := &botcontract.Run{
		ID: "run_lease_1", UserID: uid, SubjectKey: "subj_lease", SessionID: "sess_lease",
		State: botcontract.RunStateRunning, CreatedAt: now, UpdatedAt: now, StartedAt: now, LeaseUntil: initialLease,
	}
	if err := st.CreateRun(ctx, uid, r); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// 并发写 ResultCard 的同时周期续期 lease；原子 TouchRunLease 绝不能把 ResultCard 覆写回 nil。
	stopWriter := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-stopWriter:
				return
			default:
			}
			card := &botcontract.ResultCard{Summary: "card summary", ReportMarkdown: "# report body"}
			_, _ = st.UpdateRun(context.Background(), uid, r.ID, botcontract.RunPatch{ResultCard: card})
			time.Sleep(5 * time.Millisecond)
		}
	}()

	stop := rt.startLeaseRenewal(uid, r.ID)
	time.Sleep(160 * time.Millisecond)
	stop()

	close(stopWriter)
	<-writerDone

	got, err := st.GetRun(ctx, uid, r.ID)
	if err != nil || got == nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.ResultCard == nil || got.ResultCard.Summary != "card summary" {
		t.Fatalf("ResultCard clobbered by lease renewal: %+v", got.ResultCard)
	}
	until, perr := time.Parse(time.RFC3339Nano, got.LeaseUntil)
	if perr != nil || time.Until(until) < 8*time.Minute {
		t.Fatalf("LeaseUntil not extended to ~10min: %q (until=%v err=%v)", got.LeaseUntil, until, perr)
	}

	// stop 幂等，且 stop 返回后不再有任何续期写库（goroutine 无泄漏）。
	stop()
	l1 := got.LeaseUntil
	time.Sleep(120 * time.Millisecond)
	got2, _ := st.GetRun(ctx, uid, r.ID)
	if got2.LeaseUntil != l1 {
		t.Fatalf("LeaseUntil changed after stop(): before=%s after=%s", l1, got2.LeaseUntil)
	}

	// Runtime.Stop() 通过 bgCtx 终止续期 goroutine。
	seedRunningRun(t, st, uid, "run_lease_2", "sess_lease2")
	_ = rt.startLeaseRenewal(uid, "run_lease_2") // 故意不调返回的 stop，仅靠 r.Stop() 触发 bgCtx.Done()
	time.Sleep(60 * time.Millisecond)
	rt.Stop()
	lBefore := getRunLeaseUntil(t, st, uid, "run_lease_2")
	time.Sleep(120 * time.Millisecond)
	lAfter := getRunLeaseUntil(t, st, uid, "run_lease_2")
	if lBefore != lAfter {
		t.Fatalf("lease renewal still running after Runtime.Stop: before=%s after=%s", lBefore, lAfter)
	}
}

func getRunLeaseUntil(t *testing.T, st *botstore.Store, uid, runID string) string {
	t.Helper()
	r, err := st.GetRun(context.Background(), uid, runID)
	if err != nil || r == nil {
		t.Fatalf("GetRun %s: %v", runID, err)
	}
	return r.LeaseUntil
}
