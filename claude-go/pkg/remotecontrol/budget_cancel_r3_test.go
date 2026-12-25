package remotecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/termreason"
	"github.com/anthropic/claude-go/pkg/types"
)

// budget_cancel_r3_test.go — Round-3 P1-1 R1 预算契约、取消归因、expectedTurnId fencing、
// LastTermination 与 native/native_detached 一致性单测。
// 全部离线运行：不访问真实端口、不访问真实模型网关、不触碰 systemctl/kubectl。

var (
	_ InterruptReasonEngine   = (*TurnController)(nil)
	_ BudgetPostMessageEngine = (*TurnController)(nil)
	_ InterruptCauseRunner    = (*NativeRunner)(nil)
	_ InterruptCauseRunner    = (*detachedProxy)(nil)
	_ BudgetContractSetter    = (*NativeRunner)(nil)
	_ InterruptCauseRunner    = (*r3CauseRunner)(nil)
)

func r3SetFlags(t *testing.T, budgetOn, cancelOn, unlimDef bool) {
	t.Helper()
	if budgetOn {
		t.Setenv("BUDGET_CONTRACT_V1", "true")
	} else {
		t.Setenv("BUDGET_CONTRACT_V1", "false")
	}
	if cancelOn {
		t.Setenv("CANCEL_REASON_V1", "true")
	} else {
		t.Setenv("CANCEL_REASON_V1", "false")
	}
	if unlimDef {
		t.Setenv("BUDGET_MAX_TURNS_UNLIMITED_DEFAULT", "true")
	} else {
		t.Setenv("BUDGET_MAX_TURNS_UNLIMITED_DEFAULT", "false")
	}
}

