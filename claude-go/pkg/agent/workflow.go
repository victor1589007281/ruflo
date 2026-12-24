// Workflow — 多 Agent 协作工作流模式。
//
// 三种核心模式 (参考 CrewAI + LangGraph + AutoGen):
//
//  1. Pipeline (开发): Architect → Coder → Reviewer → Tester (串行依赖)
//  2. Fan-Out (调研): Researcher₁ ∥ Researcher₂ → Synthesizer (并行汇聚)
//  3. Adversarial (辩论): Proposer ↔ Opponent × N轮 → Judge (对抗决策)
//
// 工作流执行器按 stage 依赖拓扑排序, 自动传递上下文。
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/anthropic/claude-go/pkg/evolution/tracestore"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/graph"
	"github.com/anthropic/claude-go/pkg/logging"
	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/observability"
	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/session"
	"github.com/anthropic/claude-go/pkg/textutil"
	"github.com/anthropic/claude-go/pkg/trace"
)

// stageTimeout 单阶段执行超时 (防止 agent 无限循环)
const stageTimeout = 10 * time.Minute

// maxWorkflowParallelDefault 默认 workflow 层并行上限
const maxWorkflowParallelDefault = 6

// stageRetryMaxRetries 阶段级重试次数 (API 瞬态错误自动恢复)
const stageRetryMaxRetries = 3

// stageRateLimitMaxRetries 429 限流路径的硬上限 (design/01 §1.2-4 P0 止血):
// 历史上限流分支 `continue` 无限循环, 仅靠上层 context/watchdog 兜底;
// 现按每次 30-120s 退避 × 20 次 ≈ 最长 ~40min 的等待耐心, 超过即判失败交上层。
const stageRateLimitMaxRetries = 20

// outerRetryDrivenKey 标记"重试由 Coordinator 恢复路径驱动"的 context 键。
// Coordinator.executeStageWithRetry(最多 maxRetries 次) 会经 ExecuteSingleStage
// 进入本文件的 executeStageWithRetry(又 3 次 + 429 无限), 两层叠加把重试放大
// (design/01 §1.2-4)。外层在 ctx 打标后, 内层退化为单次尝试(仅保留输出校验
// 的快速修正重试), 消除乘法效应。
type outerRetryDrivenKey struct{}

// WithOuterRetryDriven 供 Coordinator 在恢复路径标记 ctx。
func WithOuterRetryDriven(ctx context.Context) context.Context {
	return context.WithValue(ctx, outerRetryDrivenKey{}, true)
}

// isOuterRetryDriven 判断本次执行是否由 Coordinator 恢复路径驱动 (见 outerRetryDrivenKey)。
func isOuterRetryDriven(ctx context.Context) bool {
	v, _ := ctx.Value(outerRetryDrivenKey{}).(bool)
	return v
}

// dedicatedExecutorModes 列出在 WorkflowExecutor.Execute 中拥有专用执行器、
// 必须经 executor 分发的模式。Coordinator.RunWithRecovery 据此路由, 取代历史上
// 与本文件 Execute switch 各自维护的第二张模式表——两表不同步曾导致
// app_composite/game_composite 被静默降级为普通 pipeline 恢复路径
// (design/01 §1.2-1)。新增专用模式时: 在 Execute 加 case + 本表加一行, 同文件
// 相邻可见, 不再跨文件漂移。pipeline/fanout 故意不在表内——fanout 目前是
// pipeline 的空壳转调, 走 Coordinator 的检查点恢复路径收益更大。
var dedicatedExecutorModes = map[string]bool{
	"adversarial":      true,
	"adversarial_dev":  true,
	"orchestrated":     true,
	"trading_debate":   true,
	"creative_media":   true,
	"novel_writing":    true,
	"swarm_novel":      true,
	"plot_simulate":    true,
	"plot_predict":     true,
	"ensemble_extract": true,
	"review_panel":     true,
	"app_composite":    true,
	"game_composite":   true,
	"graph":            true, // 图引擎自带 Journal 恢复, 不走 pipeline 检查点路径
}

// ModeHasDedicatedExecutor 供 Coordinator 判断是否走 executor 专用分发。
func ModeHasDedicatedExecutor(mode string) bool {
	return dedicatedExecutorModes[mode]
}

// stageRetryBaseDelay 重试基础退避时间
const stageRetryBaseDelay = 3 * time.Second

// stageRetryMaxDelay 重试最大退避时间
const stageRetryMaxDelay = 120 * time.Second

// antiLoopDirective 防死循环指令，注入到所有 agent prompt 中
const antiLoopDirective = `
## CRITICAL — 防死循环规则
- 你正在参与一个自动化工作流，每个阶段只执行一次。
- 如果上一轮输出已被接受，直接返回上一轮内容，不要重新生成。
- 不要反复解释、道歉或自我修正已通过的步骤。
`

// codeIntelDirective 代码分析铁律: 强制"先索引后精读", 注入到代码类 agent prompt,
// 取代对大仓库的 Read/Grep/Glob 地毯式扫描, 大幅节省 token。
const codeIntelDirective = `
## CRITICAL — 代码分析铁律 (必须遵守, 否则浪费大量 token)
分析任何代码仓库 (尤其大型仓库) 时:
1. **先索引后精读**: 先用 code_intel_status 确认索引就绪; 未就绪则用 code_intel_init 建一次索引 (由外部 CLI 完成, 不消耗 LLM token)。
2. **用知识图谱精准定位**: 用 code_intel_query 以自然语言查询相关执行流/符号/调用关系/影响面, 拿到精确文件与位置。
3. **只精读命中文件**: 仅对 code_intel_query 指向的少量文件做 Read (尽量带行号范围)。
4. **严禁地毯式扫描**: 不要用 Glob/Grep/Read 遍历整个仓库; code_intel_query 已能回答时不要再翻文件。
`

// isCodeAnalysisRole 判定角色是否为"代码类"(需要读/分析源码), 用于决定是否注入 codeIntelDirective。
func isCodeAnalysisRole(role *RoleDef) bool {
	if role == nil {
		return false
	}
	hay := strings.ToLower(role.Name + " " + role.Description + " " + strings.Join(role.Tags, " "))
	for _, kw := range []string{"source", "code", "源码", "coder", "architect", "review", "tester", "implement", "debug", "refactor", "analyst"} {
		if strings.Contains(hay, kw) {
			return true
		}
	}
	return false
}

// maxDepOutputLen 每个依赖阶段输出注入 prompt 的最大字符数, 防止上下文膨胀。
const maxDepOutputLen = 1500

// mysqlBuildState MySQL 编译状态跟踪 (避免重复 cmake configure)。
var mysqlBuildState = struct {
	sync.Mutex
	configured map[string]bool
}{
	configured: make(map[string]bool),
}

// mysqlEssentialTargets MySQL 首次编译必须构建的最小核心目标。
var mysqlEssentialTargets = []string{
	"mysys",     // 底层系统库
	"clientlib", // MySQL 客户端库
	"heap",      // MEMORY 存储引擎
	"csv",       // CSV 存储引擎
	"innobase",  // InnoDB 存储引擎
	"myisam",    // MyISAM 存储引擎
}

// workflowRegistry 工作流名 → 构造函数. 注意: 工作流定义本身不带状态,
// 每次按需 new 一份, 避免不同 team 之间共享同一 WorkflowDef 引用.
var workflowRegistry = map[string]func() *WorkflowDef{
	"development":                  developmentWorkflow,
	"dev-flow":                     devFlowWorkflow,
	"app":                          appCompositeWorkflow,
	"game":                         gameCompositeWorkflow,
	"code-review":                  codeReviewWorkflow,
	"planning-audit":               planningAuditWorkflow,
	"planning-forge":               planningForgeWorkflow,
	"testing":                      testingWorkflow,
	"creative-v2":                  creativeV2Workflow,
	"trading-v2":                   tradingV2Workflow,
	"sector-scan":                  sectorScanWorkflow,
	"industry-map":                 industryMapWorkflow,
	"novel-v2":                     novelV2Workflow,
	"novel-v3":                     novelV3Workflow,
	"plot-simulate":                plotSimulateWorkflow,      // 剧情模拟/演化 (swarm_intel.Simulate)
	"plot-predict":                 plotPredictWorkflow,       // 走向群体评估 (swarm_intel.Predict)
	"graph-extract-swarm":          graphExtractSwarmWorkflow, // 合议图谱抽取 (FanOut + 投票融合)
	"review-panel":                 reviewPanelWorkflow,       // 合议评审团 (FanOut + 截尾均值)
	"ml-training":                  mlTrainingWorkflow,
	"hiring":                       hiringWorkflow,
	"parenting":                    parentingWorkflow,
	"research":                     researchWorkflow,
	"finance":                      financeWorkflow,
	"mr-worker":                    mrWorkerWorkflow,        // market-radar 手脚(gemma), 单 agent
	"quant-strategist":             quantStrategistWorkflow, // market-radar 大脑(kimi), 单 agent
	"mr-chain":                     mrChainWorkflow,         // market-radar 产业链建模(kimi), 单 agent
	"techblog":                     techBlogWorkflow,
	"creative":                     creativeWorkflow,
	"manager-lab-rehearsal-npc":    managerLabRehearsalNPCWorkflow,
	"manager-lab-rehearsal-critic": managerLabRehearsalCriticWorkflow,
	"manager-lab-simulation-v2":    managerLabSimulationV2Workflow,
	"harness-evo":                  harnessEvoWorkflow,       // 目录元数据; 真实执行 = 专用进化引擎 (dashboard /api/harness-evo/runs)
	"repo-cartographer":            repoCartographerWorkflow, // 目录元数据; 真实执行 = webapp 宿主侧 spawn bin/run_agent.py
}

// BuiltinWorkflowNames 列出全部内置工作流名 (排序)。
//
// 单独提出来是给自检用的: 自检要遍历的正是"内置"这一档, 而**内置的名字只能从
// 这张表里问** —— 从 ListWorkflows() 反推 (减去 custom) 会把"某个内置构造器返回
// 了 nil"这种情形悄悄漏掉, 而那种情形恰好是自检最该报的。
func BuiltinWorkflowNames() []string {
	out := make([]string, 0, len(workflowRegistry))
	for n := range workflowRegistry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// WorkflowDefFromBuiltin 取一份内置工作流的**全新副本** (不存在返回 nil)。
func WorkflowDefFromBuiltin(name string) *WorkflowDef {
	f, ok := workflowRegistry[name]
	if !ok {
		return nil
	}
	return f()
}

// BuiltinWorkflowIssue 一条内置工作流的自检结果。
type BuiltinWorkflowIssue struct {
	Name     string
	Hard     string   // 硬错 (空 = 无)
	Warnings []string // 降级告警
	// Stages 本次**真正检查过**的 stage 数。
	//
	// 有它的理由: 一部分内置 (graph-extract-swarm / review-panel / plot-predict /
	// plot-simulate) 的 stage 活在各自的图模板里, WorkflowDef.Stages 本来就是空的 ——
	// 它们一个 stage 都查不到。若只报"无硬错无告警", 那种"0 条问题"与"0 个被检查
	// 对象"在输出上完全同形 ([[empty-hard-gate-set-is-vacuous-truth]])。消费方据此
	// 能如实报出"共 N 条, 其中 M 条不在此处定义, 无从检查"。
	Stages int
}

// AuditBuiltinWorkflows 让内置工作流走**内置适用的那条校验路径**并回报 (21.8.12 W4)。
//
// ---------------------------------------------------------------------------
// 为什么内置需要这一条
// ---------------------------------------------------------------------------
//
// 内置是唯一零校验的路径: 动态工作流在注册/装载时必过 Validate, 而内置定义是
// 直接写进 workflowRegistry 的 Go 字面量 —— 它们从来没有任何一步问过"这个 stage
// 的 agent 在角色表里吗"。
//
// 而它们恰恰是问题最集中的一批: 内置定义里 stage 的 Agent 写的是角色名, 这张表
// 与角色注册表是**两份独立的字面量**, 谁改了一边另一边不会有任何提示。改名 D2
// (Role → Agent) 之所以要改 188 处字面量, 根源就在这里。
//
// 内置**不能**因为校验不过就拒绝装载 (那是几十条里的一条坏了, 其余不该受影响,
// 而且内置定义编译期就固定了, 拒绝装载没有可修的动作)。所以这里只回报, 不阻断:
// 由调用方决定打到日志里还是 doctor 的检查项里。
//
// ★ 不缓存结果: 角色注册表可以随会话变 (/cwd 会重建), 缓存的审计结果会与"现在
// 这张表"脱节 —— 而脱节的审计报告比没有更糟, 它是一份看起来确定的错误答案。
//
// ---------------------------------------------------------------------------
// ★ 为什么调 ValidateStagesOnly 而不是 ValidateAll
// ---------------------------------------------------------------------------
//
// ValidateAll 有三道闸门**只对本进程执行的定义成立**, 拿它们卡内置会造出固定的误报:
//
//   - `mode ∈ dynamicModes`: 那张表的定义就是"除有伴生硬编码执行器的模式之外"
//     (见其注释)。而内置里恰好有 app_composite / creative_media / game_composite /
//     novel_writing / swarm_novel / trading_debate 这些**有**伴生执行器的模式 ——
//     它们被 dynamicModes 拒是必然的, 不是缺陷。6 条。
//   - `至少一个 stage`: graph-extract-swarm / review-panel / plot-predict /
//     plot-simulate 的 stage 活在各自的图模板里 (workflow_ensemble.go 的
//     ensembleExtractKind 等), WorkflowDef.Stages 本来就是空的。4 条。
//   - `DependsOn 指向已声明的 stage`: novel-v3 的 outline-design 依赖
//     best-narrative / second-narrative / evaluation —— 那是它自己的 Phase B
//     (swarm_intel 模拟) 注入的**数据键**, 不是它声明的阶段。1 条。
//
// 合计 11 条固定误报 (接近内置总数的四成), 而且每次启动都打印。一批永远不变、又永远不修的
// ERROR 只会训练人跳过这一整行输出 —— 那正是 [[steady-error-is-a-filtered-error]]
// 记的失效形态: 真的有一条坏掉时没人看得见。
//
// 所以只跑内置真正适用的那一档 (阶段名 + agent 解析 —— 后者才是内置唯一没人查过的
// 东西)。检查不到的 stage 数如实进 Stages 字段, 而不是让"没有告警"冒充"全都查过了"。
func AuditBuiltinWorkflows(roles *RoleRegistry) []BuiltinWorkflowIssue {
	names := BuiltinWorkflowNames()
	out := make([]BuiltinWorkflowIssue, 0, len(names))
	for _, n := range names {
		def := WorkflowDefFromBuiltin(n)
		if def == nil {
			// 构造器返回 nil 而键还在表里: 这条工作流在 GetWorkflow 上是**不可达**的,
			// 与"没注册"同形 —— 而它占着一个名字, 于是 ListWorkflows 里也不会出现。
			out = append(out, BuiltinWorkflowIssue{Name: n, Hard: "构造函数返回 nil (该工作流不可达)"})
			continue
		}
		warns, err := def.ValidateStagesOnly(roles)
		issue := BuiltinWorkflowIssue{Name: n, Warnings: warns, Stages: len(def.Stages)}
		if err != nil {
			issue.Hard = err.Error()
		}
		out = append(out, issue)
	}
	return out
}

// BuiltinAuditSummary 把自检结果压成几个数 (供启动日志与 doctor 的一行汇总)。
//
// 存在的理由与 BuiltinWorkflowIssue.Stages 同源: 汇总必须同时报出"几条有问题"与
// "几条的 stage 不在此处定义所以无从检查"。只报前者时, 一个全绿的汇总既可能是
// "全都查过且都对", 也可能是"一大半根本没被查" —— 后者会让人对这份自检建立
// 错误的信心, 而它的全部价值就是"内置与角色表有没有脱节"这个判断。
func BuiltinAuditSummary(issues []BuiltinWorkflowIssue) (total, hard, degraded, unchecked int) {
	for _, is := range issues {
		total++
		if is.Hard != "" {
			hard++
		}
		if len(is.Warnings) > 0 {
			degraded++
		}
		if is.Stages == 0 {
			unchecked++
		}
	}
	return
}

// GetWorkflow 获取工作流: 先查内置, 再查运行时注册的动态工作流. 都没有返回 nil.
func GetWorkflow(name string) *WorkflowDef {
	if factory, ok := workflowRegistry[name]; ok {
		return factory()
	}
	return getCustomWorkflow(name)
}

// ListWorkflows 列出所有可用工作流 (内置 + 动态, 按名称排序, 便于 CLI/API 输出稳定).
func ListWorkflows() []WorkflowDef {
	return mergedWorkflowList()
}

// executeFanOut 并行扇出 → 汇聚 (简化版: 直接复用 pipeline 执行)。
func (we *WorkflowExecutor) executeFanOut(ctx context.Context, wf *WorkflowDef, objective string, team *ProductionTeam) ([]StageResult, error) {
	return we.executePipeline(ctx, wf, objective, team)
}

// executeAdversarial 对抗辩论执行 (简化版: 直接复用 pipeline 执行)。
func (we *WorkflowExecutor) executeAdversarial(ctx context.Context, wf *WorkflowDef, objective string, team *ProductionTeam) ([]StageResult, error) {
	return we.executePipeline(ctx, wf, objective, team)
}

type PromptCache struct {
	mu           sync.RWMutex
	staticPrefix string // 不变内容: system prompt + tool defs + repo context
	prefixHash   string // SHA256 用于缓存追踪
	cacheHits    int64  // 命中次数 (同一 prefix 复用)
	cacheMisses  int64  // 未命中 (prefix 变化)
}

// UpdatePrefix 更新静态前缀（对应测试中的 PromptCache API）。
func (p *PromptCache) UpdatePrefix(prefix string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.staticPrefix = prefix
	p.prefixHash = fmt.Sprintf("%x", sha256.Sum256([]byte(prefix)))[:16]
	p.cacheMisses++
}

// BuildPrompt 组合 static + dynamic 内容（对应测试中的 PromptCache API）。
func (p *PromptCache) BuildPrompt(dynamic string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.staticPrefix + "\n" + dynamic
}

// HitRate 返回缓存命中率（供测试/观测使用）。
func (p *PromptCache) HitRate() float64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	total := p.cacheHits + p.cacheMisses
	if total == 0 {
		return 0
	}
	return float64(p.cacheHits) / float64(total)
}

// maxCodeDepOutputLen 代码/HTML 类依赖件注入下游(审查/渲染)stage 时的上限。
// 远大于 maxDepOutputLen: 评审/渲染必须看到完整产物。1500 字符会把 17KB 的 HTML 砍到只剩
// <head>+场景1, 导致 art-director 把"看不到的后续场景"误判成"内容缺失", 对抗循环永不通过。
const maxCodeDepOutputLen = 60000

// looksLikeCodeArtifact 判断依赖输出是否为需完整传递的代码/HTML 产物 (而非可摘要的散文)。
func looksLikeCodeArtifact(s string) bool {
	h := strings.ToLower(s)
	for _, m := range []string{"<!doctype", "<html", "<section", "<svg", "<style", "<script", "```"} {
		if strings.Contains(h, m) {
			return true
		}
	}
	// 严格 JSON 也是**机器产物**, 不是散文。按关键行摘要会把 28K 的审核矩阵
	// 压成 1500 字符的残片, 下游 challenge/adjudicate 拿到的是截断 JSON, 只能
	// 重新审一遍而不是在上一版上修订 —— 实测 planning-audit 的 Deep 路径就是
	// 这样退化成三次独立初审的。合法 JSON 走代码产物通道 (60K 上限)。
	if trimmed := strings.TrimSpace(s); strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return true
	}
	return false
}

