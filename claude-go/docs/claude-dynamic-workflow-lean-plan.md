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
2. **Context Assembler（下一阶段，优先做纯确定性部分）**
   - 进入每个 agent 的上下文只包含：静态任务说明、本 item 证据切片（≤2–3KB）、共享 facts 子集、必要的 1–4 个文件片段、上一步 handoff；
   - 禁止把全仓统计、全量日志、上一阶段所有结果拼进 prompt；
   - `schema` 输出限制小体积：摘要 ≤600 字 + 路径/行号证据 + 待办，而不是贴大段原文。
3. **确定性节点与工具层**
   - 能由脚本/确定性函数/codeintel 计算的数字和命中列表，一律在 `agent()` 之外算好，不交给模型“数一遍”；
   - 已有工具结果落盘（内容寻址）与结构化输出是工具层第一版；后续如需要，可在 `pkg/tool` 增加按内容哈希复用的读取缓存（只缓存只读结果、默认关闭，先观测再启用），不改模型路由。
4. **Planner → DAG → 短 Worker → Verifier/Merger**
   - Planner 只产出任务清单/依赖（小 JSON），不读实现细节；
   - Worker 按 item 短事务执行，带 handoff；
   - Verifier 独立小上下文复核证据（path:line），Merger 只做结果去重与汇总，不重读源码。
5. **观测开关（预留、默认关闭）**
   - 仅记录 KPI 与阈值触发次数（如 avg context/call、calls/task、tool_result_bytes/task、compactions、handoff 次数、tokens/deliverable）；不参与预算拒绝、并发限制或模型路由。

### 3.4 验证清单

- `go test ./pkg/dynworkflow ./pkg/types ./pkg/tool -run '...'`（usage accounting、tool spill、workflow tool detailed usage/metrics tags）。
- 构造 >8KB 工具输出验证落盘路径/摘要与 8192 上限（已有 `workflow_tool_test.go`、`pkg/tool/*_test.go`）。
- 真实 workflow 运行后检查：
  - `~/.claude-go/metrics/llm.jsonl` 中出现 `workflow/role/purpose`；
  - webapp `GET /api/token/workflows` 能按 workflow→agent 展示 billing 与 context 两套数字；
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
