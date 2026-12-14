package edg

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/anthropic/claude-go/pkg/tool"
)

// MaxNodes 与设计文档一致: 超过 8 步的"规划"本来就不可信, 复用收益也覆盖
// 不了创作成本。
const MaxNodes = 8

// ValidationErrorKind 是拒收原因的可判别分类。
//
// 为什么需要分类而不是只拼字符串: 提交侧要把"工具没注册 (档位/白名单装错)"
// 与"参数不是只读"分开给出修复提示 —— 两者对模型和装配方是完全不同的动作。
// 错误文案保持不变, 只是给调用方一个 errors.As 的抓手。
type ValidationErrorKind string

const (
	ValidationUnknownTool     ValidationErrorKind = "unknown_tool"
	ValidationToolNotAllowed  ValidationErrorKind = "tool_not_allowed"
	ValidationToolNotReadOnly ValidationErrorKind = "tool_not_read_only"
)

// ValidationError 携带拒收分类与触发节点/动作, Error() 与原文案逐字一致。
type ValidationError struct {
	Kind   ValidationErrorKind
	NodeID string
	Action string
	msg    string
}

func (e *ValidationError) Error() string { return e.msg }

func validationError(kind ValidationErrorKind, nodeID, action, format string, args ...any) *ValidationError {
	return &ValidationError{Kind: kind, NodeID: nodeID, Action: action, msg: fmt.Sprintf(format, args...)}
}

// 结构化写工具名。只有这两个能进入写阶段; Bash 永远不是写通道。
const (
	WriteToolName      = "Write"
	StrReplaceToolName = "StrReplace"
)

// IsWriteAction 报告某个工具名是否属于被允许的终止写入口。
func IsWriteAction(name string) bool {
	return name == WriteToolName || name == StrReplaceToolName
}

// Validate 校验整张图。reg 用于确认工具存在且当前参数下是只读的 (写工具除外)。
//
// 任何一条不满足都整图拒收, 不做"部分节点可用"的降级 —— 一张被部分接受的图
// 会让模型以为自己的计划生效了, 而实际只跑了一半。
func Validate(g *Graph, reg *tool.Registry, cwd string) error {
	return ValidateWithPolicy(g, reg, cwd, nil)
}

