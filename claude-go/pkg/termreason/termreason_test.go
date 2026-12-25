package termreason_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
	"github.com/anthropic/claude-go/pkg/types"
)

func TestTenCodesExactAndStatusMapping(t *testing.T) {
	want := []string{
		"user_cancel", "shutdown_drain", "turn_timeout", "wall_timeout", "max_turns",
		"max_tokens", "first_byte_timeout", "upstream_error", "service_restart", "parent_cancel",
	}
	gotCodes := termreason.AllCodes()
	if len(gotCodes) != 10 {
		t.Fatalf("必须冻结 10 个码，got %d", len(gotCodes))
	}
	for i, s := range want {
		if string(gotCodes[i]) != s {
			t.Fatalf("第 %d 码 got %q want %q", i, gotCodes[i], s)
		}
		if !termreason.IsValidCode(s) {
			t.Fatalf("IsValidCode(%s) 应为 true", s)
		}
	}
	if termreason.IsValidCode("interrupted") || termreason.IsValidCode("") {
		t.Fatal("非法码不应通过 IsValidCode")
	}
	cancelled := map[termreason.Code]bool{
		termreason.UserCancel: true, termreason.ShutdownDrain: true, termreason.ParentCancel: true,
	}
	for _, c := range gotCodes {
		st := termreason.StatusFor(c)
		if cancelled[c] && st != "cancelled" {
			t.Errorf("%s status 应为 cancelled，got %s", c, st)
		}
		if !cancelled[c] && st != "failed" {
			t.Errorf("%s status 应为 failed，got %s", c, st)
		}
		if termreason.DefaultSource(c) == "" {
			t.Errorf("%s 默认 cancel_source 不应为空", c)
		}
	}
}

func TestContextCauseSemanticsPreserved(t *testing.T) {
	base := context.Background()
	tctx, cancelT := context.WithTimeoutCause(base, 20*time.Millisecond, &budget.TimeoutCause{Kind: "turn_timeout", LimitSec: 1800, Source: "schedule"})
	defer cancelT()
	<-tctx.Done()
	if tctx.Err() != context.DeadlineExceeded || !errors.Is(tctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("WithTimeoutCause 后 ctx.Err() 必须仍是 context.DeadlineExceeded: %v", tctx.Err())
	}
	if termreason.FromContext(tctx) != termreason.TurnTimeout {
		t.Fatalf("FromContext 超时应为 turn_timeout，got %s", termreason.FromContext(tctx))
	}

	cctx, cancelC := termreason.WithCancelCause(base)
	termreason.CancelWithCause(cancelC, termreason.UserCancel, "user")
	if cctx.Err() != context.Canceled {
		t.Fatalf("WithCancelCause 后 ctx.Err() 必须仍是 context.Canceled: %v", cctx.Err())
	}
	c := termreason.CauseFromContext(cctx)
	if c == nil || c.Code != termreason.UserCancel || c.Source != "user" {
		t.Fatalf("CauseFromContext 提取失败: %+v", c)
	}
	if termreason.FromContext(cctx) != termreason.UserCancel {
		t.Fatalf("FromContext 应优先自定义 cause 的 Code: %s", termreason.FromContext(cctx))
	}
	if context.Cause(cctx) == nil {
		t.Fatal("context.Cause 不应为空")
	}
	// 纯 WithCancelCause 传 context.Canceled 兜底行为
	plainCtx, cancelPlain := context.WithCancelCause(base)
	cancelPlain(context.Canceled)
	if termreason.FromContext(plainCtx) != termreason.ParentCancel {
		t.Fatalf("context.Canceled cause 应归一为 parent_cancel，got %s", termreason.FromContext(plainCtx))
	}
}

func TestCauseJSONRoundTrip(t *testing.T) {
	orig := &termreason.Cause{Code: termreason.TurnTimeout, Source: "schedule", Limit: "1800s", Detail: "预算到期", Err: errors.New("底层错误不入 JSON")}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var back termreason.Cause
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("带 Err 字段的 Cause JSON round-trip 不应失败: %v", err)
	}
	if back.Code != orig.Code || back.Source != orig.Source || back.Limit != orig.Limit {
		t.Fatalf("round-trip 字段丢失: %+v", back)
	}
	causeTimeout := &termreason.Cause{Code: termreason.TurnTimeout, Limit: "1800s", Source: "schedule"}
	if got := causeTimeout.Error(); got != "turn_timeout:1800s(source=schedule)" {
		t.Fatalf("Cause.Error 格式不符: %q", got)
	}
}

