package feishu

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/termreason"
	"github.com/anthropic/claude-go/pkg/types"
)

// session_rc.go — Remote Control 在 SessionManager 上的原子占位流式执行入口。
//
// 与旧 HTTP sessionapi 路径（sessionHost.Reserve → Host.Run → endRun）共享同一把
// sess.mu 与 reservedRunID/reservedAt/processing 标志，区别是：
//   - 占位判断（processing || reservationLive）与写占位标志在同一个 sess.mu
//     临界区内完成，忙时返回哨兵 ErrSessionBusy 而不是软拒绝文本；
//   - Reserve 只写 reservedRunID/reservedAt，这里同时把 processing 置 true，保证
//     占位到引擎起跑之间没有任何窗口让别的调用方挤进来；
//   - 占位释放严格单出口：defer 里先 SetProcessing(false) 再 endRun（endRun 内部
//     首行 defer session.releaseReserved() 释放占位，见 session_trace.go），绝不
//     再调 sm.ReleaseReservation / sess.releaseReserved 造成重复释放。

var _ RCStreamRunner = (*SessionManager)(nil)

// ReserveAndRunStream 实现 RCStreamRunner。
func (sm *SessionManager) ReserveAndRunStream(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (reply string, runID string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", "", ctxErr
	}
	if sm == nil {
		return "", "", errors.New("feishu: session manager is nil")
	}
	if id == "" {
		return "", "", errors.New("feishu: session id is empty")
	}

	// 1. 在拿 sess.mu 之前完成内存 session 的获取/创建（锁顺序恒为 sm.mu → sess.mu，
	// 与 ensureSession/evictOldest 一致）。ensureSession 与 sessionHost.Reserve 用的是
	// 同一条内部路径：有 Spec 按 Spec 装配，无 Spec（纯飞书聊天/未登记身份）按默认配置装配，
	// 不会卸载已存在的活跃会话。
	sess := sm.Get(id)
	if sess == nil {
		sess = sm.ensureSessionInitialized(id)
	}
	if sess == nil {
		if _, ok := sm.specFor(id); !ok {
			return "", "", fmt.Errorf("feishu: session %s spec not found", id)
		}
		return "", "", fmt.Errorf("feishu: session %s unavailable", id)
	}
	if sess.Engine == nil {
		return "", "", fmt.Errorf("feishu: session %s engine not initialized", id)
	}

	// 2. 原子占位（与 sessionHost.Reserve 字段写法一致，并同时置 processing=true）。
	runID = fmt.Sprintf("run-%s-%d", id, sm.nextRunSeq())
	sess.mu.Lock()
	if sess.processing || sess.reservationLive(time.Now()) {
		sess.mu.Unlock()
		return "", "", ErrSessionBusy
	}
	sess.reservedRunID = runID
	sess.reservedAt = time.Now()
	sess.processing = true
	sess.mu.Unlock()

	// 3. 解锁后开 trace 作用域；endRun 内部已 defer session.releaseReserved()，
	// 这里只负责复位 processing 与写 run 终态，绝不调 ReleaseReservation。
	runCtx, endRun := sm.beginSessionRun(ctx, sess)
	var runErr error
	defer func() {
		if r := recover(); r != nil {
			runErr = fmt.Errorf("feishu: session run panic: %v", r)
			err = runErr
		}
		sess.SetProcessing(false)
		status := runSpanStatusOK
		if runErr != nil {
			status = runSpanStatusFailed
		}
		endRun(status, errTextOf(runErr))
	}()

	sess.Touch()
	// 工具档位：与 runSessionMessageStream 同一规则（spec 钉死优先，否则按文本启发式）。
	if pinned, ok := sm.pinnedProfileFor(id); ok {
		sm.configureSessionTools(sess, pinned)
	} else {
		sm.configureSessionTools(sess, resolveSessionToolProfile(text))
	}

	// 直接会话入口（非 native runner 标记上下文）按 spec 应用回合预算契约：
	// 显式 unlimited/bounded 轮数、墙钟、run 级 token 闸门（含清理残留闸门），回合结束还原。
	runCtx, restoreBudget, berr := sm.applySessionTurnBudget(runCtx, sess)
	if berr != nil {
		runErr = berr
		err = berr
		return "", runID, berr
	}
	defer restoreBudget()

	// 4. 原子占位已完成且 sess.mu 已释放：触发占位成功回调（单次运行最多一次，
	// 在 SubmitStreamBlocks 之前同步执行）。
	if fn := RCReserveHookFromContext(runCtx); fn != nil {
		fn(runID)
	}

	// 5. 排干引擎流（SubmitStreamBlocks 在 queryLoop 结束后 close(streamCh)，
	// ctx 取消也会沿 queryLoop 传到流尾关闭；绝不提前 break 阻塞发送方）。
	// 把流式出口挂到 runCtx 上，工具（如 Workflow）可在执行中直接发射 task 帧。
	runCtx = types.WithStreamEmitter(runCtx, emit)
	streamCh := sess.Engine.SubmitStreamBlocks(runCtx, text, blocks)
	var response strings.Builder
	for ev := range streamCh {
		if emit != nil {
			emit(ev)
		}
		// 回复只累计非 thinking 的正文 delta（与 runSessionMessageStream 同口径）。
		if ev.Kind == types.StreamEventDelta && !ev.IsThinking {
			response.WriteString(ev.DeltaText)
		}
		if ev.Kind == types.StreamEventError || ev.Error != nil {
			if ev.Error != nil {
				runErr = ev.Error
			} else if runErr == nil {
				runErr = errors.New("feishu: stream error event")
			}
		}
	}

	reply = response.String()
	if ctxErr := runCtx.Err(); ctxErr != nil {
		if runErr == nil {
			runErr = ctxErr
		}
		// 保留 context.Cause(runCtx)（TimeoutCause / termreason.Cause / ReasonError）与部分回复，
		// 同时通过 errors.Is 链保持 ctxErr 可判（§3.3.3 G13）。裸 cancel 且无自定义 cause 时，
		// 保持 legacy 返回裸 ctxErr 让上层 classifyNativeTurnEnd 走原有分支（flag off 行为不变）。
		rawCause := context.Cause(runCtx)
		if typedCtxEndCause(rawCause) {
			code := termreason.FromContext(runCtx)
			if code == "" {
				if errors.Is(ctxErr, context.DeadlineExceeded) {
					code = termreason.TurnTimeout
				} else {
					code = termreason.ParentCancel
				}
			}
			src := termreason.SourceOf(runCtx, runCtx, code)
			msg := rawCause.Error()
			var tc *budget.TimeoutCause
			if errors.As(rawCause, &tc) && tc != nil {
				if code == termreason.WallTimeout {
					msg = budget.FormatBudgetError(nil, tc)
				} else {
					msg = tc.Error()
				}
			}
			joined := errors.Join(rawCause, ctxErr, runErr)
			return reply, runID, termreason.NewReasonError(code, src, msg, joined)
		}
		return reply, runID, ctxErr
	}
	// 流正常排空不等于业务成功：max_turns 耗尽 / run 预算耗尽 / 异常终态只写在
	// Engine.LastTerminal()，不会发 StreamEventError。漏掉这一步会把跑满轮数被掐停的
	// 回合误报成 completed + "(无回复内容)"（与 runSessionMessageStream 同一收口判据）。
	maxTurnsCfg := 0
	if sess.Engine.Config != nil {
		maxTurnsCfg = sess.Engine.Config.MaxTurns
	}
	if termErr := resolveStreamRunError(runCtx.Err(), sess.Engine.LastTerminal(), maxTurnsFallbackForRun(runCtx, maxTurnsCfg), runErr); termErr != nil {
		return reply, runID, termErr
	}
	return reply, runID, runErr
}

