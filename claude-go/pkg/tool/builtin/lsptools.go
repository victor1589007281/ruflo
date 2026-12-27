// lsptools.go 实现一组高级/集成向工具（LSP、配置、技能、结构化输出、工具搜索）。
//
// 说明:
//   - LSP：本 Go 移植未连接语言服务器，统一返回固定提示「LSP not connected」。
//   - Config：进程内简单键值配置，用于演示 get/set；非持久化。
//   - Skill：模拟斜杠指令/技能入口，仅返回引导说明，不执行外部命令。
//   - StructuredOutput：将 LLM 传入的 JSON 原样回传，便于 SDK 结构化输出管线调试。
//   - ToolSearch：按关键词在 tool.Registry 中搜索已注册工具的名称与描述。
package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

const (
	LSPToolName              = "LSP"
	ConfigToolName           = "Config"
	SkillToolName            = "Skill"
	StructuredOutputToolName = "StructuredOutput"
	ToolSearchToolName       = "ToolSearch"
)

var validLSPOperations = map[string]struct{}{
	"goToDefinition":  {},
	"findReferences":  {},
	"hover":           {},
	"documentSymbol":  {},
	"workspaceSymbol": {},
}

// --- LSPTool ---

type lspInput struct {
	Operation string `json:"operation"`
	FilePath  string `json:"filePath"`
	Line      *int   `json:"line,omitempty"`
	Character *int   `json:"character,omitempty"`
}

// LSPTool 语言服务器协议相关操作的占位实现。
type LSPTool struct{}

// NewLSPTool 构造 LSP 工具。
func NewLSPTool() *LSPTool {
	return &LSPTool{}
}

// Name 返回工具名 "LSP"。
func (t *LSPTool) Name() string { return LSPToolName }

// Description 返回工具描述: 列出支持的 LSP 操作, 并说明当前 Go 移植未连接语言服务器。
func (t *LSPTool) Description() string {
	return `对接到语言服务器：支持 goToDefinition、findReferences、hover、documentSymbol、workspaceSymbol。当前 Go 移植未连接 LSP。`
}

// InputSchema 返回入参 schema: operation 取枚举白名单, filePath 必填, line/character 可选透传。
func (t *LSPTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"operation": {
				"type": "string",
				"enum": ["goToDefinition", "findReferences", "hover", "documentSymbol", "workspaceSymbol"],
				"description": "LSP 操作类型"
			},
			"filePath": {"type": "string", "description": "目标文件路径（部分操作可为工作区相对路径）"},
			"line": {"type": "integer", "description": "可选，0-based 或 1-based 由客户端约定；此处仅透传"},
			"character": {"type": "integer", "description": "可选，列偏移"}
		},
		"required": ["operation", "filePath"]
	}`)
}

// IsReadOnly 恒为 true: LSP 查询不产生副作用。
func (t *LSPTool) IsReadOnly(_ json.RawMessage) bool { return true }

// IsConcurrencySafe 恒为 true: 工具无共享可变状态, 可并发调用。
func (t *LSPTool) IsConcurrencySafe(_ json.RawMessage) bool { return true }

// CheckPermissions 返回 nil, 表示不做额外权限拦截。
func (t *LSPTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

// Call 校验入参后返回固定提示「LSP not connected」——本 Go 移植未接入真实语言服务器。
//
// 算法解读：
//
//	原理：把 LLM 传来的 operation 当作路由键, 先查白名单表, 再校验 filePath, 最后才落到执行体。
//	关键不变量：白名单校验必须先于任何执行——非法 operation 绝不能触达执行体, 否则路由表形同虚设。
//	代价与边界：查表 O(1)；当前执行体是桩, 恒返回同一句提示, 因此 line/character 只透传、不做范围校验。
//	设计权衡：宁可回固定提示也不报错, 是为了让未接入 LSP 的宿主仍能完成工具发现与 schema 校验。
func (t *LSPTool) Call(_ context.Context, input json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	var in lspInput
	if err := json.Unmarshal(input, &in); err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("输入解析错误: %v", err), IsError: true}, nil
	}
	if _, ok := validLSPOperations[in.Operation]; !ok {
		return &tool.ToolResult{Content: fmt.Sprintf("未知 operation: %q", in.Operation), IsError: true}, nil
	}
	if strings.TrimSpace(in.FilePath) == "" {
		return &tool.ToolResult{Content: "filePath 不能为空", IsError: true}, nil
	}
	return &tool.ToolResult{Content: "LSP not connected"}, nil
}

// --- ConfigTool ---

type configInput struct {
	Setting string  `json:"setting"`
	Value   *string `json:"value,omitempty"`
}

// ConfigTool 进程内配置读写（非持久化）。
type ConfigTool struct {
	mu     sync.RWMutex
	values map[string]string
}

// NewConfigTool 构造配置工具，并初始化空存储。
func NewConfigTool() *ConfigTool {
	return &ConfigTool{values: make(map[string]string)}
}

// Name 返回工具名 "Config"。
func (t *ConfigTool) Name() string { return ConfigToolName }

// Description 返回工具描述: 未提供 value 视为查询, 提供 value 视为写入。
func (t *ConfigTool) Description() string {
	return `读取或设置简单配置项。未提供 value 时视为查询；提供 value 时视为设置（内存中，重启后丢失）。`
}

// InputSchema 返回入参 schema: setting 必填, value 可选(省略=get, 提供=set)。
func (t *ConfigTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"setting": {"type": "string", "description": "配置键名"},
			"value": {"type": "string", "description": "可选。若省略则执行 get；若提供则执行 set"}
		},
		"required": ["setting"]
	}`)
}

