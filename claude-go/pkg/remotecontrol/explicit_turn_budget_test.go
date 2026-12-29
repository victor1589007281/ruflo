package remotecontrol

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/termreason"
)

func TestExplicitTurnBudgetHTTPValidationAndFlagOffStorage(t *testing.T) {
	invalidEB := []map[string]any{
		{"maxTurns": -1},
		{"runMaxTokens": -2},
		{"wallTimeoutSec": -3},
	}
	for _, flagOn := range []bool{false, true} {
		t.Run(map[bool]string{false: "flag_off", true: "flag_on"}[flagOn], func(t *testing.T) {
			r3SetFlags(t, flagOn, false, false)
			sid := "explicit_http_" + map[bool]string{false: "off", true: "on"}[flagOn]
			m := wp5NewCustomManager(t, t.TempDir(), wp5Secret, nil, nil, nil)
			wp5DoReq(m, "POST", sid, []string{"config"}, wp5Secret, nil, map[string]any{"maxTurns": 50})
			e, ok := m.getLoadedEntry(sid)
			if !ok {
				t.Fatal("session entry not loaded")
			}
			tc := e.te.(*TurnController)

			gate := make(chan struct{})
			defer func() {
				select {
				case <-gate:
				default:
					close(gate)
				}
			}()
			r := newWP3StubRunner()
			r.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
				if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
					fn("run-" + item.ItemID)
				}
				if item.Text == "blocker" {
					<-gate
				}
				return TurnRunResult{Status: "completed", Reply: "ok", NumTurns: 1}, nil
			})
			tc.SetRunnerForTest(r)

			for _, eb := range invalidEB {
				rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "bad", "explicitBudget": eb})
				if rec.Code != http.StatusBadRequest || wp5JSONBody(t, rec)["code"] != "invalid_input" {
					t.Fatalf("flag=%v invalid explicitBudget %v on /messages: got %d %s", flagOn, eb, rec.Code, rec.Body.String())
				}
				recI := wp5DoReq(m, "POST", sid, []string{"interrupt"}, wp5Secret, nil, map[string]any{"mode": "stop", "explicitBudget": eb})
				if recI.Code != http.StatusBadRequest || wp5JSONBody(t, recI)["code"] != "invalid_input" {
					t.Fatalf("flag=%v invalid explicitBudget %v on /interrupt: got %d %s", flagOn, eb, recI.Code, recI.Body.String())
				}
			}

			// 启动一个交互 blocker 占住泵，保证后续入队项保持 queued 可观测。
			if rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "blocker", "source": "interactive"}); rec.Code != http.StatusAccepted {
				t.Fatalf("blocker status=%d %s", rec.Code, rec.Body.String())
			}
			wp5WaitFor(t, 3*time.Second, "blocker running", func() bool { return tc.Snapshot().Busy })

			// flag OFF 下合法 explicitBudget 依然落 OutboxItem.ExplicitBudget，而 legacy budget 不写入 OutboxItem.Budget。
			validB := r3BudgetMap(r3BoundedBudget(budget.SourceAPIRequest, 9, -1, -1))
			recOK := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{
				"text":           "sched-with-eb",
				"source":         "schedule",
				"budget":         validB,
				"explicitBudget": map[string]any{"maxTurnsUnlimited": true, "unlimitedRunTokens": true},
			})
			if recOK.Code != http.StatusAccepted {
				t.Fatalf("flag=%v valid explicitBudget should be accepted flag off too: %d %s", flagOn, recOK.Code, recOK.Body.String())
			}
			found := false
			for _, it := range tc.Snapshot().Outbox {
				if it.Text == "sched-with-eb" {
					found = true
					if it.ExplicitBudget == nil || !it.ExplicitBudget.MaxTurnsUnlimited || !it.ExplicitBudget.UnlimitedRunTokens {
						t.Fatalf("item ExplicitBudget not stored: %+v", it.ExplicitBudget)
					}
					if it.Source != "schedule" {
						t.Fatalf("item Source = %q, want schedule", it.Source)
					}
					if !flagOn && it.Budget != nil {
						t.Fatalf("flag off item Budget must be nil, got %+v", it.Budget)
					}
				}
			}
			if !found {
				t.Fatal("queued item sched-with-eb not found in outbox")
			}

			// interrupt-and-send 在 idle 或 running 下携带 explicitBudget：先用 idle 会话验证透传。
			sid2 := sid + "_idle"
			wp5DoReq(m, "POST", sid2, []string{"config"}, wp5Secret, nil, map[string]any{"maxTurns": 50})
			e2, _ := m.getLoadedEntry(sid2)
			tc2 := e2.te.(*TurnController)
			gate2 := make(chan struct{})
			r2 := newWP3StubRunner()
			r2.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
				if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
					fn("run-" + item.ItemID)
				}
				<-gate2
				return TurnRunResult{Status: "completed", NumTurns: 1}, nil
			})
			tc2.SetRunnerForTest(r2)
			recInt := wp5DoReq(m, "POST", sid2, []string{"interrupt"}, wp5Secret, nil, map[string]any{
				"mode":           "interrupt-and-send",
				"text":           "from-interrupt",
				"turnKey":        "tk-int-eb",
				"explicitBudget": map[string]any{"maxTurns": 11},
			})
			if recInt.Code != http.StatusOK {
				t.Fatalf("idle interrupt-and-send expected 200, got %d %s", recInt.Code, recInt.Body.String())
			}
			wp5WaitFor(t, 3*time.Second, "interrupt-and-send item started", func() bool {
				r2.mu.Lock()
				defer r2.mu.Unlock()
				return len(r2.ranItems) >= 1
			})
			r2.mu.Lock()
			gotItem := r2.ranItems[0]
			r2.mu.Unlock()
			close(gate2)
			if gotItem.ExplicitBudget == nil || gotItem.ExplicitBudget.MaxTurns != 11 {
				t.Fatalf("interrupt-and-send item ExplicitBudget not propagated: %+v", gotItem)
			}
		})
	}
}

