// Package edg 实现可执行决策图 (Executable Decision Graph) 的校验、
// 资格求值与终止写约束。
//
// 包内不做任何工具执行 —— 执行仍走 pkg/tool 的原生 RunToolUse 路径, 这样
// 权限 / hook / 超时 / 结果截断全部沿用既有语义。edg 只回答两个问题:
//  1. 这张图合法吗 (引用只读直接前驱、无环、只读阶段在写阶段之前、写可回滚);
//  2. 现在哪个节点可以确定性地执行 (前驱完成 + 守卫为真 + 唯一候选)。
package edg

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Config 是 engine.edg 段的运行期形态。
//
// 只有两个字段: 总开关与角色范围。随机抽样被刻意删除 —— 灰度靠角色逐个
// 放开, 出问题关总开关; 随机抽样还会让"这个会话为什么没开"不可解释。
type Config struct {
	Enabled bool     `json:"enabled"`
	Roles   []string `json:"roles,omitempty"`
}

// ForRole 判断某个角色是否开启。roles 为空 = 全部角色。
func (c Config) ForRole(role string) bool {
	if !c.Enabled {
		return false
	}
	if len(c.Roles) == 0 {
		return true
	}
	for _, r := range c.Roles {
		if strings.EqualFold(strings.TrimSpace(r), strings.TrimSpace(role)) {
			return true
		}
	}
	return false
}

// Graph 是一张有界无环图。nodes 上限 8。
type Graph struct {
	Nodes []Node `json:"nodes"`
}

// Node 是四元组 (action, literal_args, predecessors, guards)。
type Node struct {
	ID           string          `json:"id"`
	Action       string          `json:"action"`
	LiteralArgs  json.RawMessage `json:"literal_args"`
	Predecessors []string        `json:"predecessors,omitempty"`
	Guards       []Guard         `json:"guards,omitempty"`
}

// Guard 只读公开回执的谓词。
//
//	Node:   被读回执的节点 id。省略时表示"读本节点自己的回执"(执行后判定)。
//	Path:   file_exists 的路径 (相对工作区)。
//	Equals: return_code 的目标值。
//	Value:  stdout_equals 的目标值。
//	Contains: stdout_contains 的子串。
type Guard struct {
	Type     string `json:"type"`
	Node     string `json:"node,omitempty"`
	Path     string `json:"path,omitempty"`
	Equals   *int   `json:"equals,omitempty"`
	Value    string `json:"value,omitempty"`
	Contains string `json:"contains,omitempty"`
}

// Guard 类型词汇表。刻意只保留可确定性求值的五种 —— "代码是正确的"这类
// 语义判断不可表达, 否则守卫就退化成又一次模型调用。
const (
	GuardReturnCode     = "return_code"
	GuardStdoutContains = "stdout_contains"
	GuardStdoutEquals   = "stdout_equals"
	GuardStderrEmpty    = "stderr_empty"
	GuardFileExists     = "file_exists"
)

// ParseGraph 解析 plan_next 的入参。允许直接传 {"nodes":[...]}。
func ParseGraph(raw json.RawMessage) (*Graph, error) {
	var g Graph
	if err := json.Unmarshal(raw, &g); err != nil || len(g.Nodes) == 0 {
		// 兼容模型把节点头直接当数组传的形态: {"nodes":[...]} 是契约, 但顶层
		// 数组是常见错误, 形状合法就接受, 不为一个括号浪费一次往返。
		var arr []Node
		if aerr := json.Unmarshal(raw, &arr); aerr == nil && len(arr) > 0 {
			g.Nodes = arr
		} else if err != nil {
			return nil, fmt.Errorf("图解析失败: %w", err)
		}
	}
	if len(g.Nodes) == 0 {
		return nil, fmt.Errorf("图里没有节点")
	}
	return &g, nil
}
