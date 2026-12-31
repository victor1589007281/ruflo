// Package remotecontrol 实现 claude-go 会话级 Remote Control 控制面。
//
// 本文件（contract.go）与 wire.go / hooks.go 是 WP1–WP9 并行施工的**冻结契约**：
// 任何工作包不得修改这里的结构体字段、接口签名、常量值或线协议格式；若确需扩展，
// 只能新增方法/可选字段并保持向后兼容，且先与集成负责人对齐。
package remotecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/httpauth"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/termreason"
	"github.com/anthropic/claude-go/pkg/tool"
)

// ---------------------------------------------------------------------------
// 常量与哨兵错误
// ---------------------------------------------------------------------------

const (
	// DefaultRingSize 与 webapp remoteControl.ts:68 RING_MAX 对齐。
	DefaultRingSize = 2000
	// DefaultMaxDiskTailBytes 回放磁盘尾读取上限（4MB）。
	DefaultMaxDiskTailBytes int64 = 4 << 20
	// DefaultNDJSONRotateBytes NDJSON 轮转阈值（32MB）。
	DefaultNDJSONRotateBytes int64 = 32 << 20
	// DefaultStaleAfter 回放帧最大年龄（5 分钟），超龄发 rc_gap{stale:true}。
	DefaultStaleAfter = 5 * time.Minute
	// DefaultPermTimeout 权限/提问超时（15min，按首次 createdAt 计）。
	DefaultPermTimeout = 15 * time.Minute
	// DefaultBridgeSlice 内部桥长轮询分片时长（25s）。
	DefaultBridgeSlice = 25 * time.Second
	// ListenerQueueCap SSE 监听者有界队列默认容量（256）。
	ListenerQueueCap = 256
	// DefaultMaxSSEPerSession 单会话 SSE 连接默认上限（8）。
	DefaultMaxSSEPerSession = 8
	// MaxMessageBytes /rc/messages 文本上限（256KB）。
	MaxMessageBytes = 256 << 10
	// MaxDenyMessageLen deny message 最大字符数（2000）。
	MaxDenyMessageLen = 2000
	// StateVersion state.json 当前版本号（保持 1 兼容既有 state.json 读写方）。
	StateVersion = 1
	// RCContractVersion RC 线协议契约版本：>=2 表示支持 budget、cancelReason、LastTermination、expectedTurnId。
	RCContractVersion = 2

	// Phase 取值
	PhaseIdle        = "idle"
	PhaseQueued      = "queued"
	PhaseRunning     = "running"
	PhaseWaiting     = "waiting"
	PhaseInterrupted = "interrupted"

	// RunnerMode / Executor
	RunnerModeInProcess = "inprocess"
	RunnerModeDetached  = "detached"
	ExecutorNative      = "native"
	ExecutorClaudeCLI   = "claude-cli"

	// OwnerTrack
	TrackClaudeGo = "claude-go"
	TrackLocal    = "local"
)

// canonical msg.type 常量（附录 A.2）。
const (
	MsgTurnQueued         = "turn_queued"
	MsgTurnStart          = "turn_start"
	MsgTextDelta          = "text_delta"
	MsgThinkingDelta      = "thinking_delta"
	MsgToolStart          = "tool_start"
	MsgToolDelta          = "tool_delta"
	MsgToolDone           = "tool_done"
	MsgAssistantMessage   = "assistant_message"
	MsgTurnDone           = "turn_done"
	MsgPermissionRequest  = "permission_request"
	MsgPermissionResolved = "permission_resolved"
	MsgQuestionRequest    = "question_request"
	MsgQuestionResolved   = "question_resolved"
	MsgInjectAccepted     = "inject_accepted"
	MsgSteerConsumed      = "steer_consumed"
	MsgInterrupted        = "interrupted"
	MsgResumed            = "resumed"
	MsgInterruptDismissed = "interrupt_dismissed"
	MsgConfigApplied      = "config_applied"
	MsgActivity           = "activity"
	MsgTaskStarted        = "task_started"
	MsgTaskProgress       = "task_progress"
	MsgTaskNotification   = "task_notification"
	MsgTurnInterruptAck   = "turn_interrupt_ack"
	MsgRCGap              = "rc_gap"
	MsgReset              = "reset"
	MsgError              = "error"
)

// 传输合成帧类型（Seq==0，不占 seq、不写 NDJSON、SSE 不带 id:）。
const (
	SyntheticRCGap = "rc_gap"
	SyntheticReset = "reset"
)

var (
	ErrNotPending          = errors.New("rc: pending item not found or already resolved")
	ErrNotFound            = errors.New("rc: session or resource not found")
	ErrForbidden           = errors.New("rc: forbidden")
	ErrInvalidInput        = errors.New("rc: invalid input")
	ErrConflict            = errors.New("rc: conflict")
	ErrHandoffInProgress   = errors.New("rc: handoff_in_progress")
	ErrWorkersActive       = errors.New("rc: workers_active")
	ErrRunnerActive        = errors.New("rc: runner busy")
	ErrTooManyConns        = errors.New("rc: too many sse connections")
	ErrRateLimited         = errors.New("rc: rate limited")
	ErrRCDisabled          = errors.New("rc: disabled")
	ErrTurnMismatch        = errors.New("rc: turn_mismatch")
	ErrInvalidCancelReason = errors.New("invalid_cancel_reason")
	ErrUserInterrupted     = errors.New("rc: user_interrupt pending")
)

// TurnMismatchError 携带 expectedTurnId fencing 失败的期望/实际 turn 信息。
type TurnMismatchError struct {
	Expected string `json:"expectedTurnId"`
	Actual   string `json:"actualTurnId"`
	Busy     bool   `json:"busy"`
}

