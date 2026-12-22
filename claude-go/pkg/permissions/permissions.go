// Package permissions 实现工具权限检查系统。
// 对应 TS 源码: review/claude/src/utils/permissions/permissions.ts
//
// 权限规则来源:
//   - settings.json (项目/用户)
//   - .claude/settings.json
//   - CLI 参数 (--allowedTools 等)
//   - Hook 决策 (pre-tool-use hook)
package permissions

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"

	"github.com/anthropic/claude-go/pkg/types"
)

// Checker 权限检查器
type Checker struct {
	mu           sync.RWMutex
	Mode         types.PermissionMode
	AllowRules   []types.PermissionRule
	DenyRules    []types.PermissionRule
	AskRules     []types.PermissionRule
	ContentRules []types.ContentRule
}

// NewChecker 创建权限检查器
func NewChecker(mode types.PermissionMode) *Checker {
	return &Checker{Mode: mode}
}

// Check 检查工具是否可以执行（不含单工具 CheckPermissions，仅全局规则 + 模式）。
// 用于测试或仅需全局策略的场景；执行路径请使用 CheckGlobal。
func (c *Checker) Check(toolName string, input json.RawMessage, isReadOnly bool) types.PermissionResult {
	return c.CheckGlobal(toolName, input, isReadOnly, nil)
}

// CheckGlobal 在工具执行路径上合并全局检查器与单工具的 CheckPermissions 结果。
//
// 权限优先级链算法（从高到低，命中即生效或进入下一层；中文说明便于与产品文档对齐）：
//
//  1. 【拒绝规则 DenyRules】始终最高：任意一条 matchRule 命中 → 立即 Deny，不再看其余层。
//     用于黑名单（如危险 Shell、敏感路径）。
//
//  2. 【工具自带 CheckPermissions】若 toolPerm 非 nil 且 Behavior 为 deny → 立即 Deny。
//     体现工具域内硬约束（例如 Plan 模式下写工具自行拒绝）。
//     若为 allow/ask，不在这里结束，继续交给内容规则与模式，避免绕过全局策略。
//
//  3. 【内容规则 ContentRules】在工具名匹配前提下，用 Pattern 对输入 JSON/路径做匹配：
//     命中则采用该规则的 Behavior（allow/deny/ask），用于细粒度内容策略。
//
//  4. 【模式 PermissionMode】bypass / plan / auto / dontAsk / acceptEdits / default：
//     在未被上述层明确放行或拒绝时，决定默认是允许、拒绝还是询问。
//
//  5. 【允许规则 AllowRules】最后应用：任意一条 matchRule 命中 → Allow。
//     作为白名单兜底，可覆盖模式层产生的 Ask（便于用户显式 alwaysAllow）。
//
//  6. 若仍无明确允许且模式要求询问 → Ask；dontAsk 模式下将 Ask 转为 Deny。
//
// 注意：Deny 永远优先于 Allow；Allow 规则排在模式之后，用于在「默认要确认」时仍允许特定工具/路径。
func (c *Checker) CheckGlobal(
	toolName string,
	input json.RawMessage,
	isReadOnly bool,
	toolPerm *types.PermissionResult,
) types.PermissionResult {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.checkGlobalLocked(toolName, input, isReadOnly, toolPerm)
}

func (c *Checker) checkGlobalLocked(
	toolName string,
	input json.RawMessage,
	isReadOnly bool,
	toolPerm *types.PermissionResult,
) types.PermissionResult {
	// 第 1 层：全局拒绝规则（最高优先级）
	for _, rule := range c.DenyRules {
		if matchRule(rule, toolName, input) {
			return types.PermissionResult{
				Behavior: types.PermissionDeny,
				Reason:   "被 alwaysDeny 规则匹配: " + rule.Pattern,
				Source:   rule.Source,
			}
		}
	}

	// 第 2 层：工具自带权限（仅 deny 直接短路）
	if toolPerm != nil && toolPerm.Behavior == types.PermissionDeny {
		return *toolPerm
	}

	// 第 3 层：内容规则
	for _, cr := range c.ContentRules {
		if matchContentRule(cr, toolName, input) {
			return c.applyDontAsk(types.PermissionResult{
				Behavior: cr.Behavior,
				Reason:   "内容规则匹配: " + cr.Pattern,
				Source:   cr.Source,
			})
		}
	}

	// 第 4 层：模式
	modeRes := c.modeDecision(toolName, isReadOnly)

	// 第 5 层：允许规则（可覆盖模式产生的 Ask）
	for _, rule := range c.AllowRules {
		if matchRule(rule, toolName, input) {
			return types.PermissionResult{
				Behavior: types.PermissionAllow,
				Reason:   "被 alwaysAllow 规则匹配",
				Source:   rule.Source,
			}
		}
	}

	return c.applyDontAsk(modeRes)
}