func r3BudgetMap(c *budget.Contract) map[string]any {
	b, err := json.Marshal(c)
	if err != nil {
		panic(err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		panic(err)
	}
	return m
}

func r3BoundedBudget(src string, turns, tokens, wall int) *budget.Contract {
	c := budget.New(src)
	if turns != -1 {
		if turns == 0 {
			c.MaxTurns = budget.Unlimited()
		} else {
			c.MaxTurns = budget.Bounded(turns)
		}
	}
	if tokens != -1 {
		if tokens == 0 {
			c.MaxTokens = budget.Unlimited()
		} else {
			c.MaxTokens = budget.Bounded(tokens)
		}
	}
	if wall > 0 {
		c.WallTimeoutSec = budget.Bounded(wall)
	}
	return c
}

// ---------------------------------------------------------------------------
// 1. 预算三态合并、字段级继承、平台默认与 RunOverrides 映射
// ---------------------------------------------------------------------------

func TestR3ResolveTurnBudgetThreeStateAndInheritance(t *testing.T) {
	r3SetFlags(t, true, false, false)

	// flag 关闭 → resolveTurnBudget 返回 nil（执行层走 legacy）。
	r3SetFlags(t, false, false, false)
	b, err := resolveTurnBudget(r3BoundedBudget(budget.SourceAPIRequest, 9, 4000, 120), SessionConfig{MaxTurns: 5})
	if err != nil || b != nil {
		t.Fatalf("flag off: want nil budget, got %+v err=%v", b, err)
	}
	ovOff := engine.RunOverrides{}
	if n := applyBudgetRunOverrides(&ovOff, r3BoundedBudget(budget.SourceAPIRequest, 9, 4000, 120)); n != 0 || ovOff.MaxTurnsOverride != nil {
		t.Fatalf("flag off applyBudgetRunOverrides should no-op, got %+v n=%d", ovOff, n)
	}

	r3SetFlags(t, true, false, false)
	cfg := SessionConfig{MaxTurns: 12, MaxTokens: 6000, Budget: r3BoundedBudget(budget.SourceSessionConfig, 8, -1, 90)}

	// itemBudget 全 inherit → 继承 cfg.Budget（turns=8, wall=90），maxTokens 继承 cfg.MaxTokens=6000。
	allInherit := budget.New(budget.SourceAPIRequest)
	got, err := resolveTurnBudget(allInherit, cfg)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.MaxTurns.Mode != budget.ModeBounded || got.MaxTurns.Value == nil || *got.MaxTurns.Value != 8 {
		t.Fatalf("maxTurns inherit cfg.Budget: %+v", got.MaxTurns)
	}
	if got.MaxTokens.Mode != budget.ModeBounded || got.MaxTokens.Value == nil || *got.MaxTokens.Value != 6000 {
		t.Fatalf("maxTokens inherit cfg.MaxTokens: %+v", got.MaxTokens)
	}
	if got.WallTimeoutSec.Mode != budget.ModeBounded || *got.WallTimeoutSec.Value != 90 {
		t.Fatalf("wall inherit cfg.Budget: %+v", got.WallTimeoutSec)
	}
	if got.Effective == nil || got.Effective.MaxTurns == nil || *got.Effective.MaxTurns != 8 {
		t.Fatalf("Effective must be frozen: %+v", got.Effective)
	}

	// itemBudget 单字段覆盖 + 字段级继承：maxTurns unlimited（item 优先），maxTokens 仍来自 cfg.MaxTokens。
	itemB := budget.New(budget.SourceAPIRequest)
	itemB.MaxTurns = budget.Unlimited()
	got2, err := resolveTurnBudget(itemB, cfg)
	if err != nil {
		t.Fatalf("resolve2: %v", err)
	}
	if got2.MaxTurns.Mode != budget.ModeUnlimited {
		t.Fatalf("item unlimited must win: %+v", got2.MaxTurns)
	}
	ov := engine.RunOverrides{}
	runTok := applyBudgetRunOverrides(&ov, got2)
	if ov.MaxTurnsOverride == nil || *ov.MaxTurnsOverride != 0 {
		t.Fatalf("unlimited must set MaxTurnsOverride ptr to 0 (bypass cfg & engine default), got %+v", ov.MaxTurnsOverride)
	}
	if ov.MaxTokens != 0 || ov.MaxTokensOverride != nil || ov.Budget != nil {
		t.Fatalf("run token budget must never leak into per-request maxTokens overrides: %+v", ov)
	}
	if runTok != 6000 {
		t.Fatalf("inherited cfg.MaxTokens=6000 should apply run token limit, got %d", runTok)
	}

	// item bounded turns=3 覆盖 cfg.MaxTurns。
	itemB3 := r3BoundedBudget(budget.SourceAPIRequest, 3, 4096, -1)
	got3, err := resolveTurnBudget(itemB3, cfg)
	if err != nil {
		t.Fatalf("resolve3: %v", err)
	}
	ov3 := engine.RunOverrides{}
	if n := applyBudgetRunOverrides(&ov3, got3); n != 4096 {
		t.Fatalf("bounded maxTokens run limit = %d want 4096", n)
	}
	if ov3.MaxTurnsOverride == nil || *ov3.MaxTurnsOverride != 3 {
		t.Fatalf("bounded turns override = %+v", ov3.MaxTurnsOverride)
	}

	// BUDGET_MAX_TURNS_UNLIMITED_DEFAULT=true（仅 BUDGET_CONTRACT_V1=true 时有意义）：全 inherit 时平台默认 maxTurns=unlimited。
	r3SetFlags(t, true, false, true)
	gotU, err := resolveTurnBudget(budget.New(budget.SourceAPIRequest), SessionConfig{})
	if err != nil {
		t.Fatalf("resolve unlimited default: %v", err)
	}
	if gotU.MaxTurns.Mode != budget.ModeUnlimited {
		t.Fatalf("platform unlimited default expected, got %+v", gotU.MaxTurns)
	}
	r3SetFlags(t, true, false, false)
	gotF, _ := resolveTurnBudget(budget.New(budget.SourceAPIRequest), SessionConfig{MaxTurns: 25})
	if gotF.MaxTurns.Mode != budget.ModeBounded || *gotF.MaxTurns.Value != 25 {
		t.Fatalf("flag false must inherit legacy cfg.MaxTurns=25, got %+v", gotF.MaxTurns)
	}
	if _, err := resolveTurnBudget(nil, SessionConfig{}); err != nil {
		t.Fatalf("nil budgets resolve: %v", err)
	}

	// wallTimeoutSec helper
	wb := r3BoundedBudget(budget.SourceAPIRequest, -1, -1, 1800)
	dur, tc := nativeBudgetWallTimeout(wb)
	if dur != 1800*time.Second || tc == nil || tc.Kind != budget.TimeoutKindTurn || tc.LimitSec != 1800 {
		t.Fatalf("nativeBudgetWallTimeout unexpected: dur=%v tc=%+v", dur, tc)
	}
	if d, c := nativeBudgetWallTimeout(budget.New(budget.SourceAPIRequest)); d != 0 || c != nil {
		t.Fatalf("inherit wallTimeoutSec must not set budget timeout: d=%v c=%+v", d, c)
	}
}

// ---------------------------------------------------------------------------
// 2. 严格校验（400 边界）、maxTurns 冲突与 flag-off 忽略
// ---------------------------------------------------------------------------

func TestR3BudgetStrictValidationAndPatchConflicts(t *testing.T) {
	r3SetFlags(t, true, false, false)
	intPtr := func(v int) *int { return &v }

	badBudgets := []*budget.Contract{
		{SchemaVersion: 2, Source: "api_request"},
		{SchemaVersion: 1, Source: ""},
		{SchemaVersion: 1, Source: "api_request", MaxTurns: budget.Bound{Mode: budget.ModeBounded, Value: intPtr(0)}},
		{SchemaVersion: 1, Source: "api_request", MaxTurns: budget.Bound{Mode: budget.ModeBounded, Value: intPtr(10001)}},
		{SchemaVersion: 1, Source: "api_request", MaxTurns: budget.Bound{Mode: budget.ModeUnlimited, Value: intPtr(5)}},
		{SchemaVersion: 1, Source: "api_request", MaxTokens: budget.Bound{Mode: budget.ModeBounded, Value: intPtr(10)}},
		{SchemaVersion: 1, Source: "api_request", WallTimeoutSec: budget.Bound{Mode: budget.ModeBounded, Value: intPtr(1)}},
	}
	for i, bc := range badBudgets {
		p := ConfigPatch{Budget: bc}
		if err := turnValidatePatch(p); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("bad budget #%d should fail turnValidatePatch with ErrInvalidInput, got %v", i, err)
		}
		if err := turnValidateConfig(SessionConfig{Budget: bc, PermMode: "default"}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("bad budget #%d should fail turnValidateConfig with ErrInvalidInput, got %v", i, err)
		}
	}
	neg := -1
	if err := turnValidatePatch(ConfigPatch{MaxTurns: &neg}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("maxTurns=-1 must be rejected, got %v", err)
	}
	if err := turnValidatePatch(ConfigPatch{MaxTokens: &neg}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("maxTokens=-1 must be rejected, got %v", err)
	}
	mt5, mt10 := 5, 10
	if err := turnValidatePatch(ConfigPatch{MaxTurns: &mt5, Budget: r3BoundedBudget("api_request", mt10, -1, -1)}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("conflicting maxTurns must fail, got %v", err)
	}
	mt0 := 0
	if err := turnValidatePatch(ConfigPatch{MaxTurns: &mt0, Budget: r3BoundedBudget("api_request", 0, -1, -1)}); err != nil {
		t.Fatalf("maxTurns=0 + unlimited is consistent, got %v", err)
	}
	if err := turnValidatePatch(ConfigPatch{MaxTurns: &mt0, Budget: r3BoundedBudget("api_request", mt5, -1, -1)}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("maxTurns=0 + bounded 5 must conflict, got %v", err)
	}
	if err := turnValidatePatch(ConfigPatch{Budget: r3BoundedBudget("api_request", 5, 2048, 60)}); err != nil {
		t.Fatalf("valid budget rejected: %v", err)
	}

	// flag 关闭时 ConfigPatch.Budget 被忽略（不修改 cfg.Budget / 不投影 maxTurns），但 turnValidatePatch 仍强校验。
	r3SetFlags(t, false, false, false)
	base := SessionConfig{MaxTurns: 20, PermMode: "default"}
	out, changed := turnApplyPatch(base, ConfigPatch{Budget: r3BoundedBudget("api_request", 9, -1, -1)})
	if changed || out.Budget != nil || out.MaxTurns != 20 {
		t.Fatalf("flag off turnApplyPatch must ignore Budget: out=%+v changed=%v", out, changed)
	}
	if httpPatchEmpty(ConfigPatch{Budget: r3BoundedBudget("api_request", 9, -1, -1)}) {
		t.Fatal("httpPatchEmpty must be false when Budget is present")
	}
	if err := turnValidatePatch(ConfigPatch{MaxTurns: &neg}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("flag off negative maxTurns must still fail validation, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// 3. TurnController Budget patch 不重建 runner、PostMessage budget 落单与 flag 行为
// ---------------------------------------------------------------------------

func TestR3BudgetConfigPatchNoRunnerRebuildAndItemBudget(t *testing.T) {
	r3SetFlags(t, true, true, false)
	tc, _, _, stub := wp3NewController(t, "r3_budget_cfg", nil)
	if err := tc.Ensure(context.Background(), SessionConfig{PermMode: "default", Model: "r3-model-a"}); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	stub.mu.Lock()
	startBefore := stub.startCalls
	stub.disposedKills = nil
	stub.mu.Unlock()

	br := r3BoundedBudget(budget.SourceSessionConfig, 11, -1, -1)
	res, err := tc.UpdateConfig(context.Background(), ConfigPatch{Budget: br})
	if err != nil || res == nil || !res.Applied {
		t.Fatalf("UpdateConfig Budget: %+v err=%v", res, err)
	}
	st2 := tc.Snapshot()
	if st2.Config.Budget == nil || st2.Config.Budget.MaxTurns.Value == nil || *st2.Config.Budget.MaxTurns.Value != 11 {
		t.Fatalf("cfg.Budget not persisted: %+v", st2.Config.Budget)
	}
	if st2.Config.MaxTurns != 11 {
		t.Fatalf("cfg.MaxTurns projection = %d want 11", st2.Config.MaxTurns)
	}
	if st2.Config.Model != "r3-model-a" {
		t.Fatalf("Budget patch must not alter model: %q", st2.Config.Model)
	}
	stub.mu.Lock()
	startAfter, disposes := stub.startCalls, len(stub.disposedKills)
	stub.mu.Unlock()
	if startAfter != startBefore || disposes != 0 {
		t.Fatalf("Budget change triggered runner rebuild: startCalls %d->%d disposes=%d", startBefore, startAfter, disposes)
	}

	// 对照：Model 变更触发重建（确保断言本身有效）。
	m2 := "r3-model-b"
	if _, err := tc.UpdateConfig(context.Background(), ConfigPatch{Model: &m2}); err != nil {
		t.Fatalf("UpdateConfig Model: %v", err)
	}
	stub.mu.Lock()
	startAfterModel, disposesAfterModel := stub.startCalls, len(stub.disposedKills)
	stub.mu.Unlock()
	if disposesAfterModel == 0 && startAfterModel <= startAfter {
		t.Fatalf("control Model patch should rebuild runner (startCalls %d -> %d, disposes %d)", startAfter, startAfterModel, disposesAfterModel)
	}

	// 队列落单 item.Budget → 领取时 TurnInfo.Budget 为字段级合并结果。
	tc2, store2, _, stub2 := wp3NewController(t, "r3_item_budget_queue", nil)
	release1 := make(chan struct{})
	stub2.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		if item.Text == "block first" {
			if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
				fn("rb1-" + item.ItemID)
			}
			select {
			case <-release1:
				return TurnRunResult{Status: "completed", Reply: "done", NumTurns: 1}, nil
			case <-ctx.Done():
				return TurnRunResult{Status: "cancelled", NumTurns: 1}, ctx.Err()
			}
		}
		if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
			fn("rb2-" + item.ItemID)
		}
		<-ctx.Done()
		return TurnRunResult{Status: "cancelled", NumTurns: 1}, ctx.Err()
	})
	if err := tc2.Ensure(context.Background(), SessionConfig{PermMode: "default"}); err != nil {
		t.Fatalf("Ensure 2: %v", err)
	}
	first, err := tc2.PostMessage(context.Background(), "block first", "", nil, nil)
	if err != nil || first == nil {
		t.Fatalf("first PostMessage: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "first running", func() bool { return tc2.Snapshot().Busy })
	p2, err := tc2.PostMessageWithBudget(context.Background(), "budget-item", "tk-b1", nil, nil, r3BoundedBudget("api_request", 7, 4096, -1))
	if err != nil || p2 == nil {
		t.Fatalf("PostMessageWithBudget: %v", err)
	}
	stQ, _ := store2.Load()
	var found *OutboxItem
	for i := range stQ.Outbox {
		if stQ.Outbox[i].ItemID == p2.ItemID {
			found = &stQ.Outbox[i]
		}
	}
	if found == nil || found.Budget == nil || found.Budget.MaxTurns.Value == nil || *found.Budget.MaxTurns.Value != 7 {
		t.Fatalf("queued OutboxItem.Budget missing: found=%+v", found)
	}
	close(release1)
	wp3WaitFor(t, 3*time.Second, "item budget in TurnInfo", func() bool {
		st := tc2.Snapshot()
		return st.Turn != nil && st.Turn.ID == p2.TurnID && st.Turn.Budget != nil
	})
	stActive := tc2.Snapshot()
	if stActive.Turn.Budget.MaxTurns.Value == nil || *stActive.Turn.Budget.MaxTurns.Value != 7 {
		t.Fatalf("active TurnInfo.Budget.MaxTurns = %+v want 7", stActive.Turn.Budget.MaxTurns)
	}
	if stActive.Turn.Budget.MaxTokens.Value == nil || *stActive.Turn.Budget.MaxTokens.Value != 4096 {
		t.Fatalf("active TurnInfo.Budget.MaxTokens = %+v want 4096", stActive.Turn.Budget.MaxTokens)
	}

	// flag off：PostMessageWithBudget 不写入 item.Budget；非法 budget 仍拒绝。
	r3SetFlags(t, false, false, false)
	tc3, store3, _, _ := wp3NewController(t, "r3_budget_flagoff", nil)
	tc3.SetRunnerForTest(newWP3StubRunner())
	if _, err := tc3.PostMessageWithBudget(context.Background(), "x", "tk-off-1", nil, nil, r3BoundedBudget("api_request", 4, -1, -1)); err != nil {
		t.Fatalf("PostMessageWithBudget flag off valid: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "flag off item processed", func() bool {
		st, _ := store3.Load()
		return !st.Busy && len(st.Outbox) == 0
	})
	badB := budget.Bound{Mode: budget.ModeBounded, Value: func() *int { v := 0; return &v }()}
	if _, err := tc3.PostMessageWithBudget(context.Background(), "x", "tk-off-bad", nil, nil, &budget.Contract{SchemaVersion: 1, Source: "api_request", MaxTurns: badB}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("flag off invalid budget still must fail strict validation, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// 自定义可观测 runner
// ---------------------------------------------------------------------------

type r3CauseRunner struct {
	wp3StubRunner
	causeMu         sync.Mutex
	causeInterrupts []string
	interruptCtxOK  []bool
}

func newR3CauseRunner() *r3CauseRunner {
	r := &r3CauseRunner{}
	r.runFn = func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
			fn("r3-run-" + item.ItemID)
		}
		<-ctx.Done()
		return TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: ctx.Err().Error()}, ctx.Err()
	}
	return r
}

func (r *r3CauseRunner) InterruptWithCause(ctx context.Context, cause *termreason.Cause) error {
	r.causeMu.Lock()
	code := ""
	if cause != nil {
		code = string(cause.Code)
	}
	r.causeInterrupts = append(r.causeInterrupts, code)
	r.interruptCtxOK = append(r.interruptCtxOK, ctx.Err() == nil)
	r.causeMu.Unlock()
	return nil
}

// r3FallbackOnlyRunner 只实现 Runner（不实现 InterruptCauseRunner）。
type r3FallbackOnlyRunner struct {
	mu             sync.Mutex
	interrupts     []string
	interruptCtxOK []bool
}

func (r *r3FallbackOnlyRunner) Start(ctx context.Context) error { return nil }
func (r *r3FallbackOnlyRunner) RunTurn(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
	if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
		fn("fb-run")
	}
	<-ctx.Done()
	return TurnRunResult{Status: "cancelled", NumTurns: 1}, ctx.Err()
}
func (r *r3FallbackOnlyRunner) Interrupt(ctx context.Context, mode string) error {
	r.mu.Lock()
	r.interrupts = append(r.interrupts, mode)
	r.interruptCtxOK = append(r.interruptCtxOK, ctx.Err() == nil)
	r.mu.Unlock()
	return nil
}
func (r *r3FallbackOnlyRunner) Inject(string, string) bool          { return false }
func (r *r3FallbackOnlyRunner) SetPermissionMode(string) error      { return nil }
func (r *r3FallbackOnlyRunner) Dispose(context.Context, bool) error { return nil }
func (r *r3FallbackOnlyRunner) Health() RunnerInfo                  { return RunnerInfo{Alive: true} }

