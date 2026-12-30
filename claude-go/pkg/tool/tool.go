// Package tool 定义了工具系统的核心接口和注册表。
// 对应 TS 源码: review/claude/src/Tool.ts
//
// 设计思路:
// Claude Code 的工具系统基于 Tool<Input, Output> 泛型接口，
// 每个工具定义自己的 inputSchema (Zod)、call()、checkPermissions()、
// isConcurrencySafe() 等。Go 中无法完全复刻 TS 泛型 + Zod，
// 改用 interface + json.RawMessage 实现相同的运行时行为。
package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/types"
	"github.com/anthropic/claude-go/pkg/workstate"
)

// DelegateToolName 子代理分解工具名 (Path B)。
// 规划方 (主模型) 用它把工具密集/可并行的子任务拆给在快速执行模型上运行的
// 独立子代理执行。engine 与 agent 包都引用它 —— 放在 tool 包避免 agent↔engine 环。
const DelegateToolName = "delegate_task"

// delegationTools 委派工具集合: 其 tool_result 消费回合应回主模型综合,
// 不应路由到快速执行模型 (路由例外见 engine.isDelegationResultTurn)。
var delegationTools = map[string]bool{
	DelegateToolName: true,
	"Workflow":       true,
	"Agent":          true,
	"Task":           true, // Agent 的遗留别名
}

// IsDelegationTool 判定工具名是否属于子代理委派类。
func IsDelegationTool(name string) bool { return delegationTools[name] }

// GlobalPermissionChecker 全局权限与单工具 CheckPermissions 的合并入口；
// 由 pkg/permissions.Checker 实现。
type GlobalPermissionChecker interface {
	CheckGlobal(toolName string, input json.RawMessage, isReadOnly bool, toolPerm *types.PermissionResult) types.PermissionResult
	AddSessionAllowRule(toolName string)
}

// Tool 定义一个可被 LLM 调用的工具。
// 对应 TS: Tool.ts 中的 Tool<Input, Output, P> 类型。
//
// 每个工具实现此接口即可被注册到工具池中。
// queryLoop 通过 Name() 匹配 LLM 返回的 tool_use.name，
// 通过 Call() 执行工具，并将结果作为 tool_result 返回给 LLM。
type Tool interface {
	// Name 返回工具名称 (LLM 调用时使用此名称)
	Name() string

	// Description 返回工具描述 (用于系统提示词中)
	Description() string

	// InputSchema 返回 JSON Schema (用于 API tools 参数)
	InputSchema() json.RawMessage

	// Call 执行工具。input 是 LLM 生成的 JSON 输入，
	// 返回 ToolResult (文本结果 + 是否错误)。
	// 对应 TS: tool.call(toolInput, context)
	Call(ctx context.Context, input json.RawMessage, tctx *ToolContext) (*ToolResult, error)

	// IsConcurrencySafe 返回此工具对于给定输入是否可以并发执行。
	// 对应 TS: tool.isConcurrencySafe?.(parsedInput, context)
	// 只读操作 (如 FileRead, Glob, Grep) 通常是并发安全的，
	// 写入操作 (如 FileWrite, Bash) 必须串行执行。
	// 这是 toolOrchestration.ts 中 partitionToolCalls 的核心判断依据。
	IsConcurrencySafe(input json.RawMessage) bool

	// CheckPermissions 检查此工具在给定输入下是否需要权限确认。
	// 返回 nil 表示 "allow" (无需确认)。
	// 对应 TS: tool.checkPermissions?.(toolInput, context)
	CheckPermissions(input json.RawMessage, tctx *ToolContext) *types.PermissionResult

	// IsReadOnly 返回此工具在给定输入下是否是只读的 (用于权限分类)。
	// input 可为 nil（例如仅列出工具时）；实现方应对 nil 做保守默认。
	IsReadOnly(input json.RawMessage) bool
}

// AliasedTool 可选接口：定义工具别名。
// 对应 TS: Tool.ts 中的 aliases?: string[]
// 如果工具实现此接口，Registry.Get 也会通过别名匹配。
type AliasedTool interface {
	Aliases() []string
}

