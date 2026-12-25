package botruntime

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// runCancelRegistration 登记一次正在执行（或即将执行）的本地 turn 的取消句柄。
type runCancelRegistration struct {
	cancel    context.CancelCauseFunc
	userID    string
	sessionID string
}

type runCancelIntent struct {
	reason string
	source string
	at     time.Time
}

type runCanceller interface {
	CancelRun(ctx context.Context, sessionID, runID, reason, source string) error
}

// registerRunCancel 把 runID 对应的本地 turn cancelCause 登记到运行时，使 requestCancelRun 能用带 cause 的取消
// 终止本地 turn（与直接 SQL CAS 改状态不同）。若取消意图已先于登记到达，会立即补发取消。
func (r *Runtime) registerRunCancel(runID, userID, sessionID string, cancel context.CancelCauseFunc) func() {
	if runID == "" || cancel == nil {
		return func() {}
	}
	reg := &runCancelRegistration{cancel: cancel, userID: userID, sessionID: sessionID}
	r.runCancels.Store(runID, reg)

	if v, ok := r.runCancelIntents.Load(runID); ok {
		if intent, ok := v.(runCancelIntent); ok {
			code := termreason.Code(intent.reason)
			if !termreason.Valid(code) {
				code = termreason.ParentCancel
			}
			cancel(&termreason.Cause{Code: code, Source: intent.source})
		}
	}
	return func() {
		if v, ok := r.runCancels.Load(runID); ok && v == reg {
			r.runCancels.Delete(runID)
		}
	}
}

func (r *Runtime) cancelGraceOrDefault() time.Duration {
	if r.cancelGracePeriod > 0 {
		return r.cancelGracePeriod
	}
	return 15 * time.Second
}

// requestCancelRun 统一发起 run 取消：记录取消意图、以带原因 cause 取消本地 turn ctx、
// 通过可选执行器接口（如 sessionapi.WebappExecutor.CancelRun）向远端会话发送取消，
// 然后在脱离取消的背景 ctx 下宽限等待（默认 15s）run 到达终态。
// 绝不在宽限内/后用裸 SQL 把 run CAS 成 failed：宽限到期仍未终态时交还 owner 循环/孤儿对账器兜底。
func (r *Runtime) requestCancelRun(runID, reason, source string) error {
	if runID == "" {
		return nil
	}
	code := termreason.Code(reason)
	if reason == "" {
		code = termreason.UserCancel
	}
	if !termreason.Valid(code) {
		code = termreason.ParentCancel
	}
	if source == "" {
		source = termreason.DefaultSource(code)
	}
	r.runCancelIntents.Store(runID, runCancelIntent{reason: string(code), source: source, at: time.Now()})

	var userID, sessionID string
	if v, ok := r.runCancels.Load(runID); ok {
		if reg, ok := v.(*runCancelRegistration); ok {
			userID, sessionID = reg.userID, reg.sessionID
			reg.cancel(&termreason.Cause{Code: code, Source: source})
		}
	}

	// 读取 run 当前状态（终态先行保护：已终态不再向远端发取消，只确保本地 ctx 已取消）。
	gctx, gcancel := context.WithTimeout(context.Background(), 3*time.Second)
	cur := r.lookupRunForCancel(gctx, runID, userID)
	gcancel()
	if cur != nil {
		if userID == "" {
			userID = cur.UserID
		}
		if sessionID == "" {
			sessionID = cur.SessionID
		}
		if isTerminalOrPauseState(cur.State) {
			return nil
		}
	}

	exec := r.execForSession(sessionID)
	if exec == nil {
		exec = r.exec
	}
	var cancelErr error
	if cc, ok := exec.(runCanceller); ok && (sessionID != "" || runID != "") {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		cancelErr = cc.CancelRun(cctx, sessionID, runID, string(code), source)
		ccancel()
		if cancelErr != nil {
			// 不吞掉失败：打 warn 日志供运维观测（不含 token）。
			log.Printf("[botruntime] WARN requestCancelRun remote CancelRun failed runID=%s sessionID=%s reason=%s source=%s err=%v",
				runID, sessionID, code, source, cancelErr)
		}
	}

	// 宽限等待终态回写（owner 回合正常收口写库），超时后交由 owner/对账器兜底。
	grace := r.cancelGraceOrDefault()
	deadline := time.Now().Add(grace)
	interval := 200 * time.Millisecond
	if grace/5 < interval {
		interval = grace / 5
	}
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if cur != nil && isTerminalOrPauseState(cur.State) {
			return nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return cancelErr
		}
		select {
		case <-t.C:
			rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
			cur = r.lookupRunForCancel(rctx, runID, userID)
			rcancel()
		}
	}
}

func (r *Runtime) lookupRunForCancel(ctx context.Context, runID, userID string) *botcontract.Run {
	if userID != "" {
		if cur, err := r.st.GetRun(ctx, userID, runID); err == nil && cur != nil {
			return cur
		}
	}
	// ListActiveRuns 的 userID 是精确等值条件（传 "" 只会匹配空 user_id），因此遍历已知用户逐一查 run。
	seen := map[string]bool{}
	for _, uid := range append([]string{userID}, r.knownUserIDs()...) {
		if uid == "" || seen[uid] {
			continue
		}
		seen[uid] = true
		if cur, err := r.st.GetRun(ctx, uid, runID); err == nil && cur != nil {
			return cur
		}
	}
	return nil
}

// cancelEndInfo 从已取消/超时的 ctx 提取 reason 码、cancel_source 与可读错误文案，
// 明确区分用户取消与优雅停机 drain，绝不笼统返回「定时执行上下文已取消」。
func cancelEndInfo(ctx context.Context, timeoutSec int, timeoutSource string) (reason, source, msg string) {
	if ctx == nil || ctx.Err() == nil {
		return "", "", ""
	}
	code := termreason.FromContext(ctx)
	switch code {
	case termreason.TurnTimeout, termreason.WallTimeout:
		if timeoutSource == "" {
			timeoutSource = "botruntime"
		}
		return string(code), timeoutSource, formatTimeoutErr(timeoutSec)
	case termreason.ShutdownDrain:
		return string(code), firstNonEmptyStr(causeSourceOf(ctx), termreason.DefaultSource(termreason.ShutdownDrain)),
			"执行因优雅停机 drain 中断（shutdown_drain）"
	case termreason.UserCancel:
		return string(code), firstNonEmptyStr(causeSourceOf(ctx), termreason.DefaultSource(termreason.UserCancel)),
			"执行被用户取消（user_cancel）"
	default:
		return string(termreason.ParentCancel), firstNonEmptyStr(causeSourceOf(ctx), termreason.DefaultSource(termreason.ParentCancel)),
			"执行因父上下文取消而中断（parent_cancel）"
	}
}

func causeSourceOf(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	raw := context.Cause(ctx)
	var c *termreason.Cause
	if errors.As(raw, &c) && c != nil && c.Source != "" {
		return c.Source
	}
	var tc *budget.TimeoutCause
	if errors.As(raw, &tc) && tc != nil && tc.Source != "" {
		return tc.Source
	}
	return ""
}
