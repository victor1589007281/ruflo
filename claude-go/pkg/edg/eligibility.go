package edg

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/anthropic/claude-go/pkg/types"
)

// Eligible 返回当前所有可执行节点。
//
// 调用方必须要求**恰好一个**: 0 个 = 没有可确定性执行的动作, 多个 = 图本身
// 有歧义。两种情形都只能 abstain (清图、回到模型), 引擎不得替模型挑一个。
//
// 自指守卫 (Guard.Node == "" 或等于本节点) 在这里被跳过: 它读的是本节点
// 执行之后才存在的回执, 属于"执行后断言", 由 SelfGuardsPassed 判定。
func Eligible(s *RunState, cwd string) []*Node {
	if s == nil || s.Graph == nil || s.Aborted {
		return nil
	}
	var out []*Node
	for i := range s.Graph.Nodes {
		n := &s.Graph.Nodes[i]
		if s.Done[n.ID] {
			continue
		}
		if !predecessorsSucceeded(s, n) {
			continue
		}
		if !guardsPass(s, n, cwd) {
			continue
		}
		out = append(out, n)
	}
	return out
}

func predecessorsSucceeded(s *RunState, n *Node) bool {
	for _, p := range n.Predecessors {
		if !s.Succeeded[p] {
			return false
		}
	}
	return true
}

func guardsPass(s *RunState, n *Node, cwd string) bool {
	for _, g := range n.Guards {
		ref := g.Node
		if ref == "" || ref == n.ID {
			continue // 执行后断言, 见 Eligible 注释
		}
		if !guardHolds(g, s.Receipts[ref], cwd) {
			return false
		}
	}
	return true
}

// SelfGuardsPassed 判定节点自身的执行后断言。返回 false 表示这个节点虽然
// 执行了, 但它声称的前提不成立 —— 链必须停在这里, 交回模型。
func SelfGuardsPassed(n *Node, r *types.ToolReceipt, cwd string) bool {
	for _, g := range n.Guards {
		ref := g.Node
		if ref != "" && ref != n.ID {
			continue
		}
		if !guardHolds(g, r, cwd) {
			return false
		}
	}
	return true
}

func guardHolds(g Guard, r *types.ToolReceipt, cwd string) bool {
	switch g.Type {
	case GuardReturnCode:
		if g.Equals == nil || r == nil {
			return false
		}
		// Write/Read/Grep 这类结构化工具没有进程退出码。它们的成功由 IsError
		// 表达, 因此 return_code=0 等价于"调用成功"; 其它取值不可能成立。
		// 不这样处理, 模型给写节点补一个 return_code 守卫就会让后继永远不可执行,
		// 表现为难以理解的 no_unique_candidate。
		if r.ExitCode == nil {
			return !r.IsError && *g.Equals == 0
		}
		return *r.ExitCode == *g.Equals
	case GuardStdoutContains:
		if r == nil || g.Contains == "" {
			return false
		}
		return strings.Contains(r.Stdout, g.Contains)
	case GuardStdoutEquals:
		if r == nil {
			return false
		}
		// 两侧都裁掉尾部换行: 命令输出几乎总带 "\n", 要求模型在 JSON 里写出
		// 这个换行只会制造无意义的失败。
		return strings.TrimRight(r.Stdout, "\r\n") == strings.TrimRight(g.Value, "\r\n")
	case GuardStderrEmpty:
		if r == nil {
			return false
		}
		return strings.TrimSpace(r.Stderr) == ""
	case GuardFileExists:
		if r != nil {
			for _, f := range r.Files {
				if samePath(f.Path, g.Path, cwd) {
					return f.Exists
				}
			}
		}
		p := g.Path
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		_, err := os.Stat(p)
		return err == nil
	}
	return false
}

func samePath(a, b, cwd string) bool {
	norm := func(p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		return filepath.Clean(p)
	}
	return norm(a) == norm(b)
}