func TestReasonErrorIsAndUnwrap(t *testing.T) {
	baseErr := errors.New("io broken")
	for _, c := range []termreason.Code{termreason.UserCancel, termreason.ShutdownDrain, termreason.ParentCancel} {
		re := termreason.NewReasonError(c, "user", "", baseErr)
		if !errors.Is(re, termreason.ErrCancelled) || !errors.Is(re, context.Canceled) {
			t.Errorf("%s 应 Is(ErrCancelled) 与 Is(context.Canceled)", c)
		}
		if errors.Is(re, context.DeadlineExceeded) {
			t.Errorf("%s 不应 Is(DeadlineExceeded)", c)
		}
		if !errors.Is(re, baseErr) || !errors.As(re, new(*termreason.ReasonError)) {
			t.Errorf("%s Unwrap 应保留底层 cause", c)
		}
	}
	for _, c := range []termreason.Code{termreason.TurnTimeout, termreason.WallTimeout} {
		re := termreason.NewReasonError(c, "botruntime", "turn_timeout:1800s(source=botruntime)", baseErr)
		if !errors.Is(re, context.DeadlineExceeded) || !errors.Is(re, termreason.ErrTimeout) || !errors.Is(re, termreason.ErrRunTimeout) {
			t.Errorf("%s 应 Is(DeadlineExceeded) 与 Is(ErrTimeout)", c)
		}
		if errors.Is(re, context.Canceled) {
			t.Errorf("%s 不应 Is(Canceled)", c)
		}
	}
}

// 验证 sessionapi 未来实现 RunCancelledError 薄包装的模式：嵌入 *ReasonError 并自定义 Is，
// 不 import sessionapi 也能同时满足 errors.As(*ReasonError) 与外部 ErrRunCancelled 兼容。
type fakeRunCancelledError struct {
	*termreason.ReasonError
}

var errFakeRunCancelled = errors.New("webapp_session_run_cancelled")

func (f *fakeRunCancelledError) Error() string { return f.ReasonError.Error() }
func (f *fakeRunCancelledError) Is(target error) bool {
	if target == errFakeRunCancelled {
		return true
	}
	return f.ReasonError.Is(target)
}
func (f *fakeRunCancelledError) Unwrap() error { return f.ReasonError }

func TestEmbeddedReasonErrorCompatibility(t *testing.T) {
	inner := termreason.NewReasonError(termreason.UserCancel, "user", "user_cancel: user stop", nil)
	err := &fakeRunCancelledError{ReasonError: inner}
	if !errors.Is(err, errFakeRunCancelled) || !errors.Is(err, context.Canceled) {
		t.Fatal("薄包装应同时命中 ErrRunCancelled 与 context.Canceled")
	}
	status, code, _, _ := termreason.ClassifyTurnEnd(context.Background(), err, nil)
	if status != "cancelled" || code != termreason.UserCancel {
		t.Fatalf("嵌入 ReasonError 经 ClassifyTurnEnd 识别失败: %s %s", status, code)
	}
}

func TestPriorityLevels(t *testing.T) {
	bg := context.Background()
	// 2. runCtx user_cancel cause 优先于 types.Terminal 的 max_turns 与 api.ErrFirstTokenTimeout
	rctx, rcancel := context.WithCancelCause(bg)
	rcancel(&termreason.Cause{Code: termreason.UserCancel, Source: "user"})
	status, code, src, msg := termreason.ClassifyTurnEnd(rctx, api.ErrFirstTokenTimeout, types.Terminal{Reason: "max_turns", MaxTurnsLimit: 40})
	if status != "cancelled" || code != termreason.UserCancel || src != "user" || msg != "user_cancel" {
		t.Fatalf("runCtx cause 优先级失败: %s %s %s %s", status, code, src, msg)
	}

	// 3. 父 ctx 自然到期（无 TimeoutCause）→ turn_timeout；裸 cancel → parent_cancel
	dctx, dcancel := context.WithTimeout(bg, time.Millisecond)
	defer dcancel()
	<-dctx.Done()
	_, code, _, _ = termreason.ClassifyTurnEnd(dctx, nil, nil)
	if code != termreason.TurnTimeout {
		t.Fatalf("父 ctx DeadlineExceeded 应为 turn_timeout，got %s", code)
	}
	bctx, bcancel := context.WithCancel(bg)
	bcancel()
	status, code, _, _ = termreason.ClassifyTurnEnd(bctx, nil, nil)
	if status != "cancelled" || code != termreason.ParentCancel {
		t.Fatalf("裸 cancel 应为 cancelled/parent_cancel，got %s %s", status, code)
	}

	// 4. 引擎终态 max_turns / max_tokens
	st, c, _, msg := termreason.ClassifyTurnEnd(bg, nil, types.Terminal{Reason: "max_turns", MaxTurnsLimit: 60})
	if st != "failed" || c != termreason.MaxTurns || !strings.Contains(msg, "60") {
		t.Fatalf("max_turns 归因失败: %s %s %s", st, c, msg)
	}
	_, c, _, _ = termreason.ClassifyTurnEnd(bg, nil, types.Terminal{Reason: "max_tokens"})
	if c != termreason.MaxTokens {
		t.Fatalf("max_tokens 归因失败: %s", c)
	}
}

