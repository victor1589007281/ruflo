// Package prompt 实现系统提示词组装。
// 对应 TS 源码: review/claude/src/utils/systemPrompt.ts
//
//	review/claude/src/constants/prompts.ts
//
// Claude Code 的系统提示词由多个部分组成，按优先级链组装:
//
//	优先级 (从高到低):
//	0. Override system prompt (覆盖一切)
//	1. Coordinator prompt (协调器模式, Manager.CoordinatorPrompt)
//	2. Agent prompt (代理定义的提示词)
//	3. Custom system prompt (--system-prompt 参数)
//	4. Default system prompt (标准 Claude Code 提示词)
//	+ appendSystemPrompt (override 以外各分支可追加)
//
//	Default prompt 的组成部分:
//	- 工具描述 (自动生成)
//	- 环境信息 (OS, shell, cwd)
//	- CLAUDE.md 记忆内容
//	- 行为指南 (编码规范, 文件操作规则)
//	- memdir/MEMORY.md 内容
package prompt

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/memory"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// Manager 提示词管理器
type Manager struct {
	Cwd               string
	CustomPrompt      string // --system-prompt
	AppendPrompt      string // --append-system-prompt
	OverridePrompt    string // 覆盖提示词
	CoordinatorPrompt string // 协调器模式系统提示 (优先级低于 Override、高于 Agent)
	MemoryLoader      *memory.Loader
	AgentPrompt       string // 代理定义的提示词
	// HookConfigs 非空时在默认提示词中追加已配置 hooks 列表
	HookConfigs []types.HookConfig
	// DreamMemoryDir dream 记忆目录 (.claude/memory/)
	// 非空时，加载 consolidated.md 和 index.md 到系统提示词
	DreamMemoryDir string
	// Model 当前主循环模型名 (可选，供环境块展示)
	Model string
	// SkillListing 可选的技能清单，通常来自 skills.Registry.FormatListing()。
	SkillListing string
	// DisableSkillListing 为 true 时不注入技能目录清单（供 --no-inject 评测对照组使用）。
	DisableSkillListing bool
	// ProductName 产品显示名 (空则默认 "Claude Code (Go)")
	ProductName string
	// FastMode 是否启用快速/精简模式 (环境块展示)
	FastMode bool
	// ShowEnvironmentDate 是否在 <environment> 块里写当前日期 (默认关)。
	//
	// 为什么默认关: 日期行排在系统提示**靠前**的位置, 而它每跨一天就变一次 ——
	// 一变, 它之后的整段前缀全部作废 (工具说明 / 记忆 / 角色指令)。对按次计费的
	// 提示缓存来说, 这等于每天固定"重算一次全部前缀", 且发生在所有会话上。
	//
	// 更关键的是: 多数业务场景**根本不需要知道今天是几号**。面试平台这类
	// "分析一段固定文本、产出结构化结果"的任务里日期是纯噪声。所以交给业务按场景
	// 开: 需要时效的 (日程/新闻/行情) 显式打开, 其余保持关闭。
	ShowEnvironmentDate bool
	// WeakModelHints 弱模型规划指引 (方案三 L6b): 在默认 prompt 的 plan_mode 段后
	// 注入 <planning_checklist>——先列 3-7 条计划再动手、失败换策略、收尾即停。
	WeakModelHints bool
	// ExperienceHints 经验卡注入段 (方案三 L7): 非空时在 long_term_memory 后
	// 注入 <experience> 块。由调用方用 learners.RetrieveExperience 预渲染。
	ExperienceHints string
}

// NewManager 创建提示词管理器
func NewManager(cwd string) *Manager {
	return &Manager{
		Cwd:          cwd,
		MemoryLoader: memory.NewLoader(cwd),
	}
}

