package graph

// runner.go —— 节点执行接口 (design/01 §4.9 AgentRuntime 的本地化前身)。
//
// 引擎不 import pkg/agent (防循环依赖): 节点如何变成一次 LLM agent 执行
// (QueryEngine 隔离实例、prompt 占位替换、工具画像) 全部由注入的 NodeRunner
// 决定。引擎只负责调度/循环/重试/journal/hook 生命周期。

import (
	"context"
	"time"
)

// 节点状态 (design/01 §4.3)。skipped 表示未执行 (join 无满足入边 / hook deny)。
const (
	NodeStatusCompleted = "completed"
	NodeStatusFailed    = "failed"
	NodeStatusSkipped   = "skipped"
	// NodeStatusSuspended **唯一的非终态**: 节点跑过但没跑完, 等外部条件 (人工答复 /
	// 限流退避) 满足后继续。它不是 failed 也不是 skipped, 这个区分是刻意的:
	//   - 记成 failed ⇒ fail 条件边会误触发, 平台把"在等人"当成"出错了";
	//   - 记成 skipped ⇒ 下游的无条件入边**恒真**, 于是下游会拿着空产出照跑
	//     (skipped 前驱只让本边不满足, 而 skipped 不会阻止别的入边满足)。
	// 挂起节点**不进** dagRun.state, 于是它的下游永不就绪 —— 见 suspend.go 文件头。
	NodeStatusSuspended = "suspended"
)

// NodeInput 一次节点执行的输入。
type NodeInput struct {
	Objective string            // 整图目标 (RunOpts.Objective 透传)
	Params    map[string]string // 图参数 (RunOpts.Params 透传, runner 只读)
	// PrevOutputs 按节点 ID 的上游产出, 仅含直接前驱中 completed 的
	// (与入边条件是否满足无关, 见 engine.go 语义5)。
	PrevOutputs map[string]string
	Iteration   int    // 节点级 loop 轮次, 0 起 (design/01 §4.4)
	Feedback    string // loop 回灌 (Feedback 模板中 {prev_output} 已被引擎替换)

	// GroupIteration loop-group 组级轮次 (0 起), 仅组内成员节点非零。
	// 与 Iteration 分开是必须的: 成员节点自己也可能声明节点级 Loop, 那会覆写
	// Iteration —— 两个轮次挤一个字段会让 runner 分不清"第几轮组循环"。
	GroupIteration int
	// Shard 本次执行是 map 节点的一个分片时非 nil (§4.2)。
	// 分片内容如何进 prompt 由 runner 决定 (引擎不做占位替换)。
	Shard *ShardInput
	// Shards reduce 节点聚合的上游分片结果 (按 map 节点 + 分片序), 非 reduce 节点为空。
	Shards []ShardResult
	// NodeRef 本次执行在 journal/hook 里的**限定 ID** (顶层 = node.ID; map 分片 =
	// <map>#<i>; loop-group 组内 = <组>#it<轮次>/<成员>)。
	// 为什么不直接把它塞进 node.ID: 宿主有一堆按"阶段名"生效的既有逻辑 (产出校验、
	// 角色推断), 换成限定 ID 会静默改变那些判定; 但宿主又需要限定 ID 才能把自己的
	// 记录与 journal 对齐。故分两个字段: node.ID 是语义名, NodeRef 是归因名。
	NodeRef string

	// RunID 本次图运行的 RunID (引擎注入)。会话类 runner 用它展开 ephemeral id
	// (`run:{runId}`) 与写 journal 归因字段。
	RunID string

	// Emit 引擎注入的 journal 追加闭包: 为**当前正在执行的节点**追加一条事件
	// (node_id 已按层作用域限定, 如 map 分片 <map>#<i>)。
	// **nil 安全**: 直接构造 NodeInput 的调用方 (测试/离线执行) 可能不提供它,
	// runner 调用前必须判 `if in.Emit != nil`。
	Emit func(typ string, data map[string]any)

	// Revive 本次执行是**挂起后的续跑**时非 nil (见 suspend.go)。
	// nil = 首次执行。runner 靠它区分"第一次跑"与"上次挂起后又被叫起来" ——
	// 这个区分跨进程也成立 (Replay 会从 journal 重建它), 否则崩溃重启后
	// 一个等人工答复的节点会以为自己是第一次跑, 再问一遍同样的问题。
	Revive *Revival

	// Spawn 派生子图的入口 (§4.8)。**仅当节点声明了 NodeSpec.Spawn 时非 nil** ——
	// runner 应把它暴露给节点内 agent 的工具, 取代"自己造裸 QueryEngine"那条路
	// (那条路对编排层不可见: 无 NodeID、不进 Journal、不受预算)。
	Spawn Spawner

	// nested 引擎内部调度标记: 本次执行属于嵌套层叶子 (map 分片 / loop-group 组内),
	// 需要先取 run 级并发票。不导出 —— 它是调度细节, 不属于 runner 契约。
	nested bool
}

// Revival 一次挂起续跑的上下文 (NodeInput.Revive, 见 suspend.go)。
type Revival struct {
	// Reason 上次挂起的原因 (journal 那条 node.suspended 的 reason 原文)。
	Reason string
	// Count 本次运行内本节点已被唤醒的次数 (1 起)。
	// **跨运行不累积**: resume 是新一轮运行, 额度重新计 —— 与 BudgetManager
	// "重放时不重建台账"同一口径 (否则一个挂起过几次的图永远无法 resume)。
	Count int
	// FromJournal true = 本次续跑跨了进程 (挂起记录来自 Replay, 不是本次运行内的 revive)。
	FromJournal bool
	// Response 外部答复原文 (human 节点靠 RespondHuman 写入 journal; 空 = 尚无答复)。
	Response string
	// RespondedAt 答复时间 (unix milli, 0 = 无答复)。
	RespondedAt int64
	// Pending 上次挂起时持久化的等待元数据 (决策轮次/截止时间等, 见 PendingState)。
	// 跨运行 resume 时从 journal Replay 的 SuspendState.Pending 带出, 供 runner 判断
	// MaxDecisionRounds / DeadlineAt; 首次执行或旧 journal 无该数据时为 nil。
	Pending *PendingState
}