// ---------------------------------------------------------------------------
// 4. InterruptWithReason：expectedTurnId fencing、取消原因矩阵、LastTermination 先落盘后广播
// ---------------------------------------------------------------------------

func TestR3InterruptWithReasonFencingAndLastTermination(t *testing.T) {
	r3SetFlags(t, false, true, false)

	tc, store, bus, _ := wp3NewController(t, "r3_fence_v1", nil)
	r := newR3CauseRunner()
	tc.SetRunnerForTest(r)
	broker := tc.deps.Broker.(*wp3StubBroker)

	postAndWaitRunning := func(text string) string {
		res, err := tc.PostMessage(context.Background(), text, "", nil, nil)
		if err != nil {
			t.Fatalf("PostMessage: %v", err)
		}
		wp3WaitFor(t, 3*time.Second, "turn running", func() bool {
			st := tc.Snapshot()
			return st.Busy && st.Turn != nil && st.Turn.ID == res.TurnID
		})
		return res.TurnID
	}

	turnID1 := postAndWaitRunning("turn 1")

	if _, err := tc.InterruptWithReason(context.Background(), InterruptRequest{Reason: "user_cancell_typo"}); !errors.Is(err, ErrInvalidCancelReason) {
		t.Fatalf("invalid reason must return ErrInvalidCancelReason, got %v", err)
	}
	if !tc.Snapshot().Busy {
		t.Fatal("invalid reason must not cancel running turn")
	}

	mismRes, err := tc.InterruptWithReason(context.Background(), InterruptRequest{
		Reason: "turn_timeout", ExpectedTurnID: "turn_nonexistent",
	})
	if err == nil || !errors.Is(err, ErrTurnMismatch) {
		t.Fatalf("mismatch must return ErrTurnMismatch, got res=%+v err=%v", mismRes, err)
	}
	var tm *TurnMismatchError
	if !errors.As(err, &tm) || tm.Expected != "turn_nonexistent" || tm.Actual != turnID1 || tm.Busy != true {
		t.Fatalf("TurnMismatchError fields = %+v", tm)
	}
	time.Sleep(30 * time.Millisecond)
	if !tc.Snapshot().Busy {
		t.Fatal("fencing mismatch must not cancel current turn")
	}
	r.causeMu.Lock()
	if len(r.causeInterrupts) != 0 {
		t.Fatalf("fencing mismatch must not call runner InterruptWithCause: %v", r.causeInterrupts)
	}
	r.causeMu.Unlock()

	var persistMu sync.Mutex
	persistSeenBeforeDone := false
	bus.setOnPublish(func(msgType string) {
		if msgType == MsgTurnDone {
			snap, _ := store.Load()
			persistMu.Lock()
			if snap != nil && snap.LastTermination != nil && snap.LastTermination.TurnID == turnID1 && snap.LastTermination.CancelReason == string(termreason.TurnTimeout) {
				persistSeenBeforeDone = true
			}
			persistMu.Unlock()
		}
	})
	okRes, err := tc.InterruptWithReason(context.Background(), InterruptRequest{
		Reason: "turn_timeout", Source: "webapp_timeout", TimeoutSec: 1800, ExpectedTurnID: turnID1,
	})
	if err != nil || !okRes.Acked || okRes.AlreadyIdle || okRes.Reason != "turn_timeout" || okRes.TurnID != turnID1 {
		t.Fatalf("valid InterruptWithReason failed: res=%+v err=%v", okRes, err)
	}
	wp3WaitFor(t, 3*time.Second, "turn_timeout turn_done", func() bool { return bus.countType(MsgTurnDone) == 1 })
	bus.setOnPublish(nil)
	persistMu.Lock()
	seenPersist := persistSeenBeforeDone
	persistMu.Unlock()
	if !seenPersist {
		t.Fatal("LastTermination must be persisted before turn_done is published")
	}

	st1 := tc.Snapshot()
	if st1.Busy || st1.Phase != PhaseIdle || st1.Interrupted != nil {
		t.Fatalf("turn_timeout must settle PhaseIdle with no InterruptedInfo: phase=%s inter=%+v", st1.Phase, st1.Interrupted)
	}
	if st1.RCContractVersion != 2 {
		t.Fatalf("rcContractVersion persisted = %d want 2", st1.RCContractVersion)
	}
	if bus.countType(MsgInterrupted) != 0 {
		t.Fatalf("turn_timeout must NOT emit fake user_interrupt card, got %d MsgInterrupted", bus.countType(MsgInterrupted))
	}
	if st1.LastTermination == nil || st1.LastTermination.Status != "failed" || st1.LastTermination.CancelReason != "turn_timeout" ||
		st1.LastTermination.CancelSource != "webapp_timeout" || !strings.Contains(st1.LastTermination.Error, "turn_timeout:1800s(source=webapp_timeout)") {
		t.Fatalf("LastTermination for turn_timeout = %+v", st1.LastTermination)
	}
	td1, _ := bus.findLast(MsgTurnDone)
	if td1.Msg["status"] != "failed" || td1.Msg["cancelReason"] != "turn_timeout" || td1.Msg["cancelSource"] != "webapp_timeout" {
		t.Fatalf("turn_done for turn_timeout = %v", td1.Msg)
	}
	errStr, _ := td1.Msg["error"].(string)
	if !strings.Contains(errStr, "turn_timeout:1800s(source=webapp_timeout)") {
		t.Fatalf("turn_done error for turn_timeout = %q", errStr)
	}
	broker.mu.Lock()
	if len(broker.cancelCalls) != 1 {
		t.Fatalf("Broker.CancelAll calls = %d want 1", len(broker.cancelCalls))
	}
	broker.mu.Unlock()

	type wantCase struct {
		reason, src string
		timeoutSec  int
		wantStatus  string
		wantCode    string
		wantPhase   string
		wantCard    bool
		wantErrPart string
	}
	cases := []wantCase{
		{"wall_timeout", "review_budget", 900, "failed", "wall_timeout", PhaseIdle, false, "wall_timeout:900s(source=review_budget)"},
		{string(termreason.ShutdownDrain), "", 0, "cancelled", "shutdown_drain", PhaseIdle, false, "shutdown_drain"},
		{string(termreason.ParentCancel), "", 0, "cancelled", "parent_cancel", PhaseIdle, false, "parent_cancel"},
		{string(termreason.ServiceRestart), "supervisor", 0, "failed", "service_restart", PhaseIdle, false, "service_restart"},
		{"user_cancel", "", 0, "cancelled", "user_cancel", PhaseInterrupted, true, ""},
	}
	for i, c := range cases {
		turnID := postAndWaitRunning(fmt.Sprintf("case %d %s", i, c.reason))
		res, err := tc.InterruptWithReason(context.Background(), InterruptRequest{
			Reason: c.reason, Source: c.src, TimeoutSec: c.timeoutSec, ExpectedTurnID: turnID,
		})
		if err != nil || !res.Acked {
			t.Fatalf("case %s InterruptWithReason: %+v err=%v", c.reason, res, err)
		}
		wantDone := i + 2
		wp3WaitFor(t, 3*time.Second, "case turn_done "+c.reason, func() bool { return bus.countType(MsgTurnDone) == wantDone })
		st := tc.Snapshot()
		if st.Busy || st.Phase != c.wantPhase {
			t.Fatalf("case %s phase = %s busy=%v want %s", c.reason, st.Phase, st.Busy, c.wantPhase)
		}
		if st.LastTermination == nil || st.LastTermination.Status != c.wantStatus || st.LastTermination.CancelReason != c.wantCode || st.LastTermination.TurnID != turnID {
			t.Fatalf("case %s LastTermination = %+v", c.reason, st.LastTermination)
		}
		td, _ := bus.findLast(MsgTurnDone)
		if td.Msg["turnId"] != turnID || td.Msg["status"] != c.wantStatus || td.Msg["cancelReason"] != c.wantCode {
			t.Fatalf("case %s turn_done = %v", c.reason, td.Msg)
		}
		if e, ok := td.Msg["error"].(string); !ok || e == "" {
			t.Fatalf("case %s turn_done error must be non-empty, got %v", c.reason, td.Msg["error"])
		}
		if c.wantErrPart != "" && !strings.Contains(st.LastTermination.Error, c.wantErrPart) {
			t.Fatalf("case %s LastTermination.Error = %q want contains %q", c.reason, st.LastTermination.Error, c.wantErrPart)
		}
		if c.wantCard {
			if st.Interrupted == nil || st.Interrupted.CancelReason != c.wantCode {
				t.Fatalf("case %s InterruptedInfo = %+v", c.reason, st.Interrupted)
			}
			if bus.countType(MsgInterrupted) != 1 {
				t.Fatalf("case %s MsgInterrupted total = %d want 1", c.reason, bus.countType(MsgInterrupted))
			}
			infF, _ := bus.findLast(MsgInterrupted)
			if infF.Msg["cancelReason"] != c.wantCode {
				t.Fatalf("MsgInterrupted cancelReason = %v", infF.Msg)
			}
			if err := tc.DismissInterrupt(context.Background()); err != nil {
				t.Fatalf("DismissInterrupt: %v", err)
			}
		} else if st.Interrupted != nil {
			t.Fatalf("case %s must not write InterruptedInfo, got %+v", c.reason, st.Interrupted)
		}
	}
	if bus.countType(MsgInterrupted) != 1 {
		t.Fatalf("non-user_cancel reasons emitted fake interrupt cards: total MsgInterrupted = %d want 1", bus.countType(MsgInterrupted))
	}

	idleRes, err := tc.InterruptWithReason(context.Background(), InterruptRequest{Reason: "user_cancel"})
	if err != nil || !idleRes.AlreadyIdle || !idleRes.Acked {
		t.Fatalf("idle InterruptWithReason: %+v err=%v", idleRes, err)
	}
	_, err = tc.InterruptWithReason(context.Background(), InterruptRequest{ExpectedTurnID: "stale-turn-id"})
	var tmIdle *TurnMismatchError
	if !errors.As(err, &tmIdle) || tmIdle.Busy != false {
		t.Fatalf("idle with stale expectedTurnId must return ErrTurnMismatch busy=false, got %v", err)
	}
}

