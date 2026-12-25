package api

import (
	"errors"
	"testing"
)

// TestP15WrapSharedBudgetErrMultiUnwrap 锁定共享重试预算耗尽时错误链同时保留
// ErrRetryBudgetExhausted 与底层原因（如 ErrFirstTokenTimeout），避免归因只能二选一。
func TestP15WrapSharedBudgetErrMultiUnwrap(t *testing.T) {
	if got := wrapSharedBudgetErr(nil); got != ErrRetryBudgetExhausted {
		t.Fatalf("nil cause 应返回裸哨兵, got %v", got)
	}
	cause := errors.New("wrapped: " + ErrFirstTokenTimeout.Error())
	wrappedCause := errors.Join(ErrFirstTokenTimeout, cause)
	err := wrapSharedBudgetErr(wrappedCause)
	if !errors.Is(err, ErrRetryBudgetExhausted) {
		t.Fatalf("应匹配 ErrRetryBudgetExhausted, got %v", err)
	}
	if !errors.Is(err, ErrFirstTokenTimeout) {
		t.Fatalf("应同时匹配底层 ErrFirstTokenTimeout, got %v", err)
	}
	// 文本格式与原先 "%w (last error: %v)" 保持一致（调用方/日志文本匹配不受影响）
	wantPrefix := ErrRetryBudgetExhausted.Error() + " (last error: "
	if len(err.Error()) <= len(wantPrefix) || err.Error()[:len(wantPrefix)] != wantPrefix {
		t.Fatalf("错误文本前缀格式改变: %s", err.Error())
	}
}