// BuildEffectiveSystemPrompt 构建有效的系统提示词。
// 对应 TS: utils/systemPrompt.ts 中的 buildEffectiveSystemPrompt()
//
// 优先级链算法:
//
//	override > coordinator > agent > custom > default；append 在除 override 外各分支末尾追加。
func (m *Manager) BuildEffectiveSystemPrompt(tools *tool.Registry) []string {
	if m.OverridePrompt != "" {
		return []string{m.OverridePrompt}
	}

	// 环境段（含 Working Directory 绝对路径）在自定义/Agent 分支同样不可缺省：
	// 否则模型不知道 cwd 在哪里，只能靠额外 Bash pwd 试探或猜绝对路径。
	// 放在 prompt 之后、技能/MCP/append 之前，cwd 在会话内稳定且默认不含日期，不破坏前缀缓存。
	if m.CoordinatorPrompt != "" {
		result := []string{m.CoordinatorPrompt, buildEnvironmentSection(m) + buildToolNamingNote(tools)}
		if m.AppendPrompt != "" {
			result = append(result, m.AppendPrompt)
		}
		return result
	}

	if m.AgentPrompt != "" {
		result := []string{m.AgentPrompt, buildEnvironmentSection(m) + buildToolNamingNote(tools)}
		if m.AppendPrompt != "" {
			result = append(result, m.AppendPrompt)
		}
		return result
	}

	if m.CustomPrompt != "" {
		result := []string{m.CustomPrompt, buildEnvironmentSection(m) + buildToolNamingNote(tools)}
		mcpGuidance := m.buildMCPGuidance(tools)
		if mcpGuidance != "" {
			result = append(result, mcpGuidance)
		}
		// 技能清单与 MCP 引导同类: 它是**能力目录**, 不是人设。自定义 systemPrompt
		// 换掉的是"它是谁", 不该顺手把"它能调什么"一起换没 —— 模型不知道技能名,
		// Skill 工具就永远调不出来 (工具已注册, 只是没人知道该叫什么)。
		// 实测 (2026-11-28): 全局 config.json 配了 365 字符的 systemPrompt, CLI 路径的
		// system 便只剩这一段, 6 个用户级技能从未进入任何一次请求, Skill 路由基准
		// 100% 必错 —— 而日志、工具面、装配自报看起来全都正常。
		if m.SkillListing != "" && !m.DisableSkillListing {
			result = append(result, m.SkillListing)
		}
		if m.AppendPrompt != "" {
			result = append(result, m.AppendPrompt)
		}
		return result
	}

	defaultPrompt := m.buildDefaultSystemPrompt(tools)
	result := []string{defaultPrompt}
	if m.AppendPrompt != "" {
		result = append(result, m.AppendPrompt)
	}
	return result
}

