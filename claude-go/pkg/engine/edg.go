// edg.go 把可执行决策图 (EDG) 接进 queryLoop。
//
// 分工:
//   - pkg/edg 只做纯判定 (校验 / 资格 / 守卫 / 终止写约束 / 审计记录);
//   - 本文件负责与循环交互: 拦截 plan_next、把模型的真实批次与图节点对齐、
//     在没有模型请求的情况下推进快速链。
//
// 执行一律走 tool.RunTools (原生路径), 因此权限 / hook / 超时 / 截断全部沿用
// 既有语义 —— EDG 不新增任何执行通道。
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/edg"
	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/logging"
	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/trace"
	"github.com/anthropic/claude-go/pkg/types"
)

// SetEDGConfig 热改决策图配置 (配置热加载调用)。
func (e *QueryEngine) SetEDGConfig(cfg edg.Config) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.edgCfg = &cfg
	e.mu.Unlock()
}

// EDGConfig 返回当前生效的决策图配置。
func (e *QueryEngine) EDGConfig() edg.Config {
	if e == nil {
		return edg.Config{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.edgCfg != nil {
		return *e.edgCfg
	}
	if e.Config != nil {
		return e.Config.EDG
	}
	return edg.Config{}
}

// edgActive 判断本引擎、本角色是否启用决策图。
//
// CLAUDE_GO_EDG=off 是**单向**的硬关: 配置里开着也无效。反过来 "on" 不会
// 打开配置里关着的开关 —— 环境变量只用于事故时一键止血, 不是第二个配置面。
func (e *QueryEngine) edgActive() bool {
	if os.Getenv("CLAUDE_GO_EDG") == "off" {
		return false
	}
	cfg := e.EDGConfig()
	role := ""
	if e.Config != nil {
		role = e.Config.Role
	}
	return cfg.ForRole(role)
}

// edgCwd 返回图执行使用的工作目录 (Config.Cwd 为空时退回进程 cwd)。
func (e *QueryEngine) edgCwd() string {
	if e != nil && e.Config != nil && e.Config.Cwd != "" {
		return e.Config.Cwd
	}
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

// edgProtocolPrompt 是 plan_next 的**行为协议**，在 EDG 生效时追加进 system prompt。
//
// 为什么必须有这一段: 只把 plan_next 放进 tools 列表，模型几乎不会主动选它
// （2026-12-10 实测: 请求体里已有 68 个工具、plan_next 在列，但所有生产 run 的
// 审计里没有一次 submitted）。原因是工具描述为了防滥用写满了"什么时候不要交图"，
// 而 system prompt 里没有任何一处告诉模型"什么时候值得交图"。工具描述负责边界，
// 这一段负责建立习惯；两者缺一，plan_next 就只是一个可见但不会被选中的工具。
func edgProtocolPrompt(runAllow map[string]bool) string {
	prompt := `## 决策图 plan_next（本会话已启用确定性执行）
在一次回复里提交一张 plan_next 图，引擎会按「前驱成功 + 守卫为真」替你推进后续步骤，
省掉中间每一轮的模型往返；失败时它会告诉你哪些节点已完成、哪些没执行。

值得交图（2 步以上、参数现在就能写死、分支只依赖退出码或输出文本）：
- 清点目录 → 读关键文件 → 写结论
- git status → git diff → 写变更说明
- 看版本/环境 → 读配置 → 写报告
- 读 JSON/日志 → jq / sort / uniq / awk / sed / python3 -c 统计 → 写结论
- 读固定路径 → grep 固定模式 → python3 -c 统计（纯只读图，不需要写节点）

图内中间节点必须是**只读命令**（ls/cat/grep/find/head/tail/wc/stat/git status|log|diff|show、
sort/uniq/cut/tr/awk/sed/jq 等数据处理命令，以及 python3 -c / node -e 的只读内联脚本；
可用管道、可用 > /dev/null 抑制输出）；构建/测试/安装这类会写盘的命令不能进图，逐步直接调用。
静态检查会拒绝脚本里的写模式（open(...,'w')）、子进程、网络请求和输出重定向；不要试图绕。
**没有写节点的纯只读图也合法** —— 跑完后每个节点的回执（exit code/stdout/stderr）会作为
tool_result 返回给你，一次就能拿到多步读取/统计的结果。

可以用运行时引用把前驱的真实输出填进参数（只能引用直接前驱，写在字符串里）：
${a.stdout} / ${a.stderr} / ${a.exit_code}，例如 {"command":"wc -l ${a.stdout}"}。
若含引用的节点由你亲自调用，**原样回填模板参数**（连 ${...} 一起）即可匹配；引擎执行前会替换。
单值超过 256KiB，或替换后命令不再是只读，会被拒绝。

写阶段：可以用多个 Write/StrReplace，也可以**写后做只读验证**（Write → cat/jq/grep/ls → 可选再写）。
整张图是一个事务：所有节点成功才算提交；任一节点失败、图中止/被新计划替换、或 run 结束时
图还没跑完，已执行的写都会用写前备份自动回滚，并在 tool_result/中止说明里告诉你回了哪些文件。
所以"写完读回来确认"可以直接放进图里：读失败就整图回滚，不会留下半成品。
写之后的节点仍必须是只读命令（或继续写），写路径必须在工作区内。

不要交图：下一步要看上一步输出才能决定**做什么**（引用只能填参数，不能改动作/分支）；
只有一步；彼此独立的只读调用（直接并行 tool_use）。

最小形状（a 先跑，a 返回 0 才跑 b）：
{"nodes":[
 {"id":"a","action":"Bash","literal_args":{"command":"git status --short"}},
 {"id":"b","action":"Bash","literal_args":{"command":"git diff"},"predecessors":["a"],"guards":[{"type":"return_code","node":"a","equals":0}]}
]}
带引用与写（读状态 → 把输出写进文件）：
{"nodes":[
 {"id":"a","action":"Bash","literal_args":{"command":"git status --short"}},
 {"id":"b","action":"Write","literal_args":{"path":"STATUS.txt","content":"${a.stdout}"},"predecessors":["a"],"guards":[{"type":"return_code","node":"a","equals":0}]}
]}
写后只读验证（写文件 → 读回校验 → 全部成功才提交；校验失败整图回滚）：
{"nodes":[
 {"id":"a","action":"Write","literal_args":{"path":"out.json","content":"{\"ok\":true}"}},
 {"id":"b","action":"Bash","literal_args":{"command":"jq -e . out.json"},"predecessors":["a"],"guards":[{"type":"return_code","node":"a","equals":0}]}
]}
约束：≤8 节点、恰好一个根、不能有汇合；写节点之后可以是写节点或只读验证节点；
参数只能是字面量或上述引用。首节点可以与 plan_next 同批发出，省一次往返。`
	if line := edgAllowedActionsLine(runAllow); line != "" {
		prompt += "\n\n" + line
	}
	return prompt
}

// edgAllowedActionNames 返回本 run 图内可用的工具名 (排序, 去掉 plan_next
// 自身)。runAllow == nil 表示没有白名单, 返回 nil; 非 nil 空集返回空切片,
// 两者语义不同, 调用方必须区分。
func edgAllowedActionNames(runAllow map[string]bool) []string {
	if runAllow == nil {
		return nil
	}
	names := make([]string, 0, len(runAllow))
	for name := range runAllow {
		if name == builtin.PlanNextToolName {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// edgAllowedActionsLine 把有效白名单写进协议提示。没有这一行时, 提示里的
// Bash/Write 示例会让只读托管 agent (例如 review-agent 的 disallowed-tools:
// Bash) 反复交上必然被白名单拒收的图 —— 模型只看到"工具已注册", 不知道
// 本 run 收窄了能力面。白名单为 nil 时返回空串, 保持原有提示逐字节不变。
func edgAllowedActionsLine(runAllow map[string]bool) string {
	if runAllow == nil {
		return ""
	}
	names := edgAllowedActionNames(runAllow)
	if len(names) == 0 {
		return "**本 run 的工具白名单为空**：图内没有可执行的 action, 不要提交图。"
	}
	return fmt.Sprintf("**本 run 的图内 action 白名单**：%s。图里只能用这些工具（大小写敏感）；"+
		"协议示例里出现但不在名单内的 Bash/Write/WebFetch 等一律不可用。Bash 仍必须是只读命令。",
		strings.Join(names, ", "))
}

// planNextExposed 报告本次 run 的 plan_next 是否暴露给模型并被引擎接管。
//
// EDG 开启时**默认暴露**, 即使 Config.AllowedTools 是显式白名单且不含
// plan_next。理由: plan_next 是引擎的控制面入口而非一项能力 —— 模型交上来
// 的图, 每个节点的 action 仍会在提交时逐项过白名单 (edgPlanResult 传入
// runAllow), 不合法整图拒收。因此放宽广告面不会扩大能力面, 却让
// `--allowed-tools Read,Grep,...` 这类只读托管 agent 也能用上确定性执行。
//
// 显式关闭优先于默认, 共三条:
//   - Config.DisablePlanNext (--no-plan-next);
//   - DisabledTools 里点名 plan_next;
//   - 单轮白名单 (RunOverrides.AllowedTools) 非 nil 且不含 plan_next ——
//     单轮收紧是调用方对**这一轮**的明确意图, 不能靠默认值绕过。
//
// 另外要求工具确实注册在本引擎的注册表里: 没注册却接管, 等于执行一张
// 模型连看都看不到的工具的图。
func (e *QueryEngine) planNextExposed(ov *RunOverrides) bool {
	if e == nil || !e.edgActive() {
		return false
	}
	if e.Config != nil {
		if e.Config.DisablePlanNext {
			return false
		}
		if e.Config.DisabledTools != nil && e.Config.DisabledTools[builtin.PlanNextToolName] {
			return false
		}
	}
	if e.Tools == nil {
		return false
	}
	if _, ok := e.Tools.Get(builtin.PlanNextToolName); !ok {
		return false
	}
	if ov != nil && ov.AllowedTools != nil {
		for _, n := range *ov.AllowedTools {
			if n == builtin.PlanNextToolName {
				return true
			}
		}
		return false
	}
	return true
}

type edgRunIDContextKey struct{}

// withEDGRunID 给没有团队 trace.RunID 的交互式 run 补一个仅用于 EDG 审计的
// episode ID。刻意不写回 trace：RunID 还参与路由与会话分片，观测面不能偷改它。
func withEDGRunID(ctx context.Context) context.Context {
	if trace.From(ctx).RunID != "" || ctx.Value(edgRunIDContextKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, edgRunIDContextKey{}, trace.NewRunID("query"))
}

func edgRunID(ctx context.Context, st *edg.RunState) string {
	if st != nil && st.RunID != "" {
		return st.RunID
	}
	if id := trace.From(ctx).RunID; id != "" {
		return id
	}
	if id, _ := ctx.Value(edgRunIDContextKey{}).(string); id != "" {
		return id
	}
	return ""
}

// auditRole 只用于审计凭据上的归因标签，不参与角色灰度/工具面判定。
//
// 优先级: --agent (Config.Role) > --edg-role (Config.EDGRole) >
// CLAUDE_GO_EDG_ROLE > CLAUDE_GO_PROCESS > "cli"。
//
// 为什么要兜底: 交互式 run 没有 --agent，旧行为让 role 留空，事后只能看到一堆
// 无主记录（分不清是哪个固定功能还是临时测试）。兜底值让每条凭据至少能归到
// "cli / eval / test" 三类入口；固定功能继续用 --agent 给出产品名。
func (e *QueryEngine) auditRole() string {
	if e == nil || e.Config == nil {
		return "cli"
	}
	if r := strings.TrimSpace(e.Config.Role); r != "" {
		return r
	}
	if r := strings.TrimSpace(e.Config.EDGRole); r != "" {
		return r
	}
	if r := strings.TrimSpace(os.Getenv("CLAUDE_GO_EDG_ROLE")); r != "" {
		return r
	}
	if r := strings.TrimSpace(os.Getenv("CLAUDE_GO_PROCESS")); r != "" {
		return r
	}
	return "cli"
}

// auditTeam 与 auditWorkflow 只用于审计归因。
//
// 为什么不能直接写 Config.Team: Team 同时是池个性化身份（pool_search/pool_load
// 按它取经验），给一个固定入口随手填 Team 会改变检索行为。所以要一个只进审计的
// 覆盖字段；Workflow 只作为 LLM 指标标签使用，直接复用 Config.Workflow 即可。
func (e *QueryEngine) auditTeam() string {
	if e == nil || e.Config == nil {
		return ""
	}
	if t := strings.TrimSpace(e.Config.EDGTeam); t != "" {
		return t
	}
	return e.Config.Team
}

// edgFixtureOnce 保证进程级 fixture 标记只在第一次打标时告警一次。
var edgFixtureOnce sync.Once

// edgFixtureTag 返回本 run 的探针标记 (EDG 审计凭据的 fixture 字段)。
//
// 优先级: run 级覆盖 (RunOverrides.Fixture) > 进程级环境变量
// CLAUDE_GO_EDG_FIXTURE。run 级是收口手段: 探针把标签收窄到自己那一次运行,
// 不让同进程的真实 run 被连坐。环境变量保留作兼容 —— 它是**进程级**作用域,
// 变量一旦残留在真实部署里 (探针脚本 export 后忘了清、Deployment 残留), 本进程
// 写出的**每一条**凭据都会被打标, 面板按"只看生产"过滤时整批静默消失。所以
// 走兜底路径时第一次打标记一条 Warn, 出问题时能在日志里立刻对上。
func edgFixtureTag(ctx context.Context) string {
	// RunOverridesFromContext 自己处理 nil ctx。
	if ov, ok := RunOverridesFromContext(ctx); ok && strings.TrimSpace(ov.Fixture) != "" {
		return strings.TrimSpace(ov.Fixture)
	}
	tag := strings.TrimSpace(os.Getenv("CLAUDE_GO_EDG_FIXTURE"))
	if tag != "" {
		edgFixtureOnce.Do(func() {
			logging.For("engine").Warn("EDG 审计凭据被打上 fixture 标签, 本进程的真实 run 也会被面板当作探针过滤 (来源: CLAUDE_GO_EDG_FIXTURE; 建议改用 RunOverrides.Fixture 收窄到单次 run)", "fixture", tag)
		})
	}
	return tag
}

func (e *QueryEngine) edgLifecycle(ctx context.Context, st *edg.RunState, event, reason, detail string) edg.Certificate {
	ids := trace.From(ctx)
	cert := edg.Certificate{
		Event: event, RunID: edgRunID(ctx, st), SessionID: e.sessionFrom(ctx),
		Role: e.auditRole(), Team: e.auditTeam(), Workflow: e.Config.Workflow,
		TraceNodeID: ids.NodeID, TurnID: ids.TurnID, CallID: ids.CallID,
		Reason: reason, Detail: detail,
		// 自测/探针由 run 级覆盖或 CLAUDE_GO_EDG_FIXTURE 显式打标; 都没有 = 生产。
		Fixture: edgFixtureTag(ctx),
	}
	if st != nil {
		cert.GraphHash = st.GraphHash
		if st.Graph != nil {
			cert.NodesTotal = len(st.Graph.Nodes)
		}
		cert.NodesSucceeded = len(st.Succeeded)
		cert.NodesFailed = len(st.Failed)
		cert.PendingNodes = st.PendingIDs()
	}
	return cert
}

func (e *QueryEngine) edgAudit(cert edg.Certificate) {
	if err := edg.AppendAudit(cert); err != nil {
		logging.For("engine").Warn("EDG 审计写入失败", "event", cert.Event, "err", err)
	}
}

// edgPlanResult 解析并校验 plan_next 的入参。返回 (新状态, 回给模型的 tool_result)。
// 失败时状态为 nil, 图整张作废。
//
// runAllow 是本 run 的有效工具白名单 (Config.AllowedTools 与单轮覆盖的
// 交集, nil = 无白名单)。图里每个节点的 action 必须在这份名单内 —— 否则
// 模型会交上一张"受理了但跑不动"的图: 快速链在推进时才发现 action 不可见,
// 静默清图, 模型却以为计划已生效。提交时整图拒收才能让它立刻改计划。
func (e *QueryEngine) edgPlanResult(ctx context.Context, blk types.ContentBlock, cwd string, runAllow map[string]bool) (*edg.RunState, types.Message) {
	ctx = withEDGRunID(ctx)
	e.edgAudit(e.edgLifecycle(ctx, nil, "submitted", "", ""))
	g, err := edg.ParseGraph(blk.Input)
	if err == nil {
		err = edg.ValidateWithPolicy(g, e.Tools, cwd, func(action string) bool {
			return e.Config.toolExposedWith(runAllow, action)
		})
	}
	if err != nil {
		hint := e.edgValidationHint(err, runAllow)
		detail := err.Error()
		if hint != "" {
			detail += "（" + hint + "）"
		}
		cert := e.edgLifecycle(ctx, nil, "rejected", "validation_failed", detail)
		if g != nil {
			cert.GraphHash = edg.Digest(g)
			cert.NodesTotal = len(g.Nodes)
		}
		e.edgAudit(cert)
		// 给模型的 tool_result 也带上提示: 只报"未知工具"会让它换一个同样
		// 未注册的工具重试 (2026-12-11 planning-forge 实测: WebSearch 被拒后
		// 6 秒内换成 WebFetch 再交一次, 两轮规划全部浪费)。
		msg := fmt.Sprintf("plan_next 被拒绝: %v", err)
		if hint != "" {
			msg += "\n提示: " + hint
		}
		return nil, edgToolResult(blk.ID, msg, true)
	}
	st := edg.NewRunState(g)
	st.GraphHash = edg.Digest(g)
	st.RunID = edgRunID(ctx, st)
	e.edgAudit(e.edgLifecycle(ctx, st, "accepted", "", ""))
	logging.For("engine").Info("EDG 图已接受", "nodes", len(g.Nodes), "hash", st.GraphHash)
	return st, edgToolResult(blk.ID,
		fmt.Sprintf("图已接受 (%d 个节点)。若本回合已同时调用首节点，引擎会直接核对并执行；否则请按计划调用第一个动作。前驱成功且守卫为真时，后续节点由引擎确定性推进。", len(g.Nodes)), false)
}

// edgValidationHint 把拒收分类翻译成可执行的修复提示。
//
// 只说"未知工具"会把两种完全不同的故障混在一起: 工具名写错 (改图即可) 与
// 档位/注册表没装这个工具 (改图也没用, 必须改阶段 tool-profile)。提示必须
// 指向后者时明确点出, 否则模型会不断换一个同样不存在的工具重试。
func (e *QueryEngine) edgValidationHint(err error, runAllow map[string]bool) string {
	var ve *edg.ValidationError
	if !errors.As(err, &ve) {
		return ""
	}
	switch ve.Kind {
	case edg.ValidationToolNotAllowed:
		allowed := edgAllowedActionNames(runAllow)
		if len(allowed) == 0 {
			return fmt.Sprintf("工具 %q 已注册, 但本 run 的工具白名单为空; 不要提交图, 逐步直接调用也不可用", ve.Action)
		}
		return fmt.Sprintf("工具 %q 已注册, 但被本 run 的工具白名单排除; 本 run 可用 action: %s。请改用其中之一, 或逐步直接调用该步骤",
			ve.Action, strings.Join(allowed, ", "))
	case edg.ValidationUnknownTool:
		if e == nil || e.Tools == nil {
			return "工具注册表未就绪"
		}
		missingWeb := 0
		for _, name := range []string{builtin.WebSearchToolName, builtin.WebFetchToolName} {
			if _, ok := e.Tools.Get(name); !ok {
				missingWeb++
			}
		}
		if missingWeb == 2 {
			return fmt.Sprintf("当前工具表未注册 WebSearch/WebFetch (共 %d 个工具, 典型为 coding 档)。"+
				"若本阶段确实需要联网, 请检查角色的 tool-profile 是否应为 analysis/research; 改图里换工具名不会生效", e.Tools.Count())
		}
		return fmt.Sprintf("工具 %q 未注册到本会话工具表 (共 %d 个工具); 请只使用已注册的工具, 或让装配方把该工具加入当前 tool-profile", ve.Action, e.Tools.Count())
	case edg.ValidationToolNotReadOnly:
		// 校验文案本身已经点名"哪些命令算只读、写盘命令该逐步直接调用", 这里
		// 不再叠加 —— 但必须显式列出: 新增分类若只靠 default 走空, 看起来像
		// "提示已覆盖", 实际什么也没说。
		return ""
	default:
		return ""
	}
}

// edgAuditOpenGraphOnEnd 在 run 结束收尾时处理仍然活着的图。
//
// 两种情形:
//   - 未 armed: 图已 accepted, 但整个 run 没有出现与唯一可执行节点完全匹配的
//     工具调用。此前这种情形只有 accepted 一条记录, 面板无法把它与"执行到一半"
//     区分开 —— accepted 看起来是健康状态, 实际那轮规划是纯开销。
//   - 已 armed 但未完成: 图是事务, 未完成就结束意味着已经执行的写必须回滚。
//     这里没有机会再给模型发消息, 但审计必须留下"回了什么/哪些失败"。
func (e *QueryEngine) edgAuditOpenGraphOnEnd(ctx context.Context, st *edg.RunState) {
	if st == nil || st.Graph == nil {
		return
	}
	if !st.Armed {
		e.edgAudit(e.edgLifecycle(ctx, st, "abstained", "run_ended_without_match",
			"图已接受, 但本次 run 结束前没有出现与唯一可执行节点完全匹配的工具调用"))
		st.Clear()
		return
	}
	e.edgDiscardGraph(ctx, st, "run_ended_with_open_graph")
}

// edgRollbackNote 把回滚结果拼成模型可见的说明。
func edgRollbackNote(restored, problems []string) string {
	if len(restored) == 0 && len(problems) == 0 {
		return ""
	}
	var parts []string
	if len(restored) > 0 {
		parts = append(parts, fmt.Sprintf("已回滚 %d 个写: %s", len(restored), strings.Join(restored, ", ")))
	}
	if len(problems) > 0 {
		parts = append(parts, fmt.Sprintf("⚠ 有 %d 个写回滚失败 (备份仍在临时目录, 需要人工检查): %s",
			len(problems), strings.Join(problems, "; ")))
	}
	return "[EDG 写回滚] " + strings.Join(parts, "；")
}

// edgDiscardGraph 丢弃一张未完成的图: 先回滚它的写, 再清状态。返回给模型
// 可见的回滚说明 (没有写时为空)。调用方通常还应先落一条自己的 aborted 审计。
func (e *QueryEngine) edgDiscardGraph(ctx context.Context, st *edg.RunState, reason string) string {
	if st == nil || st.Graph == nil {
		return ""
	}
	restored, problems := st.RollbackWrites()
	note := ""
	if len(restored) > 0 || len(problems) > 0 {
		detail := fmt.Sprintf("restored=%d failed=%d", len(restored), len(problems))
		if len(problems) > 0 {
			detail += " " + strings.Join(problems, "; ")
		}
		e.edgAudit(e.edgLifecycle(ctx, st, "rolled_back", reason, detail))
		note = edgRollbackNote(restored, problems)
	}
	st.Clear()
	return note
}

// edgComplete 结束一张全部成功的图: 提交写, 落 completed 审计, 让图退役。
//
// 退役只清 Graph, 保留 Done/Receipts 供本 run 调试 —— 后续回合里模型仍可能
// 引用这段执行事实, 而图本身不再复用 (Active() 因 Graph==nil 为 false)。
func (e *QueryEngine) edgComplete(ctx context.Context, st *edg.RunState) {
	if st == nil || st.Graph == nil {
		return
	}
	writes := st.WriteCount()
	st.CommitWrites()
	cert := e.edgLifecycle(ctx, st, "completed", "", "")
	if writes > 0 {
		cert.Reason = "writes_committed"
		cert.Detail = fmt.Sprintf("%d 个写已提交", writes)
	}
	e.edgAudit(cert)
	st.Graph = nil
	st.Armed = false
	st.TerminalWritten = false
}

// edgResolveForExec 解析运行时引用, 并对解析后的参数重做只读判定。
//
// 提交时只检查了模板形状; 数据里可能带 shell 元字符, 让一条"只读统计命令"
// 在替换后变成写/网络动作。运行时这一道是最终判据。
func (e *QueryEngine) edgResolveForExec(st *edg.RunState, n *edg.Node) (json.RawMessage, string, error) {
	args := n.LiteralArgs
	if !edg.HasRefs(args) {
		return args, "", nil
	}
	resolved, err := edg.ResolveArgs(st, n)
	if err != nil {
		return nil, "ref_resolve_failed", err
	}
	if !edg.IsWriteAction(n.Action) {
		t, ok := e.Tools.Get(n.Action)
		if !ok {
			return nil, "tool_not_allowed", fmt.Errorf("工具 %q 未注册", n.Action)
		}
		if !t.IsReadOnly(resolved) {
			return nil, "runtime_not_read_only", fmt.Errorf(
				"节点 %s 的引用替换后, 工具 %q 在当前参数下不是只读的 (引用数据里可能带 shell 元字符); 已拒绝执行", n.ID, n.Action)
		}
	}
	return resolved, "", nil
}

// edgPrepareWrite 在写执行前解析真实路径、抓取 pre-image 并登记回滚记录。
// 登记发生在执行之前: 工具失败留下的半成品也必须在图中止时被恢复。
func (e *QueryEngine) edgPrepareWrite(st *edg.RunState, n *edg.Node, args json.RawMessage) (*edg.PreImage, error) {
	p, err := edg.WritePathFromArgs(args, e.edgCwd())
	if err != nil {
		return nil, err
	}
	pi, err := edg.CapturePreImage(p)
	if err != nil {
		return nil, err
	}
	st.RecordWrite(n.ID, p, pi)
	return pi, nil
}

// edgArmNative 处理原生批次命中图节点后的准备: 引用解析、运行时只读检查、
// 写节点 pre-image。返回执行用参数与 pre-image; reason 用于审计分类。
func (e *QueryEngine) edgArmNative(st *edg.RunState, n *edg.Node) (json.RawMessage, *edg.PreImage, string, error) {
	args, reason, err := e.edgResolveForExec(st, n)
	if err != nil {
		return nil, nil, reason, err
	}
	if !edg.IsWriteAction(n.Action) {
		return args, nil, "", nil
	}
	pi, err := e.edgPrepareWrite(st, n, args)
	if err != nil {
		return nil, nil, "preimage_failed", err
	}
	return args, pi, "", nil
}

// edgMatchBatch 判断模型的这一批工具调用是否恰好等于当前唯一可执行节点。
//
// 要求"恰好一个块"是刻意的: 模型同时发多个调用时, 我们无法把其中某一个
// 提升为"图的首节点"而不解释其余调用的归属 —— 那正是 abstain 的判据。
func edgMatchBatch(st *edg.RunState, blocks []types.ContentBlock, cwd string) (*edg.Node, bool) {
	if st == nil || st.Graph == nil || len(blocks) != 1 {
		return nil, false
	}
	cands := edg.Eligible(st, cwd)
	if len(cands) != 1 {
		return nil, false
	}
	n := cands[0]
	if blocks[0].Name != n.Action {
		return nil, false
	}
	input := canonicalJSON(blocks[0].Input)
	if input == canonicalJSON(n.LiteralArgs) {
		return n, true
	}
	// 含引用的节点有两种合法回填: 原样回填模板 (模型不需要知道输出), 或模型
	// 已经看到前驱结果后自行展开。两者都算"按计划走"; 实际执行统一用引擎
	// 解析出的参数。
	if edg.HasRefs(n.LiteralArgs) {
		if resolved, err := edg.ResolveArgs(st, n); err == nil && input == canonicalJSON(resolved) {
			return n, true
		}
	}
	return nil, false
}

func canonicalJSON(raw []byte) string {
	if len(raw) == 0 {
		return "{}"
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// edgChainRuntime 把原生工具回合的 run 级上下文传进快速链。指针字段只用于
// 把工具预算与轨迹签名写回 queryLoop；测试可走 edgRunChain 的零值兼容包装。
type edgChainRuntime struct {
	runAllow       map[string]bool
	streamCh       chan<- types.StreamEvent
	transcriptSink transcriptMetaSink
	overrides      RunOverrides
	model          string
	turnCount      int
	toolCallsUsed  *int
	turnToolSigs   *[]internal_hook.ToolSig
	terminal       *types.Terminal
	// decorate 在 newToolContext 之后补齐调用路径的 run 级约束。
	//
	// 主循环不需要: 它的写入边界/并发写占用由 PermChecker 与引擎字段承担。
	// 隔离 run (RunIsolated) 把这些约束放在 ToolContext 上 (WriteRoot/BashMerge/
	// WriteClaim), 快速链若只走 newToolContext 就会绕过它们 —— 那会让"EDG 链里
	// 的一次 Write"成为唯一不受工作区限制的写路径。
	decorate func(*tool.ToolContext)
	// emit 是链消息出口。非空时**直接交给调用方**, 不再走有界通道。
	//
	// 隔离 run 在链返回前没有并发排空方: 任何容量上限都等于"多产出一条消息就
	// 永久阻塞", 而容量界依赖"每步 RunTools 恰好返回 1 条消息"这种外部假设。
	// 交给一个同步收集器 (切片 append) 后, 这个假设连同容量推导一起消失。
	// 主循环保持 ch (它本来就有并发消费方)。
	emit func(types.Message)
}

// out 把链内产生的一条消息送出口。
func (rt *edgChainRuntime) out(ch chan<- types.Message, m types.Message) {
	if rt != nil && rt.emit != nil {
		rt.emit(m)
		return
	}
	ch <- m
}

// edgRunChain 保留既有测试入口；生产路径使用 edgRunChainWithRuntime。
func (e *QueryEngine) edgRunChain(ctx context.Context, st *edg.RunState, messages *[]types.Message, ch chan<- types.Message, runAllow map[string]bool) {
	e.edgRunChainWithRuntime(ctx, st, messages, ch, &edgChainRuntime{runAllow: runAllow, model: e.Config.Model})
}

// edgRunChainWithRuntime 在模型请求之前确定性推进快速链。每次迭代只接受唯一
// 候选；失败、守卫失败或歧义都会产生可见中止，后继不得继续。
func (e *QueryEngine) edgRunChainWithRuntime(ctx context.Context, st *edg.RunState, messages *[]types.Message, ch chan<- types.Message, rt *edgChainRuntime) {
	if st == nil || !st.Armed || st.Graph == nil {
		return
	}
	if len(st.Done) >= len(st.Graph.Nodes) && len(st.Failed) == 0 {
		e.edgComplete(ctx, st)
		return
	}
	if !st.Active() {
		return
	}
	if rt.model == "" {
		rt.model = e.Config.Model
	}
	cwd := e.edgCwd()
	for step := 0; step < edg.MaxFastSteps; step++ {
		cands := edg.Eligible(st, cwd)
		if len(cands) != 1 {
			if st.Graph != nil && len(st.Done) >= len(st.Graph.Nodes) && len(st.Failed) == 0 {
				e.edgComplete(ctx, st)
			} else {
				e.edgAbort(ctx, st, messages, ch, rt, "no_unique_candidate", fmt.Sprintf("可执行候选数=%d", len(cands)))
			}
			return
		}
		n := cands[0]
		if !e.Config.toolExposedWith(rt.runAllow, n.Action) {
			e.edgAbort(ctx, st, messages, ch, rt, "tool_not_allowed", n.Action)
			return
		}
		if st.Substitutions >= edg.MaxSubstitutionsPerRun {
			e.edgAbort(ctx, st, messages, ch, rt, "substitution_limit", fmt.Sprintf("上限=%d", edg.MaxSubstitutionsPerRun))
			return
		}
		if rt.overrides.MaxToolCalls > 0 && rt.toolCallsUsed != nil && *rt.toolCallsUsed+1 > rt.overrides.MaxToolCalls {
			e.edgAbort(ctx, st, messages, ch, rt, "tool_budget_exhausted", fmt.Sprintf("上限=%d", rt.overrides.MaxToolCalls))
			rt.terminal = &types.Terminal{Reason: internal_hook.RunBudgetExhaustedReason,
				Error: fmt.Errorf("tool call budget exhausted during EDG chain: limit=%d used=%d", rt.overrides.MaxToolCalls, *rt.toolCallsUsed)}
			return
		}

		args, reason, err := e.edgResolveForExec(st, n)
		if err != nil {
			e.edgAbort(ctx, st, messages, ch, rt, reason, err.Error())
			return
		}
		var pre *edg.PreImage
		if edg.IsWriteAction(n.Action) {
			pi, werr := e.edgPrepareWrite(st, n, args)
			if werr != nil {
				e.edgAbort(ctx, st, messages, ch, rt, "preimage_failed", werr.Error())
				return
			}
			pre = pi
		}

		id := fmt.Sprintf("edg-%s-%d-%d", n.ID, step, time.Now().UnixNano())
		block := types.ContentBlock{Type: types.ContentBlockToolUse, ID: id, Name: n.Action, Input: args}
		if rt.streamCh != nil {
			inputSummary := string(args)
			if len(inputSummary) > 200 {
				inputSummary = inputSummary[:200] + "..."
			}
			rt.streamCh <- types.StreamEvent{Kind: types.StreamEventToolStart, ToolName: n.Action,
				ToolUseID: id, ToolInput: inputSummary, ToolArgsHash: canonicalArgsHash8(args)}
		}
		start := time.Now()
		tctx := e.newToolContext(withToolTurnNo(ctx, rt.turnCount), *messages, rt.model, rt.overrides, e.edgPermissionMode(rt.runAllow))
		if rt.decorate != nil {
			rt.decorate(tctx)
		}
		// 链执行的工具调用也要落 trace span: 与原生批次同一口径, 否则"确定性执行"
		// 这一步在轨迹里完全不可见。用互斥切片而不是通道收集 —— 通道容量只能猜
		// "一次调用发几条观测", 猜小了会在 RunTools 未返回时永久阻塞 (没有接收方),
		// 猜大了也没消除"工具在返回后异步回调"时 close 后 send 的 panic。
		var obsMu sync.Mutex
		var observations []tool.ToolCallObservation
		if e.TraceStore != nil {
			tctx.ObserveToolCall = func(obs tool.ToolCallObservation) {
				obsMu.Lock()
				observations = append(observations, obs)
				obsMu.Unlock()
			}
		}
		results := tool.RunTools(ctx, []types.ContentBlock{block}, e.Tools, tctx, e.HookRunner)
		e.writeToolCallSpans(ctx, takeObservations(&obsMu, &observations), string(tctx.PermissionMode), true)
		dur := time.Since(start)
		if rt.toolCallsUsed != nil {
			*rt.toolCallsUsed++
		}

		// 合成 assistant tool_use，再补 tool_result；否则 sanitizeToolPairing 会把
		// 快速链结果当孤儿丢弃，模型下一轮重复执行同一动作。
		asst := types.Message{Type: types.MessageTypeAssistant, UUID: internal_hook.GenerateUUID(),
			Content: []types.ContentBlock{block}, CreatedAt: time.Now()}
		*messages = append(*messages, asst)
		rt.out(ch, asst)
		if e.SessionStore != nil {
			e.SessionStore.AppendAssistantMessage(asst)
		}

		r := edgReceipt(results, id)
		selfOK := edg.SelfGuardsPassed(n, r, cwd)
		success, failReason := st.MarkResult(n.ID, r, selfOK)
		st.Substitutions++
		cert := e.edgCert(ctx, st, n, id, dur, pre)
		cert.Event = "node_executed"
		cert.SkippedModelRequest = fmt.Sprintf("fast-chain#%d", st.Substitutions)
		if r != nil {
			cert.ExitCode = r.ExitCode
			cert.IsError = r.IsError
		} else {
			cert.IsError = true
		}
		if !success {
			cert.IsError = true
			cert.Reason = failReason
		}
		e.edgAudit(cert)

		if e.ErrClassifier != nil && toolProducedWork(results) {
			e.ErrClassifier.NoteProgress()
		}
		if e.TrajStore != nil && rt.turnToolSigs != nil {
			*rt.turnToolSigs = append(*rt.turnToolSigs, internal_hook.ToolSig{Name: n.Action,
				InputHash: internal_hook.NormalizeHash(args), OK: success,
				LatencyMs: dur.Milliseconds(), At: start})
		}
		if e.HookChain != nil {
			postToolCtx := &internal_hook.HookContext{Ctx: ctx, Phase: internal_hook.PhasePostToolUse,
				Messages: *messages, TurnCount: rt.turnCount, Model: rt.model,
				ToolUseBlocks: []types.ContentBlock{block}, ToolResults: results}
			postToolResult, hookErr := e.HookChain.Execute(internal_hook.PhasePostToolUse, postToolCtx)
			if hookErr != nil {
				if term, fatal := hookFailureTerminal(hookErr, "PostToolUse"); fatal {
					rt.terminal = &term
				} else {
					logging.For("engine").Error("EDG PostToolUse hook failed", "err", hookErr)
				}
			}
			if postToolResult != nil {
				*messages = append(*messages, postToolResult.AppendMsgs...)
			}
		}

		for _, m := range results {
			*messages = append(*messages, m)
			rt.out(ch, m)
		}
		emitToolDoneEvents(rt.streamCh, []types.ContentBlock{block}, results)
		e.recordToolResults(rt.transcriptSink, []types.ContentBlock{block}, results)

		if rt.terminal != nil {
			e.edgAbort(ctx, st, messages, ch, rt, "post_tool_hook_terminal", rt.terminal.Reason)
			return
		}
		if !success {
			e.edgAbort(ctx, st, messages, ch, rt, failReason, fmt.Sprintf("节点=%s action=%s", n.ID, n.Action))
			return
		}
		if edg.IsWriteAction(n.Action) {
			st.TerminalWritten = true
		}
		// 写完不一定结束: 写阶段可以连续多个写。整张图完成才提交写。
		if st.Graph != nil && len(st.Done) >= len(st.Graph.Nodes) {
			e.edgComplete(ctx, st)
			return
		}
	}
}

// edgAbort 把中止变成模型可见事实，并在清图前落审计。返回模型后它可以直接
// 看到哪些步骤已做、哪些没做，不需要从缺失的 tool_result 反推世界状态。
func (e *QueryEngine) edgAbort(ctx context.Context, st *edg.RunState, messages *[]types.Message, ch chan<- types.Message, rt *edgChainRuntime, reason, detail string) {
	if st == nil || st.Graph == nil {
		return
	}
	cert := e.edgLifecycle(ctx, st, "aborted", reason, detail)
	e.edgAudit(cert)
	// 图是事务: 未完成即回滚已执行的写。回滚在拼消息之前做, 模型才能在同一
	// 条中止说明里看到"文件已经恢复到写前状态"。
	restored, problems := st.RollbackWrites()
	if len(restored) > 0 || len(problems) > 0 {
		e.edgAudit(e.edgLifecycle(ctx, st, "rolled_back", reason,
			fmt.Sprintf("restored=%d failed=%d", len(restored), len(problems))))
	}
	text := fmt.Sprintf("[EDG 已中止] 原因=%s", reason)
	if detail != "" {
		text += "；" + detail
	}
	pending := strings.Join(cert.PendingNodes, ",")
	if pending == "" {
		pending = "无"
	}
	text += fmt.Sprintf("。已成功 %d/%d 个节点，失败 %d 个；未执行节点=%s。",
		cert.NodesSucceeded, cert.NodesTotal, cert.NodesFailed, pending)
	if note := edgRollbackNote(restored, problems); note != "" {
		text += note
	}
	text += "后续请根据上述真实工具结果重新决策，不要假设图仍在推进。"
	st.Aborted = true
	st.AbortReason = reason
	msg := types.Message{Type: types.MessageTypeUser, UUID: internal_hook.GenerateUUID(),
		Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: text}}, IsMeta: true, CreatedAt: time.Now()}
	*messages = append(*messages, msg)
	// 走 rt.out 而不是裸 ch: 隔离 run 的链在返回前没有排空方, 容量 1 的通道
	// 只够容纳"一次中止"这一条; 交给 emit 后, 中止消息与链内其它消息同一出口,
	// 通道容量不再是隐含约定。
	rt.out(ch, msg)
	st.Clear()
}

// edgNodeExecuted 在模型自己的批次与图节点对齐后记账。
func (e *QueryEngine) edgNodeExecuted(ctx context.Context, st *edg.RunState, n *edg.Node, toolUseID string, results []types.Message, dur time.Duration, pre *edg.PreImage, cwd string, messages *[]types.Message, ch chan<- types.Message) {
	if st == nil || n == nil {
		return
	}
	r := edgReceipt(results, toolUseID)
	selfOK := edg.SelfGuardsPassed(n, r, cwd)
	success, failReason := st.MarkResult(n.ID, r, selfOK)
	cert := e.edgCert(ctx, st, n, toolUseID, dur, pre)
	cert.Event = "node_executed"
	if r != nil {
		cert.ExitCode = r.ExitCode
		cert.IsError = r.IsError
	} else {
		cert.IsError = true
	}
	if !success {
		cert.IsError = true
		cert.Reason = failReason
	}
	e.edgAudit(cert)
	if !success {
		// 原生批次路径: 没有链 runtime, ch 由主循环/隔离 run 的调用点传进来
		// (隔离 run 在本函数返回后立刻 consumeEDG), 直写即可。
		e.edgAbort(ctx, st, messages, ch, nil, failReason, fmt.Sprintf("节点=%s action=%s", n.ID, n.Action))
		return
	}
	if edg.IsWriteAction(n.Action) {
		st.TerminalWritten = true
	}
	if st.Graph != nil && len(st.Done) >= len(st.Graph.Nodes) {
		e.edgComplete(ctx, st)
	}
}

func (e *QueryEngine) edgCert(ctx context.Context, st *edg.RunState, n *edg.Node, toolUseID string, dur time.Duration, pre *edg.PreImage) edg.Certificate {
	cert := e.edgLifecycle(ctx, st, "node_executed", "", "")
	cert.NodeID = n.ID
	cert.Action = n.Action
	cert.ToolUseID = toolUseID
	cert.DurationMS = dur.Milliseconds()
	cert.PreImage = pre
	cert.Terminal = edg.IsWriteAction(n.Action)
	return cert
}

type toolRunTokenKey struct{}
type toolTurnNoKey struct{}

// withToolRunToken stamps a per-run identity used to build per-turn ToolContext.TurnID.
func withToolRunToken(ctx context.Context, token string) context.Context {
	if token == "" {
		return ctx
	}
	return context.WithValue(ctx, toolRunTokenKey{}, token)
}

// withToolTurnNo stamps the current turn number inside the run.
func withToolTurnNo(ctx context.Context, turn int) context.Context {
	return context.WithValue(ctx, toolTurnNoKey{}, turn)
}

// toolTurnIDFromContext returns a stable per-turn identifier unique across runs.
func toolTurnIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	token, _ := ctx.Value(toolRunTokenKey{}).(string)
	turn, ok := ctx.Value(toolTurnNoKey{}).(int)
	if token != "" && ok {
		return fmt.Sprintf("%s#t%d", token, turn)
	}
	return ""
}

// newToolContext 是原生工具回合与 EDG 快速链的唯一 ToolContext 来源。新增
// 字段只在这里接一次，避免两条路径再次出现"原生有确认/截断，EDG 没有"的漂移。
func (e *QueryEngine) newToolContext(ctx context.Context, messages []types.Message, currentModel string, ov RunOverrides, perm types.PermissionMode) *tool.ToolContext {
	if ctxOv, ok := RunOverridesFromContext(ctx); ok && ctxOv.PermModeOverride != nil && ov.PermModeOverride == nil {
		ov.PermModeOverride = ctxOv.PermModeOverride
	}
	if ov.PermModeOverride != nil {
		perm = *ov.PermModeOverride
	}
	tctx := &tool.ToolContext{
		TurnID: toolTurnIDFromContext(ctx),
		Cwd:    e.Config.Cwd, PermissionMode: perm, MainLoopModel: currentModel,
		ExecutionModel: e.Config.ExecutionModel, IsNonInteractive: e.Config.IsNonInteractive,
		Debug: e.Config.Debug, Messages: messages, MaxToolResultChars: e.maxToolResultChars(),
		WeakResultPostprocess: e.Config.WeakModel.Enabled && e.Config.WeakModel.ResultPostprocess,
		WeakEditGuard:         e.Config.WeakModel.Enabled && e.Config.WeakModel.SchemaRetry,
		SessionID:             e.sessionFrom(ctx), OwnerID: e.ownerFrom(ctx), PlanFileDir: e.Config.PlanFileDir,
		Team: e.Config.Team, Role: e.Config.Role, Confirmed: ov.Confirmation, Idempotency: ov.Idempotency,
		Sandbox: e.toolSandbox(ctx), StreamEmitter: types.StreamEmitterFromContext(ctx),
		ReadCache: e.Config.ReadCache, ToolHookRunner: e.toolHookRunner(),
		ToolAllowed: e.toolAllowedFunc(e.Config.ToolAllowlist(ov)),
	}
	if e.Config.WorkingState {
		tctx.WorkingState = e.workingStateLedger()
	}
	applyInteractor(tctx, ov)
	// 若 ctx 上带有本 run 的 RunOverrides（例如 RunIsolated 子代理派生 ctx），以 ctx 为准，
	// 保证剥离/装饰后的 Interactor 与运行上下文严格一致。
	if ctxOv, ok := RunOverridesFromContext(ctx); ok {
		applyInteractor(tctx, ctxOv)
	}
	// 不把 typed nil 装进接口，否则 RunToolUse 会直接空调用。
	if e.PermChecker != nil {
		if ov.PermModeOverride != nil {
			tctx.GlobalPerm = e.PermChecker.CloneWithMode(*ov.PermModeOverride)
		} else {
			tctx.GlobalPerm = e.PermChecker
		}
	}
	return tctx
}

// maxToolResultChars returns the configured tool-result character budget,
// falling back to the engine's historical micro-compact limit.
func (e *QueryEngine) maxToolResultChars() int {
	if e != nil && e.Config != nil && e.Config.MaxToolResultChars > 0 {
		return e.Config.MaxToolResultChars
	}
	return internal_hook.MicroCompactMaxChars
}

func runGlobalPerm(pc *permissions.Checker, perm types.PermissionMode, ov RunOverrides) tool.GlobalPermissionChecker {
	if pc == nil {
		return nil
	}
	if ov.PermModeOverride != nil {
		return pc.CloneWithMode(perm)
	}
	return pc
}

// edgPermissionMode 与原生回合共用动态 Plan Mode 判据，包括无 ExitPlanMode
// 出口时清 flag 自愈，避免 EDG 在规划档下意外获得不同权限。
func (e *QueryEngine) edgPermissionMode(runAllow map[string]bool) types.PermissionMode {
	perm := e.Config.PermissionMode
	if e.Config.DynamicPlanCheck != nil && e.Config.DynamicPlanCheck() {
		if e.Config.planExitExposed(runAllow) {
			perm = types.PermissionModePlan
		} else {
			if e.Config.PlanModeSetter != nil {
				e.Config.PlanModeSetter(false)
			}
			logging.For("engine").Warn("plan flag 置位但 ExitPlanMode 不在有效工具白名单，忽略规划档并清除 flag", "session", e.Config.SessionID)
		}
	}
	return perm
}

// emitToolDoneEvents 与原生回合共用 ToolDone 事件口径：摘要 200B，全文只给
// 进程内消费者，ID/名称/结果字节数保持一致。
func emitToolDoneEvents(streamCh chan<- types.StreamEvent, toolUseBlocks []types.ContentBlock, results []types.Message) {
	if streamCh == nil {
		return
	}
	for _, result := range results {
		for _, cb := range result.Content {
			if cb.Type != types.ContentBlockToolResult {
				continue
			}
			summary := cb.Content
			if len(summary) > 200 {
				summary = summary[:200] + "..."
			}
			// 携带该 tool_result 块所在的单块 Message：native/native_detached 等消费方通过
			// ev.Message 判定 isError（此前仅填摘要字段导致 tool_done.isError 恒为 false）。
			// 消费方均按 ToolUseID 配对读取，不会把 ToolDone 的 Message 重复追加进 transcript。
			msg := result
			msg.Content = []types.ContentBlock{cb}
			streamCh <- types.StreamEvent{Kind: types.StreamEventToolDone,
				ToolName: toolNameForUseID(toolUseBlocks, cb.ToolUseID), ToolUseID: cb.ToolUseID,
				ToolResult: summary, ToolResultFull: cb.Content, ToolResultBytes: len(cb.Content),
				Message:   &msg,
				ToolTrust: cb.Trust, ToolSource: cb.SourceURI}
		}
	}
}

func edgReceipt(results []types.Message, toolUseID string) *types.ToolReceipt {
	for _, m := range results {
		for _, b := range m.Content {
			if b.Type == types.ContentBlockToolResult && b.ToolUseID == toolUseID {
				return b.Receipt
			}
		}
	}
	return nil
}

func edgToolResult(toolUseID, content string, isError bool) types.Message {
	return types.Message{
		Type: types.MessageTypeUser,
		Content: []types.ContentBlock{{
			Type:      types.ContentBlockToolResult,
			ToolUseID: toolUseID,
			Content:   content,
			IsError:   isError,
		}},
		CreatedAt: time.Now(),
	}
}

// filterPlanNext 把 plan_next 从广告面移除 (EDG 关闭、--no-plan-next、
// DisabledTools、单轮白名单排除 — 判据统一在 planNextExposed)。
func filterPlanNext(tools []types.APITool) []types.APITool {
	out := tools[:0]
	for _, t := range tools {
		if t.Name == builtin.PlanNextToolName {
			continue
		}
		out = append(out, t)
	}
	return out
}
