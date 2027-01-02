// Package botcontract 是超级同事云桌面（Super Desk）跨包共享的纯数据契约。
//
// 契约纪律：本文件一经冻结由各工作包（botstore / botruntime / botorch /
// botattention / botinbox / botapi / botdesk）只读引用；禁止任何工作包修改字段
// 或 JSON tag。缺字段时在使用方包内定义本地扩展结构，并在交付说明里提出。
package botcontract

import "github.com/anthropic/claude-go/pkg/budget"

// ── 枚举值（JSON 字符串，与前端 deskTypes.ts 一一对应） ────────────────────────

const (
	ItemStateNeedsYou  = "needs_you"
	ItemStateSnoozed   = "snoozed"
	ItemStateResolved  = "resolved"
	ItemStateSupersede = "superseded"
)

const (
	QuestionStateOpen     = "open"
	QuestionStateAnswered = "answered"
)

const (
	RunStateQueued       = "queued"
	RunStateRunning      = "running"
	RunStateWaitingHuman = "waiting_human"
	RunStateCompleted    = "completed"
	RunStateFailed       = "failed"
	RunStateCancelled    = "cancelled"
	RunStateAmbiguous    = "ambiguous"
)

// 7 个 subjects 状态（状态机投影唯一取值域）。
const (
	SubjectNeedsYou = "needs_you"
	SubjectQueued   = "queued"
	SubjectRunning  = "running"
	SubjectReview   = "review"
	SubjectBlocked  = "blocked"
	SubjectDone     = "done"
	SubjectIdle     = "idle"
)

// 注意力四档：P0 穿透专注打断，P1 决策（拍板），P2 审阅，P3 信息静默合并。
const (
	TierP0 = "P0"
	TierP1 = "P1"
	TierP2 = "P2"
	TierP3 = "P3"
)

// 回执 disposition：steered 仅在 Inject 真实返回 true 时出现。
const (
	DispSteered          = "steered"
	DispSupplementQueued = "supplement_queued"
	DispStartedNewTurn   = "started_new_turn"
	DispQueued           = "queued"
	DispApplied          = "applied"
	DispNoop             = "noop"
)

const (
	KindBot           = "bot"
	KindClaudeSession = "claude_session"
	KindAgent         = "agent"
	KindWorkflow      = "workflow"
)

// 8 个物种 key（与 cloud-desk-demo.html 完全一致）。
const (
	SpeciesDog      = "dog"      // 边牧
	SpeciesOwl      = "owl"      // 猫头鹰
	SpeciesFox      = "fox"      // 赤狐
	SpeciesBee      = "bee"      // 蜜蜂
	SpeciesSquirrel = "squirrel" // 松鼠
	SpeciesOtter    = "otter"    // 水獭
	SpeciesOctopus  = "octopus"  // 章鱼
	SpeciesWolf     = "wolf"     // 头狼（Super Bot 专属）
)

const (
	DefaultModelAlias  = "kimi:k3.2-flash"
	SuperBotSubjectKey = "bot_super_wolf"
	SuperBotSessionID  = "bot_super_wolf_session"
)

// SSE / event_log 事件类型（type 字段）。
const (
	EventItemUpdated    = "item.updated"
	EventSubjectUpdated = "subject.updated"
	EventRunUpdated     = "run.updated"
	EventChatAppended   = "chat.appended"
	EventLayoutUpdated  = "layout.updated"
	EventFocusUpdated   = "focus.updated"
	EventP0Alert        = "p0.alert"
	EventResync         = "bot.resync"
)

// ── 核心结构 ─────────────────────────────────────────────────────────────────

type Option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Style string `json:"style,omitempty"` // primary | ghost | danger | ""
}

type Resolution struct {
	Action     string `json:"action"` // approve | reject | option | answer | snooze | supersede | batch_approve
	OptionID   string `json:"optionId,omitempty"`
	OptionText string `json:"optionText,omitempty"`
	Text       string `json:"text,omitempty"`
	Actor      string `json:"actor"`
	At         string `json:"at"` // RFC3339Nano UTC
	// Batch 表示批量收口中的自动跳过/未执行项说明。
	Note string `json:"note,omitempty"`
}