func TestExplicitTurnBudgetNativeRunnerFlagOff(t *testing.T) {
	r3SetFlags(t, false, false, false)
	stOK := &r3StreamerOK{}
	nr := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "explicit_native_flag_off", Logf: func(string, ...any) {}}, SessionConfig{MaxTurns: 50, MaxTokens: 9000}, stOK)

	// 1) ExplicitBudget unlimited maxTurns：flag OFF 也传 MaxTurnsOverride=0。
	res, err := nr.RunTurn(context.Background(), OutboxItem{
		TurnID: "eb-1", Text: "hi",
		ExplicitBudget: &ExplicitTurnBudget{MaxTurnsUnlimited: true, UnlimitedRunTokens: true},
	})
	if err != nil || res.Status != "completed" {
		t.Fatalf("RunTurn eb-1: status=%s err=%v errText=%s", res.Status, err, res.ErrText)
	}
	stOK.mu.Lock()
	ov1 := stOK.ov
	stOK.mu.Unlock()
	if ov1.MaxTurnsOverride == nil || *ov1.MaxTurnsOverride != 0 {
		t.Fatalf("MaxTurnsUnlimited flag off should give MaxTurnsOverride=0: %+v", ov1)
	}
	if ov1.MaxTokens != 0 {
		t.Fatalf("ExplicitBudget must not overwrite single-request MaxTokens output cap: %+v", ov1)
	}

	// 2) ExplicitBudget MaxTurns=7 覆盖 cfg.MaxTurns=50。
	res, err = nr.RunTurn(context.Background(), OutboxItem{
		TurnID: "eb-2", Text: "hi",
		ExplicitBudget: &ExplicitTurnBudget{MaxTurns: 7},
	})
	if err != nil || res.Status != "completed" {
		t.Fatalf("RunTurn eb-2: %+v err=%v", res, err)
	}
	stOK.mu.Lock()
	ov2 := stOK.ov
	stOK.mu.Unlock()
	if ov2.MaxTurnsOverride == nil || *ov2.MaxTurnsOverride != 7 || ov2.MaxTurns != 7 {
		t.Fatalf("ExplicitBudget maxTurns=7 should override cfg.MaxTurns=50: %+v", ov2)
	}

	// 3) 下一项不带 ExplicitBudget：恢复 cfg.MaxTurns=50，绝不残留上一项的 7 或 0（无 /rc/config 调用）。
	res, err = nr.RunTurn(context.Background(), OutboxItem{TurnID: "eb-3", Text: "hi"})
	if err != nil || res.Status != "completed" {
		t.Fatalf("RunTurn eb-3: %+v err=%v", res, err)
	}
	stOK.mu.Lock()
	ov3 := stOK.ov
	stOK.mu.Unlock()
	if ov3.MaxTurns != 50 {
		t.Fatalf("next item without ExplicitBudget must fall back to cfg.MaxTurns=50, got %+v", ov3)
	}
	nr.mu.Lock()
	cfgTurns := nr.cfg.MaxTurns
	nr.mu.Unlock()
	if cfgTurns != 50 {
		t.Fatalf("ExplicitBudget mutated session config MaxTurns: %d", cfgTurns)
	}
}

