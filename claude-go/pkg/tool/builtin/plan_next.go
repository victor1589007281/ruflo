// plan_next.go 声明可执行决策图 (EDG) 的规划入口工具。
//
// 这个工具**不会**被真正执行: engine 在 RunTools 看到 plan_next 的 tool_use 时
// 就地拦截, 校验图并接管后续的确定性执行。它注册进注册表只有一个目的 ——
// 让模型在 tools 里看见它, 从而知道可以交一张图上来。
package builtin

import (
	"context"
	"encoding/json"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// PlanNextToolName 是决策图规划工具名。
const PlanNextToolName = "plan_next"

// PlanNextTool 是决策图的声明式入口 (stub)。
type PlanNextTool struct{}

// NewPlanNextTool 构造 plan_next 工具实例。
func NewPlanNextTool() *PlanNextTool { return &PlanNextTool{} }

// Name 返回工具名。
func (t *PlanNextTool) Name() string { return PlanNextToolName }

// Description 说明图的形态与硬约束。文案刻意短: 约束在 validate 里强制执行,
// 描述只负责让模型知道"什么时候值得交图、字段长什么样"。
func (t *PlanNextTool) Description() string {
	return `提交一张有界可执行决策图, 把参数已完全确定的连续步骤交给引擎推进, 省掉中间每一轮的模型往返。
适用于你已经能确定后续若干步的参数、且这些步骤只读或最多一次结构化写入的场景。典型: 清点目录→读关键文件→写结论; git status→git diff→写说明。中间节点必须是只读命令(构建/测试/安装这类会写盘的动作不能进图)。

每个节点是 {id, action, literal_args, predecessors, guards}:
- action: 工具名。只允许当前只读工具 (Bash/Read/Glob/Grep 等) 与最多一个终止写 (Write/StrReplace)。
- literal_args: 该工具的完整参数对象。必须是字面量 —— 不能引用上一步输出 (不要 ${...}/{{...}}/$last)。
- predecessors: 必须先完成的节点 id 数组。
- guards: 可选谓词, 只能读自己或直接前驱的回执:
  {"type":"return_code","node":"a","equals":0}
  {"type":"stdout_contains","node":"a","contains":"ok"}
  {"type":"stdout_equals","node":"a","value":"clean"}
  {"type":"stderr_empty","node":"a"}
  {"type":"file_exists","path":"dist/app.js"}

图的约束: 最多 8 个节点、恰好一个根、不能有汇合；普通分叉仅允许同一前驱 return_code 不同取值的互斥判定树。最多一个写节点且它必须是终点。提交后引擎按"前驱成功 + 守卫为真"推进；失败或中止会明确说明已完成与未执行节点。
可以在同一个 assistant 回合同时调用 plan_next 和首节点，少一次模型往返；首节点的 action 与参数必须与图中完全一致。只提交 plan_next 也可以，下一回合再调用首节点。
单动作或相互独立的只读调用请直接用工具/并行 tool_use，不要为交图而交图；下一步参数依赖上一步输出时也不要交图。每个 run 最多提交 8 次。`
}

// InputSchema 描述整张图。校验在 pkg/edg, 这里只做形状声明。
func (t *PlanNextTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"nodes": {
				"type": "array",
				"maxItems": 8,
				"items": {
					"type": "object",
					"properties": {
						"id": {"type": "string", "description": "节点唯一标识, 如 a/b/c"},
						"action": {"type": "string", "description": "工具名, 如 Bash / Read / Glob / Grep / Write / StrReplace"},
						"literal_args": {"type": "object", "description": "该工具的完整字面量参数"},
						"predecessors": {"type": "array", "items": {"type": "string"}},
						"guards": {
							"type": "array",
							"items": {
								"type": "object",
								"properties": {
									"type": {"type": "string", "enum": ["return_code", "stdout_contains", "stdout_equals", "stderr_empty", "file_exists"]},
									"node": {"type": "string"},
									"path": {"type": "string"},
									"equals": {"type": "integer"},
									"value": {"type": "string"},
									"contains": {"type": "string"}
								},
								"required": ["type"]
							}
						}
					},
					"required": ["id", "action", "literal_args"]
				}
			}
		},
		"required": ["nodes"]
	}`)
}

// IsReadOnly 恒为 true: 提交计划本身不触碰任何东西。
func (t *PlanNextTool) IsReadOnly(_ json.RawMessage) bool { return true }

// IsConcurrencySafe 恒为 false: 图是 run 级状态, 不能并发提交。
func (t *PlanNextTool) IsConcurrencySafe(_ json.RawMessage) bool { return false }

// CheckPermissions 返回 nil: 真正有副作用的动作在执行时仍走各自工具的权限检查。
func (t *PlanNextTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

// Call 永远不该被走到。走到这里意味着 engine 的拦截没有装配 (例如某个调用方
// 绕过 RunTools 直接执行工具), 此时明确报错比"静默返回成功但什么也没发生"好。
func (t *PlanNextTool) Call(_ context.Context, _ json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	return &tool.ToolResult{
		Content: "plan_next 由引擎接管执行, 不应直接调用。若你看到这条消息, 说明当前运行环境未启用决策图。",
		IsError: true,
	}, nil
}
