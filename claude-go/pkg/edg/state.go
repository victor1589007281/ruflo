package edg

import (
	"fmt"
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
	// TerminalWritten 表示至少执行过一个写节点。它只是观测标记: 多写图在写之后
	// 仍可继续推进, 图的失效判据是"全部节点完成 / 中止", 不再是一次写。
	TerminalWritten bool
	// Writes 记录本图已执行的写及其 pre-image。整张图是一个事务: 全部节点成功
	// 才提交 (保留写入), 中止/替换/run 结束未完成则按逆序回滚。
	Writes []WriteRecord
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

// MaxFastSteps 是一次快速链最多连续执行的节点数。
//
// 与 MaxNodes 对齐: 写阶段是事务, 整张图必须在一次确定性推进里跑完才能提交;
// 若在半途因步数上限回到模型, 模型一旦不再按计划调用, run 结束就会回滚已执行
// 的写 —— 那不是错误, 但对"一次跑完的收尾动作"是反直觉的。上限仍由图节点数
// 兜住 (≤8), 不存在无限推进。
const MaxFastSteps = MaxNodes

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

// Active 报告图是否还可继续复用。写入不是失效条件 —— 写阶段之后可能还有写节点,
// 图只在"全部完成"或"中止"时结束。
func (s *RunState) Active() bool {
	return s != nil && s.Graph != nil && !s.Aborted && len(s.Done) < len(s.Graph.Nodes)
}

// Clear 丢弃整张图 (abstain / run 结束)。
//
// 调用方必须先用 CommitWrites 或 RollbackWrites 处理 Writes: Clear 只重置内存
// 状态, 不碰磁盘。这里是刻意的 —— 静默丢弃写记录会把"未提交的写"变成既不留痕
// 也不回滚的中间态。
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
	s.Writes = nil
}

// WriteRecord 是一次已执行的写及其写前现场。
type WriteRecord struct {
	NodeID string    `json:"node_id"`
	Path   string    `json:"path"`
	Pre    *PreImage `json:"pre_image,omitempty"`
}

// RecordWrite 在执行写之前登记, 这样工具失败留下的半成品也会被回滚覆盖。
func (s *RunState) RecordWrite(nodeID, path string, pre *PreImage) {
	if s == nil {
		return
	}
	s.Writes = append(s.Writes, WriteRecord{NodeID: nodeID, Path: path, Pre: pre})
}

// WriteCount 返回已登记的写数量 (用于审计与完成文案)。
func (s *RunState) WriteCount() int {
	if s == nil {
		return 0
	}
	return len(s.Writes)
}

// RollbackWrites 按逆序恢复所有写前现场。返回已恢复的路径与恢复失败的说明。
//
// 逆序是必需的: 同一路径被写两次时, 后一次写前的现场是前一次写的结果; 先恢复
// 它, 再恢复前一次, 才能回到最初状态。单个失败不阻断其余恢复 —— 能救多少救
// 多少, 但失败必须完整报出来, 不能假装回滚成功。
func (s *RunState) RollbackWrites() (restored []string, problems []string) {
	if s == nil {
		return nil, nil
	}
	for i := len(s.Writes) - 1; i >= 0; i-- {
		w := s.Writes[i]
		if err := RestorePreImage(w.Pre); err != nil {
			problems = append(problems, fmt.Sprintf("%s (%s): %v", w.Path, w.NodeID, err))
			continue
		}
		restored = append(restored, w.Path)
		cleanupPreImageBackup(w.Pre)
	}
	s.Writes = nil
	return restored, problems
}

// CommitWrites 让本次图的写入生效: 丢弃记录并删除临时备份。
func (s *RunState) CommitWrites() {
	if s == nil {
		return
	}
	for _, w := range s.Writes {
		cleanupPreImageBackup(w.Pre)
	}
	s.Writes = nil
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
