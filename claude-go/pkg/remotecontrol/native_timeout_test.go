package remotecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

// native_timeout_test.go — NativeRunner 超时 / 本地用户取消 / 父 ctx 取消归因单测。
// 全部使用进程内 fake nativeStreamer，绝不访问真实模型网关或 :18089/:18989。

type nativeTimeoutStreamer struct {
	fn func(ctx context.Context) (string, string, error)
}

func (s *nativeTimeoutStreamer) ReserveAndRunStream(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (string, string, error) {
	return s.fn(ctx)
}

func TestNativeRunnerParentDeadlineTimeout(t *testing.T) {
	// 模拟真实父 ctx 带 deadline（如调度 timeoutSec 1800s 墙钟超时）：阻塞到 ctx.Done 并返回 ctx.Err()。
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	st := &nativeTimeoutStreamer{fn: func(ctx context.Context) (string, string, error) {
		<-ctx.Done()
		return "部分输出", "run_timeout", ctx.Err()
	}}
	r := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "s_timeout"}, SessionConfig{}, st)

	res, err := r.RunTurn(ctx, OutboxItem{TurnID: "turn_timeout_1", Text: "run"})
	if err != nil {
		t.Fatalf("RunTurn Go err = %v, want nil（业务终态走 res.Status）", err)
	}
	if res.Status != "failed" {
		t.Fatalf("超时 Status = %q, want failed（不得再落 cancelled）", res.Status)
	}
	if strings.Contains(res.ErrText, "interrupted by user") {
		t.Fatalf("超时 ErrText 仍含 'interrupted by user': %q", res.ErrText)
	}
	if !strings.HasPrefix(res.ErrText, "turn_timeout:") || !strings.Contains(res.ErrText, "deadline exceeded") {
		t.Fatalf("超时 ErrText = %q, want turn_timeout: 前缀且含 deadline exceeded", res.ErrText)
	}
	if res.CancelReason != CancelReasonTimeout || !res.TimedOut {
		t.Fatalf("超时字段不正确: %+v (want CancelReason=%q, TimedOut=true)", res, CancelReasonTimeout)
	}
	if res.Reply != "部分输出" {
		t.Fatalf("超时应保留部分回复, Reply = %q", res.Reply)
	}

	// 验证 JSON 序列化字段名（webapp / detached 反序列化契约）
	b, mErr := json.Marshal(res)
	if mErr != nil {
		t.Fatalf("marshal: %v", mErr)
	}
	js := string(b)
	if !strings.Contains(js, `"cancelReason":"timeout"`) || !strings.Contains(js, `"timedOut":true`) || strings.Contains(js, `"cancelled":true`) {
		t.Fatalf("TurnRunResult JSON 不符合预期: %s", js)
	}
}

func TestNativeRunnerLocalInterruptCancellation(t *testing.T) {
	entered := make(chan struct{})
	st := &nativeTimeoutStreamer{fn: func(ctx context.Context) (string, string, error) {
		close(entered)
		<-ctx.Done()
		return "已取消前输出", "run_cancel", ctx.Err()
	}}
	r := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "s_interrupt"}, SessionConfig{}, st)

	type out struct {
		res TurnRunResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := r.RunTurn(context.Background(), OutboxItem{TurnID: "turn_cancel_1", Text: "run"})
		done <- out{res, err}
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("streamer 未进入")
	}
	if err := r.Interrupt(context.Background(), "stop"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}

	select {
	case got := <-done:
		if got.err != nil || got.res.Status != "cancelled" {
			t.Fatalf("用户取消结果 = %+v, err=%v, want Status=cancelled, err=nil", got.res, got.err)
		}
		if got.res.ErrText != "interrupted by user" {
			t.Fatalf("用户主动取消 ErrText = %q, want 'interrupted by user'", got.res.ErrText)
		}
		if got.res.CancelReason != CancelReasonUserInterrupt || got.res.TimedOut {
			t.Fatalf("用户取消字段不正确: %+v (want CancelReason=user_interrupt, TimedOut=false)", got.res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Interrupt 后 RunTurn 未返回")
	}
}

func TestNativeRunnerParentContextCancelNotUserInterrupt(t *testing.T) {
	entered := make(chan struct{})
	st := &nativeTimeoutStreamer{fn: func(ctx context.Context) (string, string, error) {
		close(entered)
		<-ctx.Done()
		return "", "run_parent_cancel", ctx.Err()
	}}
	r := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "s_parent_cancel"}, SessionConfig{}, st)

	ctx, cancelParent := context.WithCancel(context.Background())
	type out struct {
		res TurnRunResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := r.RunTurn(ctx, OutboxItem{TurnID: "turn_pc_1", Text: "run"})
		done <- out{res, err}
	}()

	<-entered
	// 仅取消父 ctx（如 HTTP 请求上下文断开 / TurnController turnCancel），不调用 runner.Interrupt。
	cancelParent()

	select {
	case got := <-done:
		if got.err != nil || got.res.Status != "cancelled" {
			t.Fatalf("父 ctx 取消结果 = %+v, err=%v, want Status=cancelled, err=nil", got.res, got.err)
		}
		if got.res.ErrText == "interrupted by user" || strings.Contains(got.res.ErrText, "interrupted by user") {
			t.Fatalf("父 ctx 取消不应误报 'interrupted by user': %q", got.res.ErrText)
		}
		if got.res.CancelReason != CancelReasonParentCancel || got.res.TimedOut {
			t.Fatalf("父 ctx 取消字段不正确: %+v (want CancelReason=parent_cancel, TimedOut=false)", got.res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("父 ctx 取消后 RunTurn 未返回")
	}
}

func TestNativeRunnerNormalCompletionUnaffected(t *testing.T) {
	st := &nativeTimeoutStreamer{fn: func(ctx context.Context) (string, string, error) {
		return "正常完成回复", "run_ok", nil
	}}
	r := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "s_ok"}, SessionConfig{}, st)

	res, err := r.RunTurn(context.Background(), OutboxItem{TurnID: "turn_ok_1", Text: "run"})
	if err != nil {
		t.Fatalf("RunTurn err: %v", err)
	}
	if res.Status != "completed" || res.Reply != "正常完成回复" || res.ErrText != "" {
		t.Fatalf("正常完成结果异常: %+v", res)
	}
	if res.CancelReason != "" || res.TimedOut {
		t.Fatalf("正常完成不应带 cancelReason/timedOut: %+v", res)
	}
	// 验证 omitempty：completed 结果 JSON 里不出现新字段
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "cancelReason") || strings.Contains(string(b), "timedOut") {
		t.Fatalf("completed JSON 不应包含 cancelReason/timedOut: %s", b)
	}
}