func (e *TurnMismatchError) Error() string {
	if e == nil {
		return ErrTurnMismatch.Error()
	}
	return ErrTurnMismatch.Error() + ": expected=" + e.Expected + " actual=" + e.Actual
}

func (e *TurnMismatchError) Unwrap() error { return ErrTurnMismatch }

// ---------------------------------------------------------------------------
// 线协议封装（序列化方法见 wire.go）
// ---------------------------------------------------------------------------

// Envelope 是 NDJSON 落盘行与 seq>0 SSE data 的 JSON 形状（附录 A.1）。
type Envelope struct {
	Seq uint64          `json:"seq"`
	Msg json.RawMessage `json:"msg"`
	At  time.Time       `json:"at"`
}

// Frame 是会话内传递与 SSE 写出的统一帧表示。
//
//   - 普通帧：Seq > 0，Msg 为 canonical 字段（含 "type"），SSE 写为
//     id: <seq>\nevent: <type>\ndata: {"seq":N,"msg":{...},"at":"..."}\n\n。
//   - 合成帧（rc_gap / reset / 心跳外的控制帧）：Synthetic=true 或 Seq==0，
//     SSE 写为 event: <type>\ndata: {"type":"rc_gap",...}\n\n（**无 id: 行**），
//     且永不写入 NDJSON。
type Frame struct {
	Seq       uint64         `json:"seq"`
	Type      string         `json:"type"`
	Msg       map[string]any `json:"msg"`
	At        time.Time      `json:"at"`
	Synthetic bool           `json:"-"`
}

// ---------------------------------------------------------------------------
// 状态与配置模型（state.json，0600，tmp+rename 原子替换）
// ---------------------------------------------------------------------------

type SessionConfig struct {
	Model            string           `json:"model,omitempty"`
	PermMode         string           `json:"permMode,omitempty"`
	Cwd              string           `json:"cwd,omitempty"`
	RunnerMode       string           `json:"runnerMode"`                 // "inprocess"|"detached"（默认 inprocess）
	Executor         string           `json:"executor"`                   // "native"|"claude-cli"（默认 native）
	SubagentApproval *bool            `json:"subagentApproval,omitempty"` // 默认 true
	AgentInterop     bool             `json:"agentInterop"`
	ToolProfile      string           `json:"toolProfile,omitempty"`
	AllowedTools     *[]string        `json:"allowedTools,omitempty"` // nil=不覆盖，&[]=禁用全部工具白名单
	AgentName        string           `json:"agentName,omitempty"`
	MaxTurns         int              `json:"maxTurns,omitempty"`  // 单轮最大模型轮数，<=0 不限
	MaxTokens        int              `json:"maxTokens,omitempty"` // run 级累计 token 预算，<=0 不限（兼容 maxRunTokens 输入别名）
	AutoPlan         *bool            `json:"autoPlan,omitempty"`  // 显式 false 时禁止复杂度自判断自动进入只读规划；nil 保持上游默认
	Budget           *budget.Contract `json:"budget,omitempty"`    // 会话级默认三态预算（BUDGET_CONTRACT_V1 开启时参与合并）
}

// UnmarshalJSON 兼容 maxRunTokens / snake_case 预算别名输入，保持零值语义向后兼容。
func (c *SessionConfig) UnmarshalJSON(data []byte) error {
	type plain SessionConfig
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	var aux struct {
		MaxTurnsSnake     *int `json:"max_turns"`
		MaxTokensSnake    *int `json:"max_tokens"`
		MaxRunTokens      *int `json:"maxRunTokens"`
		MaxRunTokensSnake *int `json:"max_run_tokens"`
	}
	if err := json.Unmarshal(data, &aux); err == nil {
		if p.MaxTurns == 0 && aux.MaxTurnsSnake != nil {
			p.MaxTurns = *aux.MaxTurnsSnake
		}
		if p.MaxTokens == 0 {
			for _, v := range []*int{aux.MaxTokensSnake, aux.MaxRunTokens, aux.MaxRunTokensSnake} {
				if v != nil {
					p.MaxTokens = *v
					break
				}
			}
		}
	}
	*c = SessionConfig(p)
	return nil
}

// SubagentApprovalOn 报告是否允许子代理继承 Interactor（默认 true，除非显式 false）。
func (c SessionConfig) SubagentApprovalOn() bool {
	return c.SubagentApproval == nil || *c.SubagentApproval
}

type Attachment struct {
	Type     string `json:"type,omitempty"`
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	URL      string `json:"url,omitempty"`
	Path     string `json:"path,omitempty"`
	Text     string `json:"text,omitempty"`
}

// ExplicitTurnBudget 单回合显式预算覆盖：独立于 BUDGET_CONTRACT_V1 开关生效，且只作用于当前回合，
// 绝不写回 SessionConfig 或污染后续回合（定时任务用自己的预算，用户聊天轮用 MaxTurnsUnlimited/UnlimitedRunTokens）。
// 三态映射：数值 >0 → 该回合 bounded 上限；显式 Unlimited 布尔 → 该回合解除对应上限；
// 未指定的维度（数值 0 且 Unlimited=false）沿用该回合原有预算来源。
// 冲突规则：MaxTurnsUnlimited=true 优先于 MaxTurns>0；UnlimitedRunTokens=true 优先于 RunMaxTokens>0；
// UnlimitedWallTimeout=true 优先于 WallTimeoutSec>0。任何负数一律拒绝（HTTP 400 invalid_input）。
type ExplicitTurnBudget struct {
	MaxTurns             int  `json:"maxTurns,omitempty"`
	MaxTurnsUnlimited    bool `json:"maxTurnsUnlimited,omitempty"`
	RunMaxTokens         int  `json:"runMaxTokens,omitempty"`
	UnlimitedRunTokens   bool `json:"unlimitedRunTokens,omitempty"`
	WallTimeoutSec       int  `json:"wallTimeoutSec,omitempty"`
	UnlimitedWallTimeout bool `json:"unlimitedWallTimeout,omitempty"`
}