// applyDontAsk 在 dontAsk 模式下将 Ask 统一转为 Deny（内容规则与模式层共用）。
func (c *Checker) applyDontAsk(r types.PermissionResult) types.PermissionResult {
	if r.Behavior == types.PermissionAsk && c.Mode == types.PermissionModeDontAsk {
		return types.PermissionResult{
			Behavior: types.PermissionDeny,
			Reason:   "dontAsk 模式: 不再询问，自动拒绝",
		}
	}
	return r
}

// modeDecision 按 PermissionMode 给出该工具的默认裁决 (allow / deny / ask)。
//
// 算法解读：
//
//	原理：模式是权限链的**第 4 层** (见 CheckGlobal): 前面没人明确表态时, 由模式决定默认
//	      动作。bypass 全放行; plan 只放行只读; auto / acceptEdits / default 放行只读,
//	      写入类再按工具与模式细分。
//	关键不变量：dontAsk **不在这里**把 Ask 转 Deny —— 它 fallthrough 到 default 先生成 Ask,
//	      再由 applyDontAsk 统一转换。这是刻意的: 让"dontAsk 产生的 Ask"与"内容规则层产生的
//	      Ask"走同一条转换路径, 全链只留一个转换点。改动这里的分支会让 dontAsk 的语义
//	      出现第二个真相源。
//	代价与边界：模式层看不到具体路径与入参 —— 细粒度放行只能靠 ContentRules / AllowRules;
//	      acceptEdits 的"文件编辑工具"名单写死在 isFileEditTool 里。
//	设计权衡：Plan 模式用"只读"作为唯一判据而不是工具白名单 —— 只读性由各工具自己声明
//	      (IsReadOnly), 新模式工具无需在这里登记。
func (c *Checker) modeDecision(toolName string, isReadOnly bool) types.PermissionResult {
	switch c.Mode {
	case types.PermissionModeBypass:
		return types.PermissionResult{Behavior: types.PermissionAllow, Reason: "bypass 模式"}

	case types.PermissionModePlan:
		if !isReadOnly {
			return types.PermissionResult{Behavior: types.PermissionDeny, Reason: "Plan 模式: 仅允许只读操作"}
		}
		return types.PermissionResult{Behavior: types.PermissionAllow, Reason: "Plan 模式: 只读操作"}

	case types.PermissionModeAuto:
		if isReadOnly {
			return types.PermissionResult{Behavior: types.PermissionAllow, Reason: "auto 模式: 只读工具自动允许"}
		}
		return types.PermissionResult{Behavior: types.PermissionAsk, Reason: "auto 模式: 写入类工具需确认"}

	case types.PermissionModeAcceptEdits:
		if isReadOnly {
			return types.PermissionResult{Behavior: types.PermissionAllow, Reason: "acceptEdits 模式: 只读工具自动允许"}
		}
		if isFileEditTool(toolName) {
			return types.PermissionResult{Behavior: types.PermissionAllow, Reason: "acceptEdits 模式: 文件编辑工具自动允许"}
		}
		return types.PermissionResult{Behavior: types.PermissionAsk, Reason: "acceptEdits 模式: 非文件编辑的写入需确认"}

	case types.PermissionModeDontAsk:
		// 与 default 相同：先产生 Ask，再由 CheckGlobal 将 Ask 转为 Deny
		fallthrough
	default: // PermissionModeDefault、dontAsk 及未知模式
		if isReadOnly {
			return types.PermissionResult{Behavior: types.PermissionAllow, Reason: "只读操作自动允许"}
		}
		if c.Mode == types.PermissionModeDontAsk {
			return types.PermissionResult{Behavior: types.PermissionAsk, Reason: "dontAsk: 写入类工具本会询问，将自动拒绝"}
		}
		return types.PermissionResult{Behavior: types.PermissionAsk, Reason: "default 模式: 需要用户确认"}
	}
}

