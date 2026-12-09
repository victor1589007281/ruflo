package edg

import (
	"sort"

	"github.com/anthropic/claude-go/pkg/types"
)

// RunState 是一张图在一次 run 内的执行状态。
//
// 生命周期严格等于单次 run: run 结束、图被清空、或发生一次 abstain 之后,
// 整份状态丢弃。刻意不做跨 run 持久化 —— 图描述的是"当下的世界", 世界变了
// 之后旧回执就不再是证据。
type RunState struct {
	Graph *Graph
	// Done 记录已执行完成的节点 id。它只回答"执行过"，成功必须看 Succeeded。
	// 保留这个字段是为了兼容既有调用方与调试输出；资格判定绝不单独使用它。
	Done map[string]bool
	// Succeeded 只记录工具成功且执行后守卫成立的节点。后继的前驱判定以此为准。
	Succeeded map[string]bool
	// Failed 记录失败节点及结构化原因。任何失败都会中止整图，不允许后继带错继续。
	Failed map[string]string
	// Receipts 保存每个已执行节点的公开回执, 供后继守卫读取。
	Receipts map[string]*types.ToolReceipt
	// Armed 表示模型已经用一次真实工具调用匹配上了图里的首个动作。
	// 在此之前快速链不得抢跑 —— 否则模型还没"确认"计划, 引擎就先执行了。
	Armed bool
	// Substitutions 记录本次 run 内被省掉的模型请求数, 用于上限保护。
	Substitutions int
	// TerminalWritten 表示终止写已经执行, 图已失效。
	TerminalWritten bool
	// GraphHash 是图的稳定摘要, 审计凭据用它把同一次提交的多步串起来。
	GraphHash string
	// ConsecutiveFailures 保留给旧状态解码；新状态机在第一次失败时即中止。
	ConsecutiveFailures int
	// RunID 是本 run 的审计关联键。非团队路径没有 trace.RunID，由引擎补一个本地 ID。
	RunID string
	// Aborted / AbortReason 让中止成为显式状态，而不是"图恰好不见了"。
	Aborted     bool
	AbortReason string
}

// MaxFastSteps 是一次快速链最多连续执行的节点数。超出的部分回到模型 ——
// 链越长, 一个错误前提被放大得越远。
const MaxFastSteps = 4

// MaxSubstitutionsPerRun 是单次 run 允许省掉的模型请求上限。
const MaxSubstitutionsPerRun = 40

// MaxConsecutiveFailures 已废弃：失败节点不是可重试的独立步骤，继续推进会把
// 错误前提放大。保留常量仅为源码兼容，执行器在第一次失败时中止整图。
const MaxConsecutiveFailures = 1

// MaxPlanSubmissionsPerRun 限制模型反复交图/被拒的重试风暴。plan_next 本身
// 也来自一次模型响应，不能为了省请求而不限次数地增加规划请求。
const MaxPlanSubmissionsPerRun = 8

// NewRunState 用一张已通过校验的图初始化状态。
func NewRunState(g *Graph) *RunState {
	return &RunState{
		Graph:     g,
		Done:      make(map[string]bool),
		Succeeded: make(map[string]bool),
		Failed:    make(map[string]string),
		Receipts:  make(map[string]*types.ToolReceipt),
	}
}

// Node 按 id 取节点。
func (s *RunState) Node(id string) *Node {
	if s == nil || s.Graph == nil {
		return nil
	}
	for i := range s.Graph.Nodes {
		if s.Graph.Nodes[i].ID == id {
			return &s.Graph.Nodes[i]
		}
	}
	return nil
}

// Active 报告图是否还可继续复用。
func (s *RunState) Active() bool {
	return s != nil && s.Graph != nil && !s.TerminalWritten && !s.Aborted && len(s.Done) < len(s.Graph.Nodes)
}

// Clear 丢弃整张图 (abstain / run 结束)。
func (s *RunState) Clear() {
	if s == nil {
		return
	}
	s.Graph = nil
	s.Done = nil
	s.Succeeded = nil
	s.Failed = nil
	s.Receipts = nil
	s.Armed = false
	s.TerminalWritten = false
}

// MarkDone 是旧测试/调用方的成功记账入口。新执行路径必须使用 MarkResult，
// 否则无法表达"执行过但失败"这个关键区别。
func (s *RunState) MarkDone(id string, r *types.ToolReceipt) {
	s.MarkResult(id, r, true)
}

// MarkResult 记录节点执行结果。success 由工具回执与执行后守卫共同决定；
// 调用方必须先算 SelfGuardsPassed，再传 selfGuardsOK。
func (s *RunState) MarkResult(id string, r *types.ToolReceipt, selfGuardsOK bool) (bool, string) {
	if s == nil {
		return false, "状态不存在"
	}
	if s.Done == nil {
		s.Done = make(map[string]bool)
	}
	if s.Succeeded == nil {
		s.Succeeded = make(map[string]bool)
	}
	if s.Failed == nil {
		s.Failed = make(map[string]string)
	}
	if s.Receipts == nil {
		s.Receipts = make(map[string]*types.ToolReceipt)
	}
	s.Done[id] = true
	s.Receipts[id] = r
	if r == nil {
		s.Failed[id] = "missing_receipt"
		return false, "missing_receipt"
	}
	if r.IsError {
		s.Failed[id] = "tool_error"
		return false, "tool_error"
	}
	if !selfGuardsOK {
		s.Failed[id] = "self_guard_failed"
		return false, "self_guard_failed"
	}
	s.Succeeded[id] = true
	return true, ""
}

// PendingIDs 返回尚未执行的节点，供可见中止说明与审计使用。
func (s *RunState) PendingIDs() []string {
	if s == nil || s.Graph == nil {
		return nil
	}
	out := make([]string, 0, len(s.Graph.Nodes)-len(s.Done))
	for _, n := range s.Graph.Nodes {
		if !s.Done[n.ID] {
			out = append(out, n.ID)
		}
	}
	sort.Strings(out)
	return out
}