func TestCS03aBudgetTimeoutBeatsRetryExhausted100x(t *testing.T) {
	for _, kind := range []string{"turn_timeout", "wall_timeout"} {
		wantCode := termreason.TurnTimeout
		if kind == "wall_timeout" {
			wantCode = termreason.WallTimeout
		}
		for i := 0; i < 100; i++ {
			bctx, cancel := context.WithTimeoutCause(context.Background(), 10*time.Millisecond,
				&budget.TimeoutCause{Kind: kind, LimitSec: 1800, Source: "schedule"})
			<-bctx.Done()
			// barrier：确认 budget 到期后才模拟上游迟到返回 retry budget 耗尽
			runCtx, runCancel := context.WithCancelCause(bctx)
			defer runCancel(context.Canceled)
			err := fmt.Errorf("retry loop: %w", api.ErrRetryBudgetExhausted)
			st, code, src, msg := termreason.ClassifyTurnEnd(runCtx, err, nil)
			cancel()
			if code != wantCode || st != "failed" || src != "schedule" || !strings.HasPrefix(msg, string(wantCode)) {
				t.Fatalf("第 %d 次 CS-03a 失败: st=%s code=%s src=%s msg=%s", i, st, code, src, msg)
			}
		}
	}
}

func TestCS03bFirstByteTimeoutSentinelForms100x(t *testing.T) {
	bctx, cancel := context.WithTimeoutCause(context.Background(), 20*time.Second, &budget.TimeoutCause{Kind: "turn_timeout", LimitSec: 20, Source: "role_meta"})
	defer cancel()
	// 原版 %v 拼接陷阱：errors.Is(ErrFirstTokenTimeout) 为 false，仅文本包含 upstream_first_byte_timeout
	pctV := fmt.Errorf("%w (last error: %v)", api.ErrRetryBudgetExhausted, api.ErrFirstTokenTimeout)
	if errors.Is(pctV, api.ErrFirstTokenTimeout) {
		t.Fatal("前置假设错误：原版百分号 v 拼接不应被 errors.Is 命中")
	}
	pctW := fmt.Errorf("%w (last error: %w)", api.ErrRetryBudgetExhausted, api.ErrFirstTokenTimeout)
	for i := 0; i < 100; i++ {
		for _, err := range []error{pctV, pctW, fmt.Errorf("wrap: %w", api.ErrFirstTokenTimeout)} {
			st, code, src, _ := termreason.ClassifyTurnEnd(bctx, err, nil)
			if st != "failed" || code != termreason.FirstByteTimeout || src != "llm_client" {
				t.Fatalf("第 %d 次 CS-03b 失败 err=%v: st=%s code=%s src=%s", i, err, st, code, src)
			}
			// 也验证 terminal.Error 字段携带哨兵、外层 err 为 nil 的情况
			st2, code2, _, _ := termreason.ClassifyTurnEnd(bctx, nil, types.Terminal{Reason: "model_error", Error: err})
			if st2 != "failed" || code2 != termreason.FirstByteTimeout {
				t.Fatalf("terminal.Error 通道 CS-03b 失败: %s %s", st2, code2)
			}
		}
	}
}

func TestCS03cConcurrentInterruptBeatsUpstream429(t *testing.T) {
	for i := 0; i < 100; i++ {
		rctx, cancel := context.WithCancelCause(context.Background())
		err429 := errors.New("429 too many requests: rate limit exceeded")
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			termreason.CancelWithCause(cancel, termreason.UserCancel, "user")
		}()
		close(start)
		cancelDone := make(chan struct{})
		go func() { <-rctx.Done(); close(cancelDone) }()
		<-cancelDone
		wg.Wait()
		// 用户取消与 429 错误同时就绪时，Interrupt cause 必须胜出
		st, code, src, _ := termreason.ClassifyTurnEnd(rctx, err429, nil)
		if st != "cancelled" || code != termreason.UserCancel || src != "user" {
			t.Fatalf("第 %d 次 CS-03c 失败: %s %s %s", i, st, code, src)
		}
	}
}