type BotItem struct {
	ID              string      `json:"id"`
	UserID          string      `json:"userId"`
	Kind            string      `json:"kind"` // decision | review | question
	Title           string      `json:"title"`
	Body            string      `json:"body,omitempty"`
	Meta            string      `json:"meta,omitempty"`
	SubjectKey      string      `json:"subjectKey,omitempty"`
	SessionID       string      `json:"sessionId,omitempty"`
	RunID           string      `json:"runId,omitempty"`
	State           string      `json:"state"` // needs_you | snoozed | resolved | superseded
	Irreversible    bool        `json:"irreversible"`
	Tier            string      `json:"tier"` // P0 | P1 | P2 | P3
	Options         []Option    `json:"options,omitempty"`
	Resolution      *Resolution `json:"resolution,omitempty"`
	OriginChatMsgID string      `json:"originChatMsgId,omitempty"`
	SnoozeUntil     string      `json:"snoozeUntil,omitempty"`
	DedupeKey       string      `json:"dedupeKey,omitempty"`
	Version         int64       `json:"version"`
	CreatedAt       string      `json:"createdAt"`
	UpdatedAt       string      `json:"updatedAt"`
}

type Question struct {
	ID             string   `json:"id"`
	UserID         string   `json:"userId"`
	ItemID         string   `json:"itemId"`
	RunID          string   `json:"runId"`
	SessionID      string   `json:"sessionId"`
	SubjectKey     string   `json:"subjectKey"`
	Question       string   `json:"question"`
	Options        []Option `json:"options,omitempty"`
	AllowMultiple  bool     `json:"allowMultiple,omitempty"`
	State          string   `json:"state"` // open | answered
	AnswerText     string   `json:"answerText,omitempty"`
	AnswerOptionID string   `json:"answerOptionId,omitempty"`
	CreatedAt      string   `json:"createdAt"`
	AnsweredAt     string   `json:"answeredAt,omitempty"`
}

type Run struct {
	ID           string      `json:"id"`
	UserID       string      `json:"userId"`
	SubjectKey   string      `json:"subjectKey"`
	SessionID    string      `json:"sessionId"`
	HostRunID    string      `json:"hostRunId,omitempty"` // sessionapi Reserve 分配的 runID
	ParentRunID  string      `json:"parentRunId,omitempty"`
	State        string      `json:"state"`
	Prompt       string      `json:"prompt,omitempty"`
	Reply        string      `json:"reply,omitempty"`
	Error        string      `json:"error,omitempty"`
	ModelAlias   string      `json:"modelAlias,omitempty"`
	Attempt      int         `json:"attempt"`
	FenceToken   int64       `json:"fenceToken"`
	LeaseOwner   string      `json:"leaseOwner,omitempty"`
	LeaseUntil   string      `json:"leaseUntil,omitempty"`
	ResultCard   *ResultCard `json:"resultCard,omitempty"`
	InputTokens  int         `json:"inputTokens,omitempty"`
	OutputTokens int         `json:"outputTokens,omitempty"`
	CreatedAt    string      `json:"createdAt"`
	StartedAt    string      `json:"startedAt,omitempty"`
	FinishedAt   string      `json:"finishedAt,omitempty"`
	UpdatedAt    string      `json:"updatedAt"`
	CancelReason string      `json:"cancelReason,omitempty"`
	CancelSource string      `json:"cancelSource,omitempty"`
	BudgetJSON   string      `json:"budgetJson,omitempty"`
}

// RunPatch 由 runtime 按需更新 Run 的非状态字段。
type RunPatch struct {
	HostRunID    *string     `json:"hostRunId,omitempty"`
	SessionID    *string     `json:"sessionId,omitempty"`
	ResultCard   *ResultCard `json:"resultCard,omitempty"`
	InputTokens  *int        `json:"inputTokens,omitempty"`
	OutputTokens *int        `json:"outputTokens,omitempty"`
	StartedAt    *string     `json:"startedAt,omitempty"`
	FinishedAt   *string     `json:"finishedAt,omitempty"`
	CancelReason *string     `json:"cancelReason,omitempty"`
	CancelSource *string     `json:"cancelSource,omitempty"`
	BudgetJSON   *string     `json:"budgetJson,omitempty"`
}

// ResultCard schema（bot_report_result 工具与结果卡消息共用）。
type ResultCard struct {
	Title          string   `json:"title"`
	Summary        string   `json:"summary"`
	Verdict        string   `json:"verdict,omitempty"` // pass | fail | info
	Metrics        []string `json:"metrics,omitempty"` // 形如 "p99=39ms"
	Artifacts      []string `json:"artifacts,omitempty"`
	Checks         []string `json:"checks,omitempty"`
	Risks          []string `json:"risks,omitempty"`
	ReportMarkdown string   `json:"report_markdown,omitempty"` // 完整清洗后的 Markdown 报告（自定义 JSON 同时输出 camelCase）
	RunID          string   `json:"run_id,omitempty"`          // 关联 runId（自定义 JSON 同时输出 run_id/runId）
}