// buildDefaultSystemPrompt 构建默认系统提示词。
// 对应 TS: constants/prompts.ts 中的 getSystemPrompt()
//
// 组装顺序:
//  1. 身份声明
//  2. 环境信息 (OS, date, cwd, shell)
//  3. 工具使用指南
//  4. CLAUDE.md 记忆内容
//  5. 行为准则 (代码编写、文件操作、安全)
func (m *Manager) buildDefaultSystemPrompt(tools *tool.Registry) string {
	var sb strings.Builder

	// 身份声明
	sb.WriteString("You are Claude, an AI coding assistant created by Anthropic.\n")
	sb.WriteString("You are operating in a coding environment where you can use tools to help the user.\n\n")

	sb.WriteString(buildEnvironmentSection(m))

	if len(m.HookConfigs) > 0 {
		sb.WriteString(buildHooksSection(m.HookConfigs))
	}

	// 工具列表
	var mcpTools []string
	var builtinTools []string
	sb.WriteString("<available_tools>\n")
	// 13.7-P0: available_tools 段与 API 广告面同口径 —— 池内未加载资产不写进
	// system prompt (模型侧声明面 = API 工具表 = 已加载面 + 池外 + 包装三件)。
	// 池未挂载 (默认关) 时 Pool() 为 nil, Advertised 恒 true, 行为零变化。
	for _, t := range tools.All() {
		name := t.Name()
		if !tools.Pool().Advertised(name) {
			continue
		}
		desc := firstLine(t.Description())
		sb.WriteString(fmt.Sprintf("- %s: %s\n", name, desc))
		if strings.HasPrefix(name, "mcp_") {
			mcpTools = append(mcpTools, name)
		} else {
			builtinTools = append(builtinTools, name)
		}
	}
	sb.WriteString("</available_tools>\n\n")

	if m.SkillListing != "" && !m.DisableSkillListing {
		sb.WriteString(m.SkillListing)
		sb.WriteString("\n")
	}

	// 工具使用指南
	sb.WriteString("<tool_usage>\n")
	sb.WriteString("- Use Read to read files, not shell cat/head/tail\n")
	sb.WriteString("- Use Write to create files, not shell echo/cat heredoc\n")
	sb.WriteString("- Use StrReplace to edit files, not shell sed/awk\n")
	sb.WriteString("- Use Grep to search code, not shell grep\n")
	sb.WriteString("- Use Glob to find files by pattern, not shell find\n")
	sb.WriteString("- Multiple parallel tool calls are encouraged when independent\n")
	sb.WriteString("</tool_usage>\n\n")

	// MCP 工具使用引导 (当有 MCP 工具时)
	if len(mcpTools) > 0 {
		sb.WriteString("<mcp_tool_guidance>\n")
		sb.WriteString("You have MCP (Model Context Protocol) tools available. These are EXTERNAL tools from connected servers.\n\n")
		sb.WriteString("IMPORTANT rules for using MCP tools:\n")
		sb.WriteString("1. MCP tools are for COORDINATION and EXTERNAL services, not for replacing built-in tools.\n")
		sb.WriteString("2. For complex tasks that involve MCP tools, DECOMPOSE the task into steps:\n")
		sb.WriteString("   - First understand what needs to be done\n")
		sb.WriteString("   - Use MCP tools to coordinate or fetch external data\n")
		sb.WriteString("   - Use built-in tools (Read, Write, Shell, etc.) for actual file/code operations\n")
		sb.WriteString("3. Do NOT just call one MCP tool and stop. Follow through with the complete workflow.\n")
		sb.WriteString("4. When using swarm/agent MCP tools, you still need to do the actual implementation work.\n")
		sb.WriteString("5. Prefer built-in tools for: file I/O, code search, shell commands, editing.\n")
		sb.WriteString("6. Use MCP tools for: external service integration, swarm coordination, memory retrieval.\n")
		sb.WriteString("</mcp_tool_guidance>\n\n")
	}

	sb.WriteString(buildSessionToolHints(tools))

	// 行为准则
	// 对应 TS: prompts.ts 中的 getSimpleToneAndStyleSection() + getActionsSection()
	sb.WriteString("<guidelines>\n")
	sb.WriteString("- Always read files before editing them\n")
	sb.WriteString("- Prefer editing existing files over creating new ones\n")
	sb.WriteString("- Never commit secrets or credentials\n")
	sb.WriteString("- Fix linter errors you introduce\n")
	sb.WriteString("- Only use emojis if explicitly requested\n")
	sb.WriteString("- Be concise; avoid unnecessary commentary\n")
	sb.WriteString("- Execute risky operations (delete, overwrite, git push) only with confirmation\n")
	sb.WriteString("</guidelines>\n\n")

	// Plan Mode 自动切换引导
	// 对应 TS: planModeV2.ts 中的 auto-plan 行为
	sb.WriteString("<plan_mode>\n")
	sb.WriteString("For complex tasks (multi-file changes, architectural decisions, large refactors):\n")
	sb.WriteString("1. Call EnterPlanMode first to enter read-only exploration mode\n")
	sb.WriteString("2. Read relevant files, analyze the codebase, design your approach\n")
	sb.WriteString("3. Call ExitPlanMode with a clear plan summary\n")
	sb.WriteString("4. Then execute the plan step by step\n")
	sb.WriteString("Skip plan mode for simple, single-file changes.\n")
	sb.WriteString("</plan_mode>\n\n")

	// 方案三 L6b: 弱模型 checklist 规划指引 (冻结权重的推理时脚手架)。
	// 显式计划为弱模型提供外部状态, 减少长轨迹迷失; 三条纪律直接对治
	// 本地小模型的三大高发失败: 不规划就动手 / 失败原样重试 / 完成不收尾。
	if m.WeakModelHints {
		sb.WriteString("<planning_checklist>\n")
		sb.WriteString("For any non-trivial task:\n")
		sb.WriteString("1. FIRST output a numbered plan of 3-7 concrete steps (one tool action per step).\n")
		sb.WriteString("2. Execute steps in order; after each tool result, note which step you are on.\n")
		sb.WriteString("3. If a tool call fails, read the error and CHANGE your approach; never repeat the same call unchanged.\n")
		sb.WriteString("4. When all steps are done, reply with a short final summary and STOP calling tools.\n")
		sb.WriteString("</planning_checklist>\n\n")
	}

	// CLAUDE.md 记忆内容
	// 对应 TS: prompts.ts 中整合 claudemd 的部分
	memoryFiles := m.MemoryLoader.LoadAll()
	if len(memoryFiles) > 0 {
		memoryPrompt := memory.BuildMemoryPrompt(memoryFiles)
		sb.WriteString(memoryPrompt)
	}

	// [NEW] Dream 长期记忆
	// 对应 TS: getAutoMemoryContent → MEMORY.md 注入到 user context
	if m.DreamMemoryDir != "" {
		dreamContent := loadDreamMemories(m.DreamMemoryDir)
		if dreamContent != "" {
			sb.WriteString("<long_term_memory>\n")
			sb.WriteString("The following is consolidated knowledge from past sessions:\n\n")
			sb.WriteString(dreamContent)
			sb.WriteString("</long_term_memory>\n\n")
		}
	}

	// 方案三 L7: 经验卡注入 (检索已由调用方完成, 这里只做落位)
	if strings.TrimSpace(m.ExperienceHints) != "" {
		sb.WriteString(m.ExperienceHints)
	}

	return sb.String()
}