// IsReadOnly 在未提供 value 字段（get）时为只读；提供 value（set）时为写入。
func (t *ConfigTool) IsReadOnly(input json.RawMessage) bool {
	if len(input) == 0 {
		return false
	}
	var in configInput
	if err := json.Unmarshal(input, &in); err != nil {
		return false
	}
	return in.Value == nil
}

// IsConcurrencySafe 恒为 true: 读写各自持锁, 并发安全。
func (t *ConfigTool) IsConcurrencySafe(_ json.RawMessage) bool { return true }

// CheckPermissions 在计划模式下拒绝 Config set; 查询(get)放行。
func (t *ConfigTool) CheckPermissions(input json.RawMessage, tctx *tool.ToolContext) *types.PermissionResult {
	if tctx == nil || tctx.PermissionMode != types.PermissionModePlan {
		return nil
	}
	var in configInput
	if err := json.Unmarshal(input, &in); err != nil {
		return nil
	}
	if in.Value != nil {
		return &types.PermissionResult{
			Behavior: types.PermissionDeny,
			Reason:   "计划模式下不允许修改配置（Config set）",
		}
	}
	return nil
}

// Call 执行配置读取或写入: value 为 nil 时按 setting 查询, 否则写入内存映射。
func (t *ConfigTool) Call(_ context.Context, input json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	var in configInput
	if err := json.Unmarshal(input, &in); err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("输入解析错误: %v", err), IsError: true}, nil
	}
	if strings.TrimSpace(in.Setting) == "" {
		return &tool.ToolResult{Content: "setting 不能为空", IsError: true}, nil
	}
	if in.Value == nil {
		t.mu.RLock()
		v, ok := t.values[in.Setting]
		t.mu.RUnlock()
		if !ok {
			return &tool.ToolResult{Content: fmt.Sprintf("(未设置) setting=%q", in.Setting)}, nil
		}
		return &tool.ToolResult{Content: fmt.Sprintf("%s=%s", in.Setting, v)}, nil
	}
	t.mu.Lock()
	t.values[in.Setting] = *in.Value
	t.mu.Unlock()
	return &tool.ToolResult{Content: fmt.Sprintf("已设置 %s=%s", in.Setting, *in.Value)}, nil
}

// --- SkillTool ---

type skillInput struct {
	Skill string `json:"skill"`
	Args  string `json:"args,omitempty"`
}

// SkillTool 斜杠指令 / 技能入口的引导实现。
type SkillTool struct{}

// NewSkillTool 构造 Skill 工具。
func NewSkillTool() *SkillTool {
	return &SkillTool{}
}