// PendingWait 节点执行期间向引擎上报的"挂起等待"元数据 (design §6/§8)。
// session runner 解析出决策请求后返回 Status=suspended + Pending; 引擎据此在
// node.suspended 上补 human=true/prompt 并写 human.requested, 让 PendingHuman 可见。
type PendingWait struct {
	Kind       string `json:"kind"`                  // decision|session_release
	Prompt     string `json:"prompt,omitempty"`      // 要问人/等待什么
	Round      int    `json:"round,omitempty"`       // 决策轮次 (跨运行累计)
	DeadlineAt int64  `json:"deadline_at,omitempty"` // 决策截止时间 (unix milli)
	RequestID  string `json:"request_id,omitempty"`  // 决策请求标识
}

// PendingState 落进 journal/Replay 的挂起等待元数据 (字段与 PendingWait 同步)。
// 必须持久化而不是只写事件 data: 跨运行 resume 时 runner 要从 Replay 读回 Round/
// DeadlineAt 判断决策是否超轮次/过期 (见 contract-notes 订正二)。
type PendingState struct {
	Kind       string `json:"kind"`                  // decision|session_release
	Prompt     string `json:"prompt,omitempty"`      // 要问人/等待什么
	Round      int    `json:"round,omitempty"`       // 决策轮次 (跨运行累计)
	DeadlineAt int64  `json:"deadline_at,omitempty"` // 决策截止时间 (unix milli)
	RequestID  string `json:"request_id,omitempty"`  // 决策请求标识
}

// ShardInput map 分片的输入 (design/01 §4.2)。
type ShardInput struct {
	NodeID string // 分片节点 ID: <map节点>#<序号>
	MapID  string // 所属 map 节点 ID
	Index  int    // 分片序号, 0 起
	Total  int    // 本次扇出的分片总数
	Value  string // 分片内容 (切分后的集合元素原文)
}

// ShardResult 一个 map 分片的执行结果 (进 map 节点的 NodeResult.Shards,
// 再经 NodeInput.Shards 供 reduce 聚合)。
type ShardResult struct {
	NodeID string  `json:"node_id"`
	MapID  string  `json:"map_id"`
	Index  int     `json:"index"`
	Input  string  `json:"input,omitempty"`
	Status string  `json:"status"`
	Output string  `json:"output,omitempty"`
	Score  float64 `json:"score,omitempty"`
	Err    string  `json:"err,omitempty"`
}

// NodeResult 节点执行结果。
type NodeResult struct {
	Status string  // "completed"|"failed"|"skipped"|"suspended"
	Output string  // 节点产出 (进 journal, 供下游 PrevOutputs / 条件求值)
	Score  float64 // gate 节点评分, 无则 0
	Err    string  // 失败/跳过/挂起原因

	// ReviveAfter 仅 Status==suspended 时被读: >0 = 请引擎在**本次运行内**等这么久
	// 再重新执行本节点 (in-run revive, 典型用途 = 限流后再等等); 0 = 跨运行挂起
	// (本次运行到此为止, 节点留在 suspended, resume 时续跑)。
	// 超过 SuspendSpec.MaxWaitSec 会被夹到上限并记 journal。
	ReviveAfter time.Duration

	// Tokens 本次执行消耗的 token (runner 可选回报, 供 BudgetManager 记账,
	// design/01 §4.10)。**0 表示"未回报"而非"没花"** —— 两者必须可区分, 否则
	// "用量回报尚未实现"会被当成"这次免费", 预算闸形同虚设。
	Tokens int64
	// TokensUnknown 本次执行的 token 用量**无法取得** (例如会话 Host.Run 的 Usage
	// 为 nil)。与 Tokens=0 的"未回报"不同: 这是明确的"未知", BudgetManager 据此
	// 记 tokens_unknown 而不是把它当作零扣减 (design §14 预算口径)。
	TokensUnknown bool

	// Pending 节点挂起时上报的等待元数据 (决策请求等, 见 PendingWait)。
	// Status==suspended 且节点声明了 Suspend 时由引擎写入 node.suspended/human.requested。
	Pending *PendingWait

	// Shards map 节点各分片结果 (引擎填, runner 不必理); 经 journal 往返以支持 resume。
	Shards []ShardResult
	// Expansion runner 请求追加进运行图的子图 (design/01 §4.2 动态展开)。
	// **仅当该节点声明了 NodeSpec.Expand 时被引擎接受**, 且要过深度/条数/总量
	// 三道闸与"约束只收窄"检查; 被拒绝不影响本节点自身的终态, 只记 journal + 日志。
	Expansion *Expansion
}

// Expansion 一次动态展开的载荷 (design/01 §4.2)。
// 节点 ID 会被引擎命名空间化为 <父节点>/<子节点ID> (防重名 + 归因),
// Edges 的 From/To 用**未命名空间化**的子节点 ID 或父节点 ID 书写。
type Expansion struct {
	Nodes []NodeSpec `json:"nodes"`
	Edges []EdgeSpec `json:"edges,omitempty"`
}

// NodeRunner 节点执行器接口。实现方须遵守 ctx 取消/超时
// (引擎已注入 trace NodeID 与 TimeoutSec 派生的 deadline)。
type NodeRunner interface {
	RunNode(ctx context.Context, node NodeSpec, in NodeInput) NodeResult
}