// ValidateWithPolicy 在 Validate 之上增加会话级工具策略:
// allowed != nil 时, 每个节点的 action 都必须被它接受 (传 nil = 不额外限制)。
//
// 为什么策略要在这里、而不是留给执行时: 快速链发现 action 不可执行时只能
// 静默清图 (abstain), 模型收到的是"计划被受理"然后又看到什么都没发生 ——
// 它不会想到去改图。提交时拒收能把原因直接写进 tool_result。
func ValidateWithPolicy(g *Graph, reg *tool.Registry, cwd string, allowed func(string) bool) error {
	if g == nil || len(g.Nodes) == 0 {
		return fmt.Errorf("图里没有节点")
	}
	if len(g.Nodes) > MaxNodes {
		return fmt.Errorf("节点数 %d 超过上限 %d", len(g.Nodes), MaxNodes)
	}
	if reg == nil {
		return fmt.Errorf("工具注册表未就绪")
	}

	byID := make(map[string]*Node, len(g.Nodes))
	for i := range g.Nodes {
		n := &g.Nodes[i]
		n.ID = strings.TrimSpace(n.ID)
		if n.ID == "" {
			return fmt.Errorf("第 %d 个节点缺少 id", i+1)
		}
		if _, dup := byID[n.ID]; dup {
			return fmt.Errorf("节点 id 重复: %s", n.ID)
		}
		byID[n.ID] = n
	}

	// 1) 基本形状: 参数必须是 JSON 对象; 引用只能是 ${节点id.stdout|stderr|exit_code}。
	for i := range g.Nodes {
		n := &g.Nodes[i]
		if strings.TrimSpace(n.Action) == "" {
			return fmt.Errorf("节点 %s 缺少 action", n.ID)
		}
		args, err := literalObject(n.LiteralArgs)
		if err != nil {
			return fmt.Errorf("节点 %s: %w", n.ID, err)
		}
		n.LiteralArgs = args
		if _, err := checkRefSyntax(n.LiteralArgs); err != nil {
			return fmt.Errorf("节点 %s: %w", n.ID, err)
		}
	}

	// 2) 前驱必须存在, 且不能自指。
	for i := range g.Nodes {
		n := &g.Nodes[i]
		seen := map[string]bool{}
		for _, p := range n.Predecessors {
			if p == n.ID {
				return fmt.Errorf("节点 %s 不能把自己列为前驱", n.ID)
			}
			if _, ok := byID[p]; !ok {
				return fmt.Errorf("节点 %s 的前驱 %q 不存在", n.ID, p)
			}
			if seen[p] {
				return fmt.Errorf("节点 %s 的前驱 %q 重复", n.ID, p)
			}
			seen[p] = true
		}
	}

	// 2b) 运行时引用只能读直接前驱 —— 与守卫同一口径。读更远或读自己会让
	// "前驱成功 + 守卫为真"的推进条件不再足以证明回执存在。
	for i := range g.Nodes {
		n := &g.Nodes[i]
		refs, err := CollectRefs(n.LiteralArgs)
		if err != nil {
			return fmt.Errorf("节点 %s: %w", n.ID, err)
		}
		for _, r := range refs {
			if r.NodeID == n.ID {
				return fmt.Errorf("节点 %s 不能引用自己的输出", n.ID)
			}
			if _, ok := byID[r.NodeID]; !ok {
				return fmt.Errorf("节点 %s 的运行时引用指向不存在的节点 %q", n.ID, r.NodeID)
			}
			if !isPredecessor(n, r.NodeID) {
				return fmt.Errorf("节点 %s 的运行时引用只能读直接前驱, 不能读 %q", n.ID, r.NodeID)
			}
		}
	}

	// 3) 无环 (Kahn)。图必须有界, 复用逻辑不能自己转圈。
	if err := checkAcyclic(g, byID); err != nil {
		return err
	}

	// 3b) 图形状的可执行性在守卫/工具校验之后检查，先报告更具体的字段错误，
	// 避免"两个写节点"被笼统的多根错误遮住。

	// 4) 守卫: 类型合法、被读节点已完成关系可解释 (前驱或自身)。
	for i := range g.Nodes {
		n := &g.Nodes[i]
		for _, gd := range n.Guards {
			if err := validateGuard(n, gd, byID); err != nil {
				return err
			}
		}
	}

	// 5) 工具能力: 只读工具必须真的只读; 写工具可以出现在写阶段。
	//
	// 带运行时引用的节点用占位符做静态判定 (形状是否只读), 真实值在每次执行前
	// 由引擎用**解析后的参数**再判一次 —— 数据里可能带 shell 元字符, 提交时的
	// 模板只代表形状。
	for i := range g.Nodes {
		n := &g.Nodes[i]
		if allowed != nil && !allowed(n.Action) {
			return validationError(ValidationToolNotAllowed, n.ID, n.Action,
				"节点 %s 的工具 %q 不在本会话可用范围内", n.ID, n.Action)
		}
		t, ok := reg.Get(n.Action)
		if !ok {
			return validationError(ValidationUnknownTool, n.ID, n.Action,
				"节点 %s 引用了未知工具 %q", n.ID, n.Action)
		}
		staticArgs := SanitizeRefs(n.LiteralArgs)
		if IsWriteAction(n.Action) {
			if err := validateWriteNode(n, staticArgs, cwd); err != nil {
				return err
			}
			continue
		}
		if !t.IsReadOnly(staticArgs) {
			return validationError(ValidationToolNotReadOnly, n.ID, n.Action,
				"节点 %s 的工具 %q 在当前参数下不是只读的, 不能进入决策图。"+
					"图内中间节点只能用只读命令 (ls/cat/grep/find/head/tail/wc/stat/git status|log|diff|show, "+
					"以及 sort/uniq/cut/tr/awk/sed/jq 等数据处理命令与 python3 -c / node -e 的只读内联脚本; "+
					"可用管道和 > /dev/null); 写盘、子进程、网络请求或输出重定向会判非只读。"+
					"构建/测试/安装这类命令请逐步直接调用, 不要放进图里", n.ID, n.Action)
		}
	}

	// 6) 写之后的读取是允许的（写后验证）。
	//
	// 曾经的约束是"写之后只能是写"，理由是写改变了世界、读取前提不再成立。
	// 但整张图现在是事务：写之后的本节点读取仍在**同一事务内**，读失败/守卫
	// 不成立会中止整图并回滚已执行的写。因此写后读取不是"基于旧世界的猜测"，
	// 而是"提交前对新世界的校验"（Write → cat/jq/grep → 可选再写）。
	// 读节点仍必须通过只读判定：静态用占位符判形状，执行前用解析后的真实参数
	// 再判一次（见第 5 步与引擎的 edgResolveForExec）。
	//
	// 唯一保留的限制是写节点本身：它的后继可以是写或只读验证，路径仍由
	// validateWriteNode / CheckWritePath 限制在工作区内。

	// 7) 只接受执行器能确定性推进的形状：单根、无汇合；分叉必须是同一前驱
	// return_code 的互斥判定树。否则运行时会出现 0/多个候选，提交即接受只会
	// 把"必死图"推迟成一次难以理解的 abstain。
	if err := checkDeterministicShape(g, byID); err != nil {
		return err
	}
	return nil
}

func literalObject(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(`{}`), nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("literal_args 必须是 JSON 对象: %w", err)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("literal_args 规范化失败: %w", err)
	}
	return b, nil
}