// summarizeDependency 为依赖注入选择策略: 代码/HTML 产物保留原文(大上限, 供完整审查/渲染),
// 普通文本走关键行摘要(小上限, 防上下文膨胀)。
func summarizeDependency(output string) string {
	if looksLikeCodeArtifact(output) {
		return textutil.Truncate(output, maxCodeDepOutputLen, "\n...(truncated)")
	}
	return SummarizeOldOutput(output, maxDepOutputLen)
}

// SummarizeOldOutput 把过长输出压成"关键行摘要" (标题/代码声明/决策/结论/推荐/错误行),
// 加 "[摘要] " 前缀返回; 未超长则原样返回。
//
// 注意：兜底分支 result = output[:maxLen] 是按**字节**切, 中文/emoji 混排时可能劈出
// 半个 UTF-8 序列 (上面的摘要分支同样如此)。上游 textutil.Truncate 已按 rune 截,
// 这条路径没有 —— 若下游要直接渲染这段文本, 值得复核。
func SummarizeOldOutput(output string, maxLen int) string {
	if len(output) <= maxLen {
		return output
	}
	lines := strings.Split(output, "\n")
	var summary []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		isKey := strings.HasPrefix(line, "#") || strings.HasPrefix(line, "func ") ||
			strings.HasPrefix(line, "type ") || strings.Contains(line, "决策") ||
			strings.Contains(line, "结论") || strings.Contains(line, "推荐") ||
			strings.Contains(line, "错误") || strings.Contains(line, "FAIL") ||
			strings.HasPrefix(line, "- [") || strings.HasPrefix(line, "│")
		if isKey {
			summary = append(summary, line)
		}
	}
	result := strings.Join(summary, "\n")
	if len(result) > maxLen {
		result = result[:maxLen]
	}
	if result == "" {
		result = output[:maxLen]
	}
	return "[摘要] " + result
}

type WorkflowDef struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Mode        string     `json:"mode"`             // pipeline, fanout, adversarial, adversarial_dev, orchestrated, ...
	Stages      []StageDef `json:"stages,omitempty"` // pipeline/fanout 模式
	Rounds      int        `json:"rounds,omitempty"` // adversarial 模式的对抗轮数

	// 动态工作流(运行时定义)用的声明式元数据。内置工作流通过名字白名单判定门禁(见 teams.go /
	// content_gate.go), 自定义工作流则读下列字段——否则按名字判定会让自定义工作流静默丢门禁。
	ProducesCode bool   `json:"producesCode,omitempty"` // 是否跑编译/测试门禁
	QualityGate  string `json:"qualityGate,omitempty"`  // ""|"content"|"none": 内容质量门禁策略
	Custom       bool   `json:"custom,omitempty"`       // 运行时注册的动态工作流标记

	// Revision 乐观并发版本号 (21.8.12 P3)。每次**改写**一个已注册的动态工作流 +1。
	//
	// 为什么必须有它: 在本次改造之前, 同名 re-POST 走的是 RegisterWorkflow, 它 Lock 之后
	// 直接 `customWFs[name] = &cp` —— **后到者静默覆盖先到者, 双方都不知情**。对一个
	// 工作流定义而言, 这意味着"改写"是不可撤销的: 被覆盖掉的那一版再也拿不回来。
	// 而进化引擎 (learners.Proposal 的 Parent 谱系 + evo_promote/rollback) 的前提正是
	// "旧版本还在, 能回退"。没有版本守卫, 那条回退链在资产这一层是断的。
	//
	// 语义与 pkg/agent.TaskRecord.Revision 逐条一致 (外改者必须携带读到的值, 不匹配即拒),
	// 不新造版本机制 —— 两处语义不一致会让"我按任务那套传了怎么不对"变成一个要分别记住的问题。
	//
	// 0 表示"这份文件写在版本守卫之前"。装载时归一到 1 (见 normalizeRevision),
	// 于是 GET 出去的值永远 ≥1, 客户端拿到的就是可回传的期望值。
	Revision int64 `json:"revision,omitempty"`

	// Graph 本工作流声明的**工作流级**图能力 (21.8.12 P5 / X3)。
	//
	// ---------------------------------------------------------------------------
	// 它补的是 X3 那个缺口: "不用改 env 重启"的那个入口
	// ---------------------------------------------------------------------------
	//
	// 改造前, 图覆盖表只有两个投放面, 而且两个都不适合工作流定义自己用:
	//   - CLAUDE_GO_GRAPH_OVERRIDES=<file.json> —— 要改 env、要重启, 且**全局**一份文件,
	//     一个工作流的声明住在所有工作流共用的文件里;
	//   - RegisterGraphOverride —— 全仓**零生产调用方**。graph_adapter.go 的文件头注释
	//     一直写着它会由"内置或动态工作流注册时一并声明", 而实际上没有任何一处调它:
	//     那是本仓反复出现的"注释里说接上了、代码里没有"的又一例。
	//
	// 于是"给一个自定义工作流派 loop-group / 定图级并发"这件事, 在落盘 JSON 里
	// **根本没有写法** —— 能力齐备 (foldStageGroups 全套在)、也有注入面, 缺的是
	// "随定义走"这一条。这个字段就是那条。
	//
	// 为什么这里只声明**工作流级**的四个, 阶段级的九个不在这里: 它们已经搬进 StageDef
	// 了 (P4/X1), 同一个语义只能有一条送达路径。详见 WorkflowGraphPolicy 的注释。
	//
	// 为空 (nil) 时行为与改造前**逐字节一致**: 不注册覆盖表、不遮蔽 env、不产生任何
	// 额外告警。这一点是硬要求 —— 已落盘的 40 个工作流一个都没有这个字段。
	Graph *WorkflowGraphPolicy `json:"graph,omitempty"`
}

type StageDef struct {
	Name string `json:"name"` // 阶段名称

	// Agent 本阶段由**哪个 agent 资产**执行 (21.8.12 P4 / D2: 取代原来的 Role)。
	//
	// ---------------------------------------------------------------------------
	// 为什么是改名而不是加一个别名
	// ---------------------------------------------------------------------------
	//
	// 目标形态里 role 不是资产, agent 才是: role 是"提示词槽位", agent 是"可寻址、
	// 可单独运行、可被编排的实体"。两名字并存会让这两层永远分不清 —— 而本仓正是
	// 因为它们分不清才出现了"工作流做全 / role 半通 / agent 没通电"的三块对照。
	//
	// 影响面是整个 28 条内置工作流的词表 (188 处字面量, 跨 40 个文件)。风险最高,
	// 但**改错了编译不过**; 真正不可用编译器兜住的只有一处 —— 落盘的 JSON, 见
	// UnmarshalJSON。
	Agent string `json:"agent"`

	Prompt    string   `json:"prompt,omitempty"`    // 系统提示词模板 (支持 {objective}, {prev_result}, {user_feedback} 占位符)
	DependsOn []string `json:"dependsOn,omitempty"` // 依赖的前置阶段
	Parallel  bool     `json:"parallel,omitempty"`  // 是否可与同级并行

	// Model 本阶段的模型覆盖 (空=按 plan/agent 层级解析, 与改造前一致)。
	//
	// 消费方: WorkflowExecutor 经 planCfgResolver 解析该阶段的连接参数时优先读它
	// (见 stageModelOverride)。声明了它, "这个阶段用便宜模型、那个阶段用强模型"
	// 才第一次能在工作流定义里写出来 —— 改造前只能在进程级配置里按角色名配。
	Model string `json:"model,omitempty"`

	// Hooks 本阶段额外挂的 hook 声明 (格式与资产 hooks: 段**逐字节一致**:
	// <event>:<type>:<target>[:<if>]; 解析共用 hooks.ParseAssetHooks 那一份实现)。
	//
	// 消费方: 该阶段 agent 的 hook 运行器在装配时把这批 hook 与全局配置的合并
	// (见 stageExtraHooks)。合并而非替换 —— 全局 hook 是操作员的治理面, 一个阶段
	// 不该能把它关掉 (那会是一条"声明即越权"的路)。
	Hooks []string `json:"hooks,omitempty"`

	// Skills 本阶段额外声明的技能名 (须已在技能注册表里; 未注册的会被点名报告,
	// 不静默忽略)。消费方: 装配该阶段 agent 时并入注入面 (见 stageExtraSkills)。
	Skills []string `json:"skills,omitempty"`

	// Tools 本阶段的**显式**工具声明 (21.8.12 P3 / W5)。nil = 没写这一栏。
	//
	// 加它的理由是"能力从哪来"必须可读: 改造前一个 stage 拿到什么工具, 由宿主按
	// **角色名的子串**猜 (pkg/feishu/session.go 的 profileForTeamRole), 于是
	// `world-builder` 因为名字里含 "build" 被判成 coding 档、拿到 Shell。
	// 那份猜测是 6 个下游平台的现行行为, 不能一刀切删掉 (删 = 替生产改行为),
	// 所以它保留为 fallback; 而**只要这里声明了, 猜测就不再被问**。
	//
	// 指针而不是值: nil (没写) 与 &StageTools{} (写了但三项全空) 在 StageTools.Declares
	// 下都是"未声明"; 真正需要区分的是 Allow 那一栏的 nil 与 &[] —— 见 StageTools 的注释。
	Tools *StageTools `json:"tools,omitempty"`

	// RequireWebSearch 强制本阶段至少真实调用一次 WebSearch/WebFetch 后才允许收口。
	//
	// 为什么是声明而不是写死在提示词里: 提示词已经写了"使用 WebSearch/WebFetch"，
	// 实测模型可以零调用收口并声称"本次运行无 WebSearch 可用"——提示词区分不了
	// "没试"与"试了失败"。引擎看到这条声明后会把第一次收口挡回去一次；模型要么
	// 拿到证据，要么拿到真实错误并写进 warnings。只挡一次，网络确实不可用时仍能
	// 以"已尝试并失败"的形态交付。
	RequireWebSearch bool `json:"requireWebSearch,omitempty"`

	// RequireCodeIntel 强制本阶段至少真实调用一次 codeintel 工具（code_intel_status/query）
	// 后才允许收口。与 RequireWebSearch 同一机制：提示词约束不到"根本没尝试"。
	RequireCodeIntel bool `json:"requireCodeIntel,omitempty"`

	// FinalizeTurns 最后 N 轮强制收口 (0=不收口)。严格 JSON 阶段跑满
	// maxTurns 仍可能以 tool_use 收尾, 由引擎在最后 N 轮提醒并可移除工具面。
	FinalizeTurns int `json:"finalizeTurns,omitempty"`
	// FinalizeInstruction 收口时的交付契约文案 (空=引擎默认 Markdown 报告文案)。
	FinalizeInstruction string `json:"finalizeInstruction,omitempty"`

	// ---------------------------------------------------------------------------
	// 图能力声明 (21.8.12 P4 / X1 的 9 字段)
	// ---------------------------------------------------------------------------
	//
	// 这九个字段此前**只能**经 StageGraphOverride 表达, 而覆盖表的唯一生产入口是
	// 环境变量 CLAUDE_GO_GRAPH_OVERRIDES (graph_adapter.go:341) —— 能力早已接好
	// (LookupGraphOverride 在生产路径被调用), 但"改一次要动 env + 重启"让它不是
	// 配置化, 是运维手工注入。自定义工作流的 JSON 因此一个图能力都表达不了。
	//
	// 名字与 StageGraphOverride 的 json 名**逐字一致** —— 这是 stageDeclaredOverride
	// 能"只搬字段、不改直译器"的前提 (那份注释论证过为什么其余代码一行都不用改)。
	//
	// ★ 优先级: **覆盖表 > 这里声明的**。覆盖表是运维的紧急制动闸, 让它被工作流
	// 定义盖过去, 会得到"改了 env 不生效"这种没有读数的故障。合并规则在直译器里,
	// 本次一行未动。

	// Kind 强制节点形态 ""|"agent"|"gate"|"map"|"reduce" (见 StageGraphOverride.Kind)。
	Kind string `json:"kind,omitempty"`
	// Condition 本阶段全部入边的条件 (语法见 pkg/graph/condition.go)。
	Condition string `json:"condition,omitempty"`
	// EdgeConditions 精确到上游阶段名的入边条件, 优先于 Condition。
	EdgeConditions map[string]string `json:"edgeConditions,omitempty"`
	// Join 本阶段汇聚语义 (or|and), 空沿用图级默认。门禁式下游（如 dev-flow commit
	// 同时依赖独立 review 与 verify）需要 and 才能避免任一分支完成即放行。
	Join string `json:"join,omitempty"`
	// Retry 节点级重试策略。
	Retry *graph.RetryPolicy `json:"retry,omitempty"`
	// TimeoutSec 节点总预算 (0=按 agent 推导, 见 graphNodeBudgetSec)。
	TimeoutSec int `json:"timeoutSec,omitempty"`
	// Loop 节点级循环 (max_iterations 必填 >0)。
	Loop *graph.LoopPolicy `json:"loop,omitempty"`
	// MaxTurns 本节点模型最大轮数 (0=不覆盖)。
	MaxTurns int `json:"maxTurns,omitempty"`
	// MaxTokens 单次模型调用的输出上限 (0=按角色/模型层级解析)。
	MaxTokens int `json:"maxTokens,omitempty"`
	// Deterministic 本节点为纯代码判定 (gate 节点走 runGate 的确定性分支, 零 LLM)。
	Deterministic bool `json:"deterministic,omitempty"`
	// Placement 本阶段的放置约束 (design/01 §4.9 逐节点放置)。
	Placement *graph.PlacementSpec `json:"placement,omitempty"`
	// Session 本阶段绑定到 sessionapi 长生命周期会话的声明 (design §4)。
	Session *graph.SessionBinding `json:"session,omitempty"`
	// Commit 本阶段执行真实 git 提交的声明 (design §11)。
	Commit *graph.CommitSpec `json:"commit,omitempty"`
	// Suspend 本阶段允许挂起的授权与等待边界 (design §4/§6)。
	Suspend *graph.SuspendSpec `json:"suspend,omitempty"`

	// AllowUnregisteredRole 显式承认"这个Agent 不在注册表里, 就走内联 prompt"
	// (21.8.12 W3)。
	//
	// ---------------------------------------------------------------------------
	// 为什么需要它: 降级本身合法, 但"降级了"必须看得见
	// ---------------------------------------------------------------------------
	//
	// 校验里有一条由来已久的放宽: Agent 未注册但写了内联 prompt 时**放行**。它不是
	// 权宜之计 —— 落盘的 40 条工作流里绝大多数用的都是宿主平台自己的角色名
	// (storyloom-agent / qa-case-designer ...), 这些名字永远不会进 claude-go 的角色表,
	// 而它们每一条都自带完整 prompt, 跑起来完全正确。所以这条放宽必须保留。
	//
	// 问题是它**同时也盖住了真正的错**: 把 `coder` 打成 `codr`、或者写了一个本该
	// 注册却忘了注册的角色名, 症状与上面那 40 条**完全一样** —— 都是内联 prompt
	// 生效。而"内联 prompt 生效"在看板上没有任何形态 (它就是一个正常的 stage)。
	// 一个通过了校验的工作流, 运行时静默地不按它校验时的样子跑。
	//
	// 于是: 默认**告警**(点名 stage 与角色名, 见 WorkflowDef.ValidateAll), 而这一栏
	// 置 true 表示"我知道它不在表里, 这是有意的" —— 告警消失。
	//
	// ★ 为什么不改成硬性要求这一栏 (即"未注册就必须置 true"): 那会让 40 条已落盘的
	// 工作流在启动装载时全部失败被**丢掉** —— 用一次部署事故换一条告警, 方向反了。
	// 告警默认开、开口显式关, 才是"保留降级能力但让它可见"。
	//
	// 消费方: WorkflowDef.ValidateAll (唯一的判定处)。它**不参与运行**: 声明为 true
	// 只影响校验输出, 不改执行路径上一个字节。
	AllowUnregisteredRole bool `json:"allowUnregisteredRole,omitempty"`
}

// legacyStageRole 是 StageDef 改造前用的 JSON 键 (21.8.12 P4 / D2 的迁移动作)。
//
// ---------------------------------------------------------------------------
// 为什么必须有它: 这是 D2 里唯一编译器兜不住的地方
// ---------------------------------------------------------------------------
//
// 其余连带改动全在 Go 源码里, 改错了编译不过, 改完才算数。而落盘的工作流 JSON 是
// **运行时数据**: 改名之后, 37 条已注册工作流 (<state>/workflows/*.json) 里的
// "role" 键会被 encoding/json **静默忽略**, Agent 字段为空 ⇒ 走内联 prompt 降级。
//
// 这与 21.7.5-1「截断状态被读成新任务」是同一类: 读不出来的东西与从没写过的东西,
// 在下游是同一个分支。所以不能不做, 也不能只写一份文档说"记得迁移"。
const legacyStageRole = "role"

