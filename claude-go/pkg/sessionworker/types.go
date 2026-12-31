// Package sessionworker —— 一个 SSE 会话, N 个并行 worker
// (bunny-claude-go-slots-plan §7.2)。
//
// # 模型
//
// 会话是容器, worker 是执行体。每个 worker 有独立的引擎运行时 (Session/QueryEngine)、
// 独立的持久 FIFO inbox、独立的 worktree (可选)。一条消息进来:
//
//	显式 workerId/replyTo/threadId → 指定 worker
//	确定性亲和 (消息里的文件指纹命中某 worker 触及过的文件) → 那个 worker
//	LLM 分类器 (可选, minConfidence/minMargin/timeout 护栏) → 它说的 worker
//	都没有 → 新 worker
//
// 投递模式: 目标在跑 → steer (塞进当前 turn 的 InjectQueue, 下一个轮次边界被模型
// 读到, 不占新槽); 目标忙/闲 → inbox (FIFO, 永不覆盖); 新 worker → 起 turn。
//
// # 状态机
//
//	idle → waiting_resource (建 runtime/worktree) → queued (等槽) → running → idle
//	                                                          ↘ (steer) 运行中被注入
//	cancel → stopped
//
// # 与 pkg/feishu 的接缝
//
// Runtime 接口是执行体抽象 —— feishu 用 createSessionWithClient 派生的独立 Session
// 实现它 (每个 worker 一个引擎, 与"每 chat_id 一个引擎"的旧模型同构)。分类器与
// 工厂都是注入的: 本包不 import feishu, 反向依赖由 cmd/claude-go 的装配段接上。
package sessionworker

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/tool"
)

// Worker 状态常量。
const (
	StateIdle            = "idle"
	StateRunning         = "running"
	StateQueued          = "queued"           // 已拿到消息, 在等槽
	StateWaitingResource = "waiting_resource" // 在建 runtime / worktree
	StateWaitingUser     = "waiting_user"     // turn 中途等用户补充 (steer 窗口)
	StateStopped         = "stopped"
)

// DeliveryMode 投递模式 (SubmissionResult.Mode / route_decided 事件)。
const (
	ModeSteer     = "steer"      // 注入正在跑的 turn
	ModeNextTurn  = "next_turn"  // 进持久 FIFO inbox
	ModeNewTurn   = "new_turn"   // worker 空闲, 直接开 turn
	ModeNewWorker = "new_worker" // 新起 worker
	ModeQueued    = "queued"     // worker 存在, 但当前消息只能排队
)

// IncomingMessage 一条进入会话的消息。
type IncomingMessage struct {
	// ID 路由层消息 id。空 = 由 Router 分配 (msg-<n>)。
	ID string
	// Text 正文 (唯一必填)。
	Text string
	// WorkerID 显式指定目标 worker (最高优先级)。
	WorkerID string
	// ReplyTo 回复某条消息 → 亲和到那条消息所在的 worker。
	ReplyTo string
	// ThreadID 同一线程 → 亲和到该线程最近在用的 worker。
	ThreadID string
	// From 发送者 (监控面)。
	From string
	// RequireWorktree 强制新 worker 用 worktree 隔离。
	RequireWorktree bool
	// ModelAlias 新 worker 的模型覆盖 (可选)。
	ModelAlias string
	// Attachments 结构化附件 (图片/文本/引用)。带附件时 Router 不把它注入
	// steer 通道, 而是独立排进 inbox 保留多模态块。
	Attachments []sessionapi.Attachment
	// Source 来源类别 ("interactive" | "goal" | "schedule")。
	Source string
	// TurnKey 幂等键（goal turn）。
	TurnKey string
	// GoalID 来源 goal id（可观测/审计）。
	GoalID string
	// ExplicitBudget 单回合显式预算覆盖。
	ExplicitBudget *TurnBudget
	// Delivery 已命中已有 worker 时的投递偏好 (可选):
	// "" = 默认 (在跑 steer, 空闲 new_turn); "queue" = 粘住该 worker 但排进 inbox
	// 作为独立下一轮执行 (有独立的 turn_started / turn_ended / messageId, 不与在跑回合混流);
	// "steer" = 在跑时优先 steer 注入。
	Delivery string
	// At 到达时刻 (空 = now)。
	At time.Time
}