type OutboxItem struct {
	ItemID         string              `json:"itemId"`
	TurnID         string              `json:"turnId"`
	Text           string              `json:"text"`
	TurnKey        string              `json:"turnKey,omitempty"`
	MessageID      string              `json:"messageId,omitempty"` // steer 回收幂等键
	Attachments    []Attachment        `json:"attachments,omitempty"`
	EnqueuedAt     time.Time           `json:"enqueuedAt"`
	Status         string              `json:"status"`                   // queued|running|done|cancelled
	Source         string              `json:"source,omitempty"`         // "interactive" | "schedule" | "goal"（空视为 interactive）
	Budget         *budget.Contract    `json:"budget,omitempty"`         // 本回合显式预算覆盖（随 detached 命令透传；受 BUDGET_CONTRACT_V1 门控）
	ExplicitBudget *ExplicitTurnBudget `json:"explicitBudget,omitempty"` // 本回合显式预算覆盖（不受 BUDGET_CONTRACT_V1 门控，优先于 Budget/cfg.MaxTurns）
}

// PostMessageOptions 携带单回合非 legacy 门控的扩展投递选项（来源类别 + 显式单回合预算）。
type PostMessageOptions struct {
	Source         string
	ExplicitBudget *ExplicitTurnBudget
	// PreserveUserInterrupt: goal turns must not clear an existing user_interrupt
	// marker; when one is present PostMessageWithOptions returns ErrUserInterrupted
	// without enqueuing the message (goal D4).
	PreserveUserInterrupt bool
}