// UnmarshalJSON 读 StageDef, 兼容改造前落盘的 "role" 键。
//
// 兼容是**单向**的 (读旧写新): 落盘时只写 "agent"。双向会让新文件带着一个永远为
// 空的 legacy 键, 而"文件里有两个 agent 名字且只有一个生效"是下一个人一定会踩的坑。
//
// 两个键**同时**出现时以 "agent" 为准, legacy 只作回退 —— 迁移期可能存在手工改过
// 一半的文件, 让新键赢是唯一能预测的规则。
func (s *StageDef) UnmarshalJSON(data []byte) error {
	// 别名类型: 去掉本方法, 否则 Unmarshal 会递归调回自己。
	type stageAlias StageDef
	var a stageAlias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*s = StageDef(a)
	if strings.TrimSpace(s.Agent) != "" {
		return nil
	}
	// legacy 键: 单独解一次 map (不能加进 alias —— 那样新文件也会带 legacy 字段,
	// 与"单向兼容"的取舍矛盾)。
	var legacy struct {
		Role string `json:"role"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	s.Agent = strings.TrimSpace(legacy.Role)
	return nil
}

type WorkflowExecutor struct {
	factory          CreateAgentFunc
	planCfgResolver  *PlanConfigResolver // 模型/连接参数解析器 (可选, 按 plan+role 层级解析)
	notify           NotifyFunc
	chatID           string
	llm              LLMClient                                                            // LLM 客户端 (供 swarm_intel.Engine 等需要直接调用的场景)
	taskTracker      TaskTracker                                                          // 复用 V2 Task 系统 (可为 nil)
	dagTracker       DAGTaskTracker                                                       // V2 DAG 能力 (运行时从 taskTracker 检测)
	evolution        *EvolutionEngine                                                     // 自动进化引擎 (可为 nil)
	roles            *RoleRegistry                                                        // 角色注册表 (可为 nil, 降级用 StageDef.Prompt)
	metrics          *metrics.Collector                                                   // 持续观测指标 (可为 nil)
	pool             *AgentPool                                                           // Agent 池 (动态扩缩, 可为 nil)
	checkpoints      CheckpointStore                                                      // 检查点存取 (由 Coordinator 注入, 可为 nil)
	promptCache      *PromptCache                                                         // 提示词缓存 (参考 Anthropic Prompt Caching)
	concurrency      ConcurrencySuggestor                                                 // 动态并发建议 (基于 API 流控状态, 可为 nil)
	traceStore       *tracestore.Store                                                    // 轨迹底座 (design/03 §4.1); nil = 不采集 node Span
	activityCallback func()                                                               // 活动回调: Coordinator watchdog 心跳 (可为 nil)
	progressCallback func(phase string, iteration int, bytesWritten int64, taskID string) // 进展上报 (可为 nil)
}

// tryInitDAG 惰性探测 taskTracker 是否实现 DAGTaskTracker, 命中则缓存到 dagTracker (只探测一次)。
func (we *WorkflowExecutor) tryInitDAG() {
	if we.dagTracker != nil || we.taskTracker == nil {
		return
	}
	if dag, ok := we.taskTracker.(DAGTaskTracker); ok {
		we.dagTracker = dag
	}
}

// Execute 是工作流总入口: 按 wf.Mode 分派到专用执行器, 并全程发 team 级观测事件
// (EvtTeamStart / EvtTeamComplete / EvtTeamFail)。
//
// 分派优先级: 图模板灰度 (CLAUDE_GO_GRAPH_ENGINE 开 + 该 mode 有已验证等价的模板)
// > switch 里的专用执行器 > 默认 executePipeline。pipeline/fanout/graph 也在 switch 内,
// default 只是最后兜底 —— 未知 mode 静默按 pipeline 跑。
func (we *WorkflowExecutor) Execute(ctx context.Context, wf *WorkflowDef, objective string, team *ProductionTeam) ([]StageResult, error) {
	// 每次运行的模型/轮次/输出/超时预算随 objective 下发，只作用于 planning-audit
	// 的本次副本；注册表里的共享定义保持不变，避免并发运行互相串配置。
	wf = applyPlanningAuditRuntimeControls(ctx, wf, objective)
	// 方案规划有独立的阶段名与预算行；同样只改本次副本。
	wf = applyPlanningForgeRuntimeControls(ctx, wf, objective)
	start := time.Now()
	traceCtx := observability.NewRootTrace().WithBaggage("team_id", team.Name).WithBaggage("workflow", wf.Mode)
	ctx = observability.WithTrace(ctx, traceCtx)

	observability.Emit(observability.Event{
		Type:      observability.EvtTeamStart,
		Timestamp: start,
		TraceID:   traceCtx.TraceID,
		Module:    "workflow",
		Name:      wf.Mode,
		Payload: map[string]interface{}{
			"team_id":     team.Name,
			"workflow":    wf.Mode,
			"objective":   objective,
			"stage_count": len(wf.Stages),
		},
	})

	var results []StageResult
	var err error
	defer func() {
		dur := time.Since(start).Seconds()
		ev := observability.Event{
			Type:      observability.EvtTeamComplete,
			Timestamp: time.Now(),
			TraceID:   traceCtx.TraceID,
			Module:    "workflow",
			Name:      wf.Mode,
			Payload: map[string]interface{}{
				"team_id":      team.Name,
				"workflow":     wf.Mode,
				"duration_sec": dur,
				"stage_count":  len(results),
				"success":      err == nil,
				"error":        "",
			},
		}
		if err != nil {
			ev.Type = observability.EvtTeamFail
			ev.Payload["error"] = err.Error()
			ev.Payload["success"] = false
		}
		observability.Emit(ev)
	}()

	// 图模板库灰度分发 (design/01 §五): 开关命中且该 mode 有**已验证等价**的图模板时,
	// 由图引擎接管调度 (模板 = 该 mode 执行器真实阶段序列的展开, 见 graph_templates.go)。
	// 三条纪律:
	//   - 默认关: CLAUDE_GO_GRAPH_ENGINE 未设 ⇒ 下面的 switch 一字不变地生效
	//     (:18080 上有 8+ 个下游平台在跑, 默认路径改了就是生产事故);
	//   - 只认 modeGraphTemplates 里的 mode: 未验证等价的 mode 一律继续走自己的执行器;
	//   - Mode=="graph" 不走这里: 它本来就是图, 直接落 executeGraph 的直译路径。
	if wf.Mode != "graph" && graphEngineEnabled() && ModeHasGraphTemplate(wf.Mode) {
		return we.executeGraph(ctx, wf, objective, team)
	}

	switch wf.Mode {
	case "pipeline":
		return we.executePipeline(ctx, wf, objective, team)
	case "fanout":
		return we.executeFanOut(ctx, wf, objective, team)
	case "graph":
		return we.executeGraph(ctx, wf, objective, team)
	case "adversarial":
		return we.executeAdversarial(ctx, wf, objective, team)
	case "adversarial_dev":
		return we.executeAdversarialDev(ctx, wf, objective, team)
	case "trading_debate":
		return we.executeTradingDebate(ctx, wf, objective, team)
	case "creative_media":
		return we.executeCreativeMedia(ctx, wf, objective, team)
	case "novel_writing":
		return we.executeNovelWriting(ctx, wf, objective, team)
	case "swarm_novel":
		return we.executeSwarmNovel(ctx, wf, objective, team)
	case "plot_simulate":
		return we.executePlotSimulate(ctx, wf, objective, team)
	case "plot_predict":
		return we.executePlotPredict(ctx, wf, objective, team)
	case "ensemble_extract":
		return we.executeEnsembleExtract(ctx, wf, objective, team)
	case "review_panel":
		return we.executeReviewPanel(ctx, wf, objective, team)
	case "orchestrated":
		return we.executeOrchestrated(ctx, wf, objective, team)
	case "app_composite":
		return we.executeAppComposite(ctx, wf, objective, team)
	case "game_composite":
		return we.executeGameComposite(ctx, wf, objective, team)
	default:
		return we.executePipeline(ctx, wf, objective, team)
	}
}

// savePhaseCheckpoints 把终态阶段写入检查点 (completed 存产出, failed 存错误), 供后续恢复。
func (we *WorkflowExecutor) savePhaseCheckpoints(results []StageResult) {
	if we.checkpoints == nil {
		return
	}
	for _, r := range results {
		if r.Name == "" {
			continue
		}
		if r.Status == TaskCompleted {
			we.checkpoints.SaveCheckpoint(r.Name, "completed", 0, r.Output)
		} else if r.Status == TaskFailed {
			we.checkpoints.SaveCheckpoint(r.Name, "failed", 0, r.Error)
		}
	}
}

// flushStagesLive 把阶段结果实时回写 team.Stages 并落盘, 同时上报细粒度 stage 指标
// (与 Coordinator.recordStageMetrics 同口径, 保证两条路径的读数一致)。
func (we *WorkflowExecutor) flushStagesLive(team *ProductionTeam, results []StageResult) {
	if team == nil || len(results) == 0 {
		return
	}
	cp := make([]StageResult, len(results))
	copy(cp, results)
	team.mu.Lock()
	team.Stages = cp
	team.mu.Unlock()
	team.persist()

	// 把细粒度 stage 指标也一并上报, 与 Coordinator.recordStageMetrics 保持一致。
	if mc := team.metrics(); mc != nil {
		for _, sr := range results {
			labels := map[string]string{
				"workflow": team.Workflow,
				"stage":    sr.Name,
				"role":     sr.Role,
				"status":   string(sr.Status),
			}
			if sr.Duration != "" {
				if d, err := time.ParseDuration(sr.Duration); err == nil {
					recordTeamRun(mc, "team", metrics.MTeamStageDurationSec, d.Seconds(), team, labels)
				}
			}
			recordTeamRun(mc, "team", metrics.MTeamStageCount, 1, team, labels)
			if sr.Status == TaskCompleted {
				recordTeamRun(mc, "team", metrics.MTeamStageSuccessCount, 1, team, labels)
			} else if sr.Status == TaskFailed {
				recordTeamRun(mc, "team", metrics.MTeamStageFailCount, 1, team, labels)
			}
			if sr.Output != "" {
				recordTeamRun(mc, "team", metrics.MTeamStageOutputLen, float64(len(sr.Output)), team, labels)
			}
		}
	}
}

// restoreCheckpoints 从检查点恢复已完成阶段: 把产出注入 prevResults (同时写阶段名与
// 角色别名两个键) 并追加到 allResults, 使本轮无需重跑。
func (we *WorkflowExecutor) restoreCheckpoints(stages []StageDef, prevResults map[string]string, allResults *[]StageResult) {
	if we.checkpoints == nil {
		return
	}
	restored := 0
	for _, stage := range stages {
		cp := we.checkpoints.GetCheckpoint(stage.Name)
		if cp == nil || cp.Status != "completed" || cp.Output == "" {
			continue
		}
		prevResults[stage.Name] = cp.Output
		// 角色别名也注入 (design 阶段的 key 可能是 role name)
		if stage.Agent != "" {
			prevResults[stage.Agent] = cp.Output
		}
		*allResults = append(*allResults, StageResult{
			Name: stage.Name, Role: stage.Agent, Status: TaskCompleted,
			Output: cp.Output, StartedAt: cp.SavedAt,
		})
		restored++
	}
	if restored > 0 {
		we.notify(we.chatID, fmt.Sprintf("♻️ 从检查点恢复 %d 个已完成阶段", restored))
	}
}

// executePipeline 按依赖拓扑执行 pipeline 阶段: 每轮挑出"依赖已全部满足"的就绪集,
// 其中标记 Parallel 的阶段合并成一批并发跑, 否则取第一个串行跑。
//
// 算法解读：
//
//	原理：反复扫描未完成阶段, 收齐 DependsOn 全部落在 completed 里的那些作为就绪集;
//	      就绪集 >1 时交给 executeParallel 并发, 否则串行执行 ready[0]。
//	关键不变量：任一阶段执行前其全部依赖必须已在 completed 中 —— 否则下游会读到缺失
//	      的 results 条目; 且就绪集为空必须判死锁返回错误, 不能空转 (循环条件只保证
//	      进度, 不保证有可执行项)。
//	代价与边界：每轮 O(阶段数 × 依赖数) 全量重扫; 阶段规模在几十量级可忽略。无环假设
//	      不成立时由"就绪集为空 ⇒ 死锁"兜底, 而不是无限循环。
//	设计权衡：放弃一次性拓扑排序 + 分层, 换成每轮重扫 —— 省掉独立的环检测与分层结构,
//	      代价是重复扫描。
func (we *WorkflowExecutor) executePipeline(ctx context.Context, wf *WorkflowDef, objective string, team *ProductionTeam) ([]StageResult, error) {
	// 灰度切换 (design/01 M1): CLAUDE_GO_GRAPH_ENGINE=1 时 pipeline 走图引擎
	// (ready-set 调度 + Journal 恢复), 行为等价验收后成为默认路径。
	if graphEngineEnabled() {
		return we.executeGraph(ctx, wf, objective, team)
	}
	results := make(map[string]string)
	var allResults []StageResult

	// 按依赖拓扑执行 (检测可并行的阶段)
	completed := make(map[string]bool)

	for len(completed) < len(wf.Stages) {
		if ctx.Err() != nil {
			return allResults, ctx.Err()
		}

		// 找到所有依赖已满足的阶段
		var ready []StageDef
		for _, stage := range wf.Stages {
			if completed[stage.Name] {
				continue
			}
			allDepsReady := true
			for _, dep := range stage.DependsOn {
				if !completed[dep] {
					allDepsReady = false
					break
				}
			}
			if allDepsReady {
				ready = append(ready, stage)
			}
		}

		// 就绪集为空 = 依赖成环 (或 DependsOn 写了不存在的阶段名); 必须判死锁退出,
		// 否则外层 for 会永久空转 (循环条件只看 completed 是否增长)。
		if len(ready) == 0 {
			return allResults, fmt.Errorf("工作流死锁: 无法找到可执行的阶段")
		}

		// 检查是否有多个可并行的阶段
		// 只有显式标了 Parallel 的阶段才合并成一批; 未标记的就绪阶段仍逐个串行, 不隐式并行。
		parallelGroup := filterParallel(ready)
		if len(parallelGroup) > 1 {
			stageResults := we.executeParallel(ctx, parallelGroup, objective, results, team)
			for _, sr := range stageResults {
				allResults = append(allResults, sr)
				if sr.Status == TaskCompleted {
					completed[sr.Name] = true
					results[sr.Name] = sr.Output
				} else {
					return allResults, fmt.Errorf("阶段 %s 失败: %s", sr.Name, sr.Error)
				}
			}
		} else {
			stage := ready[0]
			sr := we.executeStage(ctx, stage, objective, results, team)
			allResults = append(allResults, sr)
			if sr.Status == TaskCompleted {
				completed[stage.Name] = true
				results[stage.Name] = sr.Output
			} else {
				return allResults, fmt.Errorf("阶段 %s 失败: %s", stage.Name, sr.Error)
			}
		}
	}
	return allResults, nil
}

// estimateDebateDivergence 用关键词计数 + 文本长度比, 启发式估计正反双方的分歧度 ∈ [0,1]。
//
// 算法解读：
//
//	原理：统计双方文本里"同意/反对"两类标记词的出现次数, 分歧度 = 反对数 / (同意+反对);
//	      再叠加长度比修正 —— 一方篇幅明显更长 (>2x) 通常意味着它在大量反驳, 此时把
//	      分歧度按 divergence*0.7+0.3 往高处拉。
//	关键不变量：结果恒落在 [0,1], 且两端都有确定的兜底 —— 任一输出为空、或两类标记词
//	      一个都没命中时返回 0.5 (中性), 而不是 0 或 1 这种"确定判断"。
//	代价与边界：纯词频, 对"我同意...但是"这类条件式同意会误判; 中英文词表各不到 10 个,
//	      覆盖面有限, 只适合当粗粒度信号而非判决依据。
//	设计权衡：刻意不调 LLM 做语义分歧判定 —— 那要每轮一次额外 RPC, 而本函数服务于对抗
//	      循环的收敛判据, 需要便宜、确定、可复现。
func estimateDebateDivergence(proposerOutput, opponentOutput string) float64 {
	if proposerOutput == "" || opponentOutput == "" {
		return 0.5
	}

	agreementMarkers := []string{"agree", "同意", "确实", "indeed", "correct", "正确", "是的", "没错"}
	disagreementMarkers := []string{"disagree", "不同意", "反对", "however", "但是", "错误", "误导", "不正确", "fallacy"}

	pLower := strings.ToLower(proposerOutput)
	oLower := strings.ToLower(opponentOutput)
	combined := pLower + " " + oLower

	agreeCount, disagreeCount := 0, 0
	for _, m := range agreementMarkers {
		agreeCount += strings.Count(combined, m)
	}
	for _, m := range disagreementMarkers {
		disagreeCount += strings.Count(combined, m)
	}

	total := agreeCount + disagreeCount
	if total == 0 {
		return 0.5
	}

	divergence := float64(disagreeCount) / float64(total)

	// 文本长度差异也暗示分歧 (一方明显更长说明有更多反驳)
	lenRatio := float64(len(proposerOutput)) / float64(len(opponentOutput))
	if lenRatio < 1 {
		lenRatio = 1 / lenRatio
	}
	if lenRatio > 2 {
		divergence = divergence*0.7 + 0.3
	}

	if divergence > 1 {
		divergence = 1
	}
	return divergence
}

// ExecuteSingleStage 暴露单阶段执行入口 (Coordinator 的恢复路径经此进入 executeStage)。
func (we *WorkflowExecutor) ExecuteSingleStage(ctx context.Context, stage StageDef, objective string, prevResults map[string]string, team *ProductionTeam) StageResult {
	// 恢复路径不经 Execute，需在这里同样应用本次运行预算；非规划阶段原样返回。
	stage = applyPlanningAuditSingleStageControls(ctx, stage, objective)
	stage = applyPlanningForgeSingleStageControls(ctx, stage, objective)
	return we.executeStage(ctx, stage, objective, prevResults, team)
}

// buildLocalReferenceContextForStage 为调研/架构阶段拼装本地参考资料摘录块 (总预算 24000 字符);
// 其他角色直接返回空串 —— 参考资料只喂给形成接口与约束的那一步。
func buildLocalReferenceContextForStage(stage StageDef, objective string) string {
	role := strings.ToLower(strings.TrimSpace(stage.Agent))
	name := strings.ToLower(strings.TrimSpace(stage.Name))
	if role != "researcher" && role != "architect" && name != "research" && name != "design" {
		return ""
	}
	paths := extractLocalReferencePaths(objective)
	if len(paths) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## 本地参考资料摘录 (仅供调研/架构阶段使用)\n")
	b.WriteString("说明: 这些资料用于架构师形成接口、约束、目录和验证策略; Planner 不会直接读取这些原始资料。\n")
	total := 0
	for _, p := range paths {
		chunk := readLocalReferenceExcerpt(p, 24000-total)
		if chunk == "" {
			continue
		}
		b.WriteString("\n### 来源: " + p + "\n")
		b.WriteString(chunk)
		if !strings.HasSuffix(chunk, "\n") {
			b.WriteString("\n")
		}
		total = b.Len()
		if total >= 24000 {
			b.WriteString("\n[reference truncated]\n")
			break
		}
	}
	if total == 0 {
		return ""
	}
	return b.String()
}

// extractLocalReferencePaths 从 objective 文本里抠出绝对路径, 只保留磁盘上真实存在的, 去重后返回。
func extractLocalReferencePaths(objective string) []string {
	re := regexp.MustCompile(`/[^\s，,。；;：:)）]+`)
	matches := re.FindAllString(objective, -1)
	var paths []string
	for _, match := range matches {
		match = strings.TrimRight(match, "。；;，,、)）]")
		if match == "" {
			continue
		}
		if _, err := os.Stat(match); err == nil {
			paths = append(paths, match)
		}
	}
	return uniqueStrings(paths)
}

// readLocalReferenceExcerpt 读取参考资料摘录: 单文件直读; 目录则按文件名字序遍历其中的
// 文档类文件 (跳过 .git/vendor/node_modules 等), 每个文件最多取 4000 字符。
func readLocalReferenceExcerpt(path string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if !info.IsDir() {
		return readReferenceFileExcerpt(path, maxChars)
	}
	var files []string
	_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != path {
				switch d.Name() {
				case ".git", ".claude-go", "node_modules", "vendor", "dist", "build":
					return filepath.SkipDir
				}
			}
			return nil
		}
		if isReferenceDocFile(p) {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	var b strings.Builder
	for _, file := range files {
		if b.Len() >= maxChars {
			break
		}
		excerpt := readReferenceFileExcerpt(file, min(4000, maxChars-b.Len()))
		if excerpt == "" {
			continue
		}
		rel, _ := filepath.Rel(path, file)
		b.WriteString("\n#### " + filepath.ToSlash(rel) + "\n")
		b.WriteString(excerpt)
		if !strings.HasSuffix(excerpt, "\n") {
			b.WriteString("\n")
		}
	}
	return b.String()
}

// isReferenceDocFile 判断扩展名是否属于可当参考资料读取的文档类文件 (md/txt/rst/json/yaml/toml)。
func isReferenceDocFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".txt", ".rst", ".json", ".yaml", ".yml", ".toml":
		return true
	default:
		return false
	}
}

// readReferenceFileExcerpt 读文档类文件并按**字符数** (而非字节) 截断, 避免把中文劈成非法 UTF-8。
func readReferenceFileExcerpt(path string, maxChars int) string {
	if maxChars <= 0 || !isReferenceDocFile(path) {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return ""
	}
	// 按字符数截断 (不是字节): 这里读的是参考文档, 中英混排是常态, 按字节切
	// 会把中文劈成半个非法 UTF-8 序列。
	return textutil.Truncate(string(data), maxChars, "\n[truncated]\n")
}

// stageFeedbackScore 决定一个阶段的学习反馈分 (design/03 §4.3a 升级点3):
// 有 RewardBus 证据时用加权分, 否则回退到 stage 二值 (±1)。
//
// 两条约束都是必需的:
//  1. **必须保留二值回退** —— 绝大多数工作流一条奖励源都没接, 若无证据时直接用聚合分
//     (那会是 0), 成功和失败会被反馈成同一个值, 学习信号整体归零。
//  2. **只认同 run 同节点的证据** —— run 级奖励 (全局编译/测试门禁、episode 终态) 都发生在
//     所有阶段之后; 把它们归因到单个阶段, 会让门禁失败后触发的"修复阶段"被它正要修的
//     那次失败倒打一耙 (修复阶段执行在失败奖励之后)。
func stageFeedbackScore(ee *EvolutionEngine, runID, teamName, node string, completed bool) float64 {
	if s, ok := ee.StageRewardScore(runID, teamName, node); ok {
		return s
	}
	return boolFeedbackScore(completed)
}

// executeStage 执行单个阶段: 组装 prompt (黑板上下文 + 定向消息 + 用户反馈 + 进化经验)
// → 建 V2 Task → 带重试跑 Agent → 结果写回黑板与 Task → 记录轨迹与学习反馈。
//
// 这是四条执行路径 (pipeline / fanout / adversarial / graph) 的唯一汇聚点: 阶段级的
// 声明下发 (Tools/Model/Hooks/Skills) 与各类注入都接在这里, 接一次四条都通 —— 只接
// pipeline 一处会让另外三条路径上的 agent 静默收不到, 且与"根本没配"完全同形。
func (we *WorkflowExecutor) executeStage(ctx context.Context, stage StageDef, objective string, prevResults map[string]string, team *ProductionTeam) StageResult {
	stageStart := time.Now()
	// trace 四元组 NodeID = stage 名 (design/03 §4.1 E0): 本阶段内所有 LLM 调用
	// 的 llm.jsonl 记录都可按 (RunID, NodeID) 聚合回本 stage。
	ctx = trace.With(ctx, trace.IDs{NodeID: stage.Name})

	// 阶段声明的工具面下发 (21.8.12 P3 / W5)。
	//
	// 放在 executeStage 而不是各个执行器里, 是因为**四条路径全过这里**:
	// pipeline / fanout / adversarial 直接调, graph 经 stageNodeRunner →
	// ExecuteSingleStage 也调。接一次 = 四条都通。
	// 只接 pipeline 一处的后果本仓已经见过一次: 信箱接线只接了 workflow.go,
	// 图路径上的 agent 就永远收不到信 (21.8.9 D6-3 缺口 2)。
	//
	// 这里只**下发声明**, 不在这里决定档位 —— 决策点是宿主的 CreateAgentRunner,
	// 因为只有它同时看得到图覆盖表 (NodeExecHints) 与本声明, 才知道该按什么优先级来。
	ctx = WithStageTools(ctx, stage.Tools)
	// 同一个注入点的另外三项 (21.8.12 P4 / X1): Model / Hooks / Skills。
	// 与上面 StageTools 是同一条理由 —— 四条路径全过这里, 接一次四条都通。
	//
	// 图路径的这三项要**先在直译器里搬进 AgentSpec、再由 stageNodeRunner 搬回
	// StageDef** (见 graph_adapter.go 的两处 stageDeclFromAgentSpec 邻居), 否则
	// 它们只对 pipeline/fanout/adversarial 生效, 对 graph 静默失效 —— 一份声明在
	// 两条执行路径上给出两个结果, 而读数上分不出哪条路在跑。
	ctx = WithStageDecl(ctx, StageDecl{
		Model: stage.Model, Hooks: stage.Hooks, Skills: stage.Skills,
		MaxTurns: stage.MaxTurns, MaxTokens: stage.MaxTokens,
		RequireWebSearch:    stage.RequireWebSearch,
		RequireCodeIntel:    stage.RequireCodeIntel,
		FinalizeTurns:       stage.FinalizeTurns,
		FinalizeInstruction: stage.FinalizeInstruction,
	})

	traceCtx := observability.TraceFromContext(ctx)

	observability.Emit(observability.Event{
		Type:      observability.EvtStageStart,
		Timestamp: stageStart,
		TraceID:   traceCtx.TraceID,
		SpanID:    traceCtx.SpanID,
		Module:    "workflow",
		Name:      stage.Name,
		Payload: map[string]interface{}{
			"team_id":    team.Name,
			"workflow":   team.Workflow,
			"stage_name": stage.Name,
			"agent_role": stage.Agent,
		},
	})

	ctx, endSpan := logging.WithSpan(ctx, "stage."+stage.Name)
	defer endSpan()
	logging.Event(ctx, "stage.start", "stage", stage.Name, "role", stage.Agent, "team", team.Name)

	// watchdog 心跳: 标记有活动
	if we.activityCallback != nil {
		we.activityCallback()
	}

	// 1. 构建 prompt: 原有模板 + Blackboard 上下文 + Handoff 信息
	bbContext := ""
	if team.Blackboard != nil {
		// **必须定序**: 这里原本直接 `for name := range prevResults` 建切片, 而 map
		// 遍历序每次运行都不同 ⇒ "### Completed Work" 段的条目顺序随机 ⇒ **提示词
		// 逐跑不同**。后果有二: prompt 前缀缓存整段失效(每次都是新前缀), 以及同一份
		// 输入的产出不可复现。等价性测试实测约 1/3 概率红就是它。
		//
		// 定序取**名字序**而不是 DependsOn 声明序: "Completed Work" 列的是**全部**已完成
		// 工作(含非直接依赖的更上游), 而 DependsOn 只覆盖直接依赖 —— 用声明序会把不在
		// DependsOn 里的上游一律甩到末尾, 于是 s0 这种根阶段反而排在它的下游后面, 读起来
		// 是倒的。依赖块那一段仍用声明序(它列的正好就是 DependsOn), 两段的定序依据不同
		// 是因为它们列的本来就是不同的集合。
		completedStages := sortedStageNames(prevResults)
		bbContext = team.Blackboard.HandoffContext(completedStages, stage.Agent)
	}
	// 1a1. shadow 比例灰度 (design/03 §4.6/§4.7): 必须在组装提示词**之前**问,
	// 因为它换的就是 StageDef.Prompt 本身。无实验/无 RunID 时原样返回 stage,
	// 提示词与改造前逐字节一致。见 prompt_canary.go。
	stage, promptCanary := we.applyPromptCanary(ctx, stage, team)
	prompt := buildStagePromptWithRoles(stage, objective, prevResults, we.roles)
	referenceContext := buildLocalReferenceContextForStage(stage, objective)
	if referenceContext != "" {
		prompt += "\n\n---\n\n" + referenceContext
	}
	if bbContext != "" {
		prompt = bbContext + "\n\n---\n\n" + prompt
	}

	// 1a1b. 定向消息 (21.8.9-D6-3): 取**发给本阶段角色**的未读消息注入。
	//
	// 接在这里而不是各执行器里, 是因为**四条路径全过 executeStage** (pipeline / fanout /
	// adversarial / graph 经 ExecuteSingleStage 都调到这里) —— 与上面 StageTools 的
	// 下发点同一条理由。只接 pipeline 的话, 另外三条路径上的 agent 永远收不到信,
	// 而那与"根本没人给他发消息"完全同形, 不报任何错。
	//
	// 收件人给**两个地址** (角色与阶段名): 团队列表给用户看的是 `- **<阶段名>** (<角色>)`,
	// 两个名字都在眼前, 而 /team msg 的 <Agent> 参数没有任何一处说"必须是角色"。
	// 只认一个的后果是发到另一个地址的消息静默丢弃 —— 用户看到"已发送", agent 什么都没有。
	// 去重由 takeMailFor 做 (否则广播会被取到两次)。
	//
	// 位置在用户反馈**之前**、黑板上下文**之后**: 信箱是增量 (每人每信一次), 反馈是
	// 本轮强约束 —— 后者离执行更近, 不与外部内容抢注意力。
	if team != nil {
		msgs, err := takeMailFor(team.mailStore(), team.Name, stage.Agent, stage.Name)
		if err != nil {
			// 不阻断本阶段 (信箱是增量通道, 不是前置条件), 但必须留痕:
			// 静默失联看起来就是"没人给他发消息"。
			logging.For("mailbox").Warn("取定向消息失败 (不阻断本阶段执行)",
				"team", team.Name, "stage", stage.Name, "role", stage.Agent, "err", err)
		}
		if mailBlock := FormatMailboxForPrompt(msgs); mailBlock != "" {
			prompt = mailBlock + "\n\n---\n\n" + prompt
		}
	}

	// 1a2. 注入用户反馈 (RefineTeam: 运行后用户反馈, 本轮重做的所有阶段都必须针对性处理)。
	// 支持角色模板里的 {user_feedback} 占位; 无占位则前置整段强约束。
	injectedUserFeedback := false
	if team != nil {
		if fb := strings.TrimSpace(team.PendingFeedback); fb != "" {
			injectedUserFeedback = true
			block := "### ⚠️ 用户反馈 (上一轮产出后收到, 本次必须针对性修正, 不得忽略):\n" + fb + "\n"
			if strings.Contains(prompt, "{user_feedback}") {
				prompt = strings.ReplaceAll(prompt, "{user_feedback}", block)
			} else {
				prompt = block + "\n---\n\n" + prompt
			}
		}
	}

	// 1b. 注入进化经验 (RETRIEVE: 执行前检索相关经验)
	var injectedExpIDs []string
	if we.evolution != nil {
		exps := we.evolution.RetrieveFor(stage.Agent, objective, 3)
		if len(exps) > 0 {
			prompt = FormatExperiencesForPrompt(exps) + "\n" + prompt
			for _, e := range exps {
				injectedExpIDs = append(injectedExpIDs, e.ID)
			}
		}
		// 本阶段的经验检索到此完成，检索键是紧凑的 team objective。打标记给
		// sessionAgentRunner：不要再用组装后的整段 stage prompt 重跑一次 ——
		// 那份 prompt 常含 5–11 万字符的历史/产物上下文，必然撞上 5k 约束预算
		// 而被跳过，除了把面板失败率染红没有任何收益（2026-12-13 实测：
		// 同一阶段 session 路径 55k 字符跳过、workflow 路径 1 秒后用 32k
		// 紧凑 objective 判定成功）。
		ctx = WithStageRecallDone(ctx)
	}

	// 1c. 策略决策留痕 (design/03 §4.4): 这一行必须紧跟在**全部注入之后、执行之前**。
	// 提前会漏掉后注入的块, 推后到执行之后则拿不到"失败的那次注入了什么" —— 而那正是
	// uplift 归因最要看的一类。见 policy_decision.go。
	we.writePolicyDecisionSpan(ctx, policyDecision{
		Stage: stage.Name, Role: stage.Agent, Team: team.Name,
		ExperienceIDs: injectedExpIDs,
		Blackboard:    bbContext != "",
		Reference:     referenceContext != "",
		UserFeedback:  injectedUserFeedback,
		Prompt:        prompt,
		Objective:     objective,
	}, promptCanary)

	// 2. 创建 V2 Task (LLM 可通过 TaskList 看到团队进度)
	var v2TaskID string
	if we.taskTracker != nil {
		taskSubject := fmt.Sprintf("[%s] %s", team.Name, stage.Name)
		id, err := we.taskTracker.AddTask(taskSubject, objective, stage.Agent)
		if err == nil {
			v2TaskID = id
			_ = we.taskTracker.SetTaskStatus(id, "in_progress")
		}
	}

	we.notify(we.chatID, fmt.Sprintf("🔄 阶段 **%s** (%s) 开始执行...", stage.Name, stage.Agent))

	// 3. 执行 Agent (带智能重试)
	sr := we.executeStageWithRetry(ctx, stage, prompt, objective, team, injectedExpIDs)
	sr.Name = stage.Name
	sr.Role = stage.Agent
	sr.V2TaskID = v2TaskID

	// 4. 将结果写入 Blackboard (bMAS 核心: Agent 执行后写回黑板)
	if team.Blackboard != nil {
		if sr.Status == TaskCompleted {
			team.Blackboard.Write(stage.Name+"-result", sr.Output, stage.Agent, "result")
			team.Blackboard.Write(stage.Name+"-status", "completed", "system", "progress")
			// 修复 handoff key 不匹配: 对抗轮次阶段 (如 implement-round3) 同时写入
			// 基础名 (如 implement-result), 确保 HandoffContext 能正确查找。
			if baseName := stripRoundSuffix(stage.Name); baseName != stage.Name {
				team.Blackboard.Write(baseName+"-result", sr.Output, stage.Agent, "result")
			}
		} else {
			team.Blackboard.Write(stage.Name+"-status", "failed: "+sr.Error, "system", "progress")
		}
	}

	// 5. 更新 V2 Task 状态
	if we.taskTracker != nil && v2TaskID != "" {
		if sr.Status == TaskCompleted {
			_ = we.taskTracker.SetTaskStatus(v2TaskID, "completed")
		} else {
			_ = we.taskTracker.SetTaskStatus(v2TaskID, "failed")
		}
	}

	// 6. 记录执行轨迹 (RECORD) + 经验反馈 (EVOLVE) + 增量学习
	if we.evolution != nil {
		traj := Trajectory{
			RunID:     trace.From(ctx).RunID,
			TeamName:  team.Name,
			StageName: stage.Name,
			Role:      stage.Agent,
			Objective: objective,
			Input:     prompt,
			Output:    sr.Output,
			Error:     sr.Error,
			Success:   sr.Status == TaskCompleted,
			Duration:  sr.Duration,
			Timestamp: time.Now(),
		}
		we.evolution.RecordTrajectory(traj)
		// V2双向学习: 成功+失败都提炼经验 (参考 ExpeL/MiniMax)
		we.evolution.LearnFromStage(traj)
		// V2反事实学习: 失败时额外生成假设性策略
		if sr.Status == TaskFailed {
			we.evolution.LearnCounterfactual(traj)
		}
		// 学习反馈: stage 二值 → RewardBus 加权分 (design/03 §4.3a 升级点3)。
		feedbackScore := stageFeedbackScore(we.evolution, traj.RunID, team.Name, stage.Name,
			sr.Status == TaskCompleted)
		if len(injectedExpIDs) > 0 {
			we.evolution.RecordBatchFeedbackScored(injectedExpIDs, feedbackScore)
			// V2注入效果追踪。带 RunID (13.8.4): 注入配对 uplift 以 (节点, 目标签名)
			// 分桶后, 同桶内"有注入 run"要按 RunID join 回 run 级事实 —— 没有 RunID
			// 的注入记录无法成为配对的一臂。
			we.evolution.RecordInjectionScoredRun(injectedExpIDs, stage.Name, team.Name, stage.Agent,
				feedbackScore, traj.RunID)
		} else {
			// 无注入: 更新基线成功率 (用于 Uplift 计算)
			we.evolution.UpdateBaselineScored(feedbackScore)
		}
	}

	// 发射 observability stage 完成/失败事件
	stageDur := time.Since(stageStart).Seconds()
	if sr.Status == TaskCompleted {
		observability.Emit(observability.Event{
			Type:      observability.EvtStageComplete,
			Timestamp: time.Now(),
			TraceID:   traceCtx.TraceID,
			SpanID:    traceCtx.SpanID,
			Module:    "workflow",
			Name:      stage.Name,
			Payload: map[string]interface{}{
				"team_id":      team.Name,
				"workflow":     team.Workflow,
				"stage_name":   stage.Name,
				"agent_role":   stage.Agent,
				"duration_sec": stageDur,
				"success":      true,
				"output_len":   len(sr.Output),
			},
		})
	} else {
		observability.Emit(observability.Event{
			Type:      observability.EvtStageFail,
			Timestamp: time.Now(),
			TraceID:   traceCtx.TraceID,
			SpanID:    traceCtx.SpanID,
			Module:    "workflow",
			Name:      stage.Name,
			Payload: map[string]interface{}{
				"team_id":      team.Name,
				"workflow":     team.Workflow,
				"stage_name":   stage.Name,
				"agent_role":   stage.Agent,
				"duration_sec": stageDur,
				"success":      false,
				"error":        sr.Error,
			},
		})
	}

	return sr
}

// executeStageWithRetry 带错误分类的重试环: 输出校验失败→改写 prompt 重试; 瞬态错误→
// 指数退避重试; 429 限流→长退避 + 独立计数上限; 永久错误→立即返回不重试。
//
// 算法解读：
//
//	原理：先跑一次 Agent, 再按错误性质分流。成功但输出不合规时, 把校验错误拼回 prompt
//	      做一次定向修正重试; 失败时用 isStageTransientError 分类 —— 永久错误直接返回,
//	      瞬态错误按 computeRetryDelay 退避重试, 429 另走独立计数器 (退避 ≥30s 起)。
//	关键不变量：限流重试**不消耗**普通 attempt 预算 (rateLimitAttempt 与 attempt 两条
//	      计数分离) —— 否则一段限流会把普通重试次数吃光; 反向也成立, 普通重试不能绕过
//	      限流硬上限。外层驱动时 (isOuterRetryDriven) 两档上限被压到 1/3, 消除与
//	      Coordinator.executeStageWithRetry 的嵌套重试乘法。
//	代价与边界：最坏耗时是各次退避之和, 由外层 stageCtx 的超时兜底; 错误分类是纯子串
//	      匹配, 上游文案一改分类就会漂 (词表见 isStageTransientError)。
//	设计权衡：不引入通用重试库 —— 这里要给"输出形态错误"单开一条便宜且有针对性 (拼
//	      校验反馈) 的修正路径, 通用退避器表达不了这条分支。
func (we *WorkflowExecutor) executeStageWithRetry(ctx context.Context, stage StageDef, prompt, objective string, team *ProductionTeam, injectedExpIDs []string) StageResult {
	var lastErr StageResult
	var rateLimitAttempt int // 限流专用重试计数器

	// 外层(Coordinator 恢复路径)驱动时内层退化为单次尝试, 消除嵌套重试放大;
	// 输出校验修正重试保留 1 次(便宜且针对性强), 限流耐心也大幅缩短(外层会再来)。
	effMaxRetries := stageRetryMaxRetries
	effRateLimitMax := stageRateLimitMaxRetries
	if isOuterRetryDriven(ctx) {
		effMaxRetries = 1
		effRateLimitMax = 3
	}
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return StageResult{Role: stage.Agent, Status: TaskFailed, Error: "cancelled"}
		}

		// 动态超时: 根据角色和尝试次数调整
		// 限流时增加超时预算, 给 RateLimitGuard 足够的等待时间
		timeout := stageAttemptTimeout(we, stage.Agent, attempt, stage.TimeoutSec, rateLimitAttempt > 0)
		stageCtx, stageCancel := context.WithTimeout(ctx, timeout)

		attemptLabel := fmt.Sprintf("%d", attempt+1)
		if rateLimitAttempt > 0 {
			attemptLabel = fmt.Sprintf("%d (限流第 %d 次)", attempt+1, rateLimitAttempt)
		}
		we.notify(we.chatID, fmt.Sprintf("🔄 阶段 **%s** (%s) 第 %s 次尝试...",
			stage.Name, stage.Agent, attemptLabel))

		sr := we.runAgent(withStage(stageCtx, stage.Name), stage.Agent, prompt, team)
		stageCancel()

		if sr.Status == TaskCompleted {
			if validationErr := validateStageOutputForRetry(stage, objective, sr.Output); validationErr != "" {
				lastErr = StageResult{Role: stage.Agent, Status: TaskFailed, Error: validationErr, Output: sr.Output}
				if fallback := deterministicStageValidationFallback(stage, objective, validationErr); fallback.Status == TaskCompleted && shouldUseStageValidationFallback(stage, objective, validationErr, attempt) {
					we.notify(we.chatID, fmt.Sprintf("🧭 阶段 **%s** 输出越界, 使用确定性 fallback: %s", stage.Name, validationErr))
					return fallback
				}
				if attempt >= effMaxRetries {
					if fallback := deterministicPlannerFallbackStageResult(stage, objective, validationErr); fallback.Status == TaskCompleted {
						we.notify(we.chatID, fmt.Sprintf("🧭 阶段 **%s** 多次越界, 使用通用 V1 纵切 fallback WBS", stage.Name))
						return fallback
					}
					we.notify(we.chatID, fmt.Sprintf("❌ 阶段 **%s** 输出校验失败: %s", stage.Name, validationErr))
					return lastErr
				}
				we.notify(we.chatID, fmt.Sprintf("⚠️ 阶段 **%s** 输出校验失败, 将重试: %s", stage.Name, validationErr))
				// 重试不是原样重放: 把校验错误回灌进 prompt, 让下一次尝试带上"上次错在哪"的定向修正。
				prompt = prompt + "\n\n## 上次输出无效, 必须修正\n" + validationErr + "\n只输出该阶段要求的最终内容; 不要输出工具调用、bash 命令或元任务。\n"
				continue
			}
			if attempt > 0 {
				we.notify(we.chatID, fmt.Sprintf("✅ 阶段 **%s** 第 %d 次尝试成功", stage.Name, attempt+1))
			}
			return sr
		}

		lastErr = sr

		// P0-1: 这里**故意没有** run 预算的分支。
		//
		// 看似该有 —— 预算闸门是事后记账, 每次重试都是真的再花一笔钱 —— 但下面那条
		// isStageTransientError 已经把它接住了: RunBudgetError 的文案含
		// "run token budget exhausted", 命中瞬态模式表里的 "retry", 于是 !transient
		// 为假, 落进"永久错误, 不重试"分支直接返回。变异测试实测: 把这条显式分支
		// 整块注释掉, 本包的预算判据一条不红 —— 它从未通电。
		//
		// 冗余不等于无害: 它插在 isStageTransientError 之前, 会把"预算失败不重试"
		// 从一个可读的既有规则变成一条隐式依赖 (删了它也不报错, 于是没人知道它在)。
		// 真正做分流的是外层 Coordinator.executeStageWithRetry 里的 cause 判据,
		// 那条是通电的 (见 budget_retry_test.go 的对照臂)。
		//
		// 这个断言把隐式依赖变成显式的。危险的方向只有一个: 往瞬态模式表里**加**一条
		// 能命中预算文案的词 (如 "budget" / "exhausted") —— 那一刻预算失败就变成了
		// "瞬态错误", 内层环会开始反复重试。反之删掉 "retry" 是安全的 (它让预算错误
		// 落进非瞬态分支, 正是想要的结果)。变异测试两个方向都跑过: 加 "budget" ⇒
		// 立刻 panic; 删 "retry" ⇒ 不 panic 且行为不变。
		if sr.cause != nil && isStageTransientError(sr.Error) &&
			errors.Is(sr.cause, internal_hook.ErrRunBudgetExhausted) {
			panic("run 预算耗尽被判成了瞬态错误 —— 内层重试环会把它当普通瞬态错误反复重试")
		}

		if isStageRetryableOutputError(sr.Error) {
			if fallback := deterministicStageValidationFallback(stage, objective, sr.Error); fallback.Status == TaskCompleted && shouldUseStageValidationFallback(stage, objective, sr.Error, attempt) {
				we.notify(we.chatID, fmt.Sprintf("🧭 阶段 **%s** 输出形态错误, 使用确定性 fallback: %s", stage.Name, sr.Error))
				return fallback
			}
			if attempt >= effMaxRetries {
				we.notify(we.chatID, fmt.Sprintf("❌ 阶段 **%s** 输出形态错误重试耗尽: %s", stage.Name, sr.Error))
				return sr
			}
			we.notify(we.chatID, fmt.Sprintf("⚠️ 阶段 **%s** 输出形态错误, 将重试: %s", stage.Name, sr.Error))
			prompt = buildStageOutputRetryPrompt(prompt, stage, sr.Error, sr.Output)
			continue
		}

		// 错误分类: 瞬态错误 vs 永久错误
		if !isStageTransientError(sr.Error) {
			// 永久错误 (产出验证失败、编译错误等): 不重试, 直接失败
			we.notify(we.chatID, fmt.Sprintf("❌ 阶段 **%s** 永久错误, 不重试: %s", stage.Name, sr.Error))
			return sr
		}

		// 检测是否为 429 限流。判据与图层 AIMD 背压拦截器共用一份
		// (graph_interceptors.go isRateLimitErrText): 两处各写一份必然漂移, 漂移后
		// "重试环认为在限流、背压环认为没有" 这种不一致极难排查。
		if isRateLimit := isRateLimitErrText(sr.Error); isRateLimit {
			rateLimitAttempt++
			if rateLimitAttempt > effRateLimitMax {
				we.notify(we.chatID, fmt.Sprintf(
					"❌ 阶段 **%s** 限流重试达硬上限 (%d 次), 交由上层处理: %s",
					stage.Name, effRateLimitMax, sr.Error))
				return StageResult{
					Role:   stage.Agent,
					Status: TaskFailed,
					Error:  fmt.Sprintf("限流重试达硬上限 (%d): %s", effRateLimitMax, sr.Error),
				}
			}
			// 429 限流: 有限耐心重试 (硬上限 effRateLimitMax), 等待期间
			// 利用 RateLimitGuard 的全局退避机制自动冷却
			delay := computeRetryDelay(min(rateLimitAttempt-1, 5), true) // 最多用第 5 档退避
			// 限流时增加固定等待, 让 RateLimitGuard 冷却
			if delay < 30*time.Second {
				delay = 30 * time.Second
			}

			we.notify(we.chatID, fmt.Sprintf(
				"⏳ 阶段 **%s** 遇到 LLM 限流 (429), 等待 %.0f 秒后无限重试...\n"+
					"▸ 已等待限流解除 %d 次 | 错误: %s",
				stage.Name, delay.Seconds(), rateLimitAttempt, sr.Error))

			if strings.TrimSpace(sr.Progress) != "" {
				prompt = appendStageProgressResume(prompt, stage, sr.Error, sr.Progress, sr.SessionID)
			}
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return StageResult{Role: stage.Agent, Status: TaskFailed, Error: "cancelled during retry"}
			}
			continue // 限流重试不计入普通 attempt 上限, 但受 effRateLimitMax 硬上限约束
		}

		// 非限流瞬态错误: 有限重试
		if attempt >= effMaxRetries {
			break
		}

		delay := computeRetryDelay(attempt, false)
		if strings.TrimSpace(sr.Progress) != "" {
			prompt = appendStageProgressResume(prompt, stage, sr.Error, sr.Progress, sr.SessionID)
		}
		we.notify(we.chatID, fmt.Sprintf("⚠️ 阶段 **%s** 第 %d 次尝试失败, %.0f秒后重试...\n错误: %s",
			stage.Name, attempt+1, delay.Seconds(), sr.Error))

		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return StageResult{Role: stage.Agent, Status: TaskFailed, Error: "cancelled during retry"}
		}
	}

	// 非限流瞬态错误重试耗尽
	return StageResult{
		Role:   stage.Agent,
		Status: TaskFailed,
		Error:  fmt.Sprintf("超过最大重试次数 (%d): %s", effMaxRetries, lastErr.Error),
	}
}

// isStageRetryableOutputError 判断错误是否属于"输出形态错误" (可通过改写 prompt 修正),
// 与瞬态网络错误区分 —— 两者都重试, 但修正手段不同。
func isStageRetryableOutputError(errStr string) bool {
	if errStr == "" {
		return false
	}
	lower := strings.ToLower(errStr)
	patterns := []string{
		"产出验证失败", "输出校验失败", "产出过短", "无结构化内容", "角色扮演空转",
		"伪工具调用", "pseudo tool", "tool call",
	}
	for _, pattern := range patterns {
		if strings.Contains(lower, strings.ToLower(pattern)) {
			return true
		}
	}
	return false
}

// deterministicPlannerFallbackStageResult 为 planner 阶段合成确定性 WBS 兜底产出
// (仅当目标是 V1 纵切、且失败原因确为 WBS 不可解析/不可执行时, 否则返回失败)。
func deterministicPlannerFallbackStageResult(stage StageDef, objective, reason string) StageResult {
	role := strings.ToLower(strings.TrimSpace(stage.Agent))
	name := strings.ToLower(strings.TrimSpace(stage.Name))
	if role != "planner" && name != "plan" {
		return StageResult{Status: TaskFailed}
	}
	if !objectiveAllowsDeterministicV1Fallback(objective) {
		return StageResult{Status: TaskFailed}
	}
	if !strings.Contains(reason, "Planner WBS 不可执行") && !strings.Contains(reason, "Planner 输出不是可解析") {
		return StageResult{Status: TaskFailed}
	}
	tasks := synthesizeObjectiveWBS(objective)
	if len(tasks) == 0 {
		return StageResult{Status: TaskFailed}
	}
	out, err := marshalRawTasksAsWBSJSON(tasks)
	if err != nil {
		return StageResult{Status: TaskFailed, Error: err.Error()}
	}
	return StageResult{
		Name:   stage.Name,
		Role:   stage.Agent,
		Status: TaskCompleted,
		Output: out,
	}
}

// deterministicStageValidationFallback 按角色分派确定性兜底: planner → 合成 WBS,
// researcher/architect → 模板报告, 其余角色不兜底 (返回失败)。
func deterministicStageValidationFallback(stage StageDef, objective, reason string) StageResult {
	if fallback := deterministicPlannerFallbackStageResult(stage, objective, reason); fallback.Status == TaskCompleted {
		return fallback
	}
	role := strings.ToLower(strings.TrimSpace(stage.Agent))
	name := strings.ToLower(strings.TrimSpace(stage.Name))
	switch {
	case role == "researcher" || name == "research":
		return deterministicResearchFallbackStageResult(stage, objective, reason)
	case role == "architect" || name == "design":
		return deterministicArchitectFallbackStageResult(stage, objective, reason)
	default:
		return StageResult{Status: TaskFailed}
	}
}

// shouldUseStageValidationFallback 判定是否该启用确定性兜底 —— 按角色 + 失败原因 +
// 尝试次数三重条件, 避免过早放弃真实模型的产出 (首轮通常仍值得重试)。
func shouldUseStageValidationFallback(stage StageDef, objective, reason string, attempt int) bool {
	role := strings.ToLower(strings.TrimSpace(stage.Agent))
	name := strings.ToLower(strings.TrimSpace(stage.Name))
	if role == "researcher" || role == "architect" || name == "research" || name == "design" {
		if objectiveRequiresDesignCompleteMode(objective) && attempt == 0 {
			return false
		}
		return strings.Contains(reason, "伪工具调用") || strings.Contains(strings.ToLower(reason), "pseudo tool")
	}
	if role == "planner" || name == "plan" {
		if !objectiveAllowsDeterministicV1Fallback(objective) {
			return false
		}
		return attempt >= 1 && strings.Contains(reason, "Planner WBS 不可执行")
	}
	return false
}

// deterministicResearchFallbackStageResult 生成 researcher 阶段的确定性调研报告兜底,
// 分 design-complete 与 V1 纵切两套模板 (由 objective 判定用哪套)。
func deterministicResearchFallbackStageResult(stage StageDef, objective, reason string) StageResult {
	if objectiveRequiresDesignCompleteMode(objective) {
		out := fmt.Sprintf(`## HEV 调研报告 (deterministic fallback)

### 假设
- 用户明确要求严格按照参考设计文档完整实现; 参考设计就是本次验收范围, 不允许降级为 V1 纵切、接口占位或仅 happy path。
- 当前回退仅用于替代无效的伪工具输出; 它不能缩小范围, 只能把设计文档中的强约束转译为研发团队可执行约束。
- 高风险内核能力必须 contract-first 分阶段落地: storage/事务/索引/查询/协议入口依赖方向必须清晰, 先核心契约和本地引擎, 后 HTTP/gRPC/MCP/CLI 适配。

### 证据与约束
- 目标: %s
- 失败原因: %s
- 必须覆盖目标中列出的高级能力, 包括 WAL/LSM/SST/Compaction/MVCC、HNSW/DiskANN/PQ、CSR/Cypher、FTS/symbol、Embedding、SQL、Memory/session/retrieve/format、MCP/HTTP/gRPC/CLI、安全与备份恢复。

### 推荐结论
- 采用 design-complete execution: contract/base layer -> core engines -> query/adapters -> protocol/CLI -> global verification。
- 每个 leaf 仍必须小于 2-4 分钟、只改 1-3 个文件、scoped build/test 通过; 但禁止用 V1 fallback 替代设计覆盖。
`, objective, truncateResult(reason, 600))
		return StageResult{Name: stage.Name, Role: stage.Agent, Status: TaskCompleted, Output: out}
	}
	out := fmt.Sprintf(`## HEV 调研报告 (deterministic fallback)

### 假设
- 用户目标要求交付一个本地可编译、可测试的 V1 纵切实现, 而不是一次性实现完整企业级/分布式/高阶存储内核。
- 参考设计只作为产品方向输入; 当前实现应优先提供稳定接口、最小本地存储、基础检索和回归测试。
- 未明确要求外部服务面时, 不引入 HTTP/gRPC/RPC server/client、API Key 或远程依赖。

### 证据与约束
- 目标: %s
- 失败原因: %s
- 研发团队应把高级能力作为未来扩展点, 包括 WAL/LSM/SSTable/HNSW/MVCC/分布式复制等, 当前 V1 不直接实现这些核心引擎。

### 推荐结论
- 采用本地库/CLI 优先的 V1 vertical slice: manifest、入口、核心 API/types、最小本地 store、最小查询/search、测试与本地验证。
- 所有 leaf 必须小于 2-4 分钟, scoped build/test 通过后再进入下游。
`, objective, truncateResult(reason, 600))
	return StageResult{Name: stage.Name, Role: stage.Agent, Status: TaskCompleted, Output: out}
}

// deterministicArchitectFallbackStageResult 生成 architect 阶段的确定性架构设计兜底,
// 同样分 design-complete 与 V1 纵切两套模板。
func deterministicArchitectFallbackStageResult(stage StageDef, objective, reason string) StageResult {
	targetRoot := inferObjectiveTargetRoot(objective)
	if targetRoot == "" {
		targetRoot = "app"
	}
	adapter := planningLanguageAdapterFor(inferPlanningLanguageID(objective, ""))
	if objectiveRequiresDesignCompleteMode(objective) {
		out := fmt.Sprintf(`## 架构设计 (deterministic fallback)

### 目标
%s

### 设计边界
- 输出目录: %s
- 语言适配器: %s
- 本次是 design-complete 任务: 参考设计文档是验收范围, 不允许降级成 V1 纵切。
- 所有高级能力必须进入模块边界和 WBS: storage/WAL/LSM/SST/compaction/MVCC、vector/HNSW/DiskANN/PQ、graph/CSR/Cypher、file/chunk/FTS/symbol、embedding、SQL、memory/session/retrieve/format、protocol/MCP/HTTP/gRPC/CLI、安全/备份恢复。

### 模块边界
- contracts: Config、Engine、Transaction、KV、Vector、Graph、File、SQL、Memory、Protocol 的公共接口和错误类型。
- storage core: WAL、SST、MemTable、Manifest、Compaction、MVCC、Page/File layout。
- model engines: vector、graph、file、embedding、memory/retrieve/format。
- query layer: SQL parser/planner/executor、Cypher subset、semantic retrieval。
- adapters: MCP、HTTP、gRPC、CLI 只依赖稳定 contracts/query facade, 不反向阻塞核心引擎实现。
- verification: 每个核心 capability 有本地单测, 最终执行 go test ./...。

### 验证策略
- Planner 必须按 contract/base -> core engines -> query/adapters -> protocol/CLI -> global verification 分层。
- Protocol/API 入口不得作为核心 engine 的上游依赖; API 失败不能阻塞 storage/vector/graph/file/sql 核心 leaf。
- 每个 leaf 只修改目标文件并执行 scoped build/test。

fallback reason: %s
`, objective, targetRoot, adapter.ID, truncateResult(reason, 600))
		return StageResult{Name: stage.Name, Role: stage.Agent, Status: TaskCompleted, Output: out}
	}
	out := fmt.Sprintf(`## 架构设计 (deterministic fallback)

### 目标
%s

### 设计边界
- 输出目录: %s
- 语言适配器: %s
- 当前版本只交付 V1 纵切: 可编译项目骨架、核心 API/types、最小本地存储、最小检索/查询、测试和本地验证。
- 不实现未明确要求的外部服务面或高级存储内核: HTTP/gRPC/RPC server/client、API Key、WAL/LSM/SSTable/HNSW/MVCC/分布式复制等。

### 模块边界
- manifest/entry: 项目声明与最小入口。
- core: Config、Record/Document、Store/Search 接口、错误约定。
- storage: 内存或简单本地实现, 负责 Put/Get/Delete/List。
- search: 基础关键词或线性检索, 作为未来向量/倒排/图谱能力扩展点。
- tests: 覆盖 create/open、write/read/update/delete/list/search 的 happy path 和基础错误路径。

### 验证策略
- 每个 leaf 只修改目标文件并执行 scoped build/test。
- 最终 verification 只跑本地 build/test/TODO scan, 不调用 tester LLM。

fallback reason: %s
`, objective, targetRoot, adapter.ID, truncateResult(reason, 600))
	return StageResult{Name: stage.Name, Role: stage.Agent, Status: TaskCompleted, Output: out}
}

// marshalRawTasksAsWBSJSON 把内部 rawTask 列表序列化成 WBS JSON, 字段名与
// parseWBSFromJSON 的读取端对齐 (保证 round-trip 不丢字段)。
func marshalRawTasksAsWBSJSON(tasks []rawTask) (string, error) {
	type taskJSON struct {
		ID              string   `json:"id"`
		Title           string   `json:"title"`
		Role            string   `json:"role"`
		TaskType        string   `json:"taskType"`
		WorkUnitType    string   `json:"workUnitType,omitempty"`
		ParentID        string   `json:"parentId,omitempty"`
		DependsOn       []string `json:"dependsOn,omitempty"`
		EstimatedMin    int      `json:"estimatedMinutes,omitempty"`
		RiskLevel       string   `json:"riskLevel,omitempty"`
		ParallelGroup   string   `json:"parallelGroup,omitempty"`
		BlockingPolicy  string   `json:"blockingPolicy,omitempty"`
		TargetFiles     []string `json:"targetFiles,omitempty"`
		WriteFiles      []string `json:"writeFiles,omitempty"`
		ReadFiles       []string `json:"readFiles,omitempty"`
		ConflictKeys    []string `json:"conflictKeys,omitempty"`
		WriteScopes     []string `json:"writeScopes,omitempty"` // F13: 写域, 与 parseWBSFromJSON round-trip
		TargetPackages  []string `json:"targetPackages,omitempty"`
		Acceptance      string   `json:"acceptance,omitempty"`
		VerifyCommand   string   `json:"verifyCommand,omitempty"`
		DesignRef       string   `json:"designRef,omitempty"`
		SplitReason     string   `json:"splitReason,omitempty"`
		CapabilityID    string   `json:"capabilityId,omitempty"`
		ContractRefs    []string `json:"contractRefs,omitempty"`
		Provides        []string `json:"provides,omitempty"`
		Requires        []string `json:"requires,omitempty"`
		ConstraintRefs  []string `json:"constraintRefs,omitempty"`
		EstimatedChange int      `json:"estimatedChangedLOC,omitempty"`
	}
	out := struct {
		Tasks []taskJSON `json:"tasks"`
	}{Tasks: make([]taskJSON, 0, len(tasks))}
	for _, task := range tasks {
		id := strings.TrimSpace(task.num)
		if id == "" {
			id = strings.TrimSpace(task.title)
		}
		out.Tasks = append(out.Tasks, taskJSON{
			ID:              id,
			Title:           task.title,
			Role:            task.role,
			TaskType:        task.taskType,
			WorkUnitType:    task.workUnitType,
			ParentID:        task.parentID,
			DependsOn:       task.depNums,
			EstimatedMin:    task.estimatedMin,
			RiskLevel:       task.riskLevel,
			ParallelGroup:   task.parallelGroup,
			BlockingPolicy:  task.blockingPolicy,
			TargetFiles:     task.targetFiles,
			WriteFiles:      task.writeFiles,
			ReadFiles:       task.readFiles,
			ConflictKeys:    task.conflictKeys,
			WriteScopes:     task.writeScopes,
			TargetPackages:  task.targetPackages,
			Acceptance:      task.accept,
			VerifyCommand:   task.verifyCommand,
			DesignRef:       task.designRef,
			SplitReason:     task.splitReason,
			CapabilityID:    task.capabilityID,
			ContractRefs:    task.contractRefs,
			Provides:        task.provides,
			Requires:        task.requires,
			ConstraintRefs:  task.constraintRefs,
			EstimatedChange: task.estimatedLOC,
		})
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// buildStageOutputRetryPrompt 拼装"输出形态错误"的重试提示: 带上硬性规则 (禁伪工具调用)
// 与上次无效输出摘录, 并按角色点名必须直接产出的内容。
// appendStageProgressResume 把失败尝试的部分进展注入重试提示词，让模型续作而不是从零重跑。
// 只保留有界片段，并提醒以最新完整产出为准，避免模型把半截草稿当成最终 JSON。
func appendStageProgressResume(prompt string, stage StageDef, errText, progress, sessionID string) string {
	progress = strings.TrimSpace(progress)
	if progress == "" {
		return prompt
	}
	var b strings.Builder
	b.WriteString(prompt)
	b.WriteString("\n\n## 上次尝试的进展（已落盘 checkpoint，请在此基础上续作）\n")
	b.WriteString("上次失败原因: ")
	b.WriteString(strings.TrimSpace(errText))
	if sessionID != "" {
		b.WriteString("\n上次会话 transcript: ")
		b.WriteString(sessionID)
	}
	b.WriteString("\n以下是上次已经产出的中间内容/草稿片段（可能有截断）：\n```\n")
	b.WriteString(truncateResult(progress, 12000))
	b.WriteString("\n```\n请复用其中已核实的事实与已读取的文件线索，不要重复已经完成的检索；最终必须重新交付本阶段要求的完整 JSON。\n")
	return b.String()
}