func TestExplicitTurnBudgetTokenGateClearAndRestoreFlagOff(t *testing.T) {
	eng := &engine.QueryEngine{}
	restoreOuter, probeOuter := installNativeRunBudget(eng, 5000)
	defer restoreOuter()
	if probeOuter == nil || probeOuter.Limit() != 5000 {
		t.Fatalf("preinstalled gate limit want 5000, got %+v", probeOuter)
	}

	// UnlimitedRunTokens 清空引擎 RunBudget 闸门（flag 无关）。
	lim, clearGate, apply := nativeExplicitTokenGate(&ExplicitTurnBudget{UnlimitedRunTokens: true})
	if !apply || !clearGate || lim != 0 {
		t.Fatalf("nativeExplicitTokenGate unlimited got (%d,%v,%v)", lim, clearGate, apply)
	}
	restoreInner, innerProbe := replaceNativeRunBudget(eng, lim, clearGate)
	f, _ := nativeRunBudgetField(eng)
	if !f.IsNil() || innerProbe != nil {
		t.Fatalf("expected engine RunBudget gate cleared to nil, field=%v", f)
	}
	restoreInner()
	f, _ = nativeRunBudgetField(eng)
	pBack, _ := f.Interface().(runBudgetProbe)
	if pBack == nil || pBack.Limit() != 5000 {
		t.Fatalf("restore must bring back outer gate limit 5000, got %+v", pBack)
	}

	// 显式 RunMaxTokens 正数替换为对应 limit。
	lim, clearGate, apply = nativeExplicitTokenGate(&ExplicitTurnBudget{RunMaxTokens: 12345})
	if !apply || clearGate || lim != 12345 {
		t.Fatalf("nativeExplicitTokenGate bounded got (%d,%v,%v)", lim, clearGate, apply)
	}
	restoreInner, innerProbe = replaceNativeRunBudget(eng, lim, clearGate)
	if innerProbe == nil || innerProbe.Limit() != 12345 {
		t.Fatalf("expected inner gate limit 12345, got %+v", innerProbe)
	}
	restoreInner()
	f, _ = nativeRunBudgetField(eng)
	pBack, _ = f.Interface().(runBudgetProbe)
	if pBack == nil || pBack.Limit() != 5000 {
		t.Fatalf("restore after bounded gate must restore 5000, got %+v", pBack)
	}

	// MaxTurnsUnlimited 且未指定 RunMaxTokens 也清空 run token 闸门（交互无限轮典型组合）。
	if _, _, apply = nativeExplicitTokenGate(&ExplicitTurnBudget{MaxTurnsUnlimited: true}); !apply {
		t.Fatal("MaxTurnsUnlimited alone should also clear stale run token gate")
	}
	if _, _, apply = nativeExplicitTokenGate(nil); apply {
		t.Fatal("nil ExplicitBudget must have apply=false")
	}
}