// buildToolNamingNote 给自定义 systemPrompt 分支补一行权威工具名对照：用户级 config 里的
// systemPrompt 常写 "Edit/Task"，而线上注册名是 StrReplace/Agent，明确映射可避免盲调别名。
func buildToolNamingNote(tools *tool.Registry) string {
	if tools == nil || tools.Count() == 0 {
		return ""
	}
	var lines []string
	if _, ok := tools.Get("StrReplace"); ok {
		lines = append(lines, "Edit files with StrReplace (canonical tool name; prompts mentioning Edit refer to this tool).")
	}
	if _, ok := tools.Get("Agent"); ok {
		lines = append(lines, "Delegate sub-work with Agent (canonical tool name; prompts mentioning Task refer to this tool).")
	}
	if tools.Pool() != nil {
		lines = append(lines, "Deferred tools (market/finance, computer use, media, DeepResearch, LSP, etc.) can be found with pool_search and loaded with pool_load.")
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n<tool_name_conventions>\n" + strings.Join(lines, "\n") + "\n</tool_name_conventions>\n"
}

// buildEnvironmentSection 组装 <environment> 块：OS、日期、cwd、shell、git、模型、产品名、快速模式。
func buildEnvironmentSection(m *Manager) string {
	var sb strings.Builder
	sb.WriteString("<environment>\n")
	product := m.ProductName
	if product == "" {
		product = "Claude Code (Go)"
	}
	sb.WriteString(fmt.Sprintf("Product: %s\n", product))
	if m.Model != "" {
		sb.WriteString(fmt.Sprintf("Model: %s\n", m.Model))
	}
	sb.WriteString(fmt.Sprintf("OS: %s %s\n", runtime.GOOS, runtime.GOARCH))
	// 日期是**可选的**: 它每天变一次, 而它后面还有工具说明/记忆/角色指令 ——
	// 排在这里等于让整段前缀每天作废一回。时间无关的场景 (如面试平台的 JD 分析、
	// 题库生成) 不需要它, 默认不写; 需要时效的场景显式打开 ShowEnvironmentDate。
	if m.ShowEnvironmentDate {
		sb.WriteString(fmt.Sprintf("Date: %s\n", time.Now().Format("2006-01-02")))
	}
	sb.WriteString(fmt.Sprintf("Working Directory: %s\n", m.Cwd))
	if shell := os.Getenv("SHELL"); shell != "" {
		sb.WriteString(fmt.Sprintf("Shell: %s\n", shell))
	}
	if m.FastMode {
		sb.WriteString("Fast mode: enabled\n")
	} else {
		sb.WriteString("Fast mode: disabled\n")
	}
	if gitBranch := getGitBranch(m.Cwd); gitBranch != "" {
		sb.WriteString(fmt.Sprintf("Git Branch: %s\n", gitBranch))
	}
	sb.WriteString("</environment>\n\n")
	return sb.String()
}

// buildHooksSection 列出已配置的 hook 事件与命令，便于模型知晓生命周期扩展点。
func buildHooksSection(configs []types.HookConfig) string {
	var sb strings.Builder
	sb.WriteString("<configured_hooks>\n")
	for _, h := range configs {
		cmd := h.Command
		if len(cmd) > 120 {
			cmd = cmd[:117] + "..."
		}
		sb.WriteString(fmt.Sprintf("- event=%s timeout_ms=%d command=%q\n", h.Event, h.Timeout, cmd))
	}
	sb.WriteString("</configured_hooks>\n\n")
	return sb.String()
}

// buildSessionToolHints 根据当前注册的工具名生成本会话专用提示 (与静态 tool_usage 互补)。
func buildSessionToolHints(tools *tool.Registry) string {
	if tools == nil || tools.Count() == 0 {
		return ""
	}
	hints := map[string]string{
		"Read":        "Use Read to inspect file contents instead of Shell cat/head/tail.",
		"Write":       "Use Write for new files or full rewrites instead of shell redirection/heredoc.",
		"StrReplace":  "Use StrReplace for surgical edits instead of sed/awk one-liners.",
		"Rewind":      "Use Rewind to undo a file edit that turned out wrong — every Write/StrReplace is checkpointed, so it still works many turns later. Do not hand-revert from memory.",
		"Glob":        "Use Glob for path patterns instead of find(1) when possible.",
		"Grep":        "Use Grep for repository search instead of spawning shell grep/rg.",
		"Bash":        "Reserve Bash for operations that have no first-class tool; prefer file tools when applicable.",
		"TodoWrite":   "Use TodoWrite to track multi-step tasks and mark progress.",
		"TaskCreate":  "Use TaskCreate to break work into trackable sub-tasks.",
		"TaskUpdate":  "Use TaskUpdate to advance structured sub-tasks.",
		"TaskList":    "Use TaskList to inspect outstanding structured tasks.",
		"TaskGet":     "Use TaskGet to fetch details for a specific task id.",
		"WebFetch":    "Use WebFetch to retrieve URL bodies when you need page content.",
		"WebSearch":   "Use WebSearch for open-web discovery instead of guessing URLs.",
		"SendMessage": "Use SendMessage when coordinating with teammate agents.",
		"TeamCreate":  "Use TeamCreate / team tools for multi-agent sessions when available.",
		"ToolSearch":  "Use ToolSearch to discover lesser-used tools instead of guessing names.",
		"Skill":       "Use Skill to load project-specific skill instructions when present.",
	}
	names := tools.Names()
	nameSet := make(map[string]struct{}, len(names))
	for _, n := range names {
		nameSet[n] = struct{}{}
	}
	var sb strings.Builder
	sb.WriteString("<session_tool_hints>\n")
	sb.WriteString("This session registers the following tools; prefer them as indicated:\n")
	wrote := false
	for _, n := range names {
		if hint, ok := hints[n]; ok {
			sb.WriteString(fmt.Sprintf("- %s\n", hint))
			wrote = true
		}
	}
	// 通用子任务提示：若存在 Agent 相关工具名变体
	if _, ok := nameSet["Agent"]; ok {
		sb.WriteString("- Use Agent for delegated sub-work rather than overloading a single turn.\n")
		wrote = true
	}
	if !wrote {
		sb.WriteString("- Follow <tool_usage> and <available_tools> for this session.\n")
	}
	if tools.Pool() != nil {
		sb.WriteString("- More tools (computer use, market/finance, media generation, DeepResearch, LSP, cron, teams, extra memory/code_intel tools) are deferred: call pool_search to find them and pool_load to load their schema (or call a known tool name directly).\n")
	}
	sb.WriteString("</session_tool_hints>\n\n")
	return sb.String()
}

// buildMCPGuidance 提取 MCP 工具引导段，供 CustomPrompt 模式追加。
func (m *Manager) buildMCPGuidance(tools *tool.Registry) string {
	if tools == nil {
		return ""
	}
	var mcpTools []string
	for _, t := range tools.All() {
		if strings.HasPrefix(t.Name(), "mcp_") {
			mcpTools = append(mcpTools, t.Name())
		}
	}
	if len(mcpTools) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<mcp_tool_guidance>\n")
	sb.WriteString("You have MCP (Model Context Protocol) tools available. These are EXTERNAL tools from connected servers.\n\n")
	sb.WriteString("IMPORTANT rules for using MCP tools:\n")
	sb.WriteString("1. MCP tools are for COORDINATION and EXTERNAL services, not for replacing built-in tools.\n")
	sb.WriteString("2. For complex tasks that involve MCP tools, DECOMPOSE the task into steps.\n")
	sb.WriteString("3. Do NOT just call one MCP tool and stop. Follow through with the complete workflow.\n")
	sb.WriteString("4. When using swarm/agent MCP tools, you still need to do the actual implementation work.\n")
	sb.WriteString("5. Prefer built-in tools for: file I/O, code search, shell commands, editing.\n")
	sb.WriteString("6. Use MCP tools for: external service integration, swarm coordination, memory retrieval.\n")
	sb.WriteString("</mcp_tool_guidance>\n")
	return sb.String()
}

// firstLine 返回字符串的第一行
func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx]
	}
	return s
}