func buildStageOutputRetryPrompt(base string, stage StageDef, reason, previousOutput string) string {
	role := strings.ToLower(strings.TrimSpace(stage.Agent))
	var required string
	switch role {
	case "researcher":
		required = "必须直接输出 HEV 调研报告，包含假设表、证据/反例、技术选型对比、关键难点方案、推荐结论。"
	case "architect":
		required = "必须直接输出架构设计文档，包含模块边界、接口契约、目录结构、依赖关系、验证策略。"
	case "planner":
		required = "必须直接输出严格 JSON WBS，不要 Markdown、不要解释、不要工具调用。"
	default:
		required = "必须直接输出该阶段要求的最终交付内容。"
	}
	return base + "\n\n## 上次输出无效, 请立即修正\n" +
		"失败原因: " + truncateResult(reason, 800) + "\n" +
		"硬性规则: 不要输出 `<minimax:tool_call>`、`<invoke>`、bash、Read、Search、Cat 或任何伪工具调用；本地参考资料已经注入 prompt，请基于已给内容直接完成。\n" +
		required + "\n" +
		"上次无效输出摘录:\n" + truncateResult(previousOutput, 1200) + "\n"
}

// validateStageOutputForRetry 校验阶段产出是否合格: planner 须是可解析且对目标可执行的
// JSON WBS, 调研/架构角色不得吐伪工具调用。合格返回空串, 否则返回失败原因。
func validateStageOutputForRetry(stage StageDef, objective, output string) string {
	role := strings.ToLower(strings.TrimSpace(stage.Agent))
	name := strings.ToLower(strings.TrimSpace(stage.Name))
	if role == "planner" || name == "plan" {
		if containsPseudoToolCall(output) {
			return "Planner 输出包含伪工具调用; Planner 只能输出严格 JSON WBS, 不能读取文件或执行命令"
		}
		tasks := parseWBSFromJSON(output)
		if len(tasks) == 0 {
			return "Planner 输出不是可解析的 JSON WBS"
		}
		if err := validateParsedWBSForObjective(tasks, objective); err != nil {
			return "Planner WBS 不可执行: " + err.Error()
		}
		return ""
	}
	if role == "researcher" || role == "architect" || name == "research" || name == "design" {
		if containsPseudoToolCall(output) {
			return "阶段输出包含伪工具调用; 本地参考资料已注入 prompt, 请直接产出最终内容"
		}
	}
	return ""
}