func TestTurnControllerInteractivePrioritySingleConcurrency(t *testing.T) {
	r3SetFlags(t, false, false, false)
	sid := "prio_interactive_vs_schedule"
	m := wp5NewCustomManager(t, t.TempDir(), wp5Secret, nil, nil, nil)
	wp5DoReq(m, "POST", sid, []string{"config"}, wp5Secret, nil, map[string]any{"maxTurns": 20})
	e, _ := m.getLoadedEntry(sid)
	tc := e.te.(*TurnController)

	r := newWP3StubRunner()
	blockerGate := make(chan struct{})
	blockerStarted := make(chan struct{})
	var mu sync.Mutex
	var order []string
	var maxConcurrent, active int
	r.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
			fn("run-" + item.ItemID)
		}
		mu.Lock()
		order = append(order, item.Text)
		active++
		if active > maxConcurrent {
			maxConcurrent = active
		}
		mu.Unlock()
		if item.Text == "blocker" {
			close(blockerStarted)
			<-blockerGate
		}
		mu.Lock()
		active--
		mu.Unlock()
		return TurnRunResult{Status: "completed", Reply: "ok:" + item.Text, NumTurns: 1}, nil
	})
	tc.SetRunnerForTest(r)

	if rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "blocker", "source": "interactive"}); rec.Code != http.StatusAccepted {
		t.Fatalf("blocker post: %d %s", rec.Code, rec.Body.String())
	}
	select {
	case <-blockerStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("blocker never started")
	}

	// 先排入两个 schedule，再排入两个 interactive（U1 带 explicitBudget）。
	posts := []map[string]any{
		{"text": "S1", "source": "schedule", "explicitBudget": map[string]any{"maxTurns": 5}},
		{"text": "S2", "source": "schedule"},
		{"text": "U1", "source": "interactive", "explicitBudget": map[string]any{"maxTurnsUnlimited": true, "unlimitedRunTokens": true}},
		{"text": "U2", "source": "interactive"},
	}
	for _, p := range posts {
		if rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, p); rec.Code != http.StatusAccepted {
			t.Fatalf("post %v failed: %d %s", p, rec.Code, rec.Body.String())
		}
	}
	wp5WaitFor(t, 3*time.Second, "all 5 items in outbox", func() bool { return len(tc.Snapshot().Outbox) == 5 })
	close(blockerGate)
	wp5WaitFor(t, 5*time.Second, "all turns drained", func() bool {
		s := tc.Snapshot()
		return len(s.Outbox) == 0 && !s.Busy
	})

	mu.Lock()
	defer mu.Unlock()
	want := []string{"blocker", "U1", "U2", "S1", "S2"}
	if len(order) != len(want) {
		t.Fatalf("ran order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("ran order = %v, want %v (interactive must precede queued schedule, FIFO within class)", order, want)
		}
	}
	if maxConcurrent != 1 {
		t.Fatalf("maxConcurrent = %d, want 1 (session single-turn mutex)", maxConcurrent)
	}
	for _, it := range r.ranItems {
		if it.Text == "U1" && (it.ExplicitBudget == nil || !it.ExplicitBudget.MaxTurnsUnlimited) {
			t.Fatalf("U1 ExplicitBudget not passed to runner: %+v", it.ExplicitBudget)
		}
	}
}

func TestTurnControllerInteractivePreemptsRunningSchedule(t *testing.T) {
	t.Setenv("RC_INTERACTIVE_PREEMPT_SCHEDULE", "true")
	for _, flagOn := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel_v1_off", true: "cancel_v1_on"}[flagOn], func(t *testing.T) {
			r3SetFlags(t, false, flagOn, false)
			sid := "preempt_sched_" + map[bool]string{false: "off", true: "on"}[flagOn]
			m := wp5NewCustomManager(t, t.TempDir(), wp5Secret, nil, nil, nil)
			wp5DoReq(m, "POST", sid, []string{"config"}, wp5Secret, nil, map[string]any{"maxTurns": 20})
			e, _ := m.getLoadedEntry(sid)
			tc := e.te.(*TurnController)

			r := newWP3StubRunner()
			schedStarted := make(chan struct{})
			schedCauseCh := make(chan error, 1)
			userRanCh := make(chan struct{}, 1)
			r.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
				if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
					fn("run-" + item.ItemID)
				}
				if isScheduleSource(effectiveItemSource(item)) {
					close(schedStarted)
					<-ctx.Done()
					schedCauseCh <- context.Cause(ctx)
					return TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: "preempted"}, ctx.Err()
				}
				userRanCh <- struct{}{}
				return TurnRunResult{Status: "completed", Reply: "user-done", NumTurns: 1}, nil
			})
			tc.SetRunnerForTest(r)

			t0 := time.Now()
			if rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "sched-job", "source": "schedule"}); rec.Code != http.StatusAccepted {
				t.Fatalf("schedule post: %d %s", rec.Code, rec.Body.String())
			}
			select {
			case <-schedStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("schedule turn never started")
			}
			if rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{
				"text": "user-now", "source": "interactive",
				"explicitBudget": map[string]any{"maxTurnsUnlimited": true, "unlimitedRunTokens": true},
			}); rec.Code != http.StatusAccepted {
				t.Fatalf("interactive post: %d %s", rec.Code, rec.Body.String())
			}

			select {
			case <-userRanCh:
			case <-time.After(4 * time.Second):
				t.Fatal("interactive turn did not run promptly after preempting schedule (pump wedged?)")
			}
			wp5WaitFor(t, 4*time.Second, "pump idle after interactive", func() bool {
				s := tc.Snapshot()
				return !s.Busy && len(s.Outbox) == 0
			})
			elapsed := time.Since(t0)
			if elapsed > 3*time.Second {
				t.Fatalf("preemption + interactive completion took too long: %v", elapsed)
			}
			cause := <-schedCauseCh
			tcObj, ok := cause.(*termreason.Cause)
			if !ok || tcObj.Source != "interactive_preempt" {
				t.Fatalf("schedule ctx cause = %#v, want *termreason.Cause with source interactive_preempt", cause)
			}
			if st := tc.Snapshot(); st.Interrupted != nil {
				t.Fatalf("schedule preemption must NOT set s.Interrupted: %+v", st.Interrupted)
			}
		})
	}
}