func TestR3InterruptFallbackRunnerAndWithoutCancelContext(t *testing.T) {
	r3SetFlags(t, false, true, false)
	tc, _, bus, _ := wp3NewController(t, "r3_fallback_runner", nil)
	r := &r3FallbackOnlyRunner{}
	tc.SetRunnerForTest(r)

	if _, err := tc.PostMessage(context.Background(), "hi", "", nil, nil); err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "running", func() bool { return tc.Snapshot().Busy })

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	res, err := tc.InterruptWithReason(callerCtx, InterruptRequest{Reason: "user_cancel"})
	if err != nil || !res.Acked {
		t.Fatalf("InterruptWithReason with cancelled caller ctx: %+v %v", res, err)
	}
	wp3WaitFor(t, 3*time.Second, "turn done", func() bool { return bus.countType(MsgTurnDone) == 1 })

	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.interrupts) != 1 {
		t.Fatalf("fallback runner Interrupt calls = %d want 1", len(r.interrupts))
	}
	if !r.interruptCtxOK[0] {
		t.Fatal("fallback runner Interrupt ctx must NOT be cancelled when caller ctx already cancelled")
	}
}

// ---------------------------------------------------------------------------
// 5. TurnKeys：failed/cancelled 不阻塞同 turnKey 重试；done 仍幂等
// ---------------------------------------------------------------------------

