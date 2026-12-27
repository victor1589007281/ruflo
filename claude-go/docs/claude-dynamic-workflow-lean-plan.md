# Claude-compatible Dynamic Workflow：Token 治理与轻量化实施方案

> 2026-12-27 · claude-go · 基于 2026-12-26 15:36 → 2026-12-27 03:27 CST 窗口的真实观测修订。
> 本文只覆盖 Claude Code 兼容的 JavaScript Dynamic Workflow（`Workflow` 工具 + `pkg/dynworkflow`）。
> 旧的配置驱动 WorkflowDef 方案见 `docs/dynamic-workflow-design.md`，两者不是同一套东西。

## 0. 约束（不改）

- **不设预算上限**（不加 token 硬闸、不因 budget 拒绝/降级调用）。
- **不设并发上限**（保留运行时默认调度语义与 Claude 兼容的并发行为，不新增人为并发额度）。
- **不改模型路由**（主循环/子代理继续走现有解析后的最便宜模型，不在 workflow 层做模型切换或降级）。
- 只优化上下文用量、工具输出、状态交接、事实复用与可观测口径；如未来增加观测开关，默认关闭且只观测、不参与路由/限额。

## 1. 观测结论（为什么必须改口径与工作方式）

窗口内 12 个 workflow / 71 个 agent：

| 指标 | 实测 |
|---|---|
| 真实计费 tokens | 886,879,738（cache_miss 47.6M + cache_hit 833.6M + output 5.66M） |
| API 调用 / 工具调用 | 8,787 / 21,560（Bash 72%） |
| 工具输出 | 113.0 MB |
| 峰值 30 分钟 | 129M tokens / 27 并发 agent |
| 平均上下文 / 次 | 101.8K（94.6% cache_read） |
| 平均输出 / 次 | 644 |

根因：
1. **原生 `totalTokens` 口径错**：`wf_*.json.totalTokens` 是 `workflowProgress[].tokens` 的单次响应上下文快照（40–168K），报告 4.96M，真实 886.9M（约 179× 低估）；观测必须用 webapp `token.db`。
2. **长生命周期 agent**：单 agent 716 次调用 / 170 分钟，2–3 分钟即冲到 160K 上下文；后续每次请求都重复携带大上下文。
3. **工具输出洪泛**：重复 `sed/nl/head` 读文件，同一文件被读 36–57 次；Bash 输出未限长。
4. **重复全局事实核对**：5 个并发波次各自重新统计同一批全局数字。
5. **不可见**：低报的进度数字掩盖了消耗。

目标（A+B+C+D 后）：平均上下文 102K → ~35K，调用 8,787 → ~4,000，工具输出 113MB → ~30MB，总 tokens ~140M（约 6× 下降）。

## 2. 统一口径（判断任何优化是否有效的唯一标准）

来自 webapp `token.db.token_calls` 的逐调用明细：

- **billing_tokens（累计、可计费）**：`Σ(cache_miss + cache_hit + cache_creation + output)`，仅 `is_error = 0`。
- **context_input（单次请求上下文）**：`total_input_tokens = cache_miss + cache_hit + cache_creation`，**是快照，绝不能累加当账单**。
- **平均上下文/次**：`Σ total_input_tokens / ok_calls`；**峰值上下文**：`MAX(total_input_tokens)`。
- **缓存命中率**：`Σ cache_hit / Σ total_input_tokens`。
- **错误**：单独计数，不计入 billing/cost（与 `/api/token/overview` 一致）。
- **工具输出体积**：`tool_result_bytes`（claude-go 进度/任务帧）与 `token_calls` 工具维度。
- 原生 workflow 进度里的 `usage.total_tokens` 只允许当作上下文快照参考，严禁再作为账单对外展示。

## 3. 自研方案（claude-go）

### 3.1 已落地（代码）