type TurnKeyRecord struct {
	TurnKey   string    `json:"turnKey"`
	ItemID    string    `json:"itemId"`
	TurnID    string    `json:"turnId"`
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type PendingItem struct {
	ID              string          `json:"id"`
	Kind            string          `json:"kind"` // permission|question
	TurnID          string          `json:"turnId,omitempty"`
	ToolUseID       string          `json:"toolUseId,omitempty"`
	ToolName        string          `json:"toolName,omitempty"`
	Input           json.RawMessage `json:"input,omitempty"`
	Questions       json.RawMessage `json:"questions,omitempty"`
	Reason          string          `json:"reason,omitempty"`
	CreatedAt       time.Time       `json:"createdAt"`
	ExpiresAt       time.Time       `json:"expiresAt"`
	Status          string          `json:"status"` // pending（未决）；resolved/timeout/cancelled 后通常从列表移除
	Subagent        string          `json:"subagent,omitempty"`
	ParentToolUseID string          `json:"parentToolUseId,omitempty"`
}

type InterruptedInfo struct {
	Reason        string    `json:"reason"`
	TurnID        string    `json:"turnId,omitempty"`
	TurnStartedAt time.Time `json:"turnStartedAt,omitempty"`
	LastUserText  string    `json:"lastUserText,omitempty"`
	Inflight      []string  `json:"inflight,omitempty"`
	CancelReason  string    `json:"cancelReason,omitempty"`
}

type TurnInfo struct {
	ID           string           `json:"id"`
	RunID        string           `json:"runId,omitempty"`
	StartedAt    time.Time        `json:"startedAt"`
	LastUserText string           `json:"lastUserText,omitempty"`
	Runner       string           `json:"runner,omitempty"`
	Budget       *budget.Contract `json:"budget,omitempty"`
}

// TerminationInfo 记录最近一次回合的真实终结原因，持久化在 PersistedState 中，重启不丢。
// 与 InterruptedInfo 的区别：InterruptedInfo 仅表达「用户主动打断、可继续对话」的 UI 状态；
// TerminationInfo 记录一切终态（包括超时、max_turns、service_restart），不会触发「点击继续」横幅。
type TerminationInfo struct {
	TurnID       string           `json:"turnId"`
	TurnKey      string           `json:"turnKey,omitempty"`
	Status       string           `json:"status"` // completed | failed | cancelled
	CancelReason string           `json:"cancelReason,omitempty"`
	CancelSource string           `json:"cancelSource,omitempty"`
	Error        string           `json:"error,omitempty"`
	Budget       *budget.Contract `json:"budget,omitempty"`
	NumTurns     int              `json:"numTurns,omitempty"`
	FinishedAt   time.Time        `json:"finishedAt"`
}

type RunnerInfo struct {
	Kind     string `json:"kind"` // native|claude-cli
	Mode     string `json:"mode"` // inprocess|detached
	Alive    bool   `json:"alive"`
	Pid      int    `json:"pid,omitempty"`
	RunnerID string `json:"runnerId,omitempty"`
}

// RunnerMeta 是 <sid>.runner.json 的内容（spawn 前先删再写）。
type RunnerMeta struct {
	Pid              int           `json:"pid"`
	ChildPid         int           `json:"childPid,omitempty"`
	RunnerID         string        `json:"runnerId"`
	Kind             string        `json:"kind"` // native|claude-cli
	StartedAt        time.Time     `json:"startedAt"`
	ProcessStartTime int64         `json:"processStartTime"` // /proc/<pid>/stat 第 22 字段原始 ticks
	HeartbeatAt      time.Time     `json:"heartbeatAt"`
	ConfigHash       string        `json:"configHash,omitempty"`
	BridgePort       int           `json:"bridgePort,omitempty"`
	Config           SessionConfig `json:"config"`
}

type LockInfo struct {
	InstanceID  string    `json:"instanceId"`
	OwnerTrack  string    `json:"ownerTrack"`
	Pid         int       `json:"pid"`
	Epoch       int64     `json:"epoch"`
	HeartbeatAt time.Time `json:"heartbeatAt"`
}

type AllowRule struct {
	ToolName  string    `json:"toolName"`
	Pattern   string    `json:"pattern,omitempty"` // 空 = 整个工具；非空匹配 input.command 或紧凑 JSON
	Prefix    bool      `json:"prefix,omitempty"`  // true 前缀匹配，false 精确匹配（Pattern 非空时）
	CreatedAt time.Time `json:"createdAt"`
}

type ContractStats struct {
	UnknownFrames uint64         `json:"unknown_frames"`
	Samples       []string       `json:"samples,omitempty"`
	Kinds         map[string]int `json:"kinds,omitempty"`
	DiscardedTail int            `json:"discardedTail,omitempty"`
}

type PersistedState struct {
	Version           int                      `json:"version"`
	SessionID         string                   `json:"sessionId"`
	Seq               uint64                   `json:"seq"`
	Phase             string                   `json:"phase"`
	Busy              bool                     `json:"busy"`
	OwnerApp          string                   `json:"ownerApp,omitempty"`
	OwnerKey          string                   `json:"ownerKey,omitempty"`
	Turn              *TurnInfo                `json:"turn,omitempty"`
	StreamingText     string                   `json:"streamingText"`
	Pending           []PendingItem            `json:"pending"`          // 权限 pending（Kind="permission"）
	PendingQuestions  []PendingItem            `json:"pendingQuestions"` // 提问 pending（Kind="question"）
	Outbox            []OutboxItem             `json:"outbox"`
	Interrupted       *InterruptedInfo         `json:"interrupted,omitempty"`
	Runner            RunnerInfo               `json:"runner"`
	OwnerTrack        string                   `json:"ownerTrack"` // "claude-go"|"local"
	Config            SessionConfig            `json:"config"`
	PendingConfig     *SessionConfig           `json:"pendingConfig,omitempty"`
	AllowRules        []AllowRule              `json:"allowRules"`
	ACL               []string                 `json:"acl,omitempty"` // 额外放行的 ownerKey（如 "app:bot-b"）
	TurnKeys          map[string]TurnKeyRecord `json:"turnKeys"`
	RunnerID          string                   `json:"runnerId,omitempty"`
	RunnerOffset      uint64                   `json:"runnerOffset"` // 已提交的 runner 输出字节偏移
	RunnerStdinOffset uint64                   `json:"runnerStdinOffset"`
	Contract          ContractStats            `json:"contract"`
	RCContractVersion int                      `json:"rcContractVersion"`
	LastTermination   *TerminationInfo         `json:"lastTermination,omitempty"`
	Activity          ActivityState            `json:"activity"`
}

// DefaultPersistedState 构造初始空状态（各切片/map 非 nil，便于 JSON 输出 []/{} 而非 null）。
func DefaultPersistedState(sessionID string) *PersistedState {
	return &PersistedState{
		Version:           StateVersion,
		RCContractVersion: RCContractVersion,
		SessionID:         sessionID,
		Phase:             PhaseIdle,
		Pending:           []PendingItem{},
		PendingQuestions:  []PendingItem{},
		Outbox:            []OutboxItem{},
		AllowRules:        []AllowRule{},
		TurnKeys:          map[string]TurnKeyRecord{},
		OwnerTrack:        TrackClaudeGo,
		Activity:          ActivityState{Tasks: []TaskActivity{}},
		Config: SessionConfig{
			RunnerMode: RunnerModeInProcess,
			Executor:   ExecutorNative,
			PermMode:   "default",
		},
	}
}

// ---------------------------------------------------------------------------
// 请求/响应 DTO
// ---------------------------------------------------------------------------

type PostMessageResult struct {
	ItemID     string `json:"itemId"`
	TurnID     string `json:"turnId,omitempty"`
	Queued     bool   `json:"queued"`
	Position   int    `json:"position"`
	Idempotent bool   `json:"idempotent,omitempty"`
}

type ConfigPatch struct {
	Model            *string          `json:"model,omitempty"`
	PermMode         *string          `json:"permMode,omitempty"`
	Cwd              *string          `json:"cwd,omitempty"`
	RunnerMode       *string          `json:"runnerMode,omitempty"`
	Executor         *string          `json:"executor,omitempty"`
	SubagentApproval *bool            `json:"subagentApproval,omitempty"`
	AgentInterop     *bool            `json:"agentInterop,omitempty"`
	ToolProfile      *string          `json:"toolProfile,omitempty"`
	AllowedTools     *[]string        `json:"allowedTools,omitempty"`
	AgentName        *string          `json:"agentName,omitempty"`
	ClearAllowRules  bool             `json:"clearAllowRules,omitempty"`
	MaxTurns         *int             `json:"maxTurns,omitempty"`  // 0 表示清除覆盖恢复 inherit
	MaxTokens        *int             `json:"maxTokens,omitempty"` // run 级累计 token 预算；<=0 恢复不限（兼容 maxRunTokens 输入别名）
	AutoPlan         *bool            `json:"autoPlan,omitempty"`  // 显式 false 禁止自动进入只读规划，true 恢复
	Budget           *budget.Contract `json:"budget,omitempty"`    // 会话级默认三态预算 patch
}

// UnmarshalJSON 兼容 maxRunTokens / snake_case 预算别名输入，显式 0 同样生效（用于清除上限）。
func (p *ConfigPatch) UnmarshalJSON(data []byte) error {
	type plain ConfigPatch
	var out plain
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err == nil {
		pickInt := func(keys ...string) *int {
			for _, k := range keys {
				if v, ok := raw[k]; ok {
					var n int
					if json.Unmarshal(v, &n) == nil {
						return &n
					}
				}
			}
			return nil
		}
		if out.MaxTurns == nil {
			out.MaxTurns = pickInt("max_turns")
		}
		if out.MaxTokens == nil {
			out.MaxTokens = pickInt("maxRunTokens", "max_tokens", "max_run_tokens")
		}
	}
	*p = ConfigPatch(out)
	return nil
}

type ConfigResult struct {
	Applied bool          `json:"applied"`
	Pending bool          `json:"pending"`
	Config  SessionConfig `json:"config"`
}

type TurnRunResult struct {
	Reply        string `json:"reply"`
	NumTurns     int    `json:"numTurns"`
	Status       string `json:"status"` // completed|failed|cancelled|interrupted
	ErrText      string `json:"error,omitempty"`
	InputTokens  int    `json:"inputTokens,omitempty"`
	OutputTokens int    `json:"outputTokens,omitempty"`
	ToolCalls    int    `json:"toolCalls,omitempty"`
	ToolDigest   string `json:"toolDigest,omitempty"`
	// CancelReason 是向后兼容新增的非 completed 终态原因码（omitempty，旧消费者忽略即可）：
	//   timeout | user_interrupt | parent_cancel | runner_disposed | cancelled
	// 用于区分「超时 / 用户主动停止 / 父上下文取消」，不新增 Status 枚举值。
	CancelReason string `json:"cancelReason,omitempty"`
	// TimedOut 仅在回合因 context.DeadlineExceeded 超时结束时为 true（omitempty）。
	TimedOut bool `json:"timedOut,omitempty"`
	// CancelSource 标记触发取消/预算终止的来源（如 user、schedule、engine），与 cancelReason 配对。
	CancelSource string `json:"cancelSource,omitempty"`
}

// InterruptRequest 是 /rc/interrupt 的内部结构化请求。
type InterruptRequest struct {
	Mode           string `json:"mode"`
	Text           string `json:"text,omitempty"`
	TurnKey        string `json:"turnKey,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Source         string `json:"source,omitempty"`
	TimeoutSec     int    `json:"timeoutSec,omitempty"`
	ExpectedTurnID string `json:"expectedTurnId,omitempty"`
	// Budget 是 interrupt-and-send 后新排队回合的预算契约（BUDGET_CONTRACT_V1 开启时生效，
	// 替换被移到队首的旧 outbox 项所携带的预算；nil 保留旧值）。切换开关时仍严格校验。
	Budget *budget.Contract `json:"budget,omitempty"`
	// ExplicitBudget 是 interrupt-and-send 后新排队回合的单回合显式预算（不受 BUDGET_CONTRACT_V1 门控，
	// 优先级高于 Budget 与 cfg.MaxTurns；nil 保留被移动项原有 ExplicitBudget）。
	ExplicitBudget *ExplicitTurnBudget `json:"explicitBudget,omitempty"`
}

// InterruptResult 是 /rc/interrupt 的结构化结果。
type InterruptResult struct {
	Acked       bool   `json:"acked"`
	AlreadyIdle bool   `json:"alreadyIdle"`
	TurnID      string `json:"turnId,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// 内部桥 DTO（独立 loopback listener 上使用）。
type BridgePermissionReq struct {
	SessionID string          `json:"sessionId"`
	RequestID string          `json:"requestId"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	ToolName  string          `json:"tool_name"`
	Input     json.RawMessage `json:"input"`
}

type BridgeAskReq struct {
	SessionID string          `json:"sessionId"`
	RequestID string          `json:"requestId"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Questions json.RawMessage `json:"questions"`
}

// BridgeVerdict 是内部桥 /internal/rc/permission、/internal/rc/ask 的 HTTP 200 统一响应。
// 长轮询分片（如 25s）到期未决时返回 {"behavior":"retry","retry":true}，桥端按同一
// requestId 重新发分片（createdAt 由服务端首次登记时间决定，绝不跨分片重置）。
type BridgeVerdict struct {
	Behavior           string          `json:"behavior,omitempty"` // allow|deny|retry
	Message            string          `json:"message,omitempty"`
	UpdatedInput       json.RawMessage `json:"updatedInput,omitempty"`
	UpdatedPermissions json.RawMessage `json:"updatedPermissions,omitempty"` // 可选透传 addRules 等
	Always             bool            `json:"always,omitempty"`
	Answers            json.RawMessage `json:"answers,omitempty"`
	Cancelled          bool            `json:"cancelled,omitempty"`
	Timeout            bool            `json:"timeout,omitempty"`
	Retry              bool            `json:"retry,omitempty"`
}

type BridgeIngestReq struct {
	SessionID      string            `json:"sessionId"`
	RunnerID       string            `json:"runnerId"`
	Kind           string            `json:"kind,omitempty"`           // native|claude-cli
	Frames         []json.RawMessage `json:"frames,omitempty"`         // canonical msg 对象（每个含 "type"）
	RawStdoutLines []string          `json:"rawStdoutLines,omitempty"` // 未解析的 stdout 行（supervisor 转发 claude stream-json 或 native 结果行）
	Offset         uint64            `json:"offset"`                   // 本批之后可提交的 stdout 日志字节偏移
	StdinOffset    uint64            `json:"stdinOffset,omitempty"`
	Pid            int               `json:"pid,omitempty"`
	Alive          bool              `json:"alive"`
	Exited         bool              `json:"exited,omitempty"`
	ExitCode       int               `json:"exitCode,omitempty"`
}

type BridgeIngestResp struct {
	OK              bool   `json:"ok"`
	CommittedOffset uint64 `json:"committedOffset"`
	Dropped         int    `json:"dropped,omitempty"` // 因 runnerId 代际过旧丢弃的帧数
}

// ---------------------------------------------------------------------------
// 核心接口
// ---------------------------------------------------------------------------

// Store 是单会话持久化（StateStore 由 WP2 在 state.go 实现：NewStateStore(dir)）。
type Store interface {
	// Load 读取 state.json；不存在返回 (nil, nil)。
	Load() (*PersistedState, error)
	// Save 原子写 state.json（tmp+fsync+rename，0600），目录 0700。
	Save(s *PersistedState) error
	// Update 在 store 互斥锁下执行 Load→fn→Save，返回保存后的深拷贝。
	// fn 内不得再调用本 Store 的任何方法（不可重入锁）。
	Update(fn func(*PersistedState)) (*PersistedState, error)
	AppendNDJSON(f Frame) error
	// ReadNDJSONTail 读最近 maxBytes（<=0 用 DefaultMaxDiskTailBytes）可解析帧；
	// 自动丢弃半行/损坏尾部并返回 discardedLines 计数。
	ReadNDJSONTail(maxBytes int64) (frames []Frame, discardedLines int, err error)
	// TruncateNDJSONIfNeeded 超过 maxBytes 时保留 seq >= keepSeq 的行原子重写。
	TruncateNDJSONIfNeeded(maxBytes int64, keepSeq uint64) (bool, error)
	// Dir 返回存放会话文件的目录（即 NewStateStore(dir, sessionID) 传入的 dir）。
	Dir() string
	SessionID() string
	// BridgeToken 读取或首次生成 <sid>.bridge.token（0600，持久不换，32B 随机 hex）。
	BridgeToken() (string, error)
	RunnerMeta() (*RunnerMeta, error) // 不存在返回 (nil, nil)
	SaveRunnerMeta(m *RunnerMeta) error
	DeleteRunnerMeta() error
	// LockPath 返回 <sid>.lock 文件路径（flock 由 WP5 持有 fd 写元数据，绝不 unlink）。
	LockPath() string
	// BridgeTokenPath 返回 <sid>.bridge.token 路径。
	BridgeTokenPath() string
	// StatePath 返回 <sid>.state.json 路径。
	StatePath() string
	// RunnerMetaPath 返回 <sid>.runner.json 路径。
	RunnerMetaPath() string
}

// Bus 是会话事件总线（SessionBus 由 WP2 在 bus.go 实现：NewSessionBus(store, opts)）。
// 不变量：Publish 先写 NDJSON 再进 ring 再广播；状态关键帧由调用方先 Store.Update
// 再 Bus.Publish（“事件可见时状态已持久”）；慢监听者队列满只关闭该监听者，不阻塞 Publish。
type Bus interface {
	Publish(msgType string, fields map[string]any) (Frame, error)
	// PublishSynthetic 向当前监听者广播不占 seq、不写盘的合成帧（rc_gap/reset 等）。
	PublishSynthetic(msgType string, fields map[string]any) Frame
	Seq() uint64
	// Subscribe 在同一把总线锁内原子完成“计算回放 + 注册 live 监听者”：
	//   - after == nil：不回放历史，从当前直播尾开始；
	//   - after != nil：先投递 seq > *after 的回放帧（ring ∪ 磁盘尾 4MB；空洞插入合成
	//     rc_gap{from,to,missing}；超 5min 超龄帧丢弃并插入 rc_gap{missing:N,stale:true}，
	//     落后超窗可发 reset），随后严格按序接直播帧，不重复（seq <= last 丢弃）、不插队；
	//   - 返回 channel 关闭表示监听者被断开（客户端应以最后收到的 seq 作为 Last-Event-ID 重连）。
	Subscribe(after *uint64, bufSize int) (ch <-chan Frame, cancel func())
	Close() error
}

type BusOptions struct {
	RingSize         int
	MaxDiskTailBytes int64
	MaxAge           time.Duration
	RotateBytes      int64
	Now              func() time.Time
	Logf             func(string, ...any)
}

// Interactor 类型别名（与 pkg/tool 同一类型，方便本包与各 WP 直接引用）。
type (
	ApprovalRequest  = tool.ApprovalRequest
	ApprovalDecision = tool.ApprovalDecision
	AskRequest       = tool.AskRequest
	AskDecision      = tool.AskDecision
)

// Broker 是审批/提问 Broker（由 WP4 在 pending.go 实现）。
type Broker interface {
	tool.Interactor

	ResolvePermission(id string, allow bool, message string, updatedInput json.RawMessage, always bool) error
	ResolveQuestion(id string, answers json.RawMessage, cancelled bool, message string) error
	// CancelAll 打断/收尾时批量 deny（权限）/cancel（提问）并广播 resolved 帧。
	// interrupted=false 表示超时语义（timeout:true），true 表示用户打断/取消。
	CancelAll(reason string, interrupted bool)
	// CancelSubagentPending 撤销某父工具调用派生的全部未决子代理 pending。
	CancelSubagentPending(parentToolUseID, reason string)
	Pending() (perms []PendingItem, questions []PendingItem)

	// PreAuthChecker 返回同步 ConfirmationChecker（只查内存 allowRules，未命中 false）。
	PreAuthChecker() tool.ConfirmationChecker
	MatchAllowRule(toolName string, input json.RawMessage) bool
	SyncAllowRules(rules []AllowRule)

	// BridgeApprove / BridgeAsk 供内部桥长轮询使用：按 req.RequestID 幂等登记/复用
	// pending（重连同 requestId 不重复发卡）；已完成的近期 requestId 返回缓存 verdict；
	// 最多阻塞 slice 时长，到期未决返回 BridgeVerdict{Behavior:"retry", Retry:true}；
	// 超时按首次 CreatedAt（+ permTimeout）计算，超时结果 timeout:true 并持久 resolved；
	// ctx.Done() 立即返回 ctx.Err()。
	BridgeApprove(ctx context.Context, req ApprovalRequest, slice time.Duration) (BridgeVerdict, error)
	BridgeAsk(ctx context.Context, req AskRequest, slice time.Duration) (BridgeVerdict, error)

	// Close 停止 Broker 后台计时器并唤醒所有等待者（按取消收尾）。
	Close()
}

type BrokerDeps struct {
	SessionID   string
	Bus         Bus
	Store       Store
	PermTimeout time.Duration
	Now         func() time.Time
	Logf        func(string, ...any)
	// OnPermissionAutoAllow Always 决议后回调（TurnController/Runner 用来加 GlobalPerm 会话工具规则）。
	OnToolAlwaysAllow func(toolName string)
}

// NativeSessionManager 是 remotecontrol 对 *feishu.SessionManager 的窄接口（也可直接用具体类型）。
type NativeSessionManager interface {
	feishu.RCStreamRunner
	Get(chatID string) *feishu.Session
}

// TurnDeps 传给 TurnEngineFactory 的依赖集合（WP5 Manager 组装后调 buildTurnEngine）。
type TurnDeps struct {
	SessionID     string
	Store         Store
	Bus           Bus
	Broker        Broker
	SM            *feishu.SessionManager // 可 nil（纯假引擎测试）
	Host          sessionapi.Host
	BridgeURL     string
	BridgeTokenFn func() string
	BinaryPath    string
	InstanceID    string
	Now           func() time.Time
	Logf          func(string, ...any)
	// WorkersActive 返回该会话非终态 :w: worker 数量（nil = 无 worker 检查）。
	WorkersActive func(sessionID string) int
	OnTurnSettled func(TurnSettledSummary)
	OnUserMessage func(sessionID string)
}

// TurnEngine 是会话回合状态机对外接口（WP3 实现并注册到 TurnEngineFactory）。
type TurnEngine interface {
	Ensure(ctx context.Context, cfg SessionConfig) error
	PostMessage(ctx context.Context, text, turnKey string, attachments []Attachment, preApprove []AllowRule) (*PostMessageResult, error)
	Inject(ctx context.Context, text, messageID string) (injected bool, msgID string, err error)
	Interrupt(ctx context.Context, mode, text, turnKey string) error
	UpdateConfig(ctx context.Context, patch ConfigPatch) (*ConfigResult, error)
	DismissInterrupt(ctx context.Context) error
	Resume(ctx context.Context, instruction string) (*PostMessageResult, error)
	// Handoff 停止本侧 runner（不标 interrupted），原子把 outbox 移出（清空本侧 outbox）
	// 并把 ownerTrack 改为 to；to != TrackClaudeGo 时后续写请求返回 ErrHandoffInProgress。
	Handoff(ctx context.Context, to string, drainOutbox bool) (outbox []OutboxItem, stopped bool, err error)
	Snapshot() *PersistedState
	Subscribe(after *uint64, bufSize int) (<-chan Frame, func())
	// BindOwner 首次绑定 ownerApp/ownerKey（已有 OwnerKey 非空时校验与期望 ownerKey 匹配；
	// 期望 ownerKey 为空（admin）只校验不绑定）；不匹配返回 ErrNotFound（对外映射 404）。
	// 同时确保 Spec.OwnerID/App 写入（经 Host.CreateIfAbsentWithResult 或空闲 Ensure）。
	BindOwner(ownerApp, ownerKey string) (*PersistedState, error)
	// Dispose 释放会话控制面。killRunner=false（serve 优雅退出/重启）：只解除挂接，不杀 detached runner；
	// killRunner=true（显式删除/handoff）：终止 runner。
	Dispose(ctx context.Context, killRunner bool)
}

// InterruptReasonEngine 是 TurnEngine 的可选扩展接口（不改动 TurnEngine 以免破坏既有 stub）。
type InterruptReasonEngine interface {
	InterruptWithReason(ctx context.Context, req InterruptRequest) (InterruptResult, error)
}

// BudgetPostMessageEngine 是 TurnEngine 的可选扩展接口：支持携带单回合 BudgetContract 的 PostMessage。
type BudgetPostMessageEngine interface {
	PostMessageWithBudget(ctx context.Context, text, turnKey string, attachments []Attachment, preApprove []AllowRule, turnBudget *budget.Contract) (*PostMessageResult, error)
}

// OptionsPostMessageEngine 是 TurnEngine 的可选扩展接口：支持 Source / ExplicitTurnBudget（不受 BUDGET_CONTRACT_V1 门控）。
type OptionsPostMessageEngine interface {
	PostMessageWithOptions(ctx context.Context, text, turnKey string, attachments []Attachment, preApprove []AllowRule, turnBudget *budget.Contract, opts PostMessageOptions) (*PostMessageResult, error)
}

// InterruptCauseRunner 是 Runner 的可选扩展接口：以 *termreason.Cause 取消底层执行。
type InterruptCauseRunner interface {
	InterruptWithCause(ctx context.Context, cause *termreason.Cause) error
}

// BudgetContractSetter 是 Runner 的可选扩展接口：同步会话级预算契约。
type BudgetContractSetter interface {
	SetBudgetContract(b *budget.Contract)
}

// Runner 是执行器接口（WP3 NativeRunner、WP6 ClaudeCliRunner 与 detached 代理实现）。
//
// 帧分工契约（重要，避免重复落库）：
//   - TurnController 负责发 turn_queued / turn_start / assistant_message（用 result.Reply）/ turn_done；
//   - Runner.RunTurn 只负责产出流式过程帧（text_delta、thinking_delta、tool_start、tool_delta、
//     tool_done、activity 等）写入 deps.Emit，并在结束时返回 TurnRunResult{Reply, NumTurns, Status, ErrText}；
//     Runner 自己不要发 turn_start / assistant_message / turn_done。
type Runner interface {
	Start(ctx context.Context) error
	RunTurn(ctx context.Context, item OutboxItem) (TurnRunResult, error)
	Interrupt(ctx context.Context, mode string) error
	Inject(messageID, text string) bool
	SetPermissionMode(mode string) error
	Dispose(ctx context.Context, kill bool) error
	Health() RunnerInfo
}

type TurnRunDeps = RunnerDeps

type RunnerDeps struct {
	SessionID     string
	Store         Store
	Bus           Bus
	Broker        Broker
	SM            *feishu.SessionManager
	Host          sessionapi.Host
	BridgeURL     string
	BridgeTokenFn func() string
	BinaryPath    string
	InstanceID    string
	// AttachMeta 非 nil 表示接管既有存活 runner（不重新 spawn）。
	AttachMeta *RunnerMeta
	// ResumeTurn 非 nil 表示 serve 重启后继续观察已在跑的回合（仅写 interrupted 之外的 attach 档使用）。
	ResumeTurn *OutboxItem
	Emit       func(msgType string, fields map[string]any) Frame
	Logf       func(string, ...any)
}

type RunnerFactory func(deps RunnerDeps, cfg SessionConfig) (Runner, error)

// ManagerDeps 是 WP5 Manager 的构造参数（main.go 在装配期注入）。
type ManagerDeps struct {
	StateDir   string // RC 状态根目录（默认 <stateDir>/remote-control，0700）
	Secret     string // wiki.apiSecret（httpauth 全局 secret）
	Apps       []httpauth.AppEntry
	SM         func() *feishu.SessionManager // 惰性取（NewBot 后才有）
	Host       func() sessionapi.Host        // 惰性取 sessionHost
	Config     feishu.RemoteControlSection
	InstanceID string
	BinaryPath string
	Now        func() time.Time
	Logf       func(string, ...any)
	// OnTurnSettled receives a typed outcome for every finalized turn.
	OnTurnSettled func(TurnSettledSummary)
	// OnUserMessage receives plain interactive user message submissions.
	OnUserMessage func(sessionID string)
}

// TurnSettledSummary is the typed turn completion summary passed to
// goal controllers (avoids an import cycle with pkg/goal).
type TurnSettledSummary struct {
	SessionID      string
	WorkerID       string
	TurnID         string
	TurnKey        string
	Source         string
	Status         string
	Outcome        string
	TerminalReason string
	Error          string
	CancelReason   string
	CancelSource   string
	ModelCalls     int
	InputTokens    int64
	OutputTokens   int64
	ToolCalls      int
	ToolDigest     string
}

// OfficialStreamHandler 处理官方信封流（WP7 注册到 hooks.go）。
type OfficialStreamHandler func(w http.ResponseWriter, r *http.Request, sessionID string)

// InternalServerDeps 是内部回环桥（WP4 internal.go：NewInternalServer）的构造参数。
type InternalServerDeps struct {
	// TokenFunc 按 sessionID 返回该会话持久化 <sid>.bridge.token 内容（0600）。
	TokenFunc func(sessionID string) (string, error)
	// BrokerFunc 按 sessionID 返回该会话 Broker（若不存在返回 nil → 404）。
	BrokerFunc func(sessionID string) Broker
	// IngestHandler 处理 /internal/rc/ingest（由 WP5 Manager 实现，校验 runnerId 代际、入 Bus、持久化 offset）。
	IngestHandler func(ctx context.Context, sessionID string, req BridgeIngestReq) (BridgeIngestResp, error)
	PermTimeout   time.Duration // 默认 15min
	Now           func() time.Time
	Logf          func(string, ...any)
}

// MCPServerOptions 是 WP4 bridge.go（RunMCPStdio）的构造参数。
// Claude Code CLI 以 stdio MCP server 启动 `claude-go rc-mcp-server` 时使用。
type MCPServerOptions struct {
	SessionID      string
	BridgeURL      string // 如 "http://127.0.0.1:34567"（不带 /internal/rc 后缀）
	BridgeToken    string
	TokenFile      string        // 非空时读取该文件获取 token（BridgeToken 为空或 401 时重读）
	LogFile        string        // 非空时打开（O_APPEND|O_CREATE|O_WRONLY, 0600）写运行日志（绝写 stdout！）
	PermTimeout    time.Duration // 权限/提问从首次提交起算的总超时（默认 15min；<=0 用默认）
	DowntimeBudget time.Duration // 连接层错误重试总预算（默认 10min，可用 RC_DOWNTIME_RETRY_MS 覆盖）
	Slice          time.Duration // 单次长轮询分片时长（默认 25s）
	HTTPClient     *http.Client
}