// containsPseudoToolCall 检测输出里是否出现伪工具调用痕迹 (模型把工具调用当普通文本吐出来)。
func containsPseudoToolCall(output string) bool {
	lower := strings.ToLower(output)
	patterns := []string{
		"<minimax:tool_call",
		"<invoke name=\"read\"",
		"<invoke name=\"bash\"",
		"```bash",
		"cat /",
		"ls -la /",
	}
	for _, pattern := range patterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// min 返回两整数中的较小者 (Go 1.21 内置 min 之前的本地实现)。
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// stageAttemptTimeout 是单次阶段尝试的墙钟预算: 角色超时 (含重试放大) 与限流放宽
// 之后, 再拿阶段**显式声明**的 timeoutSec 兜底取大。
//
// 为什么声明必须是下限而不是"仅供参考": computeStageTimeout 的角色表只有
// coder/tester/researcher 这几个内建名, 工作流自定义角色 (poster-logic-auditor
// 之类) 一律落到默认 10 分钟。声明 1800s 的审计阶段就这样在 600s 被 context
// 掐断, 报告只写了骨架; 而外层 (图引擎的节点预算) 给的更宽预算永远到不了 agent
// —— context.WithTimeout 取的是更早的那个 deadline。2026-11-25 的 poster 批
// 实测发生: logic-audit / adversarial 的发现全部丢失, 裁决只能对着空报告下 FAIL。
//
// 放宽只做"取大", 不设新的硬顶: 声明值本就由工作流作者给出, 再叠一层上限会让
// 声明的语义再次失真。
func stageAttemptTimeout(we *WorkflowExecutor, role string, attempt, declaredSec int, rateLimited bool) time.Duration {
	timeout := we.computeStageTimeout(role, attempt)
	if rateLimited {
		// 限流时增加 50% 超时预算, 让 API client 的 RateLimitGuard 有机会等待
		timeout = time.Duration(float64(timeout) * 1.5)
		if timeout > 45*time.Minute {
			timeout = 45 * time.Minute
		}
	}
	if declared := time.Duration(declaredSec) * time.Second; declared > timeout {
		timeout = declared
	}
	return timeout
}

// computeStageTimeout 按角色给阶段基础超时 (coder 25min / tester 15min / 调研架构 6min ...),
// 每次重试再放大 20%, 硬上限 40min。
func (we *WorkflowExecutor) computeStageTimeout(role string, attempt int) time.Duration {
	base := stageTimeout // 默认 10 分钟

	// 根据角色调整基础超时.
	// 注意: 做事型角色 (coder/tester) 在写 Phase1+Phase2 这种大功能时需要 20+ 分钟,
	// 之前 8 min 直接被 RunIsolated 撞墙. 这里大幅放宽; 简单 bug 修复阶段会有更短的
	// 总流水线截止时间兜底.
	switch role {
	case "coder":
		base = 25 * time.Minute
	case "researcher":
		base = 6 * time.Minute
	case "architect", "planner":
		base = 6 * time.Minute
	case "tester":
		base = 15 * time.Minute
	case "reviewer":
		base = 10 * time.Minute
	}

	// 每次重试增加 20% 超时预算 (给 LLM 更多时间)
	if attempt > 0 {
		multiplier := 1.0 + float64(attempt)*0.2
		base = time.Duration(float64(base) * multiplier)
	}

	// 硬上限: 给 coder 这种大动作放到 40 分钟; 简单角色配置远低于此, 不会受影响.
	if base > 40*time.Minute {
		base = 40 * time.Minute
	}

	return base
}

// effectiveParallel 取本 workflow 层的并发上限: 有动态建议且未超默认上限时用建议值,
// 否则用默认上限 (maxWorkflowParallelDefault)。
func (we *WorkflowExecutor) effectiveParallel() int {
	if we.concurrency != nil {
		suggested := we.concurrency.SuggestConcurrency()
		if suggested > 0 && suggested < maxWorkflowParallelDefault {
			return suggested
		}
		if suggested > maxWorkflowParallelDefault {
			return maxWorkflowParallelDefault
		}
	}
	return maxWorkflowParallelDefault
}

// executeParallel 用信号量把并发卡在 effectiveParallel() 以内, 并发执行一组阶段,
// 结果按下标写回 (与完成顺序无关)。
//
// 算法解读：
//
//	原理：每个阶段起一个 goroutine, 进入前先抢 sem 令牌, 因此同时在跑的阶段数不超过
//	      effectiveParallel()。
//	关键不变量：results 的下标必须与入参 stages 一一对应 —— 消费方按位置取结果, 若改成
//	      append 收集就变成"完成序", 与入参错位, 且这种错位只在并发时偶发。
//	代价与边界：无 per-stage 超时, 依赖 executeStage 内部的 stageCtx; 阶段内 panic 没有
//	      recover, 会带走整个进程。
//	设计权衡：不用 errgroup —— 需要"即使某个阶段失败也收齐全部结果"的语义, 由调用方
//	      按 Status 逐个判定, 而不是首个错误即取消其余。
func (we *WorkflowExecutor) executeParallel(ctx context.Context, stages []StageDef, objective string, prevResults map[string]string, team *ProductionTeam) []StageResult {
	results := make([]StageResult, len(stages))
	var wg sync.WaitGroup
	para := we.effectiveParallel()
	sem := make(chan struct{}, para)

	for i, stage := range stages {
		wg.Add(1)
		go func(idx int, s StageDef) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = we.executeStage(ctx, s, objective, prevResults, team)
		}(i, stage)
	}

	wg.Wait()
	return results
}