// Name 返回工具名 "Skill"。
func (t *SkillTool) Name() string { return SkillToolName }

// Description 返回工具描述: 触发命名技能, 本实现只回引导说明。
func (t *SkillTool) Description() string {
	return `触发命名技能或斜杠命令（本实现仅返回如何在本仓库中使用 .claude/skills 的说明，不执行外部进程）。`
}

// InputSchema 返回入参 schema: skill 必填, args 可选。
func (t *SkillTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"skill": {"type": "string", "description": "技能名称或斜杠命令标识"},
			"args": {"type": "string", "description": "可选，传给技能的参数字符串"}
		},
		"required": ["skill"]
	}`)
}

// IsReadOnly 恒为 false: 技能可能带副作用, 保守地按写入对待。
func (t *SkillTool) IsReadOnly(_ json.RawMessage) bool { return false }

// IsConcurrencySafe 恒为 true。
func (t *SkillTool) IsConcurrencySafe(_ json.RawMessage) bool { return true }

// CheckPermissions 在计划模式下拒绝执行 Skill。
func (t *SkillTool) CheckPermissions(_ json.RawMessage, tctx *tool.ToolContext) *types.PermissionResult {
	if tctx != nil && tctx.PermissionMode == types.PermissionModePlan {
		return &types.PermissionResult{Behavior: types.PermissionDeny, Reason: "计划模式下不执行 Skill"}
	}
	return nil
}

// Call 返回技能使用的引导说明; 本实现不执行外部进程, args 仅回显。
func (t *SkillTool) Call(_ context.Context, input json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	var in skillInput
	if err := json.Unmarshal(input, &in); err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("输入解析错误: %v", err), IsError: true}, nil
	}
	if strings.TrimSpace(in.Skill) == "" {
		return &tool.ToolResult{Content: "skill 不能为空", IsError: true}, nil
	}
	msg := fmt.Sprintf(
		"技能「%s」在本 Go 客户端中为占位实现：请在 Claude Code / Cursor 中使用对应 $skill 或斜杠命令加载 .claude/skills 下的 SKILL.md。",
		in.Skill,
	)
	if in.Args != "" {
		msg += fmt.Sprintf("\n\n传入的 args（未执行）: %s", in.Args)
	}
	return &tool.ToolResult{Content: msg}, nil
}

// --- StructuredOutputTool ---

// StructuredOutputTool 将输入 JSON 原样作为成功内容返回（用于结构化输出调试）。
type StructuredOutputTool struct{}

// NewStructuredOutputTool 构造 StructuredOutput 工具。
func NewStructuredOutputTool() *StructuredOutputTool {
	return &StructuredOutputTool{}
}

// Name 返回工具名 "StructuredOutput"。
func (t *StructuredOutputTool) Name() string { return StructuredOutputToolName }

// Description 返回工具描述: 原样回传输入 JSON, 供结构化输出管线调试。
func (t *StructuredOutputTool) Description() string {
	return `SDK 结构化输出通道：接受任意 JSON 对象，响应内容与输入相同（紧凑序列化），便于链式工具与 schema 校验调试。`
}

// InputSchema 返回宽松 schema: 接受任意 JSON 对象。
func (t *StructuredOutputTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"description": "动态 JSON，由调用方与上层 schema 约定字段",
		"additionalProperties": true
	}`)
}

// IsReadOnly 恒为 true。
func (t *StructuredOutputTool) IsReadOnly(_ json.RawMessage) bool { return true }

// IsConcurrencySafe 恒为 true。
func (t *StructuredOutputTool) IsConcurrencySafe(_ json.RawMessage) bool { return true }

// CheckPermissions 返回 nil。
func (t *StructuredOutputTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

// Call 把输入 JSON 紧凑序列化后原样返回; 空输入返回 "null"。
func (t *StructuredOutputTool) Call(_ context.Context, input json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	if len(input) == 0 {
		return &tool.ToolResult{Content: "null"}, nil
	}
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("输入不是合法 JSON: %v", err), IsError: true}, nil
	}
	out, err := json.Marshal(v)
	if err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("序列化失败: %v", err), IsError: true}, nil
	}
	return &tool.ToolResult{Content: string(out)}, nil
}