func TestR3TurnKeysRetryAfterFailureAndCancel(t *testing.T) {
	r3SetFlags(t, false, true, false)
	tc, store, _, stub := wp3NewController(t, "r3_turnkeys_retry", nil)
	var attempt atomic.Int32
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		n := attempt.Add(1)
		if n == 1 {
			return TurnRunResult{Status: "failed", NumTurns: 1, ErrText: "upstream_error: 503 bad gateway"}, nil
		}
		return wp3RunViaReserveHook(ctx, "rk-"+item.ItemID, TurnRunResult{Reply: "ok retry", NumTurns: 1, Status: "completed"})
	})

	r1, err := tc.PostMessage(context.Background(), "attempt1", "tk-retry-r3", nil, nil)
	if err != nil {
		t.Fatalf("PostMessage 1: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "first failed", func() bool {
		st, _ := store.Load()
		return st.TurnKeys["tk-retry-r3"].Status == "failed" && st.LastTermination != nil
	})

	r2, err := tc.PostMessage(context.Background(), "attempt2", "tk-retry-r3", nil, nil)
	if err != nil || r2 == nil {
		t.Fatalf("PostMessage 2: %v", err)
	}
	if r2.Idempotent || r2.TurnID == r1.TurnID {
		t.Fatalf("failed TurnKey must NOT block explicit retry: r1=%+v r2=%+v", r1, r2)
	}
	wp3WaitFor(t, 3*time.Second, "second done", func() bool {
		st, _ := store.Load()
		return st.TurnKeys["tk-retry-r3"].Status == "done" && !st.Busy && st.Turn == nil
	})

	r3, err := tc.PostMessage(context.Background(), "attempt3 dup", "tk-retry-r3", nil, nil)
	if err != nil || r3 == nil || !r3.Idempotent || r3.TurnID != r2.TurnID {
		t.Fatalf("done TurnKey must remain idempotent: r3=%+v err=%v", r3, err)
	}

	// cancelled 后同 turnKey 也允许重试。
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		if item.Text == "cancel me" {
			if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
				fn("rc-cancel-" + item.ItemID)
			}
			<-ctx.Done()
			return TurnRunResult{Status: "cancelled", NumTurns: 1}, ctx.Err()
		}
		return TurnRunResult{Reply: "ok after cancel", NumTurns: 1, Status: "completed"}, nil
	})
	c1, err := tc.PostMessage(context.Background(), "cancel me", "tk-cancel-r3", nil, nil)
	if err != nil {
		t.Fatalf("PostMessage cancel1: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "cancel turn running", func() bool { return tc.Snapshot().Busy })
	if _, err := tc.InterruptWithReason(context.Background(), InterruptRequest{Reason: "shutdown_drain"}); err != nil {
		t.Fatalf("cancel interrupt: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "cancelled key state", func() bool {
		st, _ := store.Load()
		return st.TurnKeys["tk-cancel-r3"].Status == "cancelled"
	})
	c2, err := tc.PostMessage(context.Background(), "retry after cancel", "tk-cancel-r3", nil, nil)
	if err != nil || c2 == nil || c2.Idempotent || c2.TurnID == c1.TurnID {
		t.Fatalf("cancelled TurnKey must not block retry: c2=%+v err=%v", c2, err)
	}
	wp3WaitFor(t, 3*time.Second, "retry after cancel done", func() bool {
		st, _ := store.Load()
		return st.TurnKeys["tk-cancel-r3"].Status == "done"
	})
}

// ---------------------------------------------------------------------------
// 6. flag off 矩阵：turn_done 保持 legacy 字段、WithCancelCause 与 LastTermination 结构重构仍生效
// ---------------------------------------------------------------------------

func TestR3FlagOffLegacyTurnDoneAndCancelCauseRefactor(t *testing.T) {
	r3SetFlags(t, false, false, false)
	tc, _, bus, _ := wp3NewController(t, "r3_flagoff_matrix", nil)
	var sawCause atomic.Value
	stub := newWP3StubRunner()
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
			fn("off-run-" + item.ItemID)
		}
		<-ctx.Done()
		if c := context.Cause(ctx); c != nil {
			sawCause.Store(c)
		}
		return TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: "interrupted by user", CancelReason: CancelReasonUserInterrupt}, nil
	})
	tc.SetRunnerForTest(stub)

	_, err := tc.PostMessage(context.Background(), "flag off turn", "", nil, nil)
	if err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "running", func() bool { return tc.Snapshot().Busy })
	if _, err := tc.InterruptWithReason(context.Background(), InterruptRequest{Reason: "user_cancel"}); err != nil {
		t.Fatalf("InterruptWithReason flag off: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "done flag off", func() bool { return bus.countType(MsgTurnDone) == 1 })

	td, _ := bus.findLast(MsgTurnDone)
	if _, has := td.Msg["cancelReason"]; has {
		t.Fatalf("flag off turn_done must NOT carry cancelReason: %v", td.Msg)
	}
	if _, has := td.Msg["error"]; has {
		t.Fatalf("flag off cancelled turn_done must NOT carry error field: %v", td.Msg)
	}
	if td.Msg["status"] != "cancelled" || td.Msg["cancelled"] != true {
		t.Fatalf("flag off turn_done status mismatch: %v", td.Msg)
	}
	st := tc.Snapshot()
	if st.LastTermination == nil {
		t.Fatal("LastTermination should still persist even when flag off")
	}
	if st.Phase != PhaseInterrupted {
		t.Fatalf("flag off user_cancel legacy PhaseInterrupted expected, got %s", st.Phase)
	}
	c := sawCause.Load()
	if c == nil {
		t.Fatal("runner ctx never observed cancel cause")
	}
	var tcCause *termreason.Cause
	if !errors.As(c.(error), &tcCause) || tcCause.Code != termreason.UserCancel {
		t.Fatalf("context.WithCancelCause structural upgrade: want *termreason.Cause UserCancel on itemCtx even flag off, got %T %v", c, c)
	}

	// flag off 下非 user_cancel 超时不伪造 turn_timeout turn_done 字段（status 保持 legacy runner 状态映射）。
	if err := tc.DismissInterrupt(context.Background()); err != nil {
		t.Fatalf("DismissInterrupt flag off: %v", err)
	}
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
			fn("off-run2-" + item.ItemID)
		}
		<-ctx.Done()
		return TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: "interrupted by user"}, nil
	})
	_, err = tc.PostMessage(context.Background(), "flag off timeout legacy", "", nil, nil)
	if err != nil {
		t.Fatalf("PostMessage 2: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "running 2", func() bool { return tc.Snapshot().Busy })
	if _, err := tc.InterruptWithReason(context.Background(), InterruptRequest{Reason: "turn_timeout", Source: "webapp_timeout", TimeoutSec: 300}); err != nil {
		t.Fatalf("InterruptWithReason turn_timeout flag off: %v", err)
	}
	wp3WaitFor(t, 3*time.Second, "done flag off 2", func() bool { return bus.countType(MsgTurnDone) == 2 })
	td2, _ := bus.findLast(MsgTurnDone)
	if td2.Msg["status"] != "cancelled" {
		t.Fatalf("flag off turn_done status must stay legacy runner status: %v", td2.Msg)
	}
	if _, has := td2.Msg["cancelReason"]; has {
		t.Fatalf("flag off turn_done 2 must NOT carry cancelReason: %v", td2.Msg)
	}
}

// ---------------------------------------------------------------------------
// 7. HTTP 契约：/rc/interrupt、/rc/messages、/rc/config、/rc/state、/rc/health
// ---------------------------------------------------------------------------

func TestR3HTTPInterruptAndHealthContracts(t *testing.T) {
	r3SetFlags(t, true, true, false)
	sid := "r3_http_sess"
	var r3r atomic.Pointer[r3CauseRunner]
	m := wp5NewCustomManager(t, t.TempDir(), wp5Secret, nil, nil, func(m *Manager) {
		m.testOnTurnEngine = func(s string, te TurnEngine) {
			if tc, ok := te.(*TurnController); ok {
				r3r.Store(newR3CauseRunner())
				tc.SetRunnerForTest(r3r.Load())
			}
		}
	})

	// GET /rc/health
	recH := wp5DoReq(m, "GET", sid, []string{"health"}, wp5Secret, nil, nil)
	if recH.Code != http.StatusOK {
		t.Fatalf("health status = %d body=%s", recH.Code, recH.Body.String())
	}
	hb := wp5JSONBody(t, recH)
	if hb["ok"] != true || hb["rcContractVersion"] != float64(2) || hb["budgetContract"] != true || hb["cancelReasonV1"] != true {
		t.Fatalf("health body = %v", hb)
	}

	// 空闲状态 GET /rc/state 带 rcContractVersion=2 与 version=1。
	st0 := wp5JSONBody(t, wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil))
	if st0["rcContractVersion"] != float64(2) || st0["version"] != float64(1) {
		t.Fatalf("state contract version fields = %v %v", st0["rcContractVersion"], st0["version"])
	}

	// 空闲 POST /rc/interrupt（无 expectedTurnId）→ 200 alreadyIdle=true
	recIdle := wp5DoReq(m, "POST", sid, []string{"interrupt"}, wp5Secret, nil, map[string]any{"reason": "user_cancel"})
	if recIdle.Code != http.StatusOK {
		t.Fatalf("idle interrupt status=%d body=%s", recIdle.Code, recIdle.Body.String())
	}
	ib := wp5JSONBody(t, recIdle)
	if ib["ok"] != true || ib["alreadyIdle"] != true || ib["acked"] != true || ib["reason"] != "user_cancel" {
		t.Fatalf("idle interrupt body = %v", ib)
	}

	// 400 校验矩阵
	badCases := []struct {
		body map[string]any
		code string
	}{
		{map[string]any{"reason": "bogus_reason"}, "invalid_cancel_reason"},
		{map[string]any{"mode": "interrupt-and-send", "text": "x", "reason": "turn_timeout"}, "invalid_input"},
		{map[string]any{"mode": "bogus_mode"}, "invalid_input"},
		{map[string]any{"timeoutSec": -5}, "invalid_input"},
	}
	for _, bc := range badCases {
		rec := wp5DoReq(m, "POST", sid, []string{"interrupt"}, wp5Secret, nil, bc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad interrupt %v status = %d want 400 body=%s", bc.body, rec.Code, rec.Body.String())
		}
		b := wp5JSONBody(t, rec)
		if b["code"] != bc.code || b["error"] == "" {
			t.Fatalf("bad interrupt %v body = %v want code %s", bc.body, b, bc.code)
		}
	}

	// 发起一个真实回合（带合法 item budget）
	recMsg := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{
		"text": "http turn", "budget": r3BudgetMap(r3BoundedBudget(budget.SourceAPIRequest, 6, -1, -1)),
	})
	if recMsg.Code != http.StatusAccepted {
		t.Fatalf("POST /rc/messages status=%d body=%s", recMsg.Code, recMsg.Body.String())
	}
	var runningTurnID string
	wp5WaitFor(t, 3*time.Second, "http turn busy", func() bool {
		st := wp5JSONBody(t, wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil))
		if st["busy"] == true {
			tmap, _ := st["turn"].(map[string]any)
			if tmap != nil {
				runningTurnID, _ = tmap["id"].(string)
				bm, _ := tmap["budget"].(map[string]any)
				return bm != nil && runningTurnID != ""
			}
		}
		return false
	})

	// expectedTurnId 不匹配 → 409 turn_mismatch，且回合不被取消
	recMis := wp5DoReq(m, "POST", sid, []string{"interrupt"}, wp5Secret, nil, map[string]any{
		"reason": "turn_timeout", "expectedTurnId": "wrong-turn-id",
	})
	if recMis.Code != http.StatusConflict {
		t.Fatalf("mismatch status=%d want 409 body=%s", recMis.Code, recMis.Body.String())
	}
	mb := wp5JSONBody(t, recMis)
	if mb["error"] != "turn_mismatch" || mb["code"] != "turn_mismatch" || mb["expectedTurnId"] != "wrong-turn-id" || mb["actualTurnId"] != runningTurnID || mb["busy"] != true {
		t.Fatalf("mismatch body = %v (want actualTurnId=%s)", mb, runningTurnID)
	}
	if st := wp5JSONBody(t, wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil)); st["busy"] != true {
		t.Fatal("409 turn_mismatch must not cancel the running turn")
	}

	// 客户端断连（请求 ctx 在调用前已取消）：interrupt 仍完成执行并返回 200。
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	reqDisc := httptest.NewRequest(http.MethodPost, "/api/sessions/"+sid+"/rc/interrupt", bytes.NewBufferString(`{"reason":"turn_timeout","source":"webapp_timeout","timeoutSec":1800,"expectedTurnId":"`+runningTurnID+`"}`))
	reqDisc = reqDisc.WithContext(callerCtx)
	reqDisc.Header.Set("Authorization", "Bearer "+wp5Secret)
	reqDisc.RemoteAddr = "127.0.0.1:12345"
	recDisc := httptest.NewRecorder()
	m.HandleRC(recDisc, reqDisc, sid, []string{"interrupt"})
	if recDisc.Code != http.StatusOK {
		t.Fatalf("disconnected client interrupt status=%d body=%s", recDisc.Code, recDisc.Body.String())
	}
	db := wp5JSONBody(t, recDisc)
	if db["acked"] != true || db["alreadyIdle"] != false || db["turnId"] != runningTurnID || db["reason"] != "turn_timeout" {
		t.Fatalf("interrupt 200 body = %v", db)
	}

	wp5WaitFor(t, 3*time.Second, "http turn settled", func() bool {
		return wp5JSONBody(t, wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil))["busy"] == false
	})
	stAfter := wp5JSONBody(t, wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil))
	lt, _ := stAfter["lastTermination"].(map[string]any)
	if lt == nil || lt["status"] != "failed" || lt["cancelReason"] != "turn_timeout" || lt["cancelSource"] != "webapp_timeout" || lt["turnId"] != runningTurnID {
		t.Fatalf("state lastTermination = %v", stAfter["lastTermination"])
	}
	if _, ok := lt["finishedAt"]; !ok {
		t.Fatalf("lastTermination.finishedAt missing: %v", lt)
	}
	if stAfter["interrupted"] != nil && stAfter["interrupted"] != false {
		t.Fatalf("state.interrupted must be null/absent for turn_timeout, got %v", stAfter["interrupted"])
	}
	if rr := r3r.Load(); rr != nil {
		rr.causeMu.Lock()
		for _, okCtx := range rr.interruptCtxOK {
			if !okCtx {
				t.Fatal("runner InterruptWithCause received already-cancelled ctx (should be WithoutCancel)")
			}
		}
		rr.causeMu.Unlock()
	}

	// 空闲但携带陈旧 expectedTurnId → 409 busy=false
	recIdleMis := wp5DoReq(m, "POST", sid, []string{"interrupt"}, wp5Secret, nil, map[string]any{
		"reason": "user_cancel", "expectedTurnId": runningTurnID,
	})
	if recIdleMis.Code != http.StatusConflict {
		t.Fatalf("idle stale expected status=%d body=%s", recIdleMis.Code, recIdleMis.Body.String())
	}
	imb := wp5JSONBody(t, recIdleMis)
	if imb["busy"] != false || imb["code"] != "turn_mismatch" {
		t.Fatalf("idle mismatch body = %v", imb)
	}
}

