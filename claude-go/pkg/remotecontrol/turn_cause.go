package remotecontrol

import (
	"context"
	"errors"
)

// NativeRunner 终态原因码（写入 TurnRunResult.CancelReason，JSON cancelReason，omitempty）。
// Status 仍严格保持原有五值枚举（completed/failed/cancelled/interrupted，本层只产出
// completed/failed/cancelled），不引入新 Status 值，也不改任何 DB 枚举。
const (
	CancelReasonTimeout       = "timeout"
	CancelReasonUserInterrupt = "user_interrupt"
	CancelReasonParentCancel  = "parent_cancel"
	CancelReasonRunnerDispose = "runner_disposed"
	CancelReasonCancelled     = "cancelled"
)

// nativeTimeoutErrText 是超时回合的标准 ErrText：
//   - 带机器可解析前缀 turn_timeout:（与 webapp claudeAgentSessions.ts 的 turn_timeout: 前缀惯例一致）；
//   - 含底层 context deadline exceeded 文本；
//   - 绝不包含 "interrupted by user"。
const nativeTimeoutErrText = "turn_timeout: context deadline exceeded"

// nativeRunCancelCause 是 NativeRunner 本地取消 runCtx 时传给 CancelCauseFunc 的原因对象，
// 使 context.Cause(runCtx) 能与父 ctx 透传下来的 context.Canceled / DeadlineExceeded 区分开。
// 注意：context 的 Err() 对任何 cancelCause 都返回 context.Canceled，因此必须用 Cause 或
// runner 本地标记区分「本地用户点停止」与「父 ctx 取消」。
type nativeRunCancelCause struct {
	reason string
	text   string
}

func (c *nativeRunCancelCause) Error() string { return c.text }

var (
	errNativeUserInterruptCause = &nativeRunCancelCause{reason: CancelReasonUserInterrupt, text: "interrupted by user"}
	errNativeDisposeCause       = &nativeRunCancelCause{reason: CancelReasonRunnerDispose, text: "native runner disposed"}
)

func nativeCancelCauseReason(cause error) string {
	var c *nativeRunCancelCause
	if errors.As(cause, &c) && c != nil {
		return c.reason
	}
	return ""
}