| 能力 | 落点 | 行为 |
|---|---|---|
| 账单/上下文分离 | `pkg/types/usage_accounting.go`、`task_stream.go`、`pkg/dynworkflow/*`、`pkg/agent/stream_nested.go` | `UsageStats` 同时保存 `billing_*` 与 `context_snapshot_*`；子代理流式事件按 message UUID 去重；重试/续跑会合并而非重复计费；任务帧/进度显式带 `billing_*`、`context_snapshot_*`、`tool_result_bytes` |
| 工具输出限长 + 落盘 | `pkg/agent/workflow_tool.go`（`workflowMaxToolResultChars = 8192`）、`pkg/tool/orchestration.go`、`pkg/tool/resultlimit.go` | Dynamic Workflow 子代理单次工具结果超 8KB 自动写入内容寻址 artifact（sha256），模型只看到 `[tool_result compacted]` + 摘要 + `full_artifact:` 路径；其他入口保持原上限 |
| LLM 指标归组标签 | `pkg/engine/engine.go`（`MetricsWorkflow/MetricsRole` 仅影响指标，不影响角色提示词/EDG）、`pkg/agent/workflow_tool.go`、`cmd/claude-go/main.go`、`pkg/feishu/session.go` | 每次子代理调用在 `llm.jsonl` 打上 `workflow=<workflowName>`、`role=workflow-agent[:<label>]`、`purpose=<runID>`、`source=dynamic_workflow`；不与真实引擎角色/路由混用 |
| 观测入口（webapp） | `backend/src/lib/tokenDb.ts`、`tokenIngest.ts`、`tokenWorkflows.ts`、`routes/token.ts`、`frontend/src/pages/Token.tsx` | `token_calls` 增 `workflow/role/purpose` 列（增量迁移，不重扫历史）；ingest 同时扫描 `~/.claude-go/metrics`（CLI/宿主）与 `~/rc-serve/state/metrics`（claude-go-rc stateDir），否则 RC 会话的子代理调用会整体漏计；新增 `GET /api/token/workflows`，原生与 claude-go 同一面板展示 workflow→agent 的计费/上下文/缓存命中/工具调用/成本；元数据仅暴露白名单字段（不返回 script/result/summary/logs/promptPreview） |
| 轻量使用指引 | `WorkflowTool.Description()` | 在工具描述里固化：单代理短生命周期、单页/单模块、≤3–4 文件、目标 35–40K 上下文、Read offset/limit ≤150 行、优先 codeintel/rg、>8KB 自动落盘、共享静态 COMMON 前缀、小结构输出、60–70K 或 60 次工具调用时返回 2–5KB handoff 并由下一个新 agent 续做 |
| 运行元数据（白名单） | `pkg/agent/workflow_tool.go`（`writeWorkflowRunMetadata`） | 每次 workflow 结束写 `<transcriptDir>/run.json`（schema `claude-go.workflow.run/v1`）：runId/status/时间/阶段/每个 agent 的 state·attempt·model·toolCalls·toolResultBytes·usage 汇总，以及 `compactions`、`readCache`、`contextAssembler`、`prefixFreeze`、`autoHandoffs`、`workingState`、`runawayGuard`、`goalContinuation` 观测；**不含** prompt、script、result、preview、logs |
| Workflow 子代理工具档位（含只读 Bash） | `pkg/tool/builtin/profile.go`（新 `workflow` 档）、`pkg/agent/constraints.go`、`pkg/agent/agent.go`（`RunOptions.ToolProfile`）、`pkg/agent/workflow_tool.go`（`NewWorkflowToolWithProfile`）、`pkg/feishu/session.go`（`profileForRunOptions`）、`cmd/claude-go/main.go`（`runNestedAgent`） | 修复 RC/飞书嵌套代理按角色名回退到 chat 档（无 Read/Bash）导致 workflow 子代理无法读写文件；新增 `workflow` 专用档 = research 只读工具面 + **不限制的完整 Bash** + `StructuredOutput`（无 Write/Edit），用于 Dynamic Workflow 只读/默认子代理的数据处理（jq/awk/wc/stat 等）；父档位为 coding/admin 时保留其原档位（已有 Bash + 写能力），显式工具 allow/deny 与 hooks 仍照常生效 |
| PTC `run_code`（MiniMax Programmatic Tool Calling） | `pkg/ptc/*`、`pkg/tool/tool.go`（`ToolContext.ToolHookRunner/ToolAllowed`）、`pkg/engine/engine.go`、`pkg/engine/runner.go`、`pkg/engine/edg.go`、`pkg/feishu/session.go`、`cmd/claude-go/main.go` | env 开关 `CLAUDE_GO_PTC_ENABLED=1`（别名 `CLAUDE_GO_PTC`，默认关闭）；goja 执行 JS 程序，通过桥接调用宿主工具，所有子调用统一走 `RunToolUse`（权限/审批/hooks/治理白名单/结果限长/读缓存）。只读并发安全调用可并行、Bash/写入/MCP 串行且队头阻塞；默认 120s wall（最大 3600s）、最多 100 次工具调用、并行 16；store/load 暂存 KV 提交语义；外层结果 >64KiB 落 `.claude-go/artifacts/tool-results/run_code-<sha>.json` |
| 运行级只读缓存与重复命令检测 | `pkg/tool/readcache.go`、`pkg/tool/orchestration.go`、`pkg/engine/*`、`pkg/agent/workflow_tool.go` | Workflow run 内共享 `ToolReadCache`：按 `(tool, 规范化入参, cwd)` 复用成功只读结果（Read/FileRead/Grep/Glob/LS/codeintel/ToolSearch），Read 带 stat 指纹校验；任何疑似写入调用会整体失效缓存；Bash 不缓存结果但统计重复命令并附提示。统计 `hits/misses/stores/invalidations/savedBytes/bashCalls/uniqueBash/duplicateBash/entries/hitRate` 写入 `run.json.readCache` |
| Checkpoint 压缩回读块 | `pkg/compact/checkpoint.go`、`pkg/compact/compact.go`、`pkg/agent/stream_nested.go`、`pkg/agent/workflow_tool.go` | 上下文压缩摘要后确定性追加 checkpoint 回读块（earlier files / 已核验 Bash 命令 / 失败死路 / 大工具结果 artifact），不依赖 LLM 摘要是否记得；统计 `EarlierFiles/Commands/Artifacts`，每子代理压缩窗口数汇总到 `run.json.compactions` |
| Context Assembler（调用前强制装配） | `pkg/contextasm/*`、`pkg/agent/stream_nested.go`、`pkg/agent/workflow_tool.go`、`cmd/claude-go/main.go`、`pkg/feishu/session.go` | Workflow 子代理调用前按 `<task>/<evidence>/<facts>/<handoff>/<files>` 标签裁剪：默认总预算 24KiB（task 4KiB / evidence 3KiB / facts 4KiB / handoff 5KiB / files 8KiB），超限按 files→evidence→facts→handoff→task 顺序收缩；确定性保留 schema/重试后缀原文，完整原 prompt 落盘 `.claude-go/artifacts/prompts/prompt-<sha>.md` 并在裁剪时插入路径头；无标签 prompt 原样返回。统计汇总到 `run.json.contextAssembler` |
| 会话前缀冻结 + 显式 epoch | `pkg/engine/prefix_freeze.go`、`pkg/engine/engine.go` | 首轮冻结 system/tools 快照并复用，保证跨轮前缀逐字一致；仅在首轮、显式 `InvalidatePrefix/RefreshPrefix`、模型变化、system 变化、tools 变化时 bump epoch 并记录原因（`first_turn` / `model_changed` / `system_prompt_changed` / `tools_changed` / 自定义显式原因）；最后一轮剥离 tools 但保持冻结快照。统计复用轮次、剥工具轮次与原因分布到 `prefixFreeze` |
| 自动 handoff 阈值 | `pkg/engine/engine.go`、`pkg/engine/runtime_features.go` | 子代理上下文 token（`Input + CacheRead + CacheCreation` 快照）≥70K 或工具调用 ≥60 次时由运行时触发（0=默认，负数关闭对应维度）：在下一轮注入 `[AUTO_HANDOFF]` 交接契约并抑制后续 wall-clock wrap-up，输出触发时阈值快照/原因/完成态到 `run.json.autoHandoffs` |
| Working State 台账与注入 | `pkg/workstate/*`、`pkg/tool/builtin/workingstate.go`、`pkg/engine/engine.go`、`pkg/engine/edg.go` | 子代理通过 `working_state` 工具维护单写者台账（条目/待办/问题/事件，带 revision 与幂等），引擎每轮按 revision 注入全量（首轮或压缩后）或增量块；PreCompact/PostCompact 替换会强制下一次全量并记录 compaction reset。统计条目/待办/注入次数与字节/压缩重置到 `workingState` |
| Runaway Guard | `pkg/runaway/*`、`pkg/engine/engine.go`、`pkg/engine/runtime_features.go` | 回合内检测重复同构工具调用（连续 3 轮）、无进展工具轮（错误/无有效产出，连续 3 轮）、重复最终回复；注入短 `NO_PROGRESS_NUDGE` 提醒（拒绝文本优先不提醒），不改预算/并发/路由。统计工具轮、触发 streak、提醒分布到 `runawayGuard` |
| Goal Continuation | `pkg/engine/engine.go`、`pkg/engine/runtime_features.go` | 首轮注入 `[GOAL_CONTRACT]` 并提取目标；最终无工具轮后若仍有 open todo 且未命中拒绝文本，则注入 `[GOAL_CONTINUE]` 续跑（默认最多 2 次，`GoalContinuationMax` 可配）；记录 kickoff/续跑/short hint/完成态与停止原因到 `goalContinuation` |
| 记忆重复加载修复 | `pkg/memory/memory.go` | `Loader.LoadAll` 每次调用重置 `processedPaths`，修复第二次 `BuildEffectiveSystemPrompt` 丢失 CLAUDE.md 导致前缀漂移的问题（配合前缀冻结）；新增跨调用可重复性测试 |
| ToolSearch 动态检索与预算 | `pkg/tool/builtin/lsptools.go` | BM25 + 词面覆盖 + 子串三路 RRF；支持 `select:A,B`、`ns:<namespace>` 过滤、`/regex/`；结果按 8KiB 输出预算截断并提示剩余条数；目录快照按注册表指纹缓存 |
| Skills 动态目录预算 | `pkg/skills/skills.go`、`pkg/skills/paths_filter.go`、`pkg/feishu/session.go`、`cmd/claude-go/main.go` | 精简清单描述预算 = `min(2% 上下文窗口, 5000 tokens)`（按 4 runes/token），名称始终全量保留；feishu 与 CLI 都传入实际 `ContextWindow` |
| RC 会话 Spec 同步 cwd/model | `pkg/remotecontrol/turn_config.go`（`syncSpecConfig`） | `UpdateConfig` 改 cwd/model 时同步写回会话 Spec 并 `Host.Ensure`（仅空闲时），否则引擎仍用旧 cwd，`.claude/workflows` 已保存脚本查找失败 |
| 引擎观测入口（webapp） | `backend/src/lib/dynamicWorkflowView.ts`、`routes/claudego.ts`、`lib/engineFeatures.ts`、`frontend/src/components/DynamicWorkflowPanel.tsx`、`EnginePanel.tsx` | `GET /api/claudego/engine/dynamic-workflow`（向量 `days/source/limit`）：同一口径聚合原生与 claude-go workflow，合并 token.db 指标与两边元数据，输出总体 summary、原生 vs claude-go 总对比、同名 workflow 对比、逐 run 阶段时间线与 agent 明细、缺失元数据提示；Engine 页新增 `dynamic_workflow` 卡片视图 |