func TestR3HTTPBudgetValidationAndFlagMatrix(t *testing.T) {
	invalidBudgets := []map[string]any{
		{"schemaVersion": 2, "source": "api_request"},
		{"schemaVersion": 1, "source": ""},
		{"schemaVersion": 1, "source": "api_request", "maxTurns": map[string]any{"mode": "bounded", "value": 0}},
		{"schemaVersion": 1, "source": "api_request", "maxTurns": map[string]any{"mode": "unlimited", "value": 5}},
		{"schemaVersion": 1, "source": "api_request", "wallTimeoutSec": map[string]any{"mode": "bounded", "value": 2}},
	}
	for _, budgetOn := range []bool{false, true} {
		r3SetFlags(t, budgetOn, false, false)
		sid := fmt.Sprintf("r3_http_budget_%v", budgetOn)
		m := wp5NewCustomManager(t, t.TempDir(), wp5Secret, nil, nil, nil)

		for _, bb := range invalidBudgets {
			rec := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "hi", "budget": bb})
			if rec.Code != http.StatusBadRequest || wp5JSONBody(t, rec)["code"] != "invalid_input" {
				t.Fatalf("flag=%v invalid message budget should be 400 invalid_input, got %d %s", budgetOn, rec.Code, rec.Body.String())
			}
			recC := wp5DoReq(m, "POST", sid, []string{"config"}, wp5Secret, nil, map[string]any{"budget": bb})
			if recC.Code != http.StatusBadRequest {
				t.Fatalf("flag=%v invalid config budget should be 400, got %d %s", budgetOn, recC.Code, recC.Body.String())
			}
		}
		for _, body := range []map[string]any{
			{"maxTurns": -1},
			{"maxTokens": -2},
			{"maxTurns": 5, "budget": map[string]any{"schemaVersion": 1, "source": "api_request", "maxTurns": map[string]any{"mode": "bounded", "value": 10}}},
		} {
			recC := wp5DoReq(m, "POST", sid, []string{"config"}, wp5Secret, nil, body)
			if recC.Code != http.StatusBadRequest {
				t.Fatalf("flag=%v invalid config %v should be 400, got %d %s", budgetOn, body, recC.Code, recC.Body.String())
			}
		}

		validB := r3BudgetMap(r3BoundedBudget(budget.SourceAPIRequest, 9, -1, -1))
		recOK := wp5DoReq(m, "POST", sid, []string{"config"}, wp5Secret, nil, map[string]any{"budget": validB})
		if recOK.Code != http.StatusOK {
			t.Fatalf("flag=%v valid config budget failed: %d %s", budgetOn, recOK.Code, recOK.Body.String())
		}
		stC := wp5JSONBody(t, wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil))
		cfgMap, _ := stC["config"].(map[string]any)
		bm, _ := cfgMap["budget"].(map[string]any)
		if budgetOn && bm == nil {
			t.Fatalf("flag on cfg.Budget should be persisted, cfg=%v", cfgMap)
		}
		if !budgetOn && bm != nil {
			t.Fatalf("flag off cfg.Budget must be ignored, cfg=%v", cfgMap)
		}

		// flag off 合法 message budget 被忽略（OutboxItem.Budget 为 nil）。
		if !budgetOn {
			e, _ := m.getLoadedEntry(sid)
			tc := e.te.(*TurnController)
			r := newWP3StubRunner()
			gate := make(chan struct{})
			r.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
				if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
					fn("blk-" + item.ItemID)
				}
				<-gate
				return TurnRunResult{Status: "completed", Reply: "ok", NumTurns: 1}, nil
			})
			tc.SetRunnerForTest(r)
			r1 := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "blocker"})
			if r1.Code != http.StatusAccepted {
				t.Fatalf("blocker msg failed: %d %s", r1.Code, r1.Body.String())
			}
			wp5WaitFor(t, 3*time.Second, "blocker busy", func() bool { return tc.Snapshot().Busy })
			r2 := wp5DoReq(m, "POST", sid, []string{"messages"}, wp5Secret, nil, map[string]any{"text": "with budget ignored", "budget": validB})
			if r2.Code != http.StatusAccepted {
				t.Fatalf("msg with ignored budget failed: %d %s", r2.Code, r2.Body.String())
			}
			stSnap := tc.Snapshot()
			for _, it := range stSnap.Outbox {
				if it.Text == "with budget ignored" && it.Budget != nil {
					t.Fatalf("flag off HTTP message budget must not reach OutboxItem.Budget: %+v", it.Budget)
				}
			}
			close(gate)
		}
	}
}

// ---------------------------------------------------------------------------
// 8. 共享分类器 classifyNativeOutcomeV1 矩阵
// ---------------------------------------------------------------------------