// ResultLimiter 是工具**可选实现**的结果字节上限声明（Moqi R-H9 的 MaxResultBytes）。
//
// # 为什么这个接口在 pkg/tool 而不是 pkg/harness
//
// 截断必须发生在**结果组装处**（RunToolUse），而 pkg/tool 不能 import pkg/harness
// （harness → tool，反向引用会成环）。契约元数据（SideEffect / NeedsConfirmation）
// 留在 harness 由业务层消费；只有"结果多大算太大"这一项必须在执行侧生效，因为
// 只有这里能看到原始结果。
//
// 两边靠**结构**对接而不是靠 import：harness.ToolMeta 与 ResultLimiter 声明了同名
// 同签名的方法 `MaxResultBytes() int`，一个实现了 harness.ToolMeta 的工具天然满足
// 本接口，不需要任何适配代码。改任一方的签名会在这里编译期炸掉（harness 的
// ToolMetaOf 与本文件的 ResultLimitOf 各有一处类型断言），不会静默失效。
//
// # 默认不截断
//
// 未实现本接口的工具得到 0（不截断），与改造前逐字节相同。这里**刻意**不设默认
// 上限：给所有存量工具加一次静默截断，上线后的表现是"某工具偶尔少半截输出"，
// 而工具本身一行没改 —— 那种缺陷极难归因。上限由声明者给定。
type ResultLimiter interface {
	// MaxResultBytes 返回结果字节上限；0 = 不截断。
	MaxResultBytes() int
}

// ResultLimitOf 返回工具的字节上限；未实现 ResultLimiter 或为 nil 时返回 0。
func ResultLimitOf(t Tool) int {
	if t == nil {
		return 0
	}
	if l, ok := t.(ResultLimiter); ok {
		return l.MaxResultBytes()
	}
	return 0
}

// ToolResult 工具执行结果。
// 对应 TS: Tool.ts 中的 ToolResult<T>。
type ToolResult struct {
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
	// Images 可选图像附件 (如 FileRead 读取图片文件)。非空时 RunToolUse 会在 tool_result
	// 块之后以 image 内容块追加到同一条 user 消息 (Anthropic 多模态格式), 供视觉模型直接查看。
	Images []types.MediaSource `json:"images,omitempty"`

	// Trust 是结果的信任标签 (H-F2)。约定值:
	//   - ""          — 未标记 (本地可信工具; 与改造前逐字节相同)
	//   - "untrusted" — 内容来自外部/不可信来源 (网页、搜索结果), 只能当数据,
	//                   不能当指令执行。
	// RunToolUse 会把它转写到 tool_result 内容块的**进程内**侧信道
	// (types.ContentBlock.Trust, json:"-"), 不进入上游请求体。
	Trust string
	// SourceURI 是结果的来源 URI (抓取 URL、搜索 query 等), 用于证据可追溯。
	// 同样只走进程内侧信道, 不进入请求体。
	SourceURI string

	// Receipt 是结构化公开回执 (EDG/CCS)。工具可自行填写精确事实 (如 Bash 的
	// 退出码与截断前 stdout/stderr); 留空时 RunToolUse 会按 Tool 名 + IsError +
	// 截断前内容构造一条通用回执。它只进 ContentBlock.Receipt (json:"-")，
	// 不改变返回给模型的文本。
	Receipt *types.ToolReceipt
}

// ToolCallObservation 是一次工具调用的实际执行观测。Duration 从 RunToolUse
// 入口到结果组装完成，包含权限检查与 hook；并发批次中每个调用单独计时，
// 不把整批 wall time 错算到每个工具头上。
type ToolCallObservation struct {
	ToolUseID string
	ToolName  string
	Input     json.RawMessage
	Output    string
	IsError   bool
	StartedAt time.Time
	Duration  time.Duration
}

// ToolSandbox 是工具侧可调用的统一沙箱执行窄接口（由 engine 侧适配 SandboxService 注入）。
// 与 SandboxService.Run 同语义：非零退出通常同时返回非 nil CommandResult 与 error。
type ToolSandbox interface {
	RunSandbox(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error)
}