### 3.2 已提供的确定性 / 原生脚本（与 §3.1 配套）

- `.claude/workflow-tools/dynamic-facts-pack.mjs`：确定性生成 `facts.json`（仓库 HEAD、包/LOC/技能/内置工作流/文档页数等），原子写入、无时间戳/随机值，可复现。
- `.claude/workflows/lean-doc-audit.js`：每页一个只读短生命周期 agent，读 facts pack + 本页 + ≤4 个源码文件；输出小结构（summary ≤600 字、stale_claims ≤12、evidence=path:line）；`verdict='handoff'` 时把 2–5KB 状态交给新 agent 续做（最多 3 次）。
- `.claude/workflows/lean-doc-update.js`：只改指定页的短生命周期 writer；吃 audit 切片 + facts pack；只允许 Edit 局部替换；handoff 同构；没有证据不做大改。
- 两个脚本已用 Go `dynworkflow.ParseMeta` + `dynworkflow.Run` 跑通（含 handoff → continuation 二次代理），并确认 `args.pages`/`args.audits`/args 缺省行为正确。

### 3.3 运行时方案（按顺序实施）

1. **短生命周期 worker + 外置状态（已完成约定，运行时无需改协议）**
   - 每个 workflow 用 `pipeline`/`parallel` 拆分到“一页/一模块/一检查”一个 agent；
   - 同一 item 的续做通过脚本循环 `agent(handoff)` 完成；运行时已有 `journal.jsonl` + `resumeFromRunId` 保证中断可续；
   - 后续只在脚本/模板层推广，不在运行时硬性截断（遵守不设预算/并发/模型路由限制）。
   - **状态**：已在 `lean-doc-audit.js` / `lean-doc-update.js` 落地并实测 handoff→continuation。