func TestTurnControllerPreemptOptOutAndInteractiveNotPreempted(t *testing.T) {
	r3SetFlags(t, false, false, false)

	t.Run("env_0_disables_schedule_preempt", func(t *testing.T) {
		t.Setenv("RC_INTERACTIVE_PREEMPT_SCHEDULE", "0")
		sid := "preempt_opt_out"
		m := wp5NewCustomManager(t, t.TempDir(), wp5Secret, nil, nil, nil)
		wp5DoReq(m, "POST", sid, []string{"config"}, wp5Secret, nil, map[string]any{"maxTurns": 20})
		e, _ := m.getLoadedEntry(sid)
		tc := e.te.(*TurnController)

		r := newWP3StubRunner()
		schedStarted := make(chan struct{})
		schedRelease := make(chan struct{})
		schedCtxCancelled := make(chan struct{}, 1)
		userRan := make(chan struct{}, 1)
		r.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
			if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
				fn("run-" + item.ItemID)
			}
			if isScheduleSource(effectiveItemSource(item)) {
				close(schedStarted)
				select {
				case <-ctx.Done():
					schedCtxCancelled <- struct{}{}
					return TurnRunResult{Status: "cancelled"}, ctx.Err()
				case <-schedRelease:
					return TurnRunResult{Status: "completed", NumTurns: 1}, nil
				}
			}
			userRan <- struct{}{}
			return TurnRunResult{Status: "completed", NumTurns: 1}, nil
		})
		tc.SetRunnerForTest(r)

		wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "s1", "source": "schedule"})
		<-schedStarted
		wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "u1", "source": "interactive"})
		time.Sleep(150 * time.Millisecond)
		select {
		case <-schedCtxCancelled:
			t.Fatal("RC_INTERACTIVE_PREEMPT_SCHEDULE=0 must NOT cancel running schedule")
		default:
		}
		select {
		case <-userRan:
			t.Fatal("u1 must still wait serially for s1 to finish")
		default:
		}
		close(schedRelease)
		wp5WaitFor(t, 3*time.Second, "both complete after release", func() bool {
			s := tc.Snapshot()
			return !s.Busy && len(s.Outbox) == 0
		})
	})

	t.Run("interactive_turn_not_preempted_by_interactive", func(t *testing.T) {
		t.Setenv("RC_INTERACTIVE_PREEMPT_SCHEDULE", "true")
		sid := "interactive_no_preempt"
		m := wp5NewCustomManager(t, t.TempDir(), wp5Secret, nil, nil, nil)
		wp5DoReq(m, "POST", sid, []string{"config"}, wp5Secret, nil, map[string]any{"maxTurns": 20})
		e, _ := m.getLoadedEntry(sid)
		tc := e.te.(*TurnController)

		r := newWP3StubRunner()
		i1Started := make(chan struct{})
		i1Release := make(chan struct{})
		i1Cancelled := make(chan struct{}, 1)
		r.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
			if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
				fn("run-" + item.ItemID)
			}
			if item.Text == "i1" {
				close(i1Started)
				select {
				case <-ctx.Done():
					i1Cancelled <- struct{}{}
					return TurnRunResult{Status: "cancelled"}, ctx.Err()
				case <-i1Release:
					return TurnRunResult{Status: "completed", NumTurns: 1}, nil
				}
			}
			return TurnRunResult{Status: "completed", NumTurns: 1}, nil
		})
		tc.SetRunnerForTest(r)

		wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "i1", "source": "interactive"})
		<-i1Started
		wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "i2", "source": "interactive"})
		time.Sleep(150 * time.Millisecond)
		select {
		case <-i1Cancelled:
			t.Fatal("interactive POST must NOT interrupt an already running interactive turn")
		default:
		}
		close(i1Release)
		wp5WaitFor(t, 3*time.Second, "both interactive turns complete", func() bool {
			s := tc.Snapshot()
			return !s.Busy && len(s.Outbox) == 0
		})
	})
}