// isFileEditTool 判断工具名是否属于 acceptEdits 模式下自动放行的"文件编辑工具"。
//
// 注意：名单是**写死的** —— 新增一个写文件的工具 (例如 NotebookEdit) 若不同步加进来,
// acceptEdits 模式下它仍会走 Ask, 表现为"我已经开了 acceptEdits 怎么还问我"。
// 判据用工具名而非 IsReadOnly, 是因为 acceptEdits 只放宽"改文件", 不放宽其它写入 (如 Bash)。
func isFileEditTool(name string) bool {
	switch name {
	case "Write", "StrReplace", "MultiEdit":
		return true
	default:
		return false
	}
}

// AddAllowRule 添加允许规则
func (c *Checker) AddAllowRule(rule types.PermissionRule) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.AllowRules = append(c.AllowRules, rule)
}

// AddDenyRule 添加拒绝规则
func (c *Checker) AddDenyRule(rule types.PermissionRule) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.DenyRules = append(c.DenyRules, rule)
}

// AddContentRule 添加基于工具输入内容的规则
func (c *Checker) AddContentRule(rule types.ContentRule) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ContentRules = append(c.ContentRules, rule)
}

// matchRule 检查 PermissionRule 是否匹配工具调用（工具名 + 可选路径/模式）。
func matchRule(rule types.PermissionRule, toolName string, input json.RawMessage) bool {
	if !toolNameMatches(rule.ToolName, toolName) {
		return false
	}
	return patternMatches(rule.Pattern, input)
}

// matchContentRule 检查 ContentRule 是否命中 (工具名匹配 + 内容模式匹配, 两者都要满足)。
func matchContentRule(rule types.ContentRule, toolName string, input json.RawMessage) bool {
	if !toolNameMatches(rule.ToolName, toolName) {
		return false
	}
	return contentPatternMatches(rule.Pattern, input)
}

// toolNameMatches 工具名匹配: 规则侧空串或 "*" 视为通配, 否则大小写不敏感地全等。
func toolNameMatches(ruleTool, actual string) bool {
	if ruleTool == "" || ruleTool == "*" {
		return true
	}
	return strings.EqualFold(ruleTool, actual)
}

// patternMatches 支持：空或 *；从 input 提取路径后的精确匹配、前缀路径（/src/*、/src/**）、filepath.Match 通配。
func patternMatches(pattern string, input json.RawMessage) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	pathVal := extractPathFromInput(input)
	if pathVal != "" {
		if matchPathPattern(pattern, pathVal) {
			return true
		}
	}
	// 无路径字段时，对原始 JSON 做精确或 glob
	s := strings.TrimSpace(string(input))
	if s == "" {
		return false
	}
	if s == pattern {
		return true
	}
	ok, err := filepath.Match(pattern, s)
	return err == nil && ok
}

// contentPatternMatches：对紧凑 JSON 串做子串或 glob 匹配。
func contentPatternMatches(pattern string, input json.RawMessage) bool {
	if pattern == "" {
		return false
	}
	compact := compactJSONInput(input)
	if compact == "" {
		return false
	}
	if strings.ContainsAny(pattern, "*?[") {
		ok, err := filepath.Match(pattern, compact)
		if err == nil && ok {
			return true
		}
	}
	return strings.Contains(compact, pattern)
}