// --- ToolSearchTool ---

type toolSearchInput struct {
	Query      string `json:"query"`
	MaxResults *int   `json:"max_results,omitempty"`
}

const (
	toolSearchDefaultMax      = 20
	toolSearchHardMax         = 50
	toolSearchMaxOutputChars  = 8192
	toolSearchDescChars       = 240
	toolSearchSelectDescChars = 600
)

// ToolSearchTool 在注册表中检索已注册工具。
//
// 检索语法 (借鉴 MiniMax Code ToolSearch):
//   - 普通查询: BM25 + 词面覆盖两路召回, RRF 融合 + 精确子串加权;
//   - `select:A,B`: 精确选择工具 (按名字/别名), 返回较长描述;
//   - `ns:<namespace>` / `namespace:<namespace>`: 按命名空间过滤 (mcp__server__
//     的 server 或工具名前缀), 可与普通查询组合;
//   - `/regex/`: 对 名称+描述 做不区分大小写的正则匹配。
//
// 输出有动态字符预算: 不超 toolSearchMaxOutputChars, 超出时截断并提示细化查询。
type ToolSearchTool struct {
	reg *tool.Registry

	// 目录快照缓存: 同一注册表指纹 (名称+描述) 内复用文档语料, 避免每次检索重算
	// BM25 词袋; 指纹变化 (工具动态加载/移除) 时自动刷新。
	mu        sync.Mutex
	cachedKey string
	cached    []toolSearchEntry
}

type toolSearchEntry struct {
	name string
	desc string
	ns   string
}

// NewToolSearchTool 构造工具搜索器；reg 为当前会话可用的工具注册表。
func NewToolSearchTool(reg *tool.Registry) *ToolSearchTool {
	return &ToolSearchTool{reg: reg}
}

// Name 返回工具名 "ToolSearch"。
func (t *ToolSearchTool) Name() string { return ToolSearchToolName }

// Description 返回工具描述: 按关键词在名称与描述中搜索已注册工具。
func (t *ToolSearchTool) Description() string {
	return `在已注册工具中检索。支持普通关键词（BM25 排序）、select:A,B 精确选择、ns:<命名空间> 过滤、/regex/ 正则。只返回名称与摘要，schema 请通过现有工具/池加载。`
}