func TestNativeRunnerDisposeKillCancellation(t *testing.T) {
	entered := make(chan struct{})
	st := &nativeTimeoutStreamer{fn: func(ctx context.Context) (string, string, error) {
		close(entered)
		<-ctx.Done()
		return "", "run_dispose", ctx.Err()
	}}
	r := newNativeRunnerWithStreamer(RunnerDeps{SessionID: "s_dispose"}, SessionConfig{}, st)

	done := make(chan TurnRunResult, 1)
	go func() {
		res, _ := r.RunTurn(context.Background(), OutboxItem{TurnID: "turn_d_1", Text: "run"})
		done <- res
	}()
	<-entered
	_ = r.Dispose(context.Background(), true)

	select {
	case res := <-done:
		if res.Status != "cancelled" || res.CancelReason != CancelReasonRunnerDispose || res.TimedOut {
			t.Fatalf("Dispose(kill=true) 结果异常: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Dispose(kill=true) 后 RunTurn 未返回")
	}
}

func TestClassifyNativeTurnEndMatrix(t *testing.T) {
	// runCtx 未取消、但底层返回 deadline exceeded（如单次上游请求超时）→ failed + timeout
	ctx := context.Background()
	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(context.Canceled)
	st, txt, reason, timedOut, handled := classifyNativeTurnEnd(ctx, runCtx, "", context.DeadlineExceeded)
	if !handled || st != "failed" || !timedOut || reason != CancelReasonTimeout || txt == "interrupted by user" {
		t.Fatalf("内层 deadline exceeded 分类错误: %v %q %q %v %v", handled, st, txt, reason, timedOut)
	}

	// runCtx 未取消、但底层返回 context.Canceled → cancelled，但不写死 "interrupted by user"
	st, txt, reason, timedOut, handled = classifyNativeTurnEnd(ctx, runCtx, "", context.Canceled)
	if !handled || st != "cancelled" || timedOut || reason != CancelReasonCancelled || strings.Contains(txt, "interrupted by user") || !strings.Contains(txt, "context canceled") {
		t.Fatalf("内层 context.Canceled 分类错误: %v %q %q %q %v", handled, st, txt, reason, timedOut)
	}

	// 本地已先取消（runCtx.Err()==context.Canceled）且 err 包装了 deadline exceeded → 不误判为超时
	cCtx, cancelLocal := context.WithCancelCause(ctx)
	cancelLocal(errNativeUserInterruptCause)
	st, txt, reason, timedOut, handled = classifyNativeTurnEnd(ctx, cCtx, CancelReasonUserInterrupt, context.DeadlineExceeded)
	if !handled || st != "cancelled" || timedOut || reason != CancelReasonUserInterrupt || txt != "interrupted by user" {
		t.Fatalf("本地先取消后又到 deadline 的分类错误: %v %q %q %q %v", handled, st, txt, reason, timedOut)
	}

	// 正常 err 业务失败 → handled=false 交还原逻辑
	st, _, _, _, handled = classifyNativeTurnEnd(ctx, runCtx, "", errors.New("upstream 502"))
	if handled || st != "" {
		t.Fatalf("非取消/超时错误不应被分类器截获: handled=%v st=%q", handled, st)
	}
}