// compactJSONInput 把工具入参压成紧凑 JSON 串 (去空白), 供内容规则做子串匹配。
// 解析失败时退回原始文本 —— 规则匹配不该因为入参不是合法 JSON 而全盘失效。
func compactJSONInput(input json.RawMessage) string {
	s := strings.TrimSpace(string(input))
	if s == "" {
		return ""
	}
	var v interface{}
	if json.Unmarshal(input, &v) != nil {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return s
	}
	return string(b)
}

// extractPathFromInput 从工具入参里取出路径字段, 用于路径模式的权限规则匹配。
//
// 注意：候选键名是**写死的**列表 (path / file_path / filepath / target / ...)。
// 新增工具若用别的键名装路径 (例如 "notebook_path"), 其路径规则会静默失效 ——
// 规则看起来配了, 实际永远匹配不到, 而失败方向是"少拦"而不是"多拦"。
// 多个键同时存在时按列表顺序取第一个非空字符串, 顺序本身也是约定。
func extractPathFromInput(input json.RawMessage) string {
	var m map[string]interface{}
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	keys := []string{"path", "file_path", "filepath", "target", "target_path", "file", "old_path", "new_path"}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return filepath.Clean(s)
			}
		}
	}
	return ""
}

// matchPathPattern：精确、/prefix/*、/prefix/**、filepath.Match。
func matchPathPattern(pattern, pathVal string) bool {
	pathVal = filepath.Clean(pathVal)
	pattern = filepath.Clean(pattern)

	if pattern == "" || pattern == "." {
		return true
	}
	if pathVal == pattern {
		return true
	}

	if strings.HasSuffix(pattern, string(filepath.Separator)+"*") {
		prefix := strings.TrimSuffix(pattern, string(filepath.Separator)+"*")
		prefix = filepath.Clean(prefix)
		return pathVal == prefix || strings.HasPrefix(pathVal, prefix+string(filepath.Separator))
	}
	if strings.HasSuffix(pattern, string(filepath.Separator)+"**") {
		prefix := strings.TrimSuffix(pattern, string(filepath.Separator)+"**")
		prefix = filepath.Clean(prefix)
		return pathVal == prefix || strings.HasPrefix(pathVal, prefix+string(filepath.Separator))
	}

	// Unix 风格规则在 Windows 上仍常见：统一再试一遍 "/" 形式
	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "/*")
		prefix = filepath.Clean(prefix)
		return pathVal == prefix || strings.HasPrefix(pathVal, prefix+"/") || strings.HasPrefix(pathVal, prefix+string(filepath.Separator))
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		prefix = filepath.Clean(prefix)
		return pathVal == prefix || strings.HasPrefix(pathVal, prefix+"/") || strings.HasPrefix(pathVal, prefix+string(filepath.Separator))
	}

	ok, err := filepath.Match(pattern, pathVal)
	return err == nil && ok
}

// AddSessionAllowRule 添加会话级别的永久允许规则 (用户交互式选择 "always allow")。
func (c *Checker) AddSessionAllowRule(toolName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.AllowRules = append(c.AllowRules, types.PermissionRule{
		ToolName: toolName,
		Source:   "session_interactive",
	})
}

// CloneWithMode 在 RLock 下浅拷贝一份规则切片并替换 Mode（返回独立指针，供 run 级
// PermModeOverride 并发安全使用，不修改原 Checker.Mode）。
func (c *Checker) CloneWithMode(mode types.PermissionMode) *Checker {
	if c == nil {
		return NewChecker(mode)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := &Checker{
		Mode:         mode,
		AllowRules:   append([]types.PermissionRule(nil), c.AllowRules...),
		DenyRules:    append([]types.PermissionRule(nil), c.DenyRules...),
		AskRules:     append([]types.PermissionRule(nil), c.AskRules...),
		ContentRules: append([]types.ContentRule(nil), c.ContentRules...),
	}
	return out
}

// SetMode 并发安全地更新权限模式。
func (c *Checker) SetMode(mode types.PermissionMode) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.Mode = mode
	c.mu.Unlock()
}

// ModeValue 并发安全读取权限模式。
func (c *Checker) ModeValue() types.PermissionMode {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Mode
}