func checkAcyclic(g *Graph, byID map[string]*Node) error {
	indeg := make(map[string]int, len(g.Nodes))
	children := make(map[string][]string, len(g.Nodes))
	for _, n := range g.Nodes {
		indeg[n.ID] = len(n.Predecessors)
		for _, p := range n.Predecessors {
			children[p] = append(children[p], n.ID)
		}
	}
	queue := make([]string, 0, len(g.Nodes))
	for id, d := range indeg {
		if d == 0 {
			queue = append(queue, id)
		}
	}
	seen := 0
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		seen++
		for _, c := range children[id] {
			indeg[c]--
			if indeg[c] == 0 {
				queue = append(queue, c)
			}
		}
	}
	if seen != len(g.Nodes) {
		return fmt.Errorf("图存在环")
	}
	return nil
}

func checkDeterministicShape(g *Graph, byID map[string]*Node) error {
	children := make(map[string][]*Node, len(g.Nodes))
	roots := 0
	for i := range g.Nodes {
		n := &g.Nodes[i]
		if len(n.Predecessors) == 0 {
			roots++
		}
		if len(n.Predecessors) > 1 {
			return fmt.Errorf("节点 %s 有多个前驱；汇合需要 AND/OR 语义，当前执行器只接受单链或互斥判定树", n.ID)
		}
		for _, p := range n.Predecessors {
			children[p] = append(children[p], n)
		}
	}
	if roots != 1 {
		return fmt.Errorf("图必须恰好有一个根节点，当前为 %d；多根会产生多个首节点候选", roots)
	}
	for id, cs := range children {
		if len(cs) <= 1 {
			continue
		}
		seenCodes := make(map[int]string, len(cs))
		for _, child := range cs {
			code, ok := branchReturnCode(child, id)
			if !ok {
				return fmt.Errorf("节点 %s 的分叉后继 %s 缺少指向前驱的 return_code 守卫，无法证明分支互斥", id, child.ID)
			}
			if other, dup := seenCodes[code]; dup {
				return fmt.Errorf("节点 %s 的分支 %s 与 %s 使用相同 return_code=%d，可能同时可执行", id, other, child.ID, code)
			}
			seenCodes[code] = child.ID
		}
	}
	return nil
}

func branchReturnCode(n *Node, parent string) (int, bool) {
	for _, gd := range n.Guards {
		if gd.Type == GuardReturnCode && gd.Node == parent && gd.Equals != nil {
			return *gd.Equals, true
		}
	}
	return 0, false
}

func validateGuard(n *Node, gd Guard, byID map[string]*Node) error {
	ref := gd.Node
	if ref == "" {
		ref = n.ID
	}
	if _, ok := byID[ref]; !ok {
		return fmt.Errorf("节点 %s 的守卫引用了不存在的节点 %q", n.ID, ref)
	}
	if ref != n.ID && !isPredecessor(n, ref) {
		return fmt.Errorf("节点 %s 的守卫只能读自己或直接前驱的回执, 不能读 %q", n.ID, ref)
	}
	switch gd.Type {
	case GuardReturnCode:
		if gd.Equals == nil {
			return fmt.Errorf("节点 %s 的 return_code 守卫缺少 equals", n.ID)
		}
	case GuardStdoutContains:
		if gd.Contains == "" {
			return fmt.Errorf("节点 %s 的 stdout_contains 守卫缺少 contains", n.ID)
		}
	case GuardStdoutEquals:
		// 空串是合法目标 ("命令没有输出"), 不额外拒绝。
	case GuardStderrEmpty:
	case GuardFileExists:
		if strings.TrimSpace(gd.Path) == "" {
			return fmt.Errorf("节点 %s 的 file_exists 守卫缺少 path", n.ID)
		}
	default:
		return fmt.Errorf("节点 %s 的守卫类型 %q 不受支持 (可用: return_code/stdout_contains/stdout_equals/stderr_empty/file_exists)", n.ID, gd.Type)
	}
	return nil
}

func isPredecessor(n *Node, id string) bool {
	for _, p := range n.Predecessors {
		if p == id {
			return true
		}
	}
	return false
}

// validateWriteNode 执行写节点的静态约束。执行前的 pre-image 等运行时条件
// 不在这里检查 (见 write.go)。args 已经过 SanitizeRefs: 路径含引用时用占位符
// 验证形状, 真实路径在执行前由 WritePathFromArgs 重新校验。
func validateWriteNode(n *Node, args json.RawMessage, cwd string) error {
	var spec struct {
		Path     string `json:"path"`
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(args, &spec); err != nil {
		return fmt.Errorf("写节点 %s: 参数解析失败: %w", n.ID, err)
	}
	p := strings.TrimSpace(spec.Path)
	if p == "" {
		p = strings.TrimSpace(spec.FilePath)
	}
	if p == "" {
		return fmt.Errorf("写节点 %s 缺少 path", n.ID)
	}
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(cwd, abs)
	}
	return CheckWritePath(abs, cwd)
}