// InputSchema 返回入参 schema: query 必填, max_results 可选(默认 20)。
func (t *ToolSearchTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "查询：关键词 / select:A,B / ns:<命名空间> 关键词 / /regex/"},
			"max_results": {"type": "integer", "description": "可选，默认 20，最大 50"}
		},
		"required": ["query"]
	}`)
}

// IsReadOnly 恒为 true: 只读注册表。
func (t *ToolSearchTool) IsReadOnly(_ json.RawMessage) bool { return true }

// IsConcurrencySafe 恒为 true。
func (t *ToolSearchTool) IsConcurrencySafe(_ json.RawMessage) bool { return true }

// CheckPermissions 返回 nil。
func (t *ToolSearchTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

func toolSearchNamespace(name string) string {
	if strings.HasPrefix(name, "mcp__") {
		rest := strings.TrimPrefix(name, "mcp__")
		if i := strings.Index(rest, "__"); i > 0 {
			return "mcp__" + rest[:i]
		}
	}
	return ""
}

func (t *ToolSearchTool) catalog() []toolSearchEntry {
	all := t.reg.All()
	var keyBuilder strings.Builder
	entries := make([]toolSearchEntry, 0, len(all))
	for _, tl := range all {
		name, desc := tl.Name(), tl.Description()
		keyBuilder.WriteString(name)
		keyBuilder.WriteByte(0)
		keyBuilder.WriteString(desc)
		keyBuilder.WriteByte(0)
		entries = append(entries, toolSearchEntry{
			name: name,
			desc: desc,
			ns:   toolSearchNamespace(name),
		})
	}
	key := keyBuilder.String()

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cachedKey == key && t.cached != nil {
		return t.cached
	}
	t.cachedKey = key
	t.cached = entries
	return entries
}

func toolSearchMatchesNamespace(e toolSearchEntry, ns string) bool {
	ns = strings.ToLower(strings.TrimSpace(ns))
	if ns == "" {
		return true
	}
	if e.ns != "" && strings.EqualFold(e.ns, ns) {
		return true
	}
	if strings.HasPrefix(strings.ToLower(e.ns), "mcp__") && strings.EqualFold(strings.TrimPrefix(e.ns, "mcp__"), ns) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(e.name), ns)
}

func toolSearchFormatLine(e toolSearchEntry, descChars int) string {
	desc := strings.Join(strings.Fields(e.desc), " ")
	runes := []rune(desc)
	if len(runes) > descChars {
		desc = string(runes[:descChars]) + "…"
	}
	if desc == "" {
		return "- " + e.name
	}
	return fmt.Sprintf("- %s: %s", e.name, desc)
}

// Call 在注册表中检索工具，返回受动态字节预算约束的匹配列表。
func (t *ToolSearchTool) Call(_ context.Context, input json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	var in toolSearchInput
	if err := json.Unmarshal(input, &in); err != nil {
		return &tool.ToolResult{Content: fmt.Sprintf("输入解析错误: %v", err), IsError: true}, nil
	}
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return &tool.ToolResult{Content: "query 不能为空", IsError: true}, nil
	}
	if t.reg == nil {
		return &tool.ToolResult{Content: "内部错误: ToolRegistry 未注入", IsError: true}, nil
	}
	maxResults := toolSearchDefaultMax
	if in.MaxResults != nil && *in.MaxResults > 0 {
		maxResults = *in.MaxResults
	}
	if maxResults > toolSearchHardMax {
		maxResults = toolSearchHardMax
	}

	entries := t.catalog()
	lowerQuery := strings.ToLower(query)

	// 1) select:A,B 精确选择。
	if strings.HasPrefix(lowerQuery, "select:") {
		raw := strings.TrimSpace(query[len("select:"):])
		fields := strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n'
		})
		var selected []toolSearchEntry
		var missing []string
		for _, name := range fields {
			found := false
			// 精确名在前, 别名/大小写不敏感在后。
			if tl, ok := t.reg.Get(name); ok {
				for _, e := range entries {
					if e.name == tl.Name() {
						selected = append(selected, e)
						found = true
						break
					}
				}
			}
			if !found {
				for _, e := range entries {
					if strings.EqualFold(e.name, name) {
						selected = append(selected, e)
						found = true
						break
					}
				}
			}
			if !found {
				missing = append(missing, name)
			}
		}
		if len(selected) == 0 {
			return &tool.ToolResult{Content: fmt.Sprintf("未找到 select 指定的工具: %s", strings.Join(missing, ", "))}, nil
		}
		lines := make([]string, 0, len(selected)+1)
		for _, e := range selected {
			lines = append(lines, toolSearchFormatLine(e, toolSearchSelectDescChars))
		}
		if len(missing) > 0 {
			lines = append(lines, fmt.Sprintf("- 未找到: %s", strings.Join(missing, ", ")))
		}
		return &tool.ToolResult{Content: toolSearchBudgetJoin(lines, len(selected))}, nil
	}

	// 2) ns:/namespace: 过滤。
	nsFilter := ""
	if idx := strings.Index(strings.ToLower(query), "ns:"); idx >= 0 {
		rest := query[idx+len("ns:"):]
		nsFilter, rest = splitFirstField(rest)
		query = strings.TrimSpace(query[:idx] + " " + rest)
	} else if idx := strings.Index(strings.ToLower(query), "namespace:"); idx >= 0 {
		rest := query[idx+len("namespace:"):]
		nsFilter, rest = splitFirstField(rest)
		query = strings.TrimSpace(query[:idx] + " " + rest)
	}
	filtered := make([]toolSearchEntry, 0, len(entries))
	if nsFilter != "" {
		for _, e := range entries {
			if toolSearchMatchesNamespace(e, nsFilter) {
				filtered = append(filtered, e)
			}
		}
	} else {
		filtered = append(filtered, entries...)
	}

	// 3) /regex/ 正则匹配。
	if len(query) >= 2 && strings.HasPrefix(query, "/") && strings.HasSuffix(query, "/") {
		pattern := query[1 : len(query)-1]
		re, err := regexp.Compile("(?i)" + pattern)
		if err != nil {
			return &tool.ToolResult{Content: fmt.Sprintf("无效正则 /%s/: %v", pattern, err), IsError: true}, nil
		}
		var lines []string
		total := 0
		for _, e := range filtered {
			if re.MatchString(e.name) || re.MatchString(e.desc) {
				total++
				if len(lines) < maxResults {
					lines = append(lines, toolSearchFormatLine(e, toolSearchDescChars))
				}
			}
		}
		if total == 0 {
			return &tool.ToolResult{Content: fmt.Sprintf("未找到与 /%s/ 匹配的工具。", pattern)}, nil
		}
		return &tool.ToolResult{Content: toolSearchBudgetJoin(lines, total)}, nil
	}

	// 4) 普通查询: 空查询 (仅 ns 过滤) 列出命名空间内工具; 非空走 BM25 + 覆盖 + 子串。
	total := len(filtered)
	if query == "" {
		lines := make([]string, 0, min(len(filtered), maxResults))
		for i := 0; i < len(filtered) && i < maxResults; i++ {
			lines = append(lines, toolSearchFormatLine(filtered[i], toolSearchDescChars))
		}
		return &tool.ToolResult{Content: toolSearchBudgetJoin(lines, total)}, nil
	}

	docs := make([]tool.Doc, len(filtered))
	for i, e := range filtered {
		docs[i] = tool.Doc{Name: e.name, Text: e.desc}
	}
	var subMatches []tool.Ranked
	for i, e := range filtered {
		if strings.Contains(strings.ToLower(e.name+" "+e.desc), lowerQuery) {
			subMatches = append(subMatches, tool.Ranked{Idx: i, Score: 1})
		}
	}
	lists := [][]tool.Ranked{
		tool.RankBM25(query, docs),
		tool.RankCoverage(query, docs),
		subMatches,
	}
	fused := tool.FuseRRF(lists)
	if len(fused) == 0 {
		return &tool.ToolResult{Content: fmt.Sprintf("未找到与 %q 匹配的工具。", in.Query)}, nil
	}
	total = len(fused)
	lines := make([]string, 0, min(len(fused), maxResults))
	for i := 0; i < len(fused) && i < maxResults; i++ {
		idx := fused[i].Idx
		if idx >= 0 && idx < len(filtered) {
			lines = append(lines, toolSearchFormatLine(filtered[idx], toolSearchDescChars))
		}
	}
	return &tool.ToolResult{Content: toolSearchBudgetJoin(lines, total)}, nil
}

func splitFirstField(s string) (field, rest string) {
	s = strings.TrimSpace(s)
	for i, r := range s {
		if r == ' ' || r == '\t' || r == '\n' {
			return s[:i], s[i:]
		}
	}
	return s, ""
}

// toolSearchBudgetJoin 拼接结果并施加动态输出预算 (字符数上限)。
// total 是命中总数, 用于在截断时提示还有多少条未展示。
func toolSearchBudgetJoin(lines []string, total int) string {
	var sb strings.Builder
	written := 0
	shown := 0
	for _, line := range lines {
		if shown > 0 && sb.Len()+len(line)+1 > toolSearchMaxOutputChars {
			break
		}
		if sb.Len()+len(line)+1 > toolSearchMaxOutputChars {
			// 单行超预算: 硬截断, 保证绝不突破上限。
			lineRunes := []rune(line)
			if len(lineRunes) > toolSearchMaxOutputChars {
				line = string(lineRunes[:toolSearchMaxOutputChars])
			}
		}
		if shown > 0 {
			sb.WriteByte('\n')
			written++
		}
		sb.WriteString(line)
		written += len(line)
		shown++
	}
	remaining := total - shown
	if remaining > 0 {
		note := fmt.Sprintf("\n[还有 %d 条未显示；可用更精确的 query 或 max_results 缩小结果]", remaining)
		if sb.Len()+len(note) <= toolSearchMaxOutputChars {
			sb.WriteString(note)
		}
	}
	return sb.String()
}