// typedCtxEndCause 判断 context.Cause 是否为携带业务归因的自定义 cause
// （区别于裸 context.Canceled 或 context.DeadlineExceeded）。
func typedCtxEndCause(cause error) bool {
	if cause == nil || cause == context.Canceled || cause == context.DeadlineExceeded {
		return false
	}
	var tc *budget.TimeoutCause
	if errors.As(cause, &tc) && tc != nil {
		return true
	}
	var rc *termreason.Cause
	if errors.As(cause, &rc) && rc != nil {
		return true
	}
	var re *termreason.ReasonError
	return errors.As(cause, &re) && re != nil
}

// LastRunTurnCount 返回指定会话最近一次引擎 run 推进到的模型轮数（供 native RC 如实填 numTurns）。
func (sm *SessionManager) LastRunTurnCount(id string) int {
	if sm == nil || id == "" {
		return 0
	}
	sess := sm.Get(id)
	if sess == nil || sess.Engine == nil {
		return 0
	}
	return sess.Engine.LastTurnCount()
}

// ensureSessionInitialized 包装 ensureSession 并保护未初始化 sessions map 的 SessionManager。
func (sm *SessionManager) ensureSessionInitialized(chatID string) *Session {
	sm.mu.Lock()
	if sm.sessions == nil {
		sm.sessions = make(map[string]*Session)
	}
	sm.mu.Unlock()
	return sm.ensureSession(chatID)
}

// InjectSteerWithID 实现 RCStreamRunner：仅当引擎有活跃主循环时注入带 ID 的 steer 消息。
func (sm *SessionManager) InjectSteerWithID(id, messageID, text string) bool {
	if sm == nil || id == "" {
		return false
	}
	sess := sm.Get(id)
	if sess == nil || sess.Engine == nil || !sess.Engine.Running() {
		return false
	}
	if messageID == "" {
		messageID = internal_hook.GenerateUUID()
	}
	return sess.Engine.InjectMessageWithID(messageID, midRunMailMessage(text))
}

// ReclaimSteer 实现 RCStreamRunner：取出未被引擎消费的注入消息并转成纯文本列表。
func (sm *SessionManager) ReclaimSteer(id string) []SteerLeftover {
	if sm == nil || id == "" {
		return nil
	}
	sess := sm.Get(id)
	if sess == nil || sess.Engine == nil {
		return nil
	}
	leftovers := sess.Engine.ReclaimLeftovers()
	if len(leftovers) == 0 {
		return nil
	}
	out := make([]SteerLeftover, 0, len(leftovers))
	for _, im := range leftovers {
		out = append(out, SteerLeftover{
			MessageID:  im.MessageID,
			Text:       messageBlocksText(im.Message),
			EnqueuedAt: im.EnqueuedAt,
		})
	}
	return out
}

// EngineRunning 实现 RCStreamRunner：报告引擎主循环当前是否活跃。
func (sm *SessionManager) EngineRunning(id string) bool {
	if sm == nil || id == "" {
		return false
	}
	sess := sm.Get(id)
	return sess != nil && sess.Engine != nil && sess.Engine.Running()
}

// SessionModelAlias 实现 RCStreamRunner：返回会话当前生效的模型别名/身份模型。
func (sm *SessionManager) SessionModelAlias(id string) string {
	if sm == nil || id == "" {
		return ""
	}
	if sp, ok := sm.specFor(id); ok && sp.ModelAlias != "" {
		return sp.ModelAlias
	}
	if sess := sm.Get(id); sess != nil && sess.Engine != nil {
		return sess.Engine.Config.Model
	}
	return ""
}