// SubmissionResult 一次投递的结果 (202 响应体)。
type SubmissionResult struct {
	MessageID  string `json:"messageId"`
	WorkerID   string `json:"workerId"`
	Mode       string `json:"mode"`
	State      string `json:"state"` // pending | steered | inbox | delivered | queued
	SessionSeq int    `json:"sessionSeq"`
}

// SessionEvent 会话级 SSE 的一条事件 (多 worker 复用一条流)。
type SessionEvent struct {
	Seq         int                           `json:"seq"`
	Kind        string                        `json:"kind"`
	SessionID   string                        `json:"sessionId,omitempty"`
	WorkerID    string                        `json:"workerId,omitempty"`
	MessageID   string                        `json:"messageId,omitempty"`
	Mode        string                        `json:"mode,omitempty"`
	Text        string                        `json:"text,omitempty"`
	Tool        string                        `json:"tool,omitempty"`
	Input       string                        `json:"input,omitempty"`
	Result      string                        `json:"result,omitempty"`
	Status      string                        `json:"status,omitempty"`
	Error       string                        `json:"error,omitempty"`
	Interaction *sessionapi.WorkerInteraction `json:"interaction,omitempty"`
	At          time.Time                     `json:"at"`
}

// 事件 kind 常量。
const (
	EvWorkerSpawned      = "worker_spawned"
	EvRouteDecided       = "route_decided"
	EvInboxAppended      = "inbox_appended"
	EvSteerInjected      = "steer_injected"
	EvSteerConsumed      = "steer_consumed"
	EvSteerReclaimed     = "steer_reclaimed"
	EvTurnStarted        = "turn_started"
	EvDelta              = "delta"
	EvThinking           = "thinking"
	EvToolStart          = "tool_start"
	EvToolDone           = "tool_done"
	EvTurnEnded          = "turn_ended"
	EvPermissionRequest  = "permission_request"
	EvPermissionResolved = "permission_resolved"
	EvQuestionRequest    = "question_request"
	EvQuestionResolved   = "question_resolved"
	EvWorkerStopped      = "worker_stopped"
	EvIntegration        = "integration"
	EvStreamReset        = "stream_reset"
	EvError              = "error"
)

// LedgerEntry 一条消息在账本里的记录 (持久状态机)。
type LedgerEntry struct {
	MessageID      string                  `json:"messageId"`
	Text           string                  `json:"text,omitempty"`
	From           string                  `json:"from,omitempty"`
	WorkerID       string                  `json:"workerId"`
	State          string                  `json:"state"` // pending | steered | inbox | delivered | running | done | failed | cancelled
	Mode           string                  `json:"mode,omitempty"`
	EnqueuedAt     time.Time               `json:"enqueuedAt"`
	UpdatedAt      time.Time               `json:"updatedAt"`
	ReplyTo        string                  `json:"replyTo,omitempty"`
	ThreadID       string                  `json:"threadId,omitempty"`
	Attachments    []sessionapi.Attachment `json:"attachments,omitempty"`
	Source         string                  `json:"source,omitempty"`
	TurnKey        string                  `json:"turnKey,omitempty"`
	GoalID         string                  `json:"goalId,omitempty"`
	ExplicitBudget *TurnBudget             `json:"explicitBudget,omitempty"`
}

// 消息状态常量。
const (
	MsgPending          = "pending"
	MsgSteered          = "steered"   // 已注入 InjectQueue, 等轮次边界
	MsgInbox            = "inbox"     // 在持久 FIFO 里
	MsgDelivered        = "delivered" // turn 已开跑
	MsgRunning          = "running"
	MsgDone             = "done"
	MsgFailed           = "failed"
	MsgInterrupted      = "interrupted"       // 进程重启/中断: 正在执行的 turn 无法恢复, fail-closed
	MsgInterruptedAcked = "interrupted_acked" // 用户已忽略中断现场 (不再出现在 recovery)
	MsgCancelled        = "cancelled"
)

// WorktreeView worker 的 worktree 视图 (嵌入 WorkerInfo)。
type WorktreeView struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Branch     string `json:"branch"`
	State      string `json:"state"`
	Checkpoint string `json:"checkpoint,omitempty"`
}

