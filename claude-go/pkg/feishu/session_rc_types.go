package feishu

import (
	"context"
	"errors"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

// ErrSessionBusy 是 ReserveAndRunStream 在会话正被占用（processing 或有效占位）时
// 返回的哨兵错误。Remote Control 的 TurnController 用 errors.Is(err, ErrSessionBusy)
// 判忙并退避重试（200ms 起、封顶 2s），绝不把它当作回合失败或软拒绝文本。
var ErrSessionBusy = errors.New("feishu: session is busy")

// SteerLeftover 是回合结束（ReclaimLeftovers）时仍未被引擎消费的注入消息。
type SteerLeftover struct {
	MessageID  string
	Text       string
	EnqueuedAt time.Time
}

type rcReserveHookKey struct{}

// WithRCReserveHook 注入占位成功回调：ReserveAndRunStream 在原子占位 + processing=true
// 完成并释放 sess.mu 之后、开始调用引擎流式接口之前同步调用一次（单次运行最多一次）。
// 遇到 ErrSessionBusy 立即返回时绝不触发。RC TurnController 用它在占位真正成功后
// 再广播 turn_start，避免占用失败后重复发 turn_start。
func WithRCReserveHook(ctx context.Context, fn func(runID string)) context.Context {
	if ctx == nil || fn == nil {
		return ctx
	}
	return context.WithValue(ctx, rcReserveHookKey{}, fn)
}

func rcReserveHookFromContext(ctx context.Context) func(runID string) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(rcReserveHookKey{}).(func(runID string))
	return fn
}

// RCReserveHookFromContext 供同包 session_rc.go 读取回调。
func RCReserveHookFromContext(ctx context.Context) func(runID string) {
	return rcReserveHookFromContext(ctx)
}

// RCStreamRunner 是 SessionManager 提供给 Remote Control（inprocess / native-detached）
// 的原子回合方法集合。具体实现位于 pkg/feishu/session_rc.go（由 WP3 交付，编译期用
// `var _ RCStreamRunner = (*SessionManager)(nil)` 断言核对签名）。
//
// 精确签名（冻结契约，任何调用方按此调用）：
//
//	ReserveAndRunStream(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (reply string, runID string, err error)
type RCStreamRunner interface {
	// ReserveAndRunStream 在单个 sess.mu 临界区内原子完成：
	// 查 processing || reservationLive → 若忙返回 ErrSessionBusy（不返回软拒绝文本）；
	// 否则写 reservedRunID/reservedAt 并置 processing=true。
	// 解锁后：beginSessionRun（不持锁，避免非可重入锁死锁）→ 工具档位配置 →
	// Engine.SubmitStreamBlocks（blocks 为 nil 时等价 SubmitStream）→ 完整排干
	// <-chan types.StreamEvent（每个事件原样回调 emit，绝提前 break）。
	// defer LIFO 收口（endRun 内部释放占位 + SetProcessing(false)）：严禁在持占位期间
	// 再调 ReleaseReservation（会触发 ErrReservationLeak）；ctx 取消时通过
	// SetProcessing(false) 复位并以 error 或取消终态返回，保证后续可继续开回合。
	// reply 只累计非 thinking 的文本 delta（与 runSessionMessageStream 同口径）。
	ReserveAndRunStream(ctx context.Context, id string, blocks []types.ContentBlock, text string, emit func(types.StreamEvent)) (reply string, runID string, err error)

	// InjectSteerWithID 运行中插话：仅当会话存在且 Engine.Running() 为真时调用
	// Engine.InjectMessageWithID(messageID, midRunMailMessage(text))；否则返回 false。
	InjectSteerWithID(id, messageID, text string) bool

	// ReclaimSteer 取出当前未消费的注入消息（Engine.ReclaimLeftovers()）并转成 SteerLeftover。
	ReclaimSteer(id string) []SteerLeftover

	// EngineRunning 报告该会话引擎当前是否有活跃主循环。
	EngineRunning(id string) bool

	// SessionModelAlias 返回会话当前生效的模型别名（取不到返回 ""）。
	SessionModelAlias(id string) string
}