func TestR3ClassifyNativeOutcomeV1Matrix(t *testing.T) {
	r3SetFlags(t, false, true, false)

	t.Run("normal_completed_terminal_first_protection", func(t *testing.T) {
		bc, cancel := context.WithCancelCause(context.Background())
		cancel(&termreason.Cause{Code: termreason.UserCancel, Source: "user"})
		out := classifyNativeOutcomeV1(bc, bc, "", nil, TurnRunResult{Status: "completed", Reply: "done", NumTurns: 2}, false, 0, 0)
		if out.Status != "completed" || out.CancelReason != "" || out.ErrText != "" {
			t.Fatalf("completed turn flipped by late cancel: %+v", out)
		}
	})

	t.Run("timeout_cause_turn_timeout", func(t *testing.T) {
		base := context.Background()
		bc, cancelT := context.WithTimeoutCause(base, 20*time.Millisecond, &budget.TimeoutCause{Kind: budget.TimeoutKindTurn, LimitSec: 1800, Source: "schedule"})
		defer cancelT()
		time.Sleep(35 * time.Millisecond)
		out := classifyNativeOutcomeV1(bc, base, "", context.DeadlineExceeded, TurnRunResult{}, false, 0, 0)
		if out.Status != "failed" || out.CancelReason != "turn_timeout" || !out.TimedOut || out.CancelSource != "schedule" ||
			!strings.Contains(out.ErrText, "turn_timeout:1800s(source=schedule)") {
			t.Fatalf("timeout cause classification = %+v", out)
		}
	})

	t.Run("explicit_cause_codes", func(t *testing.T) {
		cases := []struct {
			code     termreason.Code
			src      string
			wantSt   string
			wantCode string
		}{
			{termreason.UserCancel, "user", "cancelled", "user_cancel"},
			{termreason.ShutdownDrain, "drain_handler", "cancelled", "shutdown_drain"},
			{termreason.ParentCancel, "parent", "cancelled", "parent_cancel"},
			{termreason.ServiceRestart, "rc_turn_controller", "failed", "service_restart"},
			{termreason.TurnTimeout, "webapp_timeout", "failed", "turn_timeout"},
		}
		for _, tc := range cases {
			rc, cancel := context.WithCancelCause(context.Background())
			cause := &termreason.Cause{Code: tc.code, Source: tc.src}
			if tc.code == termreason.TurnTimeout {
				cause.Limit = "120s"
			}
			cancel(cause)
			out := classifyNativeOutcomeV1(rc, rc, "", context.Canceled, TurnRunResult{}, false, 0, 0)
			if out.Status != tc.wantSt || out.CancelReason != tc.wantCode || out.CancelSource != tc.src {
				t.Fatalf("cause %s: got %+v want status=%s code=%s src=%s", tc.code, out, tc.wantSt, tc.wantCode, tc.src)
			}
		}
	})

	t.Run("bare_parent_cancel_no_custom_cause", func(t *testing.T) {
		rc, cancel := context.WithCancelCause(context.Background())
		cancel(context.Canceled)
		out := classifyNativeOutcomeV1(rc, rc, "", context.Canceled, TurnRunResult{}, false, 0, 0)
		if out.Status != "cancelled" || out.CancelReason != "parent_cancel" {
			t.Fatalf("bare cancel must be parent_cancel, got %+v", out)
		}
	})

	t.Run("legacy_native_local_reasons", func(t *testing.T) {
		r1, c1 := context.WithCancelCause(context.Background())
		c1(errNativeUserInterruptCause)
		o1 := classifyNativeOutcomeV1(r1, r1, CancelReasonUserInterrupt, context.Canceled, TurnRunResult{}, false, 0, 0)
		if o1.Status != "cancelled" || o1.CancelReason != "user_cancel" {
			t.Fatalf("legacy user interrupt = %+v", o1)
		}
		r2, c2 := context.WithCancelCause(context.Background())
		c2(errNativeDisposeCause)
		o2 := classifyNativeOutcomeV1(r2, r2, CancelReasonRunnerDispose, context.Canceled, TurnRunResult{}, false, 0, 0)
		if o2.Status != "cancelled" || o2.CancelReason != "shutdown_drain" {
			t.Fatalf("legacy runner dispose = %+v", o2)
		}
	})

	t.Run("max_tokens_budget_and_upstream_codes", func(t *testing.T) {
		ctx := context.Background()
		b := classifyNativeOutcomeV1(ctx, ctx, "", errors.New("run token budget exhausted"), TurnRunResult{}, true, 50000, 50010)
		if b.Status != "failed" || b.CancelReason != "max_tokens" || !strings.Contains(b.ErrText, "max_tokens_exhausted") {
			t.Fatalf("max tokens classification = %+v", b)
		}
		fb := classifyNativeOutcomeV1(ctx, ctx, "", errors.New("llm stream failed: upstream_first_byte_timeout after 30s"), TurnRunResult{}, false, 0, 0)
		if fb.Status != "failed" || fb.CancelReason != "first_byte_timeout" {
			t.Fatalf("first byte timeout classification = %+v", fb)
		}
		mt := classifyNativeOutcomeV1(ctx, ctx, "", nil, TurnRunResult{Status: "failed", ErrText: "max_turns reached"}, false, 0, 0)
		if mt.Status != "failed" || mt.CancelReason != "max_turns" {
			t.Fatalf("max_turns classification = %+v", mt)
		}
	})
}

// ---------------------------------------------------------------------------
// 9. NativeRunner 与 native_detached 归因一致性、帧往返、detachedProxy
// ---------------------------------------------------------------------------

type r3FakeStreamer struct {
	mu    sync.Mutex
	gotOV engine.RunOverrides
}

func (s *r3FakeStreamer) ReserveAndRunStream(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
	if ov, ok := engine.RunOverridesFromContext(ctx); ok {
		s.mu.Lock()
		s.gotOV = ov
		s.mu.Unlock()
	}
	<-ctx.Done()
	return "", "", context.Cause(ctx)
}

func (s *r3FakeStreamer) LastRunTurnCount(string) int { return 2 }

func TestR3NativeRunnerRunTurnBudgetAndNativeDetachedConsistency(t *testing.T) {
	r3SetFlags(t, true, true, false)

	cases := []*termreason.Cause{
		{Code: termreason.UserCancel, Source: "user"},
		{Code: termreason.ShutdownDrain, Source: "drain_handler"},
		{Code: termreason.ParentCancel, Source: "parent"},
		{Code: termreason.TurnTimeout, Source: "webapp_timeout", Limit: "300s"},
		{Code: termreason.WallTimeout, Source: "review_budget", Limit: "900s"},
		{Code: termreason.ServiceRestart, Source: "supervisor"},
	}
	for i, cause := range cases {
		// Track A: NativeRunner 完整 RunTurn + InterruptWithCause
		st := &r3FakeStreamer{}
		nr := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "r3_nd_cons", Logf: func(string, ...any) {}}, SessionConfig{MaxTurns: 40, MaxTokens: 8000}, st)
		ch := make(chan TurnRunResult, 1)
		go func() {
			res, _ := nr.RunTurn(context.Background(), OutboxItem{
				TurnID: fmt.Sprintf("t-cons-%d", i), ItemID: "it",
				Text:   "hello",
				Budget: r3BoundedBudget(budget.SourceAPIRequest, 0, -1, -1),
			})
			ch <- res
		}()
		wp3WaitFor(t, 2*time.Second, "streamer started", func() bool {
			nr.mu.Lock()
			hasCancel := nr.cancel != nil
			nr.mu.Unlock()
			st.mu.Lock()
			hasOV := st.gotOV.MaxTurnsOverride != nil
			st.mu.Unlock()
			return hasCancel && hasOV
		})
		if err := nr.InterruptWithCause(context.Background(), cause); err != nil {
			t.Fatalf("NativeRunner InterruptWithCause: %v", err)
		}
		var outA TurnRunResult
		select {
		case outA = <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("NativeRunner RunTurn timeout for %s", cause.Code)
		}
		st.mu.Lock()
		ov := st.gotOV
		st.mu.Unlock()
		if ov.MaxTurnsOverride == nil || *ov.MaxTurnsOverride != 0 || ov.MaxTokensOverride != nil || ov.MaxTokens != 0 {
			t.Fatalf("NativeRunner unlimited budget overrides wrong: %+v", ov)
		}

		// Track B: detachedNativeHost 取消句柄（cancelTurn + InterruptWithCause）+ 共享分类器。
		runCtxB, cancelB := context.WithCancelCause(context.Background())
		h := detachedNewNativeHost(detachedNativeHostOpts{sessionID: "r3_nd_cons_det"})
		h.mu.Lock()
		h.cancelTurn = cancelB
		h.mu.Unlock()
		_ = h.InterruptWithCause(context.Background(), cause)
		rawCauseB := context.Cause(runCtxB)
		outB := classifyNativeOutcomeV1(runCtxB, runCtxB, "", rawCauseB, TurnRunResult{}, false, 0, 0)
		cancelB(context.Canceled)
		outB.ErrText = cliSanitizeLogLine(outB.ErrText)

		if outA.Status != outB.Status || outA.CancelReason != outB.CancelReason || outA.CancelSource != outB.CancelSource {
			t.Fatalf("native vs native_detached attribution mismatch for %s:\n native=(%s,%s,%s,err=%s)\n det   =(%s,%s,%s,err=%s)",
				cause.Code, outA.Status, outA.CancelReason, outA.CancelSource, outA.ErrText, outB.Status, outB.CancelReason, outB.CancelSource, outB.ErrText)
		}
		wantSt := termreason.StatusFor(cause.Code)
		if outA.Status != wantSt || outA.CancelReason != string(cause.Code) {
			t.Fatalf("unexpected status/code for %s: %+v", cause.Code, outA)
		}
	}

	// flag off: NativeRunner.InterruptWithCause 走 legacy Interrupt("stop")（设置 nativeRunCancelCause 而非自定义 cause）
	r3SetFlags(t, true, false, false)
	nrOff := &NativeRunner{}
	_, cancelOff := context.WithCancelCause(context.Background())
	nrOff.mu.Lock()
	nrOff.cancel = cancelOff
	nrOff.mu.Unlock()
	if err := nrOff.InterruptWithCause(context.Background(), &termreason.Cause{Code: termreason.ShutdownDrain, Source: "x"}); err != nil {
		t.Fatalf("flag off InterruptWithCause: %v", err)
	}
	nrOff.mu.Lock()
	localReason := nrOff.cancelReason
	nrOff.mu.Unlock()
	if localReason != CancelReasonUserInterrupt {
		t.Fatalf("flag off InterruptWithCause must delegate to legacy Interrupt(stop) setting local cancelReason=user_interrupt, got %q", localReason)
	}
}

type r3StreamerOK struct {
	mu sync.Mutex
	ov engine.RunOverrides
}

func (s *r3StreamerOK) ReserveAndRunStream(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
	if ov, ok := engine.RunOverridesFromContext(ctx); ok {
		s.mu.Lock()
		s.ov = ov
		s.mu.Unlock()
	}
	return "reply-ok", "run-ok", nil
}
func (s *r3StreamerOK) LastRunTurnCount(string) int { return 1 }