// isStageTransientError 用子串表判定错误是否瞬态 (超时/限流/网络/过载/5xx), 只有瞬态才重试。
func isStageTransientError(errStr string) bool {
	if errStr == "" {
		return false
	}
	lower := strings.ToLower(errStr)
	transientPatterns := []string{
		"context deadline exceeded", "timeout", "deadline",
		"429", "rate limit", "rate_limit", "throttl", "限流", "频率",
		"connection refused", "connection reset", "network",
		"503", "529", "overloaded", "过载",
		"burstrate", "allocationquota", "ratequota",
		"temporary", "transient", "retry",
	}
	for _, pat := range transientPatterns {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

// computeRetryDelay 计算重试退避: 指数增长 (base·2^attempt, 上限 120s) 后取全抖动 random(0, delay)。
//
// 算法解读：
//
//	原理：指数退避避免重试风暴, 全抖动 (full jitter) 把重试时刻摊成 [0, delay) 上的
//	      均匀分布。
//	关键不变量：必须先按 stageRetryMaxDelay 夹住 delay, **再**取抖动 —— 顺序反了
//	      (先抖动后夹) 会让上限失效, 因为抖动后的值仍可能超过上限。
//	代价与边界：全抖动下单次等待可能接近 0, 退避效果只体现在期望值 (≈delay/2) 上;
//	      限流路径 base 从 3s 提到 15s。
//	设计权衡：全抖动优于等抖动 (AWS 退避建议) —— 多 agent 并发重试时不会同步撞在同一时刻。
func computeRetryDelay(attempt int, isRateLimit bool) time.Duration {
	base := stageRetryBaseDelay
	if isRateLimit {
		base = 15 * time.Second
	}
	// 指数退避: base * 2^attempt
	delay := time.Duration(1<<uint(attempt)) * base
	if delay > stageRetryMaxDelay {
		delay = stageRetryMaxDelay
	}
	// 全抖动: random(0, delay)
	jitter := time.Duration(rand.Float64() * float64(delay))
	return jitter
}

// applyRoleOutputBudget 给工作流阶段应用角色的单次输出预算。
// 阶段显式模型优先，保留该模型自己的 maxTokens；否则角色声明覆盖 plan/模型默认值。
// 这是严格 JSON 工作流不被默认 16K 截成半份对象的执行层保障。
func applyRoleOutputBudget(roles *RoleRegistry, role string, stageModelDeclared bool, maxTokens *int) {
	if stageModelDeclared || roles == nil || maxTokens == nil {
		return
	}
	if rd := roles.Get(role); rd != nil && rd.MaxTokens > 0 {
		*maxTokens = rd.MaxTokens
	}
}

// runAgent 装配并运行单个 agent: 解析模型层级 (阶段声明 > role > plan) → 注入 RunMetadata
// → 建 runner → 挂运行中信箱投递 → 限时执行 → 产出验证 → 更新 agent 状态。
func (we *WorkflowExecutor) runAgent(ctx context.Context, role, prompt string, team *ProductionTeam) StageResult {
	start := time.Now()

	if we.factory == nil {
		return StageResult{Role: role, Status: TaskFailed, Error: "Agent 工厂未配置"}
	}

	// 更新 agent 状态 (含实时心跳: 进入运行态, 供 team status / dashboard 观测团队内部)
	team.mu.Lock()
	if ag, ok := team.Agents[role]; ok {
		ag.Status = AgentStatusRunning
		ag.Phase = "执行中"
		ag.LastBeat = time.Now()
	}
	team.mu.Unlock()
	team.persist()

	stageCtx := ctx
	stageCancel := func() {}
	if _, ok := stageCtx.Deadline(); !ok {
		// 单阶段超时保护: 防止 agent 陷入死循环。若上层已经设置了更精确的
		// 角色级 timeout, 这里不再覆盖。
		stageCtx, stageCancel = context.WithTimeout(ctx, stageTimeout)
	}
	defer stageCancel()

	// 模型层级解析: **阶段显式声明 > role > plan > 全局默认**。
	//
	// 阶段声明排在最前, 是因为它的粒度**比 role 更细** —— 同一个 role 可以在
	// "写" 的阶段用强模型、"审" 的阶段用便宜模型, 而这正是 StageDef.Model 存在的
	// 全部理由 (见其注释)。让它排在 role 之后等于永远不生效: 只要 plan.Roles 里
	// 配了这个 role (生产配置里配了大量 role), Resolve 就必然给得出一个答案。
	//
	// ★ 必须在这里解析而不能提前塞进 ctx: 本行**覆写** ModelConfigKey, 任何在
	// executeStage 里放进去的值都会被它整体冲掉 —— 这就是 graph_adapter.go 的
	// executorForNode 为什么要包一层 factory 而不是直接写 ctx 的同一条理由。
	if we.planCfgResolver != nil {
		resolved := we.planCfgResolver.Resolve(team.Workflow, role)
		stageModelDeclared := false
		if decl := StageDeclFromContext(ctx); strings.TrimSpace(decl.Model) != "" {
			stageModelDeclared = true
			alias := strings.TrimSpace(decl.Model)
			mc := we.planCfgResolver.ResolveRegisteredAlias(alias)
			if mc.ProviderName != "" {
				// 别名解析出来的这一份**完整**取代 plan 解析的那一份: 别名一旦指向
				// 另一个厂商, baseURL/apiKey/protocol 跟着换 —— 只换模型名会把请求
				// 带着别人的模型名发到默认端点去 (与 session.go 里 spec.ModelAlias
				// 的处置逐字同一条)。
				resolved = mc
				logging.Event(ctx, "stage.model_declared",
					"stage", stageFrom(ctx), "alias", alias, "model", mc.ProviderName)
			} else {
				// 显式声明是硬约束, 不是"尽力试试": 未知别名会让 runAgent 在造 runner
				// 之前失败。ResolveAlias 会猜 provider:model, 因此这里必须用严格解析,
				// 否则拼错一个字母也会静默跑成另一个模型。
				return StageResult{
					Role: role, Status: TaskFailed,
					Error:     fmt.Sprintf("阶段 %s 声明的模型别名 %q 未在模型目录注册", stageFrom(ctx), alias),
					StartedAt: start, Duration: time.Since(start).String(),
				}
			}
		}
		applyRoleOutputBudget(we.roles, role, stageModelDeclared, &resolved.MaxTokens)
		// 阶段显式预算是最后一跳：即使阶段同时声明了模型，也不能因跳过角色预算而
		// 把严格 JSON 工作流降回该模型的默认输出上限。
		if decl := StageDeclFromContext(ctx); decl.MaxTokens > 0 {
			resolved.MaxTokens = decl.MaxTokens
		}
		if decl := StageDeclFromContext(ctx); decl.MaxTurns > 0 {
			resolved.MaxTurns = decl.MaxTurns
		}
		stageCtx = context.WithValue(stageCtx, ModelConfigKey{}, resolved)
	}
	stageCtx = WithRunMetadata(stageCtx, RunMetadata{
		Source:   "team_stage",
		Purpose:  team.Name,
		Workflow: team.Workflow,
		Role:     role,
		Team:     team.Name,
		// Stage 让隔离运行的中间态按阶段分账 (H3-2, 见 withStage)
		Stage: stageFrom(ctx),
		// Cwd: 远程执行时要靠它声明工作区 (编译门禁跑在 <team.Cwd>/go.mod 上)。
		Cwd: team.Cwd,
	})
	// 成员 transcript 落在团队目录下: 部署里只有 teams 目录被挂回宿主,
	// HOME/.claude-go/projects 留在容器内 —— 放 projects 诊断侧根本读不到。
	// 支持落盘的 runner 从这里取目录; 不支持的读到空值, 行为不变。
	team.mu.Lock()
	memberDir := ""
	if team.dataDir != "" {
		memberDir = filepath.Join(team.dataDir, "members")
	}
	team.mu.Unlock()
	stageCtx = WithMemberTranscriptDir(stageCtx, memberDir)
	// 会话 id 由团队层先发号再下发, 而不是等 runner 回传: 放置感知工厂
	// (worker.runtimeRunner) 包了一层, 外层读不到内层 runner 的 SessionID()。
	// runner 仍然可以自行发号 (自定义实现); 那种情况下以它回传的值为准。
	memberSessionID := session.GenerateSessionID()
	stageCtx = WithMemberSessionID(stageCtx, memberSessionID)

	runner, err := we.factory(stageCtx, role, "")
	if err != nil {
		return StageResult{Role: role, Status: TaskFailed, Error: err.Error(), StartedAt: start, Duration: time.Since(start).String()}
	}

	// 运行中信箱投递 (21.8.12 P5 / D6-3 缺口 2 级 2)。
	//
	// 接在**这一处**而不是 executeStage: 只有这里拿得到 runner (也就是唯一可能实现
	// MidRunMailInjector 的那个对象), 而 executeStage 拿到的是 runner 已经跑完之后的
	// 返回串。四条路径 (pipeline/fanout/adversarial/graph) 全过 runAgent, 所以这一处
	// 覆盖四条 —— 与阶段起点那个注入点 (executeStage 的 takeMailFor) 是同一条理由。
	//
	// stage 名从 ctx 回读 (withStage 只在 executeStage 标注), 因此不支持的路径
	// (adversarial/novel 不带 stage) 收件人退化成 {role}, 而不是编一个名字出来。
	stopRelay := startMidRunMailRelay(stageCtx, runner, team, role, stageFrom(ctx))
	defer stopRelay()

	timeout := remainingContextTimeout(stageCtx, stageTimeout)
	if timeout <= 0 {
		return StageResult{Role: role, Status: TaskFailed, Error: "stage timeout before agent execution", StartedAt: start, Duration: time.Since(start).Round(time.Second).String()}
	}
	result, err := executeRunnerBounded(stageCtx, runner, prompt, timeout)
	duration := time.Since(start)

	// 成员 transcript 的会话 id: 优先用 runner 回传的值 (自定义 runner 可能自行
	// 发号), 它为空时退回团队层下发的那一个。放置感知工厂包了一层 runtimeRunner,
	// 内层 sessionAgentRunner 用的正是 ctx 里的 id —— 所以回退值与文件名一致。
	sessionID := ""
	if p, ok := runner.(SessionIDProvider); ok {
		sessionID = strings.TrimSpace(p.SessionID())
	}
	if sessionID == "" {
		sessionID = memberSessionID
	}
	stageName := stageFrom(ctx)
	runID := trace.From(stageCtx).RunID

	// 每次成员执行都留一条 MemberSession, 并在同一把锁里刷新 agent 状态。
	// 重试会再调一次 runAgent, 于是每次尝试各有自己的 sessionId —— 只记最后一次
	// 会让失败尝试的 transcript 变成没人引用的孤儿文件。
	recordMember := func(status string, out string, execErr error) {
		team.mu.Lock()
		if ag, ok := team.Agents[role]; ok {
			ag.Phase = ""
			ag.LastBeat = time.Now()
			ag.SessionID = sessionID
			if execErr != nil {
				ag.Status = AgentStatusFailed
				ag.Error = execErr.Error()
			} else if status == string(TaskFailed) {
				ag.Status = AgentStatusFailed
			} else {
				ag.Status = AgentStatusCompleted
				ag.Result = truncateResult(out, 1000)
			}
		}
		team.MemberSessions = append(team.MemberSessions, MemberSession{
			Role:        role,
			Stage:       stageName,
			SessionID:   sessionID,
			RunID:       runID,
			Status:      status,
			StartedAt:   start,
			Duration:    duration.Round(time.Second).String(),
			OutputChars: len(out),
		})
		// 重试密集的团队会把这张表拉得很长; 诊断只需要最近若干次,
		// 更早的 transcript 文件仍在 members/ 下, 只是不再被 team.json 引用。
		if n := len(team.MemberSessions); n > 200 {
			team.MemberSessions = append([]MemberSession(nil), team.MemberSessions[n-200:]...)
		}
		team.mu.Unlock()
		team.persist()
	}

	if err != nil {
		recordMember(string(TaskFailed), result, err)
		// cause 保留原始 error (含 budget 哨兵), 供 executeStageWithRetry 判定
		// "这个失败重试多少次都一样"。Error 字符串是给人看的, cause 是给控制流看的。
		return StageResult{Role: role, Status: TaskFailed, Error: err.Error(), Progress: truncateResult(result, 12000), cause: err, SessionID: sessionID, StartedAt: start, Duration: duration.Round(time.Second).String()}
	}

	// 产出验证: 防止 Agent "角色扮演空转"（仅声明就绪但无实际产出）
	if reason := validateAgentOutput(result, role); reason != "" {
		// V2 关键修复: 如果产出是 API 错误文本 (限流/超时/熔断), 将其转换为 API 错误,
		// 使 executeStageWithRetry 能识别为瞬态错误并自动重试。
		if reason == "__API_ERROR__" {
			recordMember(string(TaskFailed), result, nil)
			return StageResult{
				Role: role, Status: TaskFailed,
				Error:     fmt.Sprintf("API 错误 (限流/超时/熔断): %s", truncateResult(result, 200)),
				Output:    result,
				SessionID: sessionID,
				StartedAt: start, Duration: duration.Round(time.Second).String(),
			}
		}
		we.notify(we.chatID, fmt.Sprintf("⚠️ Agent **%s** 产出不合格: %s — 标记为失败并重试", role, reason))
		recordMember(string(TaskFailed), result, nil)
		return StageResult{
			Role: role, Status: TaskFailed,
			Error:     fmt.Sprintf("产出验证失败: %s", reason),
			Output:    result,
			SessionID: sessionID,
			StartedAt: start, Duration: duration.Round(time.Second).String(),
		}
	}

	recordMember(string(TaskCompleted), result, nil)
	return StageResult{
		Role: role, Status: TaskCompleted,
		Output: result, SessionID: sessionID, StartedAt: start,
		Duration: duration.Round(time.Second).String(),
	}
}

// remainingContextTimeout 返回 ctx 的剩余时间; 无 deadline 时返回 fallback, 已过期返回 0。
func remainingContextTimeout(ctx context.Context, fallback time.Duration) time.Duration {
	if ctx == nil {
		return fallback
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining < 0 {
			return 0
		}
		return remaining
	}
	return fallback
}

// ValidateAgentOutput 是 validateAgentOutput 的导出包装, 供外部包复用同一套产出校验。
func ValidateAgentOutput(output, role string) string {
	return validateAgentOutput(output, role)
}

// validateAgentOutput 判定 Agent 产出是否合格: 返回空串表示通过, 否则返回失败原因
// (特殊标记 "__API_ERROR__" 表示这其实是 API 错误文本, 应走瞬态重试)。
//
// 算法解读：
//
//	原理：分层递进的启发式筛 —— (0) 先认"明显是 API 错误包装文本"并打标; (1) 长度
//	      < 50 直接判过短; (2) 思考型角色 (architect/researcher/planner) 的"先读文档
//	      再做事"承诺型 stub; (3) 空转措辞计数 ≥2 且无实质标记; (4) 短且无结构化内容。
//	关键不变量：**必须先**认 API 错误 —— 否则限流/超时文本会被后面的长度或空转规则
//	      判成"产出不合格"这种永久错误, 重试环就不再重试它了。
//	代价与边界：全是关键词表, 对"合法但简短"的产出会误伤; 故对散文类角色 (isProseRole)
//	      单独放行 (≥50 字即算有实质内容), 否则一段成书点评会被判空转而拖垮整本书。
//	设计权衡：宁可漏判不可误杀 —— 只有确实像 stub/空转才拦, 因为误判会让整条流水线
//	      反复重试乃至失败。
func validateAgentOutput(output, role string) string {
	trimmed := strings.TrimSpace(output)

	// V2 关键修复: 只把"明显是 API 错误包装文本"的输出转成瞬态错误。
	// 不能全文匹配 "限流/timeout/429" 等词, 否则正常技术报告讨论限流、超时设计也会被误判。
	if looksLikeAPIErrorOutput(trimmed) {
		return "__API_ERROR__"
	}

	// 1. 基本长度检查 (有效产出通常 > 100 字符)
	if len(trimmed) < 50 {
		return "产出过短 (< 50 字符)，可能未实际执行任务"
	}
	lower := strings.ToLower(trimmed)

	// 思考型角色 (architect/researcher/planner) 在 DisableTools 模式下经常吐
	// "我将先读文档" 之类 1-2 句承诺型 stub. 这里识别两种典型 stub 形态:
	//   1. 输出非常短 (< 300 字符), 同时只包含 "执行/调用/读取" 这类动词 ➜ 标记为 stub
	//   2. 开头明确说 "我将先读 X / 首先读取 Y" 这类承诺型措辞 ➜ 标记为 stub
	// 对 1500+ 字符的正常设计稿不影响, 对 200-300 字符的合法简报也保留 (没有承诺措辞).
	roleLower := strings.ToLower(strings.TrimSpace(role))
	if roleLower == "architect" || roleLower == "researcher" || roleLower == "planner" {
		head := trimmed
		if len(head) > 600 {
			head = head[:600]
		}
		promiseTriggers := []string{
			"我将先读", "我将先看", "我先读", "我先看",
			"首先读取", "首先查看", "首先了解", "首先阅读", "首先获取",
			"我将按照", // "我将按照 X 流水线执行..." 这种描述性开场
			"i will first read", "i'll first read", "let me first read",
			"first, i will read", "first, let me read",
		}
		matchedPromise := false
		for _, p := range promiseTriggers {
			if strings.Contains(head, p) {
				matchedPromise = true
				break
			}
		}
		// 极短输出 + 承诺措辞 ➜ 几乎必然是 stub. 此时拒绝.
		if matchedPromise && len(trimmed) < 800 {
			return "思考型角色产出仅是 \"先读文档再做事\" 的承诺型 stub. 必须直接基于已注入的参考资料给出完整产出, 不要先承诺再行动"
		}
	}

	// 2. 空转模式检测: 仅声明角色就绪、未提供实质内容
	idlePatterns := []string{
		"i am ready", "i'm ready", "已就位", "已准备", "准备就绪",
		"i understand my role", "i have been assigned",
		"please provide", "please tell me", "请告诉我",
		"waiting for", "等待指令", "等待进一步",
		"now i have full understanding", "let me write",
	}
	idleCount := 0
	for _, pat := range idlePatterns {
		if strings.Contains(lower, pat) {
			idleCount++
		}
	}

	// 产出中 >50% 是角色声明/等待指令 → 空转
	hasSubstantiveContent := false
	substantiveMarkers := []string{
		"```", "##", "func ", "class ", "def ", "import ", "const ", "var ",
		"<svg", "<html", "<div", "export ", "package ", "module ",
		"CREATE TABLE", "SELECT ", "INSERT ",
		"步骤", "方案", "分析", "结论", "建议", "设计", "实现",
	}
	for _, marker := range substantiveMarkers {
		if strings.Contains(trimmed, marker) {
			hasSubstantiveContent = true
			break
		}
	}

	// 创作类角色 (小说家/编辑/世界观等) 的产出是自然语言散文/点评, 天然不含代码或
	// "##/```/分析/建议" 等结构化标记. 对这类角色, 只要 ≥50 字且非空转措辞即视为有实质内容,
	// 不再强求结构化标记 —— 否则一段合法但简短的成书点评会误判为 "空转", 拖垮整本已写好的书.
	if isProseRole(roleLower) && len(trimmed) >= 50 {
		hasSubstantiveContent = true
	}

	if idleCount >= 2 && !hasSubstantiveContent {
		return "检测到角色扮演空转 (仅声明就绪/等待指令，无实质产出)"
	}

	// 3. 过短且无代码/结构化内容
	if len(trimmed) < 200 && !hasSubstantiveContent {
		return "产出过短且无结构化内容 (代码、文档、分析等)"
	}

	return ""
}

// isProseRole 判断角色是否为"以自然语言散文为产出"的创作类角色 (小说家/编辑/世界观塑造等)。
// 这类角色的合法产出可能是纯散文, 不含代码/Markdown 结构标记, 故豁免结构化内容强校验。
func isProseRole(roleLower string) bool {
	proseMarkers := []string{
		"novel", "writer", "editor", "world", "char", "narrat",
		"soul", "fate", "outline", "plot", "story", "creative", "prose",
	}
	for _, m := range proseMarkers {
		if strings.Contains(roleLower, m) {
			return true
		}
	}
	return false
}

// looksLikeAPIErrorOutput 只看输出前 3 行 (最多 800 字符) 判断是否为 API 错误包装文本 ——
// 限定头部是为了避免正文里正常讨论限流/超时设计被误判。
func looksLikeAPIErrorOutput(output string) bool {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return false
	}
	lines := strings.Split(trimmed, "\n")
	head := strings.ToLower(strings.TrimSpace(strings.Join(lines[:min(len(lines), 3)], "\n")))
	if len(head) > 800 {
		head = head[:800]
	}
	apiErrorPrefixes := []string{
		"api error", "api 错误", "error:", "错误:", "request failed",
		"http 429", "429:", "status 429", "rate limit exceeded",
		"rate_limit", "context deadline exceeded", "deadline exceeded",
		"circuit breaker", "断路器触发", "family exhausted",
	}
	for _, prefix := range apiErrorPrefixes {
		if strings.HasPrefix(head, prefix) {
			return true
		}
	}
	apiErrorMarkers := []string{
		"api 返回 429", "api返回429", "api returned 429",
		"api 错误 (限流", "api 错误(限流",
		"api 错误 (超时", "api 错误(超时",
		"api 错误 (限流/超时/熔断)",
	}
	for _, marker := range apiErrorMarkers {
		if strings.Contains(head, marker) {
			return true
		}
	}
	return false
}

// buildStagePromptWithRoles 组装阶段提示词: 角色模板优先 (含专属 Skills); 角色模板是
// 纯人格 (无 {objective} 占位) 时补上 stage 的任务块; 角色表缺失/未命中时降级用内联 Prompt。
func buildStagePromptWithRoles(stage StageDef, objective string, prevResults map[string]string, roles *RoleRegistry) string {
	var prevOutput strings.Builder
	for _, dep := range stage.DependsOn {
		if r, ok := prevResults[dep]; ok {
			// 代码/HTML 产物完整传递 (供审查/渲染); 散文走关键行摘要。
			summary := summarizeDependency(r)
			prevOutput.WriteString(fmt.Sprintf("### Dependency output from %s:\n%s\n\nFull artifact/ref: blackboard key `%s-result`.\n\n", dep, summary, dep))
		}
	}

	// 代码类角色额外注入"先索引后精读"铁律
	extra := antiLoopDirective
	if roles != nil && isCodeAnalysisRole(roles.Get(stage.Agent)) {
		extra += codeIntelDirective
	}

	// 优先从角色注册表获取 (包含专属 Skills)
	if roles != nil {
		if merged := roles.MergedPrompt(stage.Agent, objective, prevOutput.String()); merged != "" {
			// 角色模板已承载任务目标 (SystemPrompt 含 {objective} 占位并已替换) → 不重复
			// 注入目标, 避免 70+ 个正常角色出现任务双写。
			//
			// ★ 但"目标已承载"不等于"阶段说明已承载": StageDef.Prompt 里除了
			//   {objective} 还可能有阶段独有的纪律与**输出契约**。原先这里直接返回
			//   merged + extra, 把整段阶段说明丢掉了 —— planning-audit 的严格 JSON
			//   契约只存在于 StageDef.Prompt, 于是 Deep 团队路径下模型只看到角色人格
			//   + 记忆, 自己造了一套 schema (items/defects/performance_conformance),
			//   webapp 的三阶段严格解析全部失败。CLI 路径没事, 是因为 --finalize-
			//   instruction 会把契约再送一次, 掩盖了这个丢失。
			//
			// 修法: 追加阶段说明的**增量** —— 目标已由角色模板承载, 这里替换成空串;
			// 上游产出若角色模板已经包含, 也不再重复 (challenge 的上游是完整审核
			// 对象, 复制一份会白白吃掉数万字符上下文)。
			if strings.TrimSpace(objective) == "" || strings.Contains(merged, objective) {
				deltaPrev := ""
				if strings.TrimSpace(prevOutput.String()) != "" && !strings.Contains(merged, prevOutput.String()) {
					deltaPrev = prevOutput.String()
				}
				if delta := strings.TrimSpace(substituteStagePlaceholders(stage.Prompt, "", deltaPrev, prevResults)); delta != "" {
					return merged + "\n\n---\n\n" + delta + extra
				}
				return merged + extra
			}
			// 角色模板是纯人格 (persona-only, 无 {objective} 占位, 如 creative-v2 的
			// creative-planner / html-developer / art-director / media-producer):
			// 必须补上 stage 的具体任务, 否则 agent 收不到目标, 只会自我介绍并反向索要需求 (历史 bug)。
			task := substituteStagePlaceholders(stage.Prompt, objective, prevOutput.String(), prevResults)
			// stage.Prompt 非空不等于它承载了目标。任务块本身也必须检查 ——
			// 海报这类动态工作流的内联 Prompt 往往只有操作说明, 没有 {objective};
			// 只看 task 是否为空会让 BRIEF 路径静默消失, agent 随后反向索要需求。
			if strings.TrimSpace(objective) == "" || !strings.Contains(task, objective) {
				if strings.TrimSpace(task) == "" {
					task = buildExplicitTaskBlock(objective, prevOutput.String())
				} else {
					task += "\n\n" + buildExplicitTaskBlock(objective, prevOutput.String())
				}
			}
			return merged + "\n\n---\n\n" + task + extra
		}
	}

	// 降级: 使用 StageDef 中的内联 Prompt
	prompt := substituteStagePlaceholders(stage.Prompt, objective, prevOutput.String(), prevResults)
	// 角色表缺失也必须保住目标。非空但无 {objective} 的 inline Prompt 与
	// persona-only 角色是同一个漏目标形状, 不能只在有角色的分支兜底。
	if strings.TrimSpace(objective) != "" && !strings.Contains(prompt, objective) {
		if strings.TrimSpace(prompt) == "" {
			prompt = buildExplicitTaskBlock(objective, prevOutput.String())
		} else {
			prompt += "\n\n" + buildExplicitTaskBlock(objective, prevOutput.String())
		}
	}
	return prompt + extra
}

// optionalStagePlaceholders 是"对应阶段可能尚未产出"的可选占位符。
// 当其对应键还不在 prevResults 中时 (如对抗第 1 轮还没有 visual-feedback),
// 替换为空字符串, 避免字面 {visual-feedback} 泄漏进提示词。
// 注意: {user_feedback} 不在此列 — 它由 executeStage 在更晚阶段按 team.PendingFeedback 处理。
var optionalStagePlaceholders = []string{"visual-feedback"}

// substituteStagePlaceholders 替换 stage 模板里的占位符:
//   - {objective}    → 任务目标
//   - {prev_result}  → 依赖阶段产出摘要
//   - {<阶段名>}      → 对应阶段产出 (如 {html-develop} {media-render} {visual-feedback})
//
// 刻意不删除未知的 {…}: taskDecompose 等模板含字面 JSON 大括号, 必须原样保留。
func substituteStagePlaceholders(tmpl, objective, prevResult string, prevResults map[string]string) string {
	s := strings.ReplaceAll(tmpl, "{objective}", objective)
	s = strings.ReplaceAll(s, "{prev_result}", prevResult)
	for k, v := range prevResults {
		s = strings.ReplaceAll(s, "{"+k+"}", summarizeDependency(v))
	}
	for _, opt := range optionalStagePlaceholders {
		if _, done := prevResults[opt]; !done {
			s = strings.ReplaceAll(s, "{"+opt+"}", "")
		}
	}
	return s
}

// buildExplicitTaskBlock 为"纯人格角色 + 无 stage 模板"的阶段 (如 final-delivery)
// 兜底注入明确任务, 直接对治"只自我介绍、反向索要需求"的失败模式。
func buildExplicitTaskBlock(objective, prevResult string) string {
	var b strings.Builder
	b.WriteString("## 当前任务\n")
	b.WriteString(objective)
	b.WriteString("\n")
	if strings.TrimSpace(prevResult) != "" {
		b.WriteString("\n## 已完成阶段产出 (基于此继续, 勿重复索要需求)\n")
		b.WriteString(prevResult)
		b.WriteString("\n")
	}
	b.WriteString("\n请直接产出本阶段要求的最终成果, 不要自我介绍, 也不要反过来索要需求。")
	return b.String()
}

// stripRoundSuffix 去掉对抗轮次后缀 (-round1..-round20), 得到阶段基础名; 无后缀则原样返回。
func stripRoundSuffix(name string) string {
	for i := 1; i <= 20; i++ {
		suffix := fmt.Sprintf("-round%d", i)
		if strings.HasSuffix(name, suffix) {
			return name[:len(name)-len(suffix)]
		}
	}
	return name
}

type LanguageToolchain struct {
	Language        string     // "go", "cpp", "rust", "python"
	BuildCmds       [][]string // 编译命令序列
	LintCmds        [][]string // 静态分析命令
	TestCmds        [][]string // 测试命令
	InitCmds        [][]string // 项目初始化命令
	FileExt         string     // ".go", ".cpp"/".h", ".rs", ".py"
	ProjectFile     string     // "go.mod", "CMakeLists.txt", "Cargo.toml", "pyproject.toml"
	Timeout         time.Duration
	MemoryMaxMB     int // 子进程内存上限 (MB), 0=不限制
	CPUQuotaPercent int // CPU 配额百分比, 0=不限制
}

// GetToolchain 按语言返回对应的工具链定义 (构建/检查/测试命令与内存/CPU 限额);
// 未知语言与空串一律回退到 Go。
func GetToolchain(lang string) *LanguageToolchain {
	switch lang {
	case "cpp", "c++":
		return &LanguageToolchain{
			Language: "cpp",
			// 默认: 最小化构建 (仅编译依赖当前源码的目标, 不构建 mysqld 全量)
			// 通过 make <file>.o 验证语法, 避免每次修改都触发全量构建
			BuildCmds:       [][]string{{"cmake", "-B", "build", "-DCMAKE_EXPORT_COMPILE_COMMANDS=ON"}, {"cmake", "--build", "build", "--parallel"}},
			LintCmds:        [][]string{{"cmake", "--build", "build", "--target", "all"}},
			TestCmds:        [][]string{{"ctest", "--test-dir", "build", "--output-on-failure"}},
			InitCmds:        [][]string{},
			FileExt:         ".cpp",
			ProjectFile:     "CMakeLists.txt",
			Timeout:         120 * time.Second,
			MemoryMaxMB:     16384,
			CPUQuotaPercent: 200,
			// MySQL/Percona 特殊处理: 增量编译时仅编译修改过的 .o
			// 在 BuildCmds 执行前, buildScript 会检测项目类型并动态调整策略
		}
	case "rust", "rs":
		return &LanguageToolchain{
			Language:        "rust",
			BuildCmds:       [][]string{{"cargo", "build"}},
			LintCmds:        [][]string{{"cargo", "clippy", "--", "-D", "warnings"}},
			TestCmds:        [][]string{{"cargo", "test"}},
			InitCmds:        [][]string{{"cargo", "init", "--name", "agentdb"}},
			FileExt:         ".rs",
			ProjectFile:     "Cargo.toml",
			Timeout:         120 * time.Second,
			MemoryMaxMB:     8192,
			CPUQuotaPercent: 200,
		}
	case "python", "py":
		return &LanguageToolchain{
			Language:        "python",
			BuildCmds:       [][]string{{"python", "-m", "compileall", "-q", "."}},
			LintCmds:        [][]string{{"python", "-m", "flake8", "."}},
			TestCmds:        [][]string{{"python", "-m", "pytest"}},
			InitCmds:        [][]string{},
			FileExt:         ".py",
			ProjectFile:     "pyproject.toml",
			Timeout:         60 * time.Second,
			MemoryMaxMB:     4096,
			CPUQuotaPercent: 200,
		}
	case "typescript", "ts":
		return &LanguageToolchain{
			Language:        "typescript",
			BuildCmds:       [][]string{},
			LintCmds:        [][]string{},
			TestCmds:        [][]string{},
			InitCmds:        [][]string{},
			FileExt:         ".ts",
			ProjectFile:     "package.json",
			Timeout:         60 * time.Second,
			MemoryMaxMB:     4096,
			CPUQuotaPercent: 200,
		}
	case "javascript", "js", "node":
		return &LanguageToolchain{
			Language:        "javascript",
			BuildCmds:       [][]string{},
			LintCmds:        [][]string{},
			TestCmds:        [][]string{{"npm", "test", "--", "--test-reporter=spec"}},
			InitCmds:        [][]string{},
			FileExt:         ".js",
			ProjectFile:     "package.json",
			Timeout:         60 * time.Second,
			MemoryMaxMB:     4096,
			CPUQuotaPercent: 200,
		}
	default: // "go" or empty
		return &LanguageToolchain{
			Language:        "go",
			BuildCmds:       [][]string{{"go", "build", "./..."}, {"go", "vet", "./..."}},
			LintCmds:        [][]string{},
			TestCmds:        [][]string{{"go", "test", "-count=1", "-timeout=30s", "-parallel=4", "./..."}},
			InitCmds:        [][]string{},
			FileExt:         ".go",
			ProjectFile:     "go.mod",
			Timeout:         30 * time.Second,
			MemoryMaxMB:     8192,
			CPUQuotaPercent: 200,
		}
	}
}

// BuildCheckLabel 返回该语言"编译通过"的人类可读判据文案 (写进交付说明用)。
func (tc *LanguageToolchain) BuildCheckLabel() string {
	switch tc.Language {
	case "cpp":
		return "cmake --build build 通过"
	case "rust":
		return "cargo build 通过"
	case "python":
		return "python -m py_compile 通过"
	default:
		return "go build 通过"
	}
}

// TestCheckLabel 返回该语言"测试通过"的人类可读判据文案。
func (tc *LanguageToolchain) TestCheckLabel() string {
	switch tc.Language {
	case "cpp":
		return "ctest --output-on-failure 通过"
	case "rust":
		return "cargo test 通过"
	case "python":
		return "pytest 通过"
	default:
		return "go test ./... 通过"
	}
}

// runBuildCheck 跑 Go 项目的编译检查 (runBuildCheckLang 的 Go 快捷入口), 返回空串表示通过。
func runBuildCheck(cwd string) string {
	return runBuildCheckLang(cwd, "go")
}

// mysqlCMakeConfigureArgs 返回 MySQL 首次 cmake configure 的参数 (关单测省 30-40% 编译时间、
// 关 debug 走 Release、复用系统 OpenSSL 与 bundled protobuf)。
func mysqlCMakeConfigureArgs() []string {
	return []string{
		"-B", "build",
		"-DWITH_UNIT_TESTS=OFF", // 节省 30-40% 编译时间
		"-DWITH_DEBUG=OFF",      // Release 模式
		"-DCMAKE_BUILD_TYPE=Release",
		"-DWITH_PROTOBUF=bundled", // 使用预编译 protobuf
		"-DWITH_SSL=system",       // 使用系统 OpenSSL
	}
}

// runMySQLBuildCheck 分三阶段做 MySQL 最小编译: 首次 configure → 构建核心库目标
// (mysqlEssentialTargets) → 链接 mysqld; 任一步失败返回诊断文本, 全通过返回空串。
func runMySQLBuildCheck(cwd string) string {
	jobs := CalcSafeMakeJobs()

	// 检测是否已配置 (避免每次 check 都重复 configure)
	mysqlBuildState.Lock()
	alreadyConfigured := mysqlBuildState.configured[cwd]
	mysqlBuildState.Unlock()

	buildCache := filepath.Join(cwd, "build", "CMakeCache.txt")
	_, statErr := os.Stat(buildCache)
	cacheOK := statErr == nil
	if cacheOK && !alreadyConfigured {
		mysqlBuildState.Lock()
		mysqlBuildState.configured[cwd] = true
		mysqlBuildState.Unlock()
		alreadyConfigured = true
	}

	// Phase 1: cmake configure (仅首次)
	if !alreadyConfigured {
		configureArgs := mysqlCMakeConfigureArgs()
		ctx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel1()
		out, err := runLimitedCommand(ctx1, cwd, append([]string{"cmake"}, configureArgs...), 16384, 200)
		if err != nil {
			return fmt.Sprintf("cmake configure 失败:\n%.*s", 2000, string(out))
		}
		mysqlBuildState.Lock()
		mysqlBuildState.configured[cwd] = true
		mysqlBuildState.Unlock()
	}

	// Phase 2: 构建基础库 (首次 + 增量都执行, CMake 增量编译)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel2()
	// 使用 ninja 或 make 的并行模式, 仅构建核心依赖
	baseArgs := []string{"--build", "build", "--parallel", fmt.Sprintf("%d", jobs)}
	for _, t := range mysqlEssentialTargets {
		baseArgs = append(baseArgs, "--target", t)
	}
	out2, err2 := runLimitedCommand(ctx2, cwd, append([]string{"cmake"}, baseArgs...), 16384, 200)
	if err2 != nil {
		return fmt.Sprintf("基础库编译失败:\n%.*s", 2000, string(out2))
	}

	// Phase 3: 构建 mysqld 主程序 (验证核心链接)
	ctx3, cancel3 := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel3()
	out3, err3 := runLimitedCommand(ctx3, cwd, []string{"cmake", "--build", "build", "--parallel", fmt.Sprintf("%d", jobs), "--target", "mysqld"}, 16384, 200)
	if err3 != nil {
		return fmt.Sprintf("mysqld 编译失败:\n%.*s", 2000, string(out3))
	}

	return ""
}

// runLimitedCommand 在沙箱限额下跑命令 (默认禁用网络)。
func runLimitedCommand(ctx context.Context, cwd string, args []string, memMaxMB, cpuQuotaPercent int) ([]byte, error) {
	return runLimitedCommandWithNetwork(ctx, cwd, args, memMaxMB, cpuQuotaPercent, true, nil)
}

// runLimitedCommandWithNetwork 在沙箱 (内存/CPU/进程数/输出字节限额) 下跑命令并返回合并输出;
// 失败且无输出时补出可诊断信息 (runtime/failureKind/exitCode/args), 让上层 build/test 报错有据可查。
func runLimitedCommandWithNetwork(ctx context.Context, cwd string, args []string, memMaxMB, cpuQuotaPercent int, networkDisabled bool, env map[string]string) ([]byte, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("empty command")
	}
	spec := sandbox.CommandSpec{
		Purpose:             "team-verification",
		Cwd:                 cwd,
		Args:                args,
		AllowUnsafeFallback: os.Getenv("CLAUDE_GO_SANDBOX_ALLOW_UNSAFE_FALLBACK") != "",
		NetworkDisabled:     networkDisabled,
		Env:                 env,
		Limits: sandbox.ResourceLimits{
			MemoryMaxMB:     memMaxMB,
			CPUQuotaPercent: cpuQuotaPercent,
			PidsMax:         256,
			OutputMaxBytes:  4 * 1024 * 1024,
			PreviewMaxBytes: 192 * 1024,
			LogMaxBytes:     16 * 1024 * 1024,
		},
	}
	tvDriver := sandbox.CurrentConfig().TeamVerification.Driver
	var result *sandbox.CommandResult
	var err error
	if sandbox.ServiceEnabled() || (tvDriver != "" && tvDriver != "legacy") {
		// 灰度开启（统一服务总开关或 TeamVerification.Driver 显式指定新后端）：走统一 SandboxService。
		// networkDisabled 已在上方映射进 spec.NetworkDisabled，trustDomain 固定 team-trusted。
		var preferredDrivers []string
		if tvDriver != "" && tvDriver != "legacy" {
			preferredDrivers = []string{tvDriver}
		}
		result, err = sandbox.RunThroughService(ctx, spec, nil, preferredDrivers, sandbox.TrustDomainTeam)
	} else {
		// 开关全关：保持原 DefaultManager().Run 路径，参数一字不差。
		result, err = sandbox.DefaultManager().Run(ctx, spec)
	}
	if result == nil {
		if err != nil {
			return []byte(fmt.Sprintf("[runLimitedCommand] sandbox 调度失败 (无 result): %v", err)), err
		}
		return nil, err
	}
	if result.Runtime == "process-unsafe" && memMaxMB > 0 {
		log.Printf("[workflow] sandbox isolated runtime unavailable, using output-limited process guard for %s", strings.Join(args, " "))
	}
	out := []byte(result.CombinedPreview)
	if err != nil {
		// 关键修复: out 为空时输出 err / FailureKind / RuntimeDetail / ExitCode, 让上层 build/test 检查能拿到可诊断信息。
		if len(out) == 0 {
			diag := buildLimitedCommandDiagnostics(result, err)
			out = []byte(diag)
		}
		if result.FailureKind != sandbox.FailureNone {
			return out, fmt.Errorf("%s: %w", result.FailureKind, err)
		}
		return out, err
	}
	return out, nil
}