2. **Context Assembler（已落地独立运行时组件）**
   - 进入每个 agent 的上下文只包含：静态任务说明、本 item 证据切片（≤2–3KB）、共享 facts 子集、必要的 1–4 个文件片段、上一步 handoff；
   - 禁止把全仓统计、全量日志、上一阶段所有结果拼进 prompt；
   - `schema` 输出限制小体积：摘要 ≤600 字 + 路径/行号证据 + 待办，而不是贴大段原文。
   - **现状**：`pkg/contextasm` 提供独立调用前强制装配组件，Dynamic Workflow 子代理显式开启（普通会话默认关闭）：按标签分区裁剪并确定性保留 schema/重试后缀，完整原 prompt 落盘可回溯；提示词/脚本层继续保留 facts pack、COMMON 前缀、每页小 prompt、小 schema 与 handoff 截断；另有 8KB 结果落盘、运行级共享只读缓存（`readCache`）与压缩 checkpoint 回读块。
3. **确定性节点与工具层（已落地主要部分）**
   - 能由脚本/确定性函数/codeintel 计算的数字和命中列表，一律在 `agent()` 之外算好，不交给模型“数一遍”；
   - 已有工具结果落盘（内容寻址）、结构化输出、运行级只读查询缓存与重复 Bash 命令检测、ToolSearch BM25/namespace/regex + 输出预算、Skills 动态目录预算；不改模型路由。