// WorkerInfo 监控面的一名 worker。
type WorkerInfo struct {
	WorkerID     string                         `json:"workerId"`
	SessionID    string                         `json:"sessionId"`
	State        string                         `json:"state"`
	CreatedAt    time.Time                      `json:"createdAt"`
	LastActive   time.Time                      `json:"lastActive"`
	Turns        int                            `json:"turns"`
	InboxLen     int                            `json:"inboxLen"`
	CurrentMsg   string                         `json:"currentMessageId,omitempty"`
	Worktree     *WorktreeView                  `json:"worktree,omitempty"`
	TouchedFile  int                            `json:"touchedFiles"`
	ModelAlias   string                         `json:"modelAlias,omitempty"`
	Pending      []sessionapi.WorkerInteraction `json:"pending,omitempty"`
	PendingCount int                            `json:"pendingCount,omitempty"`
}

// Candidate 分类器候选 worker。
type Candidate struct {
	WorkerID string
	Summary  string   // 最近在做什么 (首条消息截断)
	Files    []string // 触及过的文件路径
	Repo     string
	Busy     bool
}

// Classifier LLM 路由分类器 (可选注入)。返回它认定的 worker 与置信度;
// 无把握时应返回 ("", 0, nil) —— Router 据此回落新 worker, 不硬指派。
type Classifier interface {
	Classify(ctx context.Context, text string, candidates []Candidate) (workerID string, confidence float64, err error)
}

// WorkerMeta 新建 runtime 时传给工厂的描述。
type WorkerMeta struct {
	WorkerID     string
	SessionID    string
	WorktreePath string // "" = 主仓
	ModelAlias   string
	// Interactor / Confirmation: 本 worker 的权限审批与 AskUserQuestion 交互桥。
	// nil = 不启用桥 (例如没有装配到宿主交互通道的场景)。
	Interactor   tool.Interactor
	Confirmation tool.ConfirmationChecker
}

// Runtime 一个 worker 的执行体。由 pkg/feishu 实现 (每 worker 一个独立 Session)。
type Runtime interface {
	// RunStream 跑一轮 (一条 user 消息 → 完整回复), 中间事件经 emit 流出。
	RunStream(ctx context.Context, text string, emit func(sessionapi.Event)) (string, error)
	// Inject 往正在跑的 turn 注入 steer 消息 (带 messageID 收执)。
	Inject(messageID, text string) bool
	// RemoveInjected 取消一条还在 InjectQueue 里没被 Drain 的 steer。
	RemoveInjected(messageID string) bool
	// ReclaimLeftovers turn 结束后取走没被消费的 steer 条目 (Router 塞回 inbox 头)。
	ReclaimLeftovers() []InjectedLeftover
	// Running 报告是否有 turn 在跑。
	Running() bool
	// WorktreePath 该 worker 的工作目录 (worktree 隔离时非主仓)。
	WorktreePath() string
	// Summary 一句话最近动态 (分类器候选摘要)。
	Summary() string
	// Close 释放底层会话资源 (不删 worktree)。
	Close()
}

// RuntimeInput 可选执行体能力: 支持结构化附件 (多模态块) 的 turn 入口。
// 实现它时 Router 优先调用 RunStreamInput; 未实现时回落到 Runtime.RunStream。
type RuntimeInput interface {
	RunStreamInput(ctx context.Context, text string, attachments []sessionapi.Attachment, emit func(sessionapi.Event)) (string, error)
}

// InjectedLeftover ReclaimLeftovers 的条目 (与 engine.InjectedMessage 同形,
// 本包不 import engine —— 那条边只存在于 feishu 的实现内部)。
type InjectedLeftover struct {
	MessageID string
	Text      string
}

// RuntimeFactory 执行体工厂。
type RuntimeFactory interface {
	NewRuntime(ctx context.Context, meta WorkerMeta) (Runtime, error)
}

// Config sessionworker 配置 (sseWorkers 段)。
type Config struct {
	Enabled bool `json:"enabled"`
	// Route 开启消息路由 (false = 全部进 default worker, 退回旧单工行为)。
	Route bool `json:"route"`
	// Inbox 开启持久 FIFO inbox (false = 覆盖式, 退回旧 pendingMsg 行为)。
	Inbox bool `json:"inbox"`
	// Worktree 开启同仓冲突的 worktree 隔离。
	Worktree bool `json:"worktree"`
	// SSE 开启会话级 /stream 端点。
	SSE bool `json:"sse"`
	// MinConfidence 分类器最低置信度 (默认 0.72)。
	MinConfidence float64 `json:"minConfidence"`
	// MinMargin 分类器与第二名的最小差距 (默认 0.12)。
	MinMargin float64 `json:"minMargin"`
	// ClassifyTimeoutMs 分类超时 (默认 1500ms)。
	ClassifyTimeoutMs int `json:"classifyTimeoutMs"`
	// MaxWorkersPerSession 单会话 worker 上限 (与 slots 段同值, 这里做 fast-path)。
	MaxWorkersPerSession int `json:"maxWorkersPerSession"`
}