func TestCS03dTerminalFirstProtection(t *testing.T) {
	bctx, cancel := context.WithTimeoutCause(context.Background(), 5*time.Millisecond, &budget.TimeoutCause{Kind: "turn_timeout", LimitSec: 1800, Source: "schedule"})
	defer cancel()
	<-bctx.Done()
	// 已完成落盘 succeeded 后，并发打入超时/用户取消/迟到 cancel 均不得翻转
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			cctx, ccancel := context.WithCancelCause(context.Background())
			ccancel(&termreason.Cause{Code: termreason.UserCancel, Source: "user"})
			for i := 0; i < 100; i++ {
				st1, c1, _, _ := termreason.ClassifyTurnEnd(bctx, nil, types.Terminal{Reason: "completed"})
				if st1 != "completed" || c1 != "" {
					t.Errorf("g=%d i=%d 完成终态被超时翻转: %s %s", g, i, st1, c1)
					return
				}
				st2, c2, _, _ := termreason.ClassifyTurnEnd(cctx, nil, termreason.TerminalInfo{Status: "completed"})
				if st2 != "completed" || c2 != "" {
					t.Errorf("g=%d i=%d 完成终态被取消翻转: %s %s", g, i, st2, c2)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestCS03eFallbackAndNullBoundary(t *testing.T) {
	bg := context.Background()
	// 老错误文本 max_turns_exhausted(40) 兼容归类
	st, c, _, _ := termreason.ClassifyTurnEnd(bg, errors.New("max_turns_exhausted(40)"), nil)
	if st != "failed" || c != termreason.MaxTurns {
		t.Fatalf("max_turns_exhausted(40) 文本应归为 max_turns: %s %s", st, c)
	}
	// 普通业务/代码校验错误 → failed 且 code=""（NULL 边界）
	st, c, _, msg := termreason.ClassifyTurnEnd(bg, errors.New("字段 budget.wallTimeoutSec 校验失败：越界"), nil)
	if st != "failed" || c != "" || !strings.Contains(msg, "校验失败") {
		t.Fatalf("普通业务错误应 cancel_reason=NULL: %s %q %s", st, c, msg)
	}
	// 普通代码错误（英文、无网络关键词）
	_, c, _, _ = termreason.ClassifyTurnEnd(bg, errors.New("assertion failed: nil pointer"), nil)
	if c != "" {
		t.Fatalf("代码断言错误不应被归为取消/上游码: %s", c)
	}
	// 非 ctx 下的 context.DeadlineExceeded 错误链 → turn_timeout
	_, c, _, _ = termreason.ClassifyTurnEnd(bg, fmt.Errorf("http call: %w", context.DeadlineExceeded), nil)
	if c != termreason.TurnTimeout {
		t.Fatalf("包装 DeadlineExceeded 应为 turn_timeout，got %s", c)
	}
	// FromContext / ClassifyContext / SourceOf
	if termreason.FromContext(context.Background()) != "" || termreason.ClassifyContext(context.Background(), nil) != "" {
		t.Fatal("未取消且无错误的 ctx 不应产生原因码")
	}
	bctx, bc := context.WithTimeoutCause(bg, 10*time.Millisecond, &budget.TimeoutCause{Kind: "turn_timeout", LimitSec: 60, Source: "role_meta"})
	defer bc()
	<-bctx.Done()
	rctx, rc := context.WithCancelCause(bctx)
	defer rc(context.Canceled)
	if s := termreason.SourceOf(bctx, rctx, termreason.TurnTimeout); s != "role_meta" {
		t.Fatalf("SourceOf 超时应取 budgetCtx Source，got %s", s)
	}
	if s := termreason.SourceOf(bctx, rctx, termreason.MaxTurns); s != "engine" {
		t.Fatalf("SourceOf max_turns 应回落默认 engine，got %s", s)
	}
	if code := termreason.ClassifyContext(bg, api.ErrRetryBudgetExhausted); code != termreason.UpstreamError {
		t.Fatalf("纯 ErrRetryBudgetExhausted 应为 upstream_error，got %s", code)
	}
}