4. **Planner → DAG → 短 Worker → Verifier/Merger（约定已给，运行时未强制）**
   - Planner 只产出任务清单/依赖（小 JSON），不读实现细节；
   - Worker 按 item 短事务执行，带 handoff；
   - Verifier 独立小上下文复核证据（path:line），Merger 只做结果去重与汇总，不重读源码。
   - **现状**：由具体 workflow 脚本结构体现；运行时提供 `pipeline/parallel/phase/schema` 但不强制该拓扑。
5. **观测补强（只读、不参与限额/路由）**
   - 记录 KPI（avg context/call、calls/task、tool_result_bytes/task、compactions、tokens/deliverable）；不参与预算拒绝、并发限制或模型路由。
   - **现状**：核心 KPI 由 token.db 统一口径 + Engine → Dynamic Workflow 面板持续观测；`run.json` 已增补 `compactions`、`readCache`、`contextAssembler`、`prefixFreeze`、`autoHandoffs`、`workingState`、`runawayGuard`、`goalContinuation` 白名单统计，webapp 引擎面板同时展示窗口内 claude-go 运行时聚合与逐 run 明细；PTC 开关默认关闭、开启后也输出调用统计；没有新增预算/并发/模型路由配置项。

### 3.4 验证清单

- `go test ./pkg/dynworkflow ./pkg/types ./pkg/tool -run '...'`（usage accounting、tool spill、workflow tool detailed usage/metrics tags）。
- `go test ./pkg/engine -run 'TestPrefixFreeze|TestAutoHandoff|TestWorkingState_|TestRunawayGuard_|TestGoalContinuation_'`（运行时五个机制的假上游集成测试）；`go test ./pkg/memory -run TestLoadAllIsRepeatableAcrossCalls`；`go test ./pkg/tool/builtin -run TestWorkingStateTool`。
- 构造 >8KB 工具输出验证落盘路径/摘要与 8192 上限（已有 `workflow_tool_test.go`、`pkg/tool/*_test.go`）。
- 真实 workflow 运行后检查：
  - `~/.claude-go/metrics/llm.jsonl` 中出现 `workflow/role/purpose`；
  - webapp `GET /api/token/workflows` 能按 workflow→agent 展示 billing 与 context 两套数字；
  - `GET /api/claudego/engine/dynamic-workflow` 返回同一 run 的 phases/agents/run.json 明细，且 Engine 页 `dynamic_workflow` 视图可见；
  - 原生 workflow 的 `wf_*.json.totalTokens` 不再当账单使用。