type RunInput struct {
	ID          string `json:"id"`
	RunID       string `json:"runId,omitempty"`
	SessionID   string `json:"sessionId"`
	SubjectKey  string `json:"subjectKey"`
	UserID      string `json:"userId"`
	Kind        string `json:"kind"` // steer | supplement | resume
	Text        string `json:"text"`
	Disposition string `json:"disposition"`
	State       string `json:"state"` // queued | consumed | cancelled
	CreatedAt   string `json:"createdAt"`
	ConsumedAt  string `json:"consumedAt,omitempty"`
}

type Subject struct {
	Key          string   `json:"key"`
	Kind         string   `json:"kind"` // bot | claude_session | agent | workflow
	Species      string   `json:"species"`
	Name         string   `json:"name"`
	Role         string   `json:"role"`
	Host         string   `json:"host"`
	Color        string   `json:"color"`
	State        string   `json:"state"` // 7 states
	Bubble       string   `json:"bubble"`
	Progress     *float64 `json:"progress"`
	Steer        bool     `json:"steer"`
	Supplement   bool     `json:"supplement"`
	SessionID    string   `json:"sessionId"`
	RunID        string   `json:"runId,omitempty"`
	TemplateHash string   `json:"templateHash,omitempty"`
	UpdatedSeq   int64    `json:"updatedSeq"`
	UpdatedAt    string   `json:"updatedAt"`
}

// SubjectObservation 是 4 类 SubjectAdapter 产出的统一观测，供 botdesk reducer 折叠。
type SubjectObservation struct {
	Key        string   `json:"key"`
	Kind       string   `json:"kind"`
	Species    string   `json:"species"`
	Name       string   `json:"name"`
	Role       string   `json:"role"`
	Host       string   `json:"host"`
	Color      string   `json:"color"`
	SessionID  string   `json:"sessionId,omitempty"`
	RunID      string   `json:"runId,omitempty"`
	Busy       bool     `json:"busy"`
	Steer      bool     `json:"steer"`
	Supplement bool     `json:"supplement"`
	Progress   *float64 `json:"progress"`
	RawStatus  string   `json:"rawStatus,omitempty"` // 引擎原生状态（如 task/workflow 状态）
	LastText   string   `json:"lastText,omitempty"`
}

type SubjectDetail struct {
	Subject      Subject         `json:"subject"`
	RecentRuns   []Run           `json:"recentRuns"`
	OpenItems    []BotItem       `json:"openItems"`
	RecentEvents []Event         `json:"recentEvents"`
	Capabilities map[string]bool `json:"capabilities"` // steer / supplement / cancel / attach
}

// WidgetType 7 类组件：memo | pomodoro | review | kanban | calendar | pulse | dispatch。
type LayoutWidget struct {
	ID        string         `json:"id"`
	Type      string         `json:"type"`
	X         float64        `json:"x"`
	Y         float64        `json:"y"`
	W         float64        `json:"w"`
	H         float64        `json:"h"`
	Collapsed bool           `json:"collapsed"`
	Props     map[string]any `json:"props,omitempty"`
	UpdatedAt string         `json:"updatedAt"`
}

type LayoutDoc struct {
	Profile        string         `json:"profile"` // desktop | mobile
	Widgets        []LayoutWidget `json:"widgets"`
	CollapsedOrder []string       `json:"collapsedOrder,omitempty"`
}