// ToolContext 工具执行时的上下文环境。
// 对应 TS: Tool.ts 中的 ToolUseContext (简化版)。
// 包含当前工作目录、权限模式、消息历史等运行时信息。
type ToolContext struct {
	Cwd            string               `json:"cwd"`
	PermissionMode types.PermissionMode `json:"permissionMode"`
	AbortCh        <-chan struct{}      `json:"-"` // 对应 TS: abortController.signal
	Messages       []types.Message      `json:"messages,omitempty"`
	SessionID      string               `json:"sessionId,omitempty"` // 会话级状态工具 (plan mode) 用
	TurnID         string               `json:"turnId,omitempty"` // 当前 run/turn 标识（同轮工具守卫用）
	// OwnerID 是租户/用户身份 (Moqi R-H6)。工具若读写按 owner 隔离的数据
	// (记忆、会话、附件) 必须用它做命名空间，不能用请求体里的自报字段。
	//
	// 来源是 ctx (types.OwnerFromContext)，由 engine 在构造本结构时填入 —— 换句话说
	// 它是**鉴权结果**的透传，不是模型能影响的值。工具侧校验用
	// harness.CheckSameOwner，别自己写字符串比较：空 owner 归一会让裸比较把
	// "都是空" 判成 "隔离成立"。
	OwnerID            string        `json:"ownerId,omitempty"`
	PlanFileDir        string        `json:"planFileDir,omitempty"` // 计划文件目录: ExitPlanMode 将计划落盘, 实施阶段可读取
	MainLoopModel      string        `json:"mainLoopModel,omitempty"`
	ExecutionModel     string        `json:"executionModel,omitempty"` // 自动路由的快速执行模型 (Path B); 空=未配置
	AgentID            types.AgentID `json:"agentId,omitempty"`
	IsNonInteractive   bool          `json:"isNonInteractive"`
	Debug              bool          `json:"debug"`
	MaxToolResultChars int           `json:"maxToolResultChars,omitempty"`
	// WeakResultPostprocess 弱模型 tool_result 确定性后处理 (方案三 L3):
	// 单行截断 + 超行数保头尾, 在 compactToolResultContent 入口生效。
	WeakResultPostprocess bool `json:"weakResultPostprocess,omitempty"`
	// WeakEditGuard 写入前语法护栏 (方案三 L2): edit/write 拒写语法坏内容
	// 并回注错误 (SWE-agent ACI), 覆盖 .go/.py/.json。
	WeakEditGuard bool `json:"weakEditGuard,omitempty"`
	// Team / Role 池个性化身份 (13.7-P1): pool_search 排序按 (team, role, asset)
	// 的 Beta 后验加成。engine.Config.Team/Role 经 RunTools 透传到这里;
	// 空串 = 无身份 (个性化不表达, 恒 α·0)。
	Team string `json:"team,omitempty"`
	Role string `json:"role,omitempty"`
	// GlobalPerm 若非 nil，RunToolUse 会用其 CheckGlobal 合并全局策略与工具自带权限结果
	GlobalPerm GlobalPermissionChecker `json:"-"`
	// Confirmed 回答"这一次调用是否已被宿主确认"（Moqi R-H9 的 NeedsConfirmation）。
	//
	// 声明了 NeedsConfirmation()==true 的工具在没有确认时会被**拒绝执行**并返回
	// 错误 tool_result。nil = 没有确认能力，此时声明了 NeedsConfirmation 的工具
	// 一律被拒 —— 正是 fail-closed 想要的方向（"没有确认机制"不等于"默认批准"）。
	Confirmed ConfirmationChecker `json:"-"`
	// Interactor 远程交互审批/提问通道（Remote Control）；nil 时保持全部既有本地/非交互行为。
	Interactor Interactor `json:"-"`
	// Idempotency 是本 run 的结果去重闸（Moqi R-H9 的 IdempotencyKey）。
	//
	// 只有同时声明了 Idempotent()==true 的工具才会走它 —— 见 IdempotentTool 注释：
	// 按 IsReadOnly 自动推导会把"Read → Edit → Read"里的第二次 Read 变成陈旧内容。
	// nil = 不去重，与改造前逐字节相同。
	Idempotency *IdempotencyGate `json:"-"`
	// ObserveToolCall 可选的单次工具完成回调；只用于观测，不改变工具结果。
	// 并发执行时回调也可能并发，调用方需自行保证写入安全。
	ObserveToolCall func(ToolCallObservation) `json:"-"`

	// WriteClaim 本次运行对"我写过哪些文件"的占用 (H3-4)。非 nil 时, Write/Edit 等
	// 落盘工具在写之前先申请占用; 该路径已被另一个**仍然活着**的写者占用则拒写。
	//
	// 判等用指针身份, 所以**不能**由调用方现造一个: 每次新建 *WriteClaimant 会让每个
	// 写者都以为是独占的, 占用表也就永远不报冲突 —— "看起来装了护栏、实际全程 no-op"。
	// 取句柄的唯一正确姿势是 engine 在 run 开始时 BeginWriter 一次, 存活到 run 结束
	// (见 pkg/tool/writeclaim.go)。
	//
	// 为 nil 是**正常**情形: 主会话循环不登记写者 (生命周期是整个会话, 登记会把一次
	// 早年的写变成对后续所有子代理的长期封锁), 工具被单独调用时也没有引擎装配它。
	// nil 语义 = 未参与, 与改造前逐字节相同。
	WriteClaim *WriteClaimant `json:"-"`

	// BashMerge run 级 Bash 目标合并闸 (见 bashguard.go)。nil = 不启用,
	// 逐字节走改造前行为。由 RunIsolated 在 opts.MergeBashTargets 为真时
	// 每次运行建一个 —— 必须按 run 隔离: BashTool 是全局共享实例, 把账本挂在
	// 工具上会让并发的两个 run 互相把对方的目标算成"已访问"。
	BashMerge *BashMergeGuard `json:"-"`

	// Sandbox 可选的统一沙箱执行入口（灰度开启且装配方注入时非 nil）。
	// nil 时 Bash 等工具保持原有本地/默认执行路径，不序列化。
	Sandbox ToolSandbox `json:"-"`

	// WriteRoot 非空时, Write/Edit 只允许落在这个目录内 (含子目录)。
	//
	// 为什么需要: 调研角色只该产出当前工作目录里的 evidence.md, 但 --
	// permission-mode bypass 下 Write 对绝对路径照单全收。实测模型把
	// evidence.md 写成了 /home/victor/evidence.md —— 既污染宿主家目录, 又让
	// 并发跑的多个任务互相覆盖同一份文件。空串 = 不限制 (改造前行为)。
	WriteRoot string `json:"writeRoot,omitempty"`

	// ToolUseID 是本次调用的协议 tool_use.id（RunToolUse 按调用写入副本）。
	// Dynamic Workflow 的 task 帧用它把 task_notification 关联回工具调用。
	ToolUseID string `json:"-"`

	// StreamEmitter 可在工具执行期间发射额外流式事件（如 Dynamic Workflow 的
	// task_started / task_progress / task_notification）。nil = 无流式出口。
	StreamEmitter types.StreamEmitter `json:"-"`

	// ReadCache 是跨子代理共享的只读查询结果缓存 (Dynamic Workflow 运行级)。
	// nil = 关闭 (默认，行为不变)。
	ReadCache *ToolReadCache `json:"-"`

	// ToolHookRunner 给"工具内部再发起子工具调用"的工具 (如 PTC run_code) 用:
	// 子调用必须走同一条 RunToolUse 闸门链, 需要拿到本 run 的 pre/post hooks。
	// 与 RunTools 传入的 hookRunner 同源 (engine 在构造 ToolContext 时注入 e.HookRunner)。
	ToolHookRunner HookRunner `json:"-"`
	// ToolAllowed 给"工具内部再发起子工具调用"的工具用: 子调用除了走
	// RunToolUse 的权限/钩子链, 还必须遵守本 run 的 DisabledTools/AllowedTools
	// 治理边界 (与引擎 toolExposed/ToolGateHook 同源)。nil = 不额外限制。
	ToolAllowed func(name string) bool `json:"-"`

	// WorkingState 是本次 run 的单写者工作状态台账；由引擎在 WorkingState
	// 开关开启时创建并注入。nil = 未启用，working_state 工具会明确报错。
	WorkingState *workstate.Ledger `json:"-"`
}