## 4. 原生 Claude Dynamic Workflow 优化

### 4.1 用法改造（A–F）

- **A 细粒度**：一页/一模块/一检查一个 agent，≤3–4 文件；读取/判断与写入拆开；目标上下文 35–40K。
- **B 工具纪律**：Read 必须 offset/limit ≤150 行；用 `rg -l` / `rg -n -m` 与 codeintel，禁止 `cat`/`sed -n '1,999p'` 全文倾倒；>8KB 结果落 `/tmp` 后只引用摘要/路径。
- **C 共享事实包**：先跑 deterministic facts-pack（或等价脚本）一次；所有 agent 只引用 `facts.json` 子集，禁止重算全局统计；写文档只拿 audit 切片 + 证据 + facts 子集。
- **D 短上下文与 handoff**：上下文 ≥60–70K 或工具调用 ≥60 次时停止，输出 2–5KB handoff（已完成、证据 path:line、待办、勿重复读），由新 agent 仅带 handoff 续做；脚本自带最多 3 次续做。
- **E 结构与提示词**：每阶段单一职责（审计只读 / 改写只写）；共享逐字相同的静态 COMMON 前缀以复用 prompt cache；schema 输出 ≤600 字摘要 + 证据列表 + 待办；禁止全局重算。
- **F 观测定价**：按 §2 口径用 `token.db` 聚合（原生 workflow 通过 `source_file` 含 `/subagents/workflows/` 识别，claude-go 通过 `role=workflow-agent*` 识别）；workflow 运行元数据只展示白名单摘要。

### 4.2 已交付文件

- `.claude/workflow-tools/dynamic-facts-pack.mjs`
- `.claude/workflows/lean-doc-audit.js`
- `.claude/workflows/lean-doc-update.js`

参数示例（原生 `Workflow` 工具调用）：

```json
{
  "name": "lean-doc-audit",
  "args": { "pages": ["overview", "architecture"], "factsPath": "/tmp/claude-dynamic-facts.json" }
}
```

```json
{
  "name": "lean-doc-update",
  "args": { "pages": ["overview"], "audits": [/* lean-doc-audit 结果或按 slug 的映射 */], "factsPath": "/tmp/claude-dynamic-facts.json" }
}
```

> 注意：传给 `Workflow` 的 `args` 必须作为真实 JSON 对象/数组，不要传字符串化的 JSON；claude-go 的 `dynworkflow.Options.ArgsSet` 也必须与 `Args` 一致，否则脚本会按缺省处理。

## 5. 成功判据

在相同任务范围下对比 2026-12-26 窗口基线：
- 平均上下文/次：102K → ≤45K（目标 35–40K）；
- 总计费 tokens：886.9M → ≤200M（目标 ~140M）；
- 工具输出字节/任务：113MB → ≤35MB；
- 出现 `handoff` 续做且无信息丢失（续做结果包含原任务证据链）；
- workflow 面板能同时看到 billing 与 context 两套数字，并可按 workflow→agent 展开；错误单独计数。