func TestR3NativeRunnerNormalCompleted(t *testing.T) {
	r3SetFlags(t, true, true, false)
	stOK := &r3StreamerOK{}
	nr := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "r3_native_ok", Logf: func(string, ...any) {}}, SessionConfig{MaxTurns: 40, MaxTokens: 9000}, stOK)
	res, err := nr.RunTurn(context.Background(), OutboxItem{
		TurnID: "t-ok", Text: "hi",
		Budget: r3BoundedBudget(budget.SourceAPIRequest, 0, -1, -1),
	})
	if err != nil || res.Status != "completed" {
		t.Fatalf("NativeRunner normal completed: %+v err=%v", res, err)
	}
	stOK.mu.Lock()
	ov := stOK.ov
	stOK.mu.Unlock()
	if ov.MaxTurnsOverride == nil || *ov.MaxTurnsOverride != 0 {
		t.Fatalf("unlimited MaxTurnsOverride not passed to streamer ctx: %+v", ov)
	}
	if ov.MaxTokensOverride != nil || ov.MaxTokens != 0 {
		t.Fatalf("per-request maxTokens must not be overwritten by run token budget: %+v", ov)
	}
}

func TestR3SupervisorAndDetachedFrameRoundTrip(t *testing.T) {
	for _, flagOn := range []bool{true, false} {
		in := TurnRunResult{
			Status: "failed", CancelReason: "turn_timeout", CancelSource: "webapp_timeout",
			ErrText: "turn_timeout:1800s(source=webapp_timeout)", TimedOut: true, NumTurns: 3,
		}
		frame := map[string]any{
			"type": "__rc_turn_result", "status": in.Status, "numTurns": in.NumTurns, "error": in.ErrText,
		}
		supervisorAttachAttributionFields(frame, in, flagOn)
		b, _ := json.Marshal(frame)
		var decoded map[string]any
		if err := json.Unmarshal(b, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		out, _ := detachedParseResultFrame(decoded)
		if out.CancelReason != "turn_timeout" || out.CancelSource != "webapp_timeout" || !out.TimedOut || out.Status != "failed" {
			t.Fatalf("round-trip flagOn=%v lost attribution: %+v", flagOn, out)
		}

		legacyU := TurnRunResult{Status: "cancelled", CancelReason: CancelReasonUserInterrupt}
		fU := map[string]any{"status": "cancelled"}
		supervisorAttachAttributionFields(fU, legacyU, flagOn)
		_, hasCR := fU["cancelReason"]
		if hasCR != flagOn {
			t.Fatalf("user_interrupt frame cancelReason presence=%v want %v (flagOn=%v)", hasCR, flagOn, flagOn)
		}
	}
}

func TestR3DetachedProxyCtxDoneAndInterruptFrame(t *testing.T) {
	r3SetFlags(t, false, true, false)

	f, err := os.CreateTemp(t.TempDir(), "r3-detached-stdin")
	if err != nil {
		t.Fatalf("temp file: %v", err)
	}
	defer f.Close()

	cases := []struct {
		cause    error
		flagOn   bool
		wantSt   string
		wantCode string
	}{
		{&termreason.Cause{Code: termreason.UserCancel, Source: "user"}, true, "cancelled", "user_cancel"},
		{&termreason.Cause{Code: termreason.TurnTimeout, Source: "webapp_timeout", Limit: "120s"}, true, "failed", "turn_timeout"},
		{context.Canceled, false, "cancelled", ""},
	}
	for i, c := range cases {
		r3SetFlags(t, false, c.flagOn, false)
		p := &detachedProxy{
			cfg:       SessionConfig{},
			waiters:   map[string]*detachedTurnWaiter{},
			stdinFile: f,
		}
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(c.cause)
		out, runErr := p.RunTurn(ctx, OutboxItem{TurnID: fmt.Sprintf("t-dp-%d", i), ItemID: fmt.Sprintf("i-dp-%d", i), Text: "x"})
		if runErr != nil {
			t.Fatalf("RunTurn err: %v", runErr)
		}
		if out.Status != c.wantSt || out.CancelReason != c.wantCode {
			t.Fatalf("detachedProxy ctx.Done case %d got %+v want status=%s code=%s", i, out, c.wantSt, c.wantCode)
		}
	}
	r3SetFlags(t, false, true, false)

	p := &detachedProxy{cfg: SessionConfig{}, waiters: map[string]*detachedTurnWaiter{}, stdinFile: f}
	if err := p.InterruptWithCause(context.Background(), &termreason.Cause{Code: termreason.TurnTimeout, Source: "webapp_timeout", Limit: "1800s"}); err != nil {
		t.Fatalf("detachedProxy InterruptWithCause: %v", err)
	}
	p.SetBudgetContract(r3BoundedBudget(budget.SourceSessionConfig, 15, -1, -1))
	p.SetBudgetLimits(15, 5000)
	if got := p.currentConfig().MaxTurns; got != 15 {
		t.Fatalf("SetBudgetLimits MaxTurns = %d want 15", got)
	}
}

// ---------------------------------------------------------------------------
// 10. 并发 Interrupt vs 回合完成（-race 重复运行验证无 panic / 无误归因 / 状态自洽）
// ---------------------------------------------------------------------------

func TestR3ConcurrentInterruptVsCompletionRace(t *testing.T) {
	for _, mode := range []struct {
		name     string
		flagOn   bool
		reason   string
		wantIdle bool
	}{
		{"turn_timeout_flag_on", true, "turn_timeout", true},
		{"shutdown_drain_flag_on", true, string(termreason.ShutdownDrain), true},
		{"user_cancel_flag_on", true, "user_cancel", false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			r3SetFlags(t, false, mode.flagOn, false)
			const inner = 12
			for i := 0; i < inner; i++ {
				t.Run(fmt.Sprintf("iter-%d", i), func(t *testing.T) {
					tc, _, bus, _ := wp3NewController(t, fmt.Sprintf("r3_race_%s_%d", mode.name, i), nil)
					release := make(chan struct{})
					started := make(chan struct{})
					stub := newWP3StubRunner()
					stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
						if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
							fn("race-run-" + item.ItemID)
						}
						close(started)
						select {
						case <-release:
							return TurnRunResult{Reply: "finished cleanly", NumTurns: 1, Status: "completed"}, nil
						case <-ctx.Done():
							return TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: "cancelled by ctx", CancelReason: CancelReasonUserInterrupt}, ctx.Err()
						}
					})
					tc.SetRunnerForTest(stub)
					pres, err := tc.PostMessage(context.Background(), "race turn", "", nil, nil)
					if err != nil {
						t.Fatalf("PostMessage: %v", err)
					}
					<-started

					var wg sync.WaitGroup
					wg.Add(2)
					go func() {
						defer wg.Done()
						close(release) // 模拟回合几乎同时完成
					}()
					go func() {
						defer wg.Done()
						_, _ = tc.InterruptWithReason(context.Background(), InterruptRequest{
							Reason: mode.reason, ExpectedTurnID: pres.TurnID, Source: "race_test", TimeoutSec: 120,
						})
					}()
					wg.Wait()
					wp3WaitFor(t, 3*time.Second, "turn settled", func() bool { return !tc.Snapshot().Busy })
					wp3WaitFor(t, 3*time.Second, "turn_done emitted", func() bool { return bus.countType(MsgTurnDone) == 1 })

					st := tc.Snapshot()
					if st.Busy || st.Turn != nil {
						t.Fatalf("settled turn left busy/Turn state: busy=%v turn=%+v", st.Busy, st.Turn)
					}
					if st.LastTermination == nil {
						t.Fatal("LastTermination missing after race")
					}
					lt := st.LastTermination
					switch lt.Status {
					case "completed":
						if lt.CancelReason != "" || st.Phase != PhaseIdle || st.Interrupted != nil {
							t.Fatalf("completed race result inconsistent: lt=%+v phase=%s inter=%+v", lt, st.Phase, st.Interrupted)
						}
						td, _ := bus.findLast(MsgTurnDone)
						if td.Msg["status"] != "completed" {
							t.Fatalf("turn_done status mismatch with LastTermination: %v vs %+v", td.Msg, lt)
						}
					default:
						td, _ := bus.findLast(MsgTurnDone)
						if td.Msg["status"] != lt.Status {
							t.Fatalf("turn_done status %v != LastTermination.Status %s", td.Msg["status"], lt.Status)
						}
						if mode.reason != "user_cancel" {
							// 非 user_cancel 取消在 flag on 下绝不能产生 PhaseInterrupted / InterruptedInfo / MsgInterrupted。
							if lt.CancelReason == string(termreason.UserCancel) {
								// 只有 runner 自己以 CancelReasonUserInterrupt 返回时才允许 user_cancel
							}
							if lt.CancelReason != "user_cancel" {
								if st.Phase != PhaseIdle || st.Interrupted != nil || bus.countType(MsgInterrupted) != 0 {
									t.Fatalf("non-user_cancel cancellation must go PhaseIdle without card: lt=%+v phase=%s", lt, st.Phase)
								}
							}
						}
					}
				})
			}
		})
	}
}