type FocusState struct {
	Active    bool   `json:"active"`
	Until     string `json:"until,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type Wakeup struct {
	ID         string `json:"id"`
	UserID     string `json:"userId"`
	SubjectKey string `json:"subjectKey,omitempty"`
	Title      string `json:"title"`
	DueAt      string `json:"dueAt"`
	Kind       string `json:"kind"` // reminder | snooze_wakeup | retry
	RefID      string `json:"refId,omitempty"`
	State      string `json:"state"` // pending | done | cancelled
	CreatedAt  string `json:"createdAt"`
	DoneAt     string `json:"doneAt,omitempty"`
}

type ChatReceipt struct {
	ID          string `json:"id"`
	Action      string `json:"action"`
	Disposition string `json:"disposition"` // steered | supplement_queued | started_new_turn | ...
	Message     string `json:"message"`
	SubjectKey  string `json:"subjectKey,omitempty"`
	ItemID      string `json:"itemId,omitempty"`
	RunID       string `json:"runId,omitempty"`
}

// ChatMessage 落库时除 Items 外的字段持久化；读取时按 ItemIDs 实时水合 Items。
type ChatMessage struct {
	ID          string           `json:"id"`
	UserID      string           `json:"userId"`
	Role        string           `json:"role"` // user | assistant | system
	Kind        string           `json:"kind"` // text | decision | review_batch | receipt | result_card | p0_alert | system
	Text        string           `json:"text,omitempty"`
	Title       string           `json:"title,omitempty"`
	Body        string           `json:"body,omitempty"`
	ItemIDs     []string         `json:"itemIds,omitempty"`
	Items       []BotItem        `json:"items,omitempty"`
	Options     []Option         `json:"options,omitempty"`
	SourceName  string           `json:"sourceName,omitempty"`
	SubjectKey  string           `json:"subjectKey,omitempty"`
	Risk        string           `json:"risk,omitempty"` // reversible | irreversible
	Results     []ActionResult   `json:"results,omitempty"`
	Receipts    []ChatReceipt    `json:"receipts,omitempty"`
	ResultCard  *ResultCard      `json:"resultCard,omitempty"`
	Attachments []ChatAttachment `json:"attachments,omitempty"`
	Seq         int64            `json:"seq"`
	CreatedAt   string           `json:"createdAt"`
}

type Event struct {
	Seq       int64          `json:"seq"`
	UserID    string         `json:"userId"`
	Type      string         `json:"type"`
	EntityID  string         `json:"entityId,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
	CreatedAt string         `json:"createdAt"`
}

type BootstrapData struct {
	ServerTime    string        `json:"serverTime"`
	Subjects      []Subject     `json:"subjects"`
	Items         []BotItem     `json:"items"`
	Runs          []Run         `json:"runs"`
	Layout        LayoutDoc     `json:"layout"`
	LayoutVersion int64         `json:"layoutVersion"`
	Focus         FocusState    `json:"focus"`
	Wakeups       []Wakeup      `json:"wakeups"`
	Messages      []ChatMessage `json:"messages"`
	// MessagesHasMore 为 true 表示 messages 之前还有更早的聊天记录（前端按 limit 懒加载时用）。
	MessagesHasMore bool `json:"messagesHasMore"`
}

// ── HTTP 请求/响应 DTO（botapi 与 webapp BFF / 前端共用） ──────────────────────

type DispatchRequest struct {
	SubjectKey    string   `json:"subjectKey,omitempty"`
	Species       string   `json:"species,omitempty"`
	Name          string   `json:"name,omitempty"`
	Role          string   `json:"role,omitempty"`
	Title         string   `json:"title"`
	Prompt        string   `json:"prompt"`
	ModelAlias    string   `json:"modelAlias,omitempty"`
	ModelExplicit bool     `json:"modelExplicit,omitempty"` // true 表示用户/调用方显式指定模型（区别于默认兜底值）
	Cwd           string   `json:"cwd,omitempty"`
	ToolProfile   string   `json:"toolProfile,omitempty"`
	AllowedTools  []string `json:"allowedTools,omitempty"`
	Irreversible  bool     `json:"irreversible,omitempty"`
	SubjectKind   string   `json:"subjectKind,omitempty"` // 默认 bot；claude_session 时 sessionId 指向既有会话
	SessionID     string   `json:"sessionId,omitempty"`

	// 角色执行配置扩展（camelCase 为主 JSON tag，UnmarshalJSON 同时接受 snake_case）。
	ExecutorType      string           `json:"executorType,omitempty"`      // claude_native | webapp_claude | oneshot_agent
	AgentName         string           `json:"agentName,omitempty"`         // 自定义 agent / 人设名
	MaxTurns          int              `json:"maxTurns,omitempty"`          // 单轮最大模型轮数，<=0 未单独指定（按执行器默认预算，默认上限 40 轮）
	MaxTokens         int              `json:"maxTokens,omitempty"`         // 单轮 run 级累计 token 预算，<=0 不限
	TimeoutSec        int              `json:"timeoutSec,omitempty"`        // 单次执行超时秒数
	SessionPolicy     string           `json:"sessionPolicy,omitempty"`     // reuse_role_session | fresh_session
	PermMode          string           `json:"permMode,omitempty"`          // default | dontAsk | bypass | acceptEdits | auto | plan
	OneShot           OneShotConfig    `json:"oneShot,omitempty"`           // 一次性执行配置（或布尔 true）
	Budget            *budget.Contract `json:"budget,omitempty"`            // 三态预算契约（优先级高于平铺字段）
	MaxTurnsUnlimited bool             `json:"maxTurnsUnlimited,omitempty"` // 显式无限轮数便捷键（仅 maxTurns==0 时生效）
	// TurnBudgetOnly 标记本请求的预算/会话策略只作用于当次回合：不写回 bot_role_meta 的 MaxTurns/MaxTokens/
	// SessionPolicy/ModelAlias，也不下发到会话 /ensure 默认预算；仅 SessionPolicy=="fresh_session" 才新开 session。
	TurnBudgetOnly bool `json:"turnBudgetOnly,omitempty"`
}