// PathInPlanDir 判定展开后的绝对路径是否位于计划文件目录 (PlanFileDir) 内。
// 规划期 (PermissionModePlan) 的唯一可写例外就是计划文件目录 —— 模型可在此起草/
// 更新计划, 对齐 Claude 客户端 plan mode 只放行 plans 目录的语义; 其余路径一律拒写。
// 子路径判定用 filepath.Rel (仿 pkg/agent/team_workspace.go:106), 杜绝 `../` 逃逸。
// PlanFileDir 为空 (未配置) 时恒 false (无例外, 规划期全拒写)。
func (t *ToolContext) PathInPlanDir(path string) bool {
	if t == nil || strings.TrimSpace(t.PlanFileDir) == "" {
		return false
	}
	return pathWithinRoot(t.PlanFileDir, path)
}

// PathInWriteRoot 判定展开后的绝对路径是否位于本次运行的写入根内。
// WriteRoot 为空时恒 true (不限制); 非空时用 filepath.Rel 挡住 `../` 逃逸。
func (t *ToolContext) PathInWriteRoot(path string) bool {
	if t == nil || strings.TrimSpace(t.WriteRoot) == "" {
		return true
	}
	return pathWithinRoot(t.WriteRoot, path)
}

// pathWithinRoot 判断 target 是否等于 base 或位于其子目录 (两者都按绝对路径处理)。
// 与 orchestration.go 的三参 pathWithin 分开命名: 那个按 cwd 解析相对路径, 语义不同。
func pathWithinRoot(base, target string) bool {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// Registry 工具注册表，管理所有可用工具。
// 对应 TS: tools.ts 中的 getAllBaseTools() + assembleToolPool()。
//
// 注册表在查询循环开始时组装，包括：
//   - 内置工具 (FileRead, FileWrite, Bash 等)
//   - MCP 工具 (从外部 MCP 服务器发现的工具)
//   - Agent 工具 (Task/Agent)
type Registry struct {
	mu      sync.RWMutex
	tools   map[string]Tool
	aliases map[string]string // alias → primary name
	order   []string          // 保持注册顺序
	pool    *Pool             // 13.7-P0 池状态 (nil = 池化未开, 广告面=全量)
}

// NewRegistry 创建空的工具注册表
func NewRegistry() *Registry {
	return &Registry{
		tools:   make(map[string]Tool),
		aliases: make(map[string]string),
	}
}

// Register 注册一个工具。同名工具会被覆盖。
// 如果工具实现了 AliasedTool 接口，同时注册别名。
func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := t.Name()
	if _, exists := r.tools[name]; !exists {
		r.order = append(r.order, name)
	}
	r.tools[name] = t

	// 注册别名 (对应 TS: tool.aliases)
	if at, ok := t.(AliasedTool); ok {
		for _, alias := range at.Aliases() {
			r.aliases[alias] = name
		}
	}
}