// buildLimitedCommandDiagnostics 构造 sandbox 失败时的诊断信息, 用于 build/test 错误消息.
func buildLimitedCommandDiagnostics(result *sandbox.CommandResult, err error) string {
	if result == nil {
		if err != nil {
			return fmt.Sprintf("[runLimitedCommand] sandbox 无 result, err=%v", err)
		}
		return "[runLimitedCommand] sandbox 无 result 且无 err"
	}
	parts := []string{fmt.Sprintf("[runLimitedCommand] 命令未产生输出, sandbox 报告失败 (runtime=%s exit=%d)", result.Runtime, result.ExitCode)}
	if result.FailureKind != sandbox.FailureNone {
		parts = append(parts, fmt.Sprintf("failureKind=%s", result.FailureKind))
	}
	if result.RuntimeDetail != "" {
		parts = append(parts, fmt.Sprintf("runtimeDetail=%s", result.RuntimeDetail))
	}
	if result.LogDir != "" {
		parts = append(parts, fmt.Sprintf("logDir=%s", result.LogDir))
	}
	if err != nil {
		parts = append(parts, fmt.Sprintf("err=%v", err))
	}
	parts = append(parts, fmt.Sprintf("args=%s", strings.Join(result.Args, " ")))
	return strings.Join(parts, "\n")
}