## 6. 2026-12-27 实测结果（原生 vs claude-go，同一 `lean-doc-audit` 脚本）

所有数字来自 webapp `token.db` 统一口径（同一模型 `opencode:deepseek-v4.1-flash-ws`，参数 `pages=[overview, architecture]`）。

| 指标 | 原生 Claude（`wf_3c8d14de-59e`） | claude-go（`wf_0f37c15da46e`，2 agent） | claude-go（`wf_23d8c0a61403`，schema 重试后续做） |
|---|---|---|---|
| status / agents | completed / 2 | completed / 2 | completed / 3 |
| API calls | 40 | 72 | 73 |
| tool calls | 84（42/agent） | 69（run.json） | 69 |
| billing tokens | 2,881,102 | 2,014,764 | 1,928,262 |
| avg context / call | 69,673 | 27,614 | 26,006 |
| peak context | 124,155 | 47,585 | 42,321 |
| cache hit rate | 92.2% | 92.6% | 93.0% |
| tool_result_bytes | 原生未上报 | 236,787 | 209,890 |
| duration | 300,842 ms | 254,166 ms | 174,213 ms |
| cost（USD） | $0.193747 | $0.311482 | $0.309338 |
| errors | 0 | 0 | 0 |

结论与边界：
- **原生轻量用法确实显著降低上下文**：与 2026-12-26 历史原生基线（12 个混合 workflow / 71 agent，平均上下文 101.8K、303.7 tool calls/agent、总 billing 886.9M）方向一致；本次受控同脚本 2 页对测中，原生平均上下文从 101.8K 降到 69.7K（约 −32%），但峰值仍 124K，工具调用 42/agent，说明原生长生命周期单 agent 的上下文仍比 claude-go 大得多（claude-go 为 26–27.6K，约 −60%）。
- **历史基线不是同任务口径**：886.9M 总 billing 与 113MB 工具输出覆盖多个不同 workflow，不能直接和单个 2 页审计的运行成本相除；`lean-doc-audit` 的同脚本原生 vs claude-go 才是严格对照。
- **本任务下 claude-go 的 token 更省**：billing 低约 30%（2.01M vs 2.88M）、平均上下文低约 60%（27.6K vs 69.7K）、工具调用 69 vs 84、耗时更短。调用次数更多（72 vs 40，包含一次 schema 重试）抵消了一部分批量优势。
- **成本列不可跨端直接比较**：`token_calls.total_cost` 在原生侧记录 `model=deepseek-v4.1-flash`，claude-go 侧记录 `model=deepseek-v4.1-flash-ws`（`requested_model` 同为 `opencode:deepseek-v4.1-flash-ws`），现有定价表给前者各项单价约为后者的 2 倍（miss $0.30 vs $0.15/M、hit $0.006 vs $0.003/M、output $1.20 vs $0.60/M），导致 claude-go 账面 cost 反而更高（$0.311 vs $0.194）。这是计量映射差异，不是实际模型路由变化（未改路由）；跨端对比以 billing/context 为准。
- **schema 重试差异**：`wf_23d8c0a61403` 的 architecture agent 第一次返回自然语言而非 JSON，触发 claude-go 校验重试，第二次返回 handoff 后又起 cont2 agent，共 3 agents/73 calls；`wf_0f37c15da46e` 同样经历一次 schema 重试（architecture attempt=2，调用 48 次）但最终 2 agents 完成。原生的结构化输出重试更稳；这是后续可优化点（不涉及预算/并发/模型路由）。
- **已修复的阻塞缺陷**：首轮 claude-go 跑测（`wf_e675db25533d`，stopped）因 RC/飞书嵌套 agent 工具档位回退到 chat（无 Read/Bash）失败；已修复为 workflow 子代理继承父会话档位。该 stopped 运行仍留在 token.db/面板中作为历史记录，不纳入有效对比。
- 面板中的 `sameName` 聚合当前会把同一时间窗内所有同名运行（含上述 stopped 的历史运行）一起平均；按精确对比时应以单 run 卡片为准，后续可考虑在面板增加完成态过滤开关。