// Get 根据名称或别名查找工具。
// 对应 TS: findToolByName(tools, name) + toolMatchesName()
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if t, ok := r.tools[name]; ok {
		return t, true
	}
	// 通过别名查找
	if primary, ok := r.aliases[name]; ok {
		t, ok := r.tools[primary]
		return t, ok
	}
	return nil, false
}

// All 返回所有已注册工具的有序列表。
func (r *Registry) All() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]Tool, 0, len(r.order))
	for _, name := range r.order {
		if t, ok := r.tools[name]; ok {
			result = append(result, t)
		}
	}
	return result
}

// APITools 返回用于 API 请求的工具定义列表。
// 对应 TS: queryLoop 中构造 tools 参数传给 API。
func (r *Registry) APITools() []types.APITool {
	tools := r.All()
	result := make([]types.APITool, len(tools))
	for i, t := range tools {
		result[i] = types.APITool{
			Name:        t.Name(),
			Description: t.Description(),
			InputSchema: t.InputSchema(),
		}
	}
	return result
}

// Names 返回所有工具名称列表
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, len(r.order))
	copy(names, r.order)
	return names
}

// Count 返回已注册工具数量
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.tools)
}

// Remove 移除一个工具
func (r *Registry) Remove(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, name)
	for i, n := range r.order {
		if n == name {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
}

// FindByName 查找工具，找不到时返回错误
func FindByName(tools []Tool, name string) (Tool, error) {
	for _, t := range tools {
		if t.Name() == name {
			return t, nil
		}
	}
	return nil, fmt.Errorf("工具 %q 未找到", name)
}