// classifyNativeTurnEnd 对 ReserveAndRunStream 返回后的结果做「超时 vs 用户取消 vs 父 ctx 取消」归因。
// handled=false 表示既不是超时也不是取消，调用方继续走原有 budget_exhausted / failed / completed 分支。
//
// 修复背景（P1-1 / D2 根因）：
// 原 native.go 用 context.WithCancel(ctx)，随后判断
//
//	if runCtx.Err() != nil || errors.Is(err, context.Canceled) {
//	    errText := "interrupted by user"
//	    if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil { ... } // 死代码！
//	}
//
// WithCancel 自身永不产生 DeadlineExceeded；父 ctx 超时传导时 ctx.Err() 必非 nil，导致 deadline 分支
// 永不可达，所有超时（如调度 1800s 墙钟超时）全部落成 Status="cancelled" + ErrText="interrupted by user"。
//
// 现在的判定矩阵：
//  1. 超时（context.Cause(runCtx)/runCtx.Err()/ctx.Err() 为 DeadlineExceeded，或 runCtx 未取消但底层
//     返回 DeadlineExceeded）：Status="failed"，ErrText="turn_timeout: context deadline exceeded"，
//     CancelReason="timeout"，TimedOut=true。Go error 返回 nil（业务终态走 res.Status 的既有契约）。
//     选 "failed" 的依据（D2 拍板 + 下游兼容）：
//     - D2 拍板「用户取消/drain → cancelled；预算超时/轮数耗尽/首字节超时 → failed 且 error 带机器可解析前缀」；
//     - TurnController.finalizeTurn（turn.go）只在 status=="failed" 时把 error 写进 turn_done.error、
//     把 TurnKeys 状态置 failed，且不会触发 needInterrupted（不伪造 user_interrupt 的 InterruptedInfo /
//     MsgInterrupted / turn_interrupt_ack）；
//     - webapp claudeGoSessionPump.ts 按 status 计算 isError/cancelled/interrupted：failed →
//     isError=true, cancelled=false, interrupted=false → claudeAgentSessions.ts 走 failed 分支落库
//     （保留部分回复），claudeGoRemote.ts 翻译成 is_error=true 的 result，而不是 cancelled 或假成功。
//  2. 用户主动取消（本地 r.Interrupt 触发本地 cancelCause(errNativeUserInterruptCause)）：
//     Status="cancelled"，ErrText="interrupted by user"，CancelReason="user_interrupt"，TimedOut=false。
//     Dispose(kill=true) 本地取消：Status="cancelled"，ErrText="interrupted by user"（兼容既有测试），
//     CancelReason="runner_disposed"。
//  3. 父 ctx 被取消但非 deadline（ctx.Err()==context.Canceled，如 HTTP 连接断开、TurnController turnCancel），
//     且未观察到本地 Interrupt 先到达：Status="cancelled"，ErrText="parent context canceled"，
//     CancelReason="parent_cancel"（原因文案与字段都不误报「用户在界面点了停止」）。
//  4. 其余取消兜底（如内层 err 为 context.Canceled 但 runCtx 未取消）：Status="cancelled"，
//     ErrText 取实际 err（保留 "context canceled" 文本），CancelReason="cancelled"。
func classifyNativeTurnEnd(ctx, runCtx context.Context, localReason string, err error) (status, errText, reason string, timedOut, handled bool) {
	if runCtx == nil {
		runCtx = context.Background()
	}
	runCtxErr := runCtx.Err()
	cause := context.Cause(runCtx)
	var ctxErr error
	if ctx != nil {
		ctxErr = ctx.Err()
	}

	// 1. 超时优先看 runCtx/ctx 的真实 deadline 状态：若本地用户先取消（runCtx.Err()==context.Canceled），
	// 后续父 deadline 到期也不会改写 runCtx.Err() 与 context.Cause(runCtx)，因此不会把已取消误判成超时。
	if runCtxErr == context.DeadlineExceeded || ctxErr == context.DeadlineExceeded ||
		errors.Is(cause, context.DeadlineExceeded) || (runCtxErr == nil && errors.Is(err, context.DeadlineExceeded)) {
		return "failed", nativeTimeoutErrText, CancelReasonTimeout, true, true
	}

	isCancel := runCtxErr != nil || errors.Is(err, context.Canceled) || localReason != ""
	if !isCancel {
		return "", "", "", false, false
	}

	// 2. 本地用户主动取消 / 本地 Dispose(kill=true) 取消。
	switch localReason {
	case CancelReasonUserInterrupt:
		return "cancelled", "interrupted by user", CancelReasonUserInterrupt, false, true
	case CancelReasonRunnerDispose:
		return "cancelled", "interrupted by user", CancelReasonRunnerDispose, false, true
	}
	switch nativeCancelCauseReason(cause) {
	case CancelReasonUserInterrupt:
		return "cancelled", "interrupted by user", CancelReasonUserInterrupt, false, true
	case CancelReasonRunnerDispose:
		return "cancelled", "interrupted by user", CancelReasonRunnerDispose, false, true
	}

	// 3. 父 ctx 非 deadline 取消（与本地 Interrupt 区分，不再写 "interrupted by user"）。
	if ctxErr != nil || runCtxErr == context.Canceled || errors.Is(cause, context.Canceled) {
		if ctxErr != nil || runCtxErr != nil {
			return "cancelled", "parent context canceled", CancelReasonParentCancel, false, true
		}
	}

	// 4. 内层返回 context.Canceled 但 runCtx 未取消等兜底。
	msg := "context canceled"
	if err != nil {
		msg = err.Error()
	}
	return "cancelled", msg, CancelReasonCancelled, false, true
}