// loadDreamMemories 加载 dream 记忆文件
// 优先读 consolidated.md (LLM 整理结果)，否则读所有 memory-*.md
func loadDreamMemories(dir string) string {
	// 优先读取 LLM 整理的结果
	consolidated := filepath.Join(dir, "consolidated.md")
	if data, err := os.ReadFile(consolidated); err == nil {
		content := string(data)
		if len(content) > 25000 {
			content = content[:25000] + "\n...(truncated)"
		}
		return content
	}

	// 回退到读取 memory-*.md 文件
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}

	var sb strings.Builder
	totalBytes := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") || entry.Name() == "index.md" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		content := string(data)
		if len(content) > 2000 {
			content = content[:2000] + "..."
		}
		if totalBytes+len(content) > 25000 {
			break
		}
		sb.WriteString(content)
		sb.WriteString("\n\n")
		totalBytes += len(content)
	}
	return sb.String()
}

// getGitBranch 获取当前 git 分支名
// 对应 TS: computeSimpleEnvInfo() 中的 git 检测逻辑
func getGitBranch(cwd string) string {
	// 先检查是否是 git 仓库
	if _, err := os.Stat(filepath.Join(cwd, ".git")); os.IsNotExist(err) {
		return ""
	}
	cmd := exec.Command("git", "-C", cwd, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