// runBuildCheckLang 按语言跑编译检查: Go 项目先确保模块依赖就绪, MySQL 项目走分阶段最小编译,
// 其余语言返回失败文本。返回空串表示通过。
//
// 注意：`if tc.Language != "go" { return runBuildCheckLang(cwd, lang) }` 是**用相同实参
// 调回自己** —— 非 Go 语言在这里会无限递归直到栈溢出。从调用点 (runBuildCheck 恒传 "go"、
// runBuildCheckScoped 同款分支) 看, 这里本意应是某个按语言分派的兄弟函数。此处只记录, 未改代码。
func runBuildCheckLang(cwd, lang string) string {
	if cwd == "" {
		return ""
	}
	tc := GetToolchain(lang)
	if _, err := os.Stat(filepath.Join(cwd, tc.ProjectFile)); err != nil {
		if hasPrimarySourceFiles(cwd, tc) {
			return fmt.Sprintf("%s 未找到: 已发现源码文件，请在项目根目录初始化 %s 后再编译", tc.ProjectFile, tc.ProjectFile)
		}
		return ""
	}
	// MySQL/Percona 专用: 分阶段最小编译 (禁用测试, 仅构建核心目标)
	if lang == "cpp" && isMySQLProject(cwd) {
		return runMySQLBuildCheck(cwd)
	}
	if errText := ensureGoModuleDependencies(cwd, lang, tc); errText != "" {
		return errText
	}
	if tc.Language != "go" {
		return runBuildCheckLang(cwd, lang)
	}

	ctx, cancel := context.WithTimeout(context.Background(), tc.Timeout)
	defer cancel()

	var errors []string
	for _, args := range tc.BuildCmds {
		var env map[string]string
		if tc.Language == "go" {
			env = map[string]string{"GOFLAGS": "-mod=readonly"}
		}
		out, err := runLimitedCommandWithNetwork(ctx, cwd, args, tc.MemoryMaxMB, tc.CPUQuotaPercent, true, env)
		if err != nil {
			if tc.Language == "go" && isGoNoPackagesOutput(string(out)) {
				continue
			}
			errors = append(errors, fmt.Sprintf("%s 失败:\n%s", strings.Join(args, " "), string(out)))
		}
	}
	if len(errors) == 0 {
		return ""
	}
	result := strings.Join(errors, "\n\n")
	if len(result) > 3000 {
		result = result[:3000] + "\n...(截断)"
	}
	return result
}

// runBuildCheckScoped 只编译指定包 (scoped build, 产物写临时目录); 包列表为空或语言非 Go 时
// 退化为全量 runBuildCheckLang。返回空串表示通过。
//
// 注意：`if tc.Language != "go" { return runBuildCheckLang(cwd, lang) }` 与 runBuildCheckLang
// 内同名分支构成互相递归 —— 非 Go 语言会栈溢出 (见 runBuildCheckLang 的注释)。
func runBuildCheckScoped(cwd, lang string, targetPackages []string) string {
	if cwd == "" {
		return ""
	}
	if len(targetPackages) == 0 {
		return runBuildCheckLang(cwd, lang)
	}

	tc := GetToolchain(lang)
	if _, err := os.Stat(filepath.Join(cwd, tc.ProjectFile)); err != nil {
		if hasPrimarySourceFiles(cwd, tc) {
			return fmt.Sprintf("%s 未找到: 已发现源码文件，请在项目根目录初始化 %s 后再编译", tc.ProjectFile, tc.ProjectFile)
		}
		return ""
	}
	if errText := ensureGoModuleDependencies(cwd, lang, tc); errText != "" {
		return errText
	}
	if tc.Language != "go" {
		return runBuildCheckLang(cwd, lang)
	}
	targetPackages = existingGoTargetPackages(cwd, targetPackages)
	if len(targetPackages) == 0 {
		return runBuildCheckLang(cwd, lang)
	}

	ctx, cancel := context.WithTimeout(context.Background(), tc.Timeout)
	defer cancel()

	var errors []string
	tmpOutDir, _ := os.MkdirTemp("", "claude-go-buildcheck-*")
	if tmpOutDir != "" {
		defer os.RemoveAll(tmpOutDir)
	}
	for _, pkg := range targetPackages {
		args := []string{"go", "build", pkg}
		if tmpOutDir != "" && !strings.Contains(pkg, "...") {
			outName := strings.NewReplacer("/", "_", ".", "_").Replace(strings.Trim(pkg, "./"))
			if outName == "" {
				outName = "pkg"
			}
			args = []string{"go", "build", "-o", filepath.Join(tmpOutDir, outName), pkg}
		}
		var env map[string]string
		if tc.Language == "go" {
			env = map[string]string{"GOFLAGS": "-mod=readonly"}
		}
		out, err := runLimitedCommandWithNetwork(ctx, cwd, args, tc.MemoryMaxMB, tc.CPUQuotaPercent, true, env)
		if err != nil {
			errors = append(errors, fmt.Sprintf("%s 失败:\n%s", strings.Join(args, " "), string(out)))
		}
	}
	if len(errors) == 0 {
		return ""
	}
	result := strings.Join(errors, "\n\n")
	if len(result) > 3000 {
		result = result[:3000] + "\n...(截断)"
	}
	return result
}

// existingGoTargetPackages 把目标包规范成本地相对路径 (剥模块前缀、补 "./"、去重), 并滤掉
// 磁盘上不存在的目录; 返回空表示没有可编译的本地包。
func existingGoTargetPackages(cwd string, targetPackages []string) []string {
	if cwd == "" || len(targetPackages) == 0 {
		return nil
	}
	modulePath, _ := readGoModModuleAndRequires(filepath.Join(cwd, "go.mod"))
	modulePath = strings.TrimSpace(modulePath)
	var out []string
	seen := make(map[string]bool)
	for _, pkg := range targetPackages {
		pkg = strings.TrimSpace(filepath.ToSlash(pkg))
		if pkg == "" {
			continue
		}
		if modulePath != "" && strings.HasPrefix(pkg, modulePath+"/") {
			pkg = "./" + strings.TrimPrefix(pkg, modulePath+"/")
		}
		if strings.Contains(pkg, "...") {
			if !strings.HasPrefix(pkg, "./") && !strings.HasPrefix(pkg, ".") && !filepath.IsAbs(pkg) {
				pkg = "./" + pkg
			}
			if seen[pkg] {
				continue
			}
			out = append(out, pkg)
			seen[pkg] = true
			continue
		}
		if pkg == "." || pkg == "./" {
			if seen["."] {
				continue
			}
			out = append(out, ".")
			seen["."] = true
			continue
		}
		if !strings.HasPrefix(pkg, "./") {
			localDir := filepath.Join(cwd, filepath.FromSlash(pkg))
			if directoryHasGoFiles(localDir) {
				pkg = "./" + pkg
			} else {
				continue
			}
		}
		dir := filepath.Join(cwd, filepath.FromSlash(strings.TrimPrefix(pkg, "./")))
		if directoryHasGoFiles(dir) {
			if seen[pkg] {
				continue
			}
			out = append(out, pkg)
			seen[pkg] = true
		}
	}
	return out
}

// directoryHasGoFiles 判断目录下是否直接存在 .go 文件 (不递归子目录)。
func directoryHasGoFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.HasSuffix(entry.Name(), ".go") {
			return true
		}
	}
	return false
}

// sortedStageNames 把 prevResults 的键按名字定序。
//
// 存在的唯一理由是**确定性**: 原本直接 `for name := range prevResults` 建切片, map
// 遍历序每次运行都不同 ⇒ 提示词逐跑不同 ⇒ prompt 前缀缓存整段失效 + 同一输入的产出
// 不可复现。
func sortedStageNames(prevResults map[string]string) []string {
	out := make([]string, 0, len(prevResults))
	for name := range prevResults {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