// DefaultConfig 出厂默认。
func DefaultConfig() Config {
	return Config{
		Enabled: true, Route: true, Inbox: true, Worktree: true, SSE: true,
		MinConfidence: 0.72, MinMargin: 0.12, ClassifyTimeoutMs: 1500,
		MaxWorkersPerSession: 8,
	}
}

func (c Config) normalize() Config {
	if c.MinConfidence <= 0 {
		c.MinConfidence = 0.72
	}
	if c.MinMargin <= 0 {
		c.MinMargin = 0.12
	}
	if c.ClassifyTimeoutMs <= 0 {
		c.ClassifyTimeoutMs = 1500
	}
	if c.MaxWorkersPerSession <= 0 {
		c.MaxWorkersPerSession = 8
	}
	return c
}

// RepoResolver 会话 → 主仓路径 ("", false = 非仓内会话, 不做 worktree 隔离)。
type RepoResolver func(sessionID string) (string, bool)

// pathTokenRe 消息里的文件指纹: 绝对/相对路径形 token。
var pathTokenRe = regexp.MustCompile(`(?:[\w.\-]+/)+[\w.\-]+`)

// extractPaths 从消息文本抽路径形 token (小写、去重、封顶)。
func extractPaths(text string) []string {
	matches := pathTokenRe.FindAllString(text, -1)
	seen := map[string]bool{}
	out := []string{}
	for _, m := range matches {
		m = strings.ToLower(strings.TrimSpace(m))
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	if len(out) > 20 {
		out = out[:20]
	}
	return out
}

// ensureID 消息 id 兜底分配。
func ensureID(id string, n uint64) string {
	if strings.TrimSpace(id) != "" {
		return id
	}
	return fmt.Sprintf("msg-%d", n)
}

// TurnBudget 是 sessionworker 层的单回合显式预算（不 import remotecontrol）。
type TurnBudget struct {
	MaxTurns       int `json:"maxTurns,omitempty"`
	RunMaxTokens   int `json:"runMaxTokens,omitempty"`
	WallTimeoutSec int `json:"wallTimeoutSec,omitempty"`
}

// TurnMeta 经 ctx 传给 Runtime，使 goal turn 可以关闭 AutoPlan/GoalContinuation
// 并应用单回合显式预算。
type TurnMeta struct {
	Source   string
	TurnKey  string
	Budget   *TurnBudget
	WorkerID string
}

type turnMetaKey struct{}

// WithTurnMeta attaches turn metadata to ctx.
func WithTurnMeta(ctx context.Context, meta TurnMeta) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, turnMetaKey{}, meta)
}

// TurnMetaFromContext extracts turn metadata (zero value when absent).
func TurnMetaFromContext(ctx context.Context) TurnMeta {
	if ctx == nil {
		return TurnMeta{}
	}
	if v, ok := ctx.Value(turnMetaKey{}).(TurnMeta); ok {
		return v
	}
	return TurnMeta{}
}

// WorkerTurnSettled is emitted exactly once for every worker turn exit
// (ensureRuntime failure, admit failure, completion, cancel, panic).
type WorkerTurnSettled struct {
	SessionID    string
	WorkerID     string
	MessageID    string
	TurnKey      string
	Source       string
	Outcome      string // completed | error | admission_failed | user_abort | goal_cancel | handoff_cancel
	Status       string // completed | failed | cancelled
	Error        string
	CancelSource string
	ModelCalls   int
	Tokens       int64
	ToolCalls    int
	ToolDigest   string
	At           time.Time
}

var (
	turnSettledHookMu sync.RWMutex
	turnSettledHookFn func(WorkerTurnSettled)
)

// SetTurnSettledHook registers the global worker turn settle callback.
func SetTurnSettledHook(fn func(WorkerTurnSettled)) {
	turnSettledHookMu.Lock()
	turnSettledHookFn = fn
	turnSettledHookMu.Unlock()
}

func emitTurnSettled(ev WorkerTurnSettled) {
	turnSettledHookMu.RLock()
	fn := turnSettledHookFn
	turnSettledHookMu.RUnlock()
	if fn != nil {
		fn(ev)
	}
}