type ActionRequest struct {
	ActionID      string           `json:"actionId"` // 幂等键（必填，客户端生成 UUID）
	Kind          string           `json:"kind"`     // approve_item | approve_batch | reject_item | answer_option | answer_text | snooze_item | snooze_batch | supersede_item | dispatch | nudge | set_focus
	ItemID        string           `json:"itemId,omitempty"`
	ItemIDs       []string         `json:"itemIds,omitempty"`
	OptionID      string           `json:"optionId,omitempty"`
	Mode          string           `json:"mode,omitempty"` // nudge: steer | supplement | auto
	Text          string           `json:"text,omitempty"`
	SubjectKey    string           `json:"subjectKey,omitempty"`
	UntilMinutes  int              `json:"untilMinutes,omitempty"`
	SnoozeMinutes int              `json:"snoozeMinutes,omitempty"`
	FocusMinutes  int              `json:"focusMinutes,omitempty"`
	FocusActive   *bool            `json:"focusActive,omitempty"`
	Dispatch      *DispatchRequest `json:"dispatch,omitempty"`
	ConfirmToken  string           `json:"confirmToken,omitempty"`
	Version       *int64           `json:"version,omitempty"` // 可选 CAS 期望版本（item 乐观锁）
}

type ActionResult struct {
	ItemID  string `json:"itemId,omitempty"`
	OK      bool   `json:"ok"`
	Version int64  `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
	Code    string `json:"code,omitempty"` // version_conflict | irreversible_requires_confirm | invalid_state | not_found
}

type ActionResponse struct {
	OK              bool           `json:"ok"`
	RequiresConfirm bool           `json:"requiresConfirm,omitempty"`
	ConfirmToken    string         `json:"confirmToken,omitempty"`
	Summary         string         `json:"summary,omitempty"`
	ExpiresAt       string         `json:"expiresAt,omitempty"`
	Items           []BotItem      `json:"items,omitempty"`
	Results         []ActionResult `json:"results,omitempty"`
	Receipts        []ChatReceipt  `json:"receipts,omitempty"`
	Message         string         `json:"message,omitempty"`
	Seq             int64          `json:"seq"`
}

type ChatRequest struct {
	Text        string           `json:"text"`
	ContextKeys []string         `json:"contextKeys,omitempty"` // @ 关联的 subject keys
	MessageID   string           `json:"messageId,omitempty"`   // 客户端幂等 id（可选）
	Async       bool             `json:"async,omitempty"`       // true 时立即 202 异步受理 Super Bot 轮
	Attachments []ChatAttachment `json:"attachments,omitempty"` // Super Bot 本轮携带的附件引用（图片/视频/PDF/文件）
}

type ChatResponse struct {
	OK          bool          `json:"ok"`
	UserMessage *ChatMessage  `json:"userMessage,omitempty"`
	Reply       *ChatMessage  `json:"reply,omitempty"`
	Items       []BotItem     `json:"items,omitempty"`
	Receipts    []ChatReceipt `json:"receipts,omitempty"`
	FastPath    string        `json:"fastPath,omitempty"` // 命中的 0-token 命令名；空 = 交给 Super Bot LLM
	Seq         int64         `json:"seq"`
}

type NudgeRequest struct {
	Text string `json:"text"`
	Mode string `json:"mode,omitempty"` // steer（默认）| supplement | auto
}

type LayoutPutRequest struct {
	BaseVersion int64     `json:"baseVersion"`
	Doc         LayoutDoc `json:"doc"`
}

type LayoutPutResponse struct {
	Version int64     `json:"version"`
	Doc     LayoutDoc `json:"doc"`
	Merged  bool      `json:"merged"`
}

type ErrorResponse struct {
	Error          string     `json:"error"`
	Code           string     `json:"code,omitempty"`
	CurrentVersion int64      `json:"currentVersion,omitempty"`
	Layout         *LayoutDoc `json:"layout,omitempty"`
}
