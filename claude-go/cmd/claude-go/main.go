// main.go CLI 入口点。
// 对应 TS 源码: review/claude/src/cli/print.ts + review/claude/src/entrypoints/
//
// Claude Code 有多种运行模式:
//   - 交互式 REPL: 默认模式, 用户输入 → 模型回复 → 工具执行 → 循环
//   - Print/Pipe: claude -p "prompt" 一次性执行
//   - SDK: 程序化调用 (QueryEngine.ask)
//   - MCP Server: 作为 MCP 服务器为其他客户端提供工具
//
// Go 版本支持:
//   - chat: 交互式 REPL
//   - run/print: 一次性执行
//   - feishu: 飞书长连接后台守护 (WebSocket)
//   - mcp: 列出/管理 MCP 服务器
//   - doctor: 系统诊断
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/anthropic/claude-go/cmd/claude-go/internal/schedwire"
	"github.com/anthropic/claude-go/pkg/agent"
	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/agentbind"
	"github.com/anthropic/claude-go/pkg/agentdbsemantic"
	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/assembly"
	"github.com/anthropic/claude-go/pkg/asset"
	"github.com/anthropic/claude-go/pkg/backup"
	"github.com/anthropic/claude-go/pkg/basedir"
	"github.com/anthropic/claude-go/pkg/botapi"
	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botdesk"
	"github.com/anthropic/claude-go/pkg/botmetrics"
	"github.com/anthropic/claude-go/pkg/botorch"
	"github.com/anthropic/claude-go/pkg/botruntime"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/cluster"
	"github.com/anthropic/claude-go/pkg/codeintel"
	"github.com/anthropic/claude-go/pkg/commands"
	"github.com/anthropic/claude-go/pkg/compact"
	"github.com/anthropic/claude-go/pkg/complexity"
	"github.com/anthropic/claude-go/pkg/contextasm"
	"github.com/anthropic/claude-go/pkg/dashboard"
	"github.com/anthropic/claude-go/pkg/dreaming"
	"github.com/anthropic/claude-go/pkg/edg"
	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/evolution/console"
	"github.com/anthropic/claude-go/pkg/evolution/learners"
	"github.com/anthropic/claude-go/pkg/evolution/skillaudit"
	"github.com/anthropic/claude-go/pkg/evolution/tracestore"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/goal"
	"github.com/anthropic/claude-go/pkg/hooks"
	"github.com/anthropic/claude-go/pkg/hotreload"
	"github.com/anthropic/claude-go/pkg/httpauth"
	"github.com/anthropic/claude-go/pkg/llmgw"
	"github.com/anthropic/claude-go/pkg/mcp"
	"github.com/anthropic/claude-go/pkg/media"
	"github.com/anthropic/claude-go/pkg/memclient"
	"github.com/anthropic/claude-go/pkg/memory"
	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/prompt"
	"github.com/anthropic/claude-go/pkg/ptc"
	"github.com/anthropic/claude-go/pkg/remotecontrol"
	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sdag"
	"github.com/anthropic/claude-go/pkg/search"
	"github.com/anthropic/claude-go/pkg/session"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/sessionworker"
	"github.com/anthropic/claude-go/pkg/settings"
	"github.com/anthropic/claude-go/pkg/skills"
	"github.com/anthropic/claude-go/pkg/statestore"
	storedual "github.com/anthropic/claude-go/pkg/statestore/dual"
	swarmintel "github.com/anthropic/claude-go/pkg/swarm_intel"
	"github.com/anthropic/claude-go/pkg/synctask"
	"github.com/anthropic/claude-go/pkg/textutil"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/trace"
	"github.com/anthropic/claude-go/pkg/types"
	"github.com/anthropic/claude-go/pkg/weakmodel"
	"github.com/anthropic/claude-go/pkg/worker"
	"github.com/spf13/cobra"
)

// fullHelpGuide 由 help 子命令打印，与 README/文档中的完整用法保持一致。
const fullHelpGuide = `Claude Code (Go) - AI 编程助手

基础用法:
  claude-go chat                    交互式对话模式
  claude-go run "你的问题"          一次性执行模式
  claude-go feishu --config=xxx     飞书长连接模式
  claude-go doctor                  系统诊断
  claude-go tools                   列出可用工具
  claude-go skills                  查看技能列表/详情
  claude-go roles coder             查看角色最终技能绑定
  claude-go help                    查看完整帮助

飞书模式详细配置:
  # 使用配置文件 (推荐)
  claude-go feishu --config=claude-go.json

  # 使用命令行参数
  claude-go feishu --app-id=cli_xxx --app-secret=xxx --api-key=sk-xxx

  # 环境变量
  FEISHU_APP_ID=cli_xxx FEISHU_APP_SECRET=xxx ANTHROPIC_API_KEY=sk-xxx claude-go feishu

配置文件示例 (claude-go.json):
  {
    "feishu": { "appId": "cli_xxx", "appSecret": "xxx" },
    "ai": { "model": "qwen3.5-plus", "apiKey": "sk-xxx" },
    "mcpServers": { "ruflo": { "command": "npx", "args": ["ruflo@latest", "mcp", "start"] } },
    "dreaming": { "enabled": true, "minHours": 12 }
  }

通用参数:
  --model           AI 模型名 (默认 qwen3.5-plus)
  --api-key         API Key (或 ANTHROPIC_API_KEY 环境变量)
  --base-url        API 地址 (默认 DashScope)
  --max-tokens      最大输出 token (默认 16384)
  --max-turns       最大循环次数 (0=无限)
  --permission-mode 权限模式 bypass/default/plan/auto
  --system-prompt   自定义系统提示词
  --debug           调试模式
  --config          JSON 配置文件路径
  --mcp-config      MCP 配置 JSON 路径

交互式命令:
  /help             查看帮助
  /status           运行状态
  /clear            清除对话
  /model            查看/切换模型
  /cost             查看 token 用量

  /team create <名称> <工作流>   创建多 Agent 团队
  /team run <名称> <目标>        启动团队执行
  /team status [名称]            查看团队状态
  /team stop/delete <名称>       停止/删除团队
  /team workflows                查看可用工作流

  /go <工作流> <目标>            一键创建并启动团队
    例: /go research 调研 k8s 最佳实践
    例: /go development 开发用户登录模块

  /wiki status                   查看知识库状态
  /wiki query <问题>             查询知识库
  /wiki organize [inc]           全量/增量整理
  /wiki lint                     检查链接健康
  /wiki health                   LLM 健康检查

群体智能预测 (Swarm Intelligence):
  /predict <问题>                群体智能预测 (多Agent辩论+贝叶斯融合)
    例: /predict AI Agent 2027年市场规模?
  /simulate <场景> [--mode X]    场景模拟 (social/game/montecarlo)
    例: /simulate 如果量子计算突破会怎样?
`

var (
	flagModel          string
	flagExecutionModel string
	flagPlanModel      string // --plan-model <provider:model> 规划期独立模型 (类似 advisor 独立客户端)
	flagAttach         []string
	flagCwd            string
	flagFinalOnly      bool
	flagEmitSession    bool
	flagRunLabel       string   // --run-label <名字> 本次 run 在轨迹页上的显示名 (空=回落成 session id)
	flagAgent          string   // --agent <名字> 以单个 agent 的身份运行本次任务 (角色名或 agent 资产名)
	flagPlugins        []string // --plugin <名字> 启用插件包 (可重复); 展开其 agents/skills/hooks 并装进本次运行
	flagAPIKey         string
	flagBaseURL        string
	flagMaxTokens      int
	flagMaxTurns       int
	// 一次性结构化输出任务可覆盖收尾轮数与交付契约；默认保持角色/资产原行为。
	flagFinalizeTurns       int
	flagFinalizeInstruction string
	flagPermission          string
	flagPromptFile          string // --prompt-file: 从文件读 prompt, 避开超长 argv 的 E2BIG
	flagSystemPrompt        string
	// --system-prompt-only: 显式声明"只注入 agent/--system-prompt 这一段"，不再追加
	// 全局 config 的 systemPrompt 与 MCP 指引。给窄工具面的只读 agent 用，避免提示词
	// 声称有 Bash/Write 而实际工具面没有它们。
	flagSystemPromptOnly  bool
	flagPrint             bool
	flagNonInteractiveRun bool // run 子命令一次性执行：非交互语义（不设 -p 也成立）
	flagVerify            string
	flagBestOf            int
	flagDebug             bool
	flagMCPConfig         string
	flagConfig            string
	flagResume            string // --resume <sessionID>
	flagContinue          bool   // --continue / -c
	flagAdvisor           string // --advisor <provider:model|off>
	flagAutoPlan          string // --auto-plan on|off (空=读配置, 默认开)
	flagComplexityMode    string // --complexity-mode heuristic|llm|hybrid
	flagAllowedTools      string // --allowed-tools t1,t2 (whitelist; non-empty = only these)
	flagNoPlanNext        bool   // --no-plan-next (显式不暴露决策图入口; EDG 开启时默认暴露)
	flagEDGRole           string // --edg-role 审计凭据的归因名 (无 --agent 时使用; 如 test/cli)
	flagEDGWorkflow       string // --edg-workflow 审计凭据的工作流归因名 (固定功能的产品名)
	flagEDGTeam           string // --edg-team 审计凭据的 team 归因名 (只进审计, 不改池身份)
	flagOutputFormat      string // --output-format text|json
	flagEventFormat       string // --event-format text|ndjson (ndjson: stdout 只出 NDJSON 运行事件行, 见 run_events.go)
	flagRunID             string // --run-id <id> 调用方传入的 run 身份 (缺省内部发号 run-<sid>-<n>)
	flagNoInject          bool   // --no-inject 禁记忆/召回注入 (评测对照组, P1; 见 engine.Config.DisableMemoryInject)
	// agentDB 语义增强面 (规划 14.1.4.3): --agentdb-url <serve 地址> 装配
	// AgentDBSemanticInjectHook, 使真实引擎经 serve /v1/memory|retrieve|files
	// 跨源检索并注入 system prompt。nil = 不装配 (默认)。
	flagAgentDBURL     string // --agentdb-url http://127.0.0.1:PORT
	flagAgentDBTopK    int    // --agentdb-topk 每源检索条数 (默认 5)
	flagAgentDBBudget  int    // --agentdb-budget 注入上下文 token 预算 (默认 600)
	flagAgentDBReserve int    // --agentdb-reserve 为任务正文预留 token (默认 200)
)

// main 是 CLI 入口: 装配 cobra 根命令、注册全部子命令, 再交给 cobra 分派。
//
// 算法解读：
//
//	原理：整个二进制是"一个根命令 + 一棵子命令树"。main 自己不做业务, 只做两件事:
//	      ①在任何出站请求之前初始化全局开关 (会话分片 A/B); ②把子命令挂到根上。
//	      真正的装配发生在每个子命令的 RunE 里 (run/chat 走 buildEngine, 其余多数只读)。
//	关键不变量：**PersistentPreRun 里对 dashboard/feishu 两个子命令提前 return**。
//	      这两个子命令要按 --config 的 cwd/stateDir 精确定位数据目录, 而根命令这里
//	      只有 os.Getwd() —— 不跳过就会用错误的工作目录提前创建出一份错位的
//	      .claude-go/, 之后子命令再想纠正已经晚了 (目录已经建出来, 且指标采集器已绑定)。
//	代价与边界：所有全局旗标都是包级变量, 因此本进程内只可能跑一条命令 (cobra 天然
//	      如此), 但也意味着测试里连续跑两个子命令会互相污染旗标状态。
//	设计权衡：把 init 放在 cobra 之前而不是 PersistentPreRun 里 —— 会话分片必须
//	      在第一个出站请求前生效, 而 PersistentPreRun 只在命令真正执行时才跑,
//	      顺序上晚于某些早期初始化。
func main() {
	// 会话分片 A/B (见 pkg/api/sessionshard.go): 决定出站 X-Claude-Code-Session-Id
	// 是否把 NodeID 也算进会话键。默认 0 = 关闭, 出站头与改造前逐字节一致。
	// 放在 cobra 之前: 它必须在第一个出站请求之前生效。
	if pct := api.InitSessionShardFromEnv(); pct > 0 {
		log.Printf("[claude-go] 会话分片实验: %d%% 的 run 走 run+node 会话键 (CLAUDE_GO_SESSION_SHARD)", pct)
	}

	rootCmd := &cobra.Command{
		Use:   "claude-go",
		Short: "Claude Code (Go) - AI 编程助手",
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			// 在任何子命令执行前, 幂等初始化全局 LLM 指标采集钩子。
			// 这样 chat/run/feishu/team/dashboard 等任意路径发起的 LLM 调用,
			// 都会写入 <stateDir>/metrics/llm.jsonl, 供 dashboard 统一展示。
			//
			// 例外: dashboard / feishu 子命令会自己根据 --config (config.cwd/stateDir)
			// 解析出精确路径再调用 InitGlobalLLMCollector (支持重定位)。在这里用 os.Getwd()
			// 做兜底会提前创建错位的 .claude-go 目录, 所以直接跳过, 交给子命令自己初始化。
			// 先把 search 段的凭据注入数据面。必须早于下面的 dashboard/feishu 提前
			// return: 这两个子命令也会用到搜索工具, 而且数据面是 sync.Once 单例,
			// 晚一步注入就再也轮不到它。
			jsonCfg, _, cfgErr := loadRuntimeJSONConfig()
			if cfgErr == nil {
				applySearchConfig(jsonCfg)
			}

			path := cmd.CommandPath()
			if strings.Contains(path, " dashboard") || strings.Contains(path, " feishu") || strings.Contains(path, " rc-mcp-server") || strings.Contains(path, " rc-supervisor") {
				return
			}
			cwd, _ := os.Getwd()
			stateDirInput := ""
			if jsonCfg != nil {
				if jsonCfg.Cwd != "" {
					cwd = jsonCfg.Cwd
				}
				stateDirInput = jsonCfg.StateDir
			}
			stateDir := basedir.ResolveDefault(stateDirInput, cwd)
			_ = os.MkdirAll(filepath.Join(stateDir, "metrics"), 0o755)
			metrics.InitGlobalLLMCollector(stateDir)
		},
		Long: `Claude Code (Go) 是 Claude Code 客户端的 Go 实现，对标 review/claude/ (Tengu)，
提供交互对话、一次性执行、飞书长连接、系统诊断与工具列表等能力。

核心能力包括 QueryEngine、Tool 系统、MCP 客户端、Agent Teams、记忆与 Hook、
权限与 Compact 等。子命令：

  chat    交互式 REPL，适合本地反复调试
  run     单次执行（类似 claude -p），适合脚本与自动化
  feishu  WebSocket 长连接，企业飞书/Lark 机器人后台
  doctor  检查 API Key、rg/git/shell、CLAUDE.md 等环境
  tools   列出当前注册的内置与 MCP 工具
  skills  查看已加载技能或某个技能详情
  roles   查看角色以及某个角色最终绑定的技能

全局标志（所有子命令可用，部分会被 feishu 的配置文件合并/覆盖）：
  --model、--api-key、--base-url、--max-tokens、--max-turns、
  --permission-mode、--system-prompt、--debug、--mcp-config、--config

更完整的用法、飞书配置示例与机器人斜杠命令说明请执行：

  claude-go help`,
		Example: `  # 交互式对话
  claude-go chat

  # 一次性提问（可叠加全局参数）
  claude-go run "解释这段 Go 代码" --model qwen3.5-plus

  # 飞书机器人（推荐配置文件）
  claude-go feishu --config=claude-go.json

  # 环境与工具
  claude-go doctor
  claude-go tools
  claude-go skills
  claude-go roles coder

  # 完整使用指南（含飞书、配置 JSON、斜杠命令）
  claude-go help`,
	}

	rootCmd.PersistentFlags().StringVar(&flagModel, "model", "qwen3.5-plus", "模型名称")
	rootCmd.PersistentFlags().StringVar(&flagExecutionModel, "execution-model", "", "工具消费回合自动路由的快速模型 (留空=关闭; 例: lfm2.5:2.6b-q4_k_m)")
	rootCmd.PersistentFlags().StringVar(&flagPlanModel, "plan-model", "", "规划期独立模型 (plan mode 专用, provider:model; 留空=规划期沿用主模型; 例: kimi:kimi-k2)")
	rootCmd.PersistentFlags().StringVar(&flagAPIKey, "api-key", "", "API Key (或设置 ANTHROPIC_API_KEY 环境变量)")
	rootCmd.PersistentFlags().StringVar(&flagBaseURL, "base-url", "", "API base URL")
	rootCmd.PersistentFlags().IntVar(&flagMaxTokens, "max-tokens", 16384, "最大输出 token 数")
	rootCmd.PersistentFlags().IntVar(&flagMaxTurns, "max-turns", 0, "最大循环次数 (0=无限)")
	rootCmd.PersistentFlags().IntVar(&flagFinalizeTurns, "finalize-turns", 0, "最后 N 轮强制收口 (0=跟随 agent 声明; 末轮禁用工具)")
	rootCmd.PersistentFlags().StringVar(&flagFinalizeInstruction, "finalize-instruction", "", "收口时必须遵守的输出契约; 与 --finalize-turns 连用, 适合严格 JSON 的一次性 agent")
	rootCmd.PersistentFlags().StringVar(&flagPermission, "permission-mode", "bypass", "权限模式 (default/auto/plan/bypass)")
	rootCmd.PersistentFlags().StringVar(&flagPromptFile, "prompt-file", "", "从文件读取 prompt (替代位置参数; 超长方案/调研上下文会超过单个 argv 的 128 KiB 上限并触发 spawn E2BIG)")
	rootCmd.PersistentFlags().StringVar(&flagSystemPrompt, "system-prompt", "", "自定义系统提示词")
	rootCmd.PersistentFlags().BoolVar(&flagSystemPromptOnly, "system-prompt-only", false, "只注入 agent/--system-prompt 的提示词，不追加全局 systemPrompt 与 MCP 指引 (窄工具面 agent 用)")
	rootCmd.PersistentFlags().BoolVarP(&flagPrint, "print", "p", false, "Print 模式 (非交互式)")
	rootCmd.PersistentFlags().BoolVar(&flagDebug, "debug", false, "调试模式")
	rootCmd.PersistentFlags().StringVar(&flagMCPConfig, "mcp-config", "", "MCP 配置文件路径 (JSON，顶层 mcpServers)")
	rootCmd.PersistentFlags().StringVar(&flagConfig, "config", "", "JSON 配置文件路径 (默认自动发现 CLAUDE_GO_CONFIG、./claude-go.json、~/.claude-go/config/config.json)")
	rootCmd.PersistentFlags().StringVar(&flagResume, "resume", "", "恢复指定 session ID 的对话")
	rootCmd.PersistentFlags().StringArrayVar(&flagAttach, "attach", nil, "附加媒体文件 (图片/视频/音频, 可重复); 图片直接进视觉模型, 视频抽帧, 音频 ASR 转写")
	rootCmd.PersistentFlags().StringVar(&flagCwd, "cwd", "", "工作目录 (优先级最高, 覆盖配置文件 cwd; 工具相对路径与会话存储均锚定于此)")
	rootCmd.PersistentFlags().BoolVar(&flagFinalOnly, "final-only", false, "仅输出最终回答文本 (不输出 thinking 过程, 供程序化调用解析)")
	rootCmd.PersistentFlags().BoolVar(&flagEmitSession, "emit-session-id", false, "结束时输出 __CLAUDE_GO_SESSION__=<id> 行, 供调用方记录以便 --resume 续聊")
	rootCmd.PersistentFlags().StringVar(&flagRunLabel, "run-label", "", "本次运行在轨迹页上的显示名 (空=用 session id)。供 claude-go coder 这类调用方按任务名标注, 使运行可按名检索")
	rootCmd.PersistentFlags().StringVar(&flagAgent, "agent", "", "以单个 agent 的身份运行本次任务 (角色名或 agent 资产名); 命中后该 agent 的 systemPrompt/skills/工具面/模型/回合上限生效。名字两层都查不到时报错退出, 不回落成普通 run")
	rootCmd.PersistentFlags().StringArrayVar(&flagPlugins, "plugin", nil, "启用插件包 (可重复, 每个旗标一个名字): 展开 <root>/plugins/<name>/ 的 agents/skills/hooks 并装进本次运行, 先于 --agent 解析 (插件可提供本次要跑的 agent)。找不到该插件时报错退出, 不静默跳过")
	rootCmd.PersistentFlags().BoolVarP(&flagContinue, "continue", "c", false, "恢复最近一次对话")
	rootCmd.PersistentFlags().StringVar(&flagVerify, "verify", "", "任务验收命令 (方案三 L6a): run 结束后在 cwd 执行, 非零即未过; 配 --best-of 启用择优")
	rootCmd.PersistentFlags().IntVar(&flagBestOf, "best-of", 1, "任务级 best-of-N 尝试次数 (1=关; 2-4, 需配 --verify; 每次全新会话)")
	rootCmd.PersistentFlags().StringVar(&flagAdvisor, "advisor", "", "启用 advisor 顾问工具并指定模型别名 (provider:model); \"off\" 强制关闭 (覆盖配置文件)")
	rootCmd.PersistentFlags().StringVar(&flagAutoPlan, "auto-plan", "", "引擎级复杂任务自判断 → 自动 Plan Mode (on|off); 空=读配置, chat 默认开, run/非交互默认关")
	rootCmd.PersistentFlags().StringVar(&flagComplexityMode, "complexity-mode", "", "复杂度判定模式: heuristic|llm|hybrid (空=读配置, 默认 heuristic)")
	rootCmd.PersistentFlags().StringVar(&flagAllowedTools, "allowed-tools", "", "工具白名单 (逗号分隔); 非空时仅这些工具可见且可执行, 其余硬拒。CLI 显式白名单不含 plan_next 时默认一并关闭 plan_next 入口 (引擎内部 Config.AllowedTools 的 EDG 豁免契约不变); 需要交图请显式把 plan_next 写进白名单")
	rootCmd.PersistentFlags().BoolVar(&flagNoPlanNext, "no-plan-next", false, "不向模型暴露 plan_next (即使 EDG 已开启)。CLI 显式 --allowed-tools 不含 plan_next 时效果相同")
	rootCmd.PersistentFlags().StringVar(&flagEDGRole, "edg-role", "", "EDG 审计凭据的归因名 (无 --agent 时使用)。固定功能应传产品名; 临时验证/测试传 test; 不传则依次回落到 CLAUDE_GO_EDG_ROLE / CLAUDE_GO_PROCESS / cli")
	rootCmd.PersistentFlags().StringVar(&flagEDGWorkflow, "edg-workflow", "", "EDG 审计凭据的工作流归因名 (如 webapp-chat / deck-ticket); 只影响审计与指标标签")
	rootCmd.PersistentFlags().StringVar(&flagEDGTeam, "edg-team", "", "EDG 审计凭据的 team 归因名; 只写审计, 不参与池身份 (不改变 pool_search 结果)")
	rootCmd.PersistentFlags().StringVar(&flagOutputFormat, "output-format", "text", "输出格式: text (默认) | json (final/is_error/error_kind/session_id 顶层 envelope, 供程序化调用; token 用量见 metrics JSONL)")
	rootCmd.PersistentFlags().StringVar(&flagEventFormat, "event-format", "text", "运行事件输出格式: text (默认, 原行为) | ndjson (stdout 只出一行一个 JSON 的运行事件 started/session/heartbeat/progress/result, 启动横幅与普通日志改走 stderr; result 事件取代 --output-format json 的 envelope)")
	rootCmd.PersistentFlags().StringVar(&flagRunID, "run-id", "", "本次 run 的身份 ID, 原样写进每条 NDJSON 事件的 run_id 字段 (缺省内部生成 run-<sid>-<n>, 无会话 store 时 run-anon-<unixnano>)")
	rootCmd.PersistentFlags().BoolVar(&flagNoInject, "no-inject", false, "禁记忆/召回与目录注入 (MemoryInject + agentDB 语义注入 + 经验卡注入 + 技能清单全关) —— 评测对照组用: 上下文组装 A/B 的对照组必须真的没有注入, 靠'记忆库恰好为空'是假对照")
	rootCmd.PersistentFlags().StringVar(&flagAgentDBURL, "agentdb-url", "", "agentDB serve 地址 (如 http://127.0.0.1:8787); 设置后装配层2语义增强注入 (AgentDBSemanticInjectHook)")
	rootCmd.PersistentFlags().IntVar(&flagAgentDBTopK, "agentdb-topk", 5, "agentDB 每源检索条数")
	rootCmd.PersistentFlags().IntVar(&flagAgentDBBudget, "agentdb-budget", 600, "agentDB 注入上下文 token 预算")
	rootCmd.PersistentFlags().IntVar(&flagAgentDBReserve, "agentdb-reserve", 200, "agentDB 注入为任务正文预留 token")

	rootCmd.AddCommand(chatCmd())
	rootCmd.AddCommand(runCmd())
	rootCmd.AddCommand(coderCmd())
	rootCmd.AddCommand(feishuCmd())
	rootCmd.AddCommand(doctorCmd())
	rootCmd.AddCommand(toolsCmd())
	rootCmd.AddCommand(skillsCmd())
	rootCmd.AddCommand(rolesCmd())
	rootCmd.AddCommand(dashboardCmd())
	rootCmd.AddCommand(llmGatewayCmd())
	rootCmd.AddCommand(workerCmd())
	rootCmd.AddCommand(evoCmd())
	rootCmd.AddCommand(backupCmd())
	rootCmd.AddCommand(sandboxCmd())
	rootCmd.AddCommand(teamCmd())
	rootCmd.AddCommand(helpCmd())
	rootCmd.AddCommand(codeintelMCPServerCmd())
	rootCmd.AddCommand(platformMCPServerCmd())              // L5 platform-mcp-server (design/02 §3.5)
	rootCmd.AddCommand(rcMCPServerCmd(), rcSupervisorCmd()) // Remote Control MCP bridge & detached supervisor
	rootCmd.AddCommand(searchMCPServerCmd())                // search/market 数据面 MCP
	rootCmd.AddCommand(wechatCmd())
	rootCmd.AddCommand(swarmCmd())
	rootCmd.AddCommand(harnessSmokeCmd()) // harness 契约层真上游冒烟 (deploy/harness-smoke-k8s.sh)
	rootCmd.AddCommand(harnessEvoCmd())   // HarnessPro 论文进化逻辑 (固定 DAG 工作流)

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

// teamCmd 团队管理 CLI (list/status/resume/stop/delete)。
// resume/stop/delete 通过 dashboard API 转发到运行中的主进程执行。
func teamCmd() *cobra.Command {
	var dashboardURL string
	cmd := &cobra.Command{
		Use:   "team",
		Short: "团队管理: 列出、查看状态、恢复、停止、删除",
		Long:  `通过 CLI 管理 claude-go 团队, 无需打开 dashboard。`,
	}
	cmd.PersistentFlags().StringVar(&dashboardURL, "dashboard", "http://localhost:7777", "Dashboard API 地址")

	// list
	cmd.AddCommand(&cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "列出所有团队",
		RunE: func(cmd *cobra.Command, args []string) error {
			jsonCfg, _ := feishu.LoadJSONConfig(flagConfig)
			stateDirInput := ""
			if jsonCfg != nil {
				stateDirInput = jsonCfg.StateDir
			}
			cwd, _ := os.Getwd()
			stateDir := basedir.ResolveDefault(stateDirInput, cwd)
			teamsDir := filepath.Join(stateDir, "teams")
			entries, err := os.ReadDir(teamsDir)
			if err != nil {
				return fmt.Errorf("读取团队目录失败: %w", err)
			}
			if len(entries) == 0 {
				fmt.Println("暂无团队")
				return nil
			}
			fmt.Printf("%-24s %-12s %-16s %s\n", "名称", "状态", "工作流", "目标")
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				path := filepath.Join(teamsDir, e.Name(), "team.json")
				data, err := os.ReadFile(path)
				if err != nil {
					continue
				}
				var t struct {
					Name      string `json:"name"`
					Status    string `json:"status"`
					Workflow  string `json:"workflow"`
					Objective string `json:"objective"`
				}
				if json.Unmarshal(data, &t) != nil {
					continue
				}
				obj := t.Objective
				if len(obj) > 30 {
					obj = obj[:27] + "..."
				}
				fmt.Printf("%-24s %-12s %-16s %s\n", t.Name, t.Status, t.Workflow, obj)
			}
			return nil
		},
	})

	// status
	cmd.AddCommand(&cobra.Command{
		Use:   "status <名称>",
		Short: "查看团队详细状态",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			jsonCfg, _ := feishu.LoadJSONConfig(flagConfig)
			stateDirInput := ""
			if jsonCfg != nil {
				stateDirInput = jsonCfg.StateDir
			}
			cwd, _ := os.Getwd()
			stateDir := basedir.ResolveDefault(stateDirInput, cwd)
			path := filepath.Join(stateDir, "teams", args[0], "team.json")
			data, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("团队 %q 不存在", args[0])
			}
			var t struct {
				Name       string    `json:"name"`
				Status     string    `json:"status"`
				Workflow   string    `json:"workflow"`
				Objective  string    `json:"objective"`
				CreatedAt  time.Time `json:"createdAt"`
				StartedAt  time.Time `json:"startedAt"`
				FinishedAt time.Time `json:"finishedAt"`
				Error      string    `json:"error"`
				Progress   *struct {
					Phase        string    `json:"phase"`
					Iteration    int       `json:"iteration"`
					BytesWritten int64     `json:"bytesWritten"`
					UpdatedAt    time.Time `json:"updatedAt"`
					TaskID       string    `json:"taskId"`
				} `json:"progress"`
				Agents map[string]struct {
					Name     string    `json:"name"`
					Role     string    `json:"role"`
					Status   string    `json:"status"`
					Phase    string    `json:"phase"`
					LastBeat time.Time `json:"lastBeat"`
				} `json:"agents"`
			}
			if err := json.Unmarshal(data, &t); err != nil {
				return fmt.Errorf("解析团队状态失败: %w", err)
			}
			fmt.Printf("团队: %s [%s]\n", t.Name, t.Status)
			fmt.Printf("工作流: %s\n", t.Workflow)
			fmt.Printf("目标: %s\n", t.Objective)
			fmt.Printf("创建时间: %s\n", t.CreatedAt.Format("2006-01-02 15:04:05"))
			if !t.StartedAt.IsZero() {
				elapsed := time.Since(t.StartedAt)
				if !t.FinishedAt.IsZero() {
					elapsed = t.FinishedAt.Sub(t.StartedAt)
				}
				fmt.Printf("耗时: %v\n", elapsed.Round(time.Second))
			}
			if t.Error != "" {
				fmt.Printf("错误: %s\n", t.Error)
			}
			if t.Progress != nil && (t.Progress.Phase != "" || t.Progress.Iteration > 0 || !t.Progress.UpdatedAt.IsZero()) {
				line := fmt.Sprintf("实时进展: 阶段=%s 轮次=%d 产出=%dB", t.Progress.Phase, t.Progress.Iteration, t.Progress.BytesWritten)
				if !t.Progress.UpdatedAt.IsZero() {
					line += fmt.Sprintf(" (%s前)", time.Since(t.Progress.UpdatedAt).Round(time.Second))
				}
				fmt.Println(line)
			}
			if len(t.Agents) > 0 {
				fmt.Println("Agent 状态:")
				for _, a := range t.Agents {
					line := fmt.Sprintf("  - %s [%s]", a.Name, a.Status)
					if a.Role != "" {
						line += fmt.Sprintf(" (%s)", a.Role)
					}
					if a.Phase != "" {
						line += fmt.Sprintf(" 阶段=%s", a.Phase)
					}
					if !a.LastBeat.IsZero() {
						line += fmt.Sprintf(" 心跳=%s前", time.Since(a.LastBeat).Round(time.Second))
					}
					fmt.Println(line)
				}
			}
			return nil
		},
	})

	// resume / stop / delete 共用同一个 HTTP 调用逻辑
	for _, action := range []string{"resume", "stop", "delete"} {
		a := action
		cmd.AddCommand(&cobra.Command{
			Use:   fmt.Sprintf("%s <名称>", a),
			Short: fmt.Sprintf("%s 团队", map[string]string{"resume": "恢复", "stop": "停止", "delete": "删除"}[a]),
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				url := fmt.Sprintf("%s/api/actions/team/%s/%s", strings.TrimRight(dashboardURL, "/"), a, args[0])
				resp, err := http.Post(url, "application/json", nil)
				if err != nil {
					return fmt.Errorf("请求 dashboard 失败: %w", err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					return fmt.Errorf("dashboard 返回 %s", resp.Status)
				}
				fmt.Printf("✅ 团队 %s 已执行 %s\n", args[0], a)
				return nil
			},
		})
	}

	return cmd
}

// sandboxCmd 管理 claude-go 本地沙盒执行层。
func sandboxCmd() *cobra.Command {
	var stateDir string
	cmd := &cobra.Command{
		Use:   "sandbox",
		Short: "沙盒 runtime 诊断、状态和清理",
		Long:  "诊断 Native cgroup v2、Docker、process guard 的可用性，并管理 claude-go 创建的沙盒残留资源。",
	}
	cmd.PersistentFlags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认 <cwd>/.claude-go)")

	cmd.AddCommand(&cobra.Command{
		Use:   "doctor",
		Short: "检查 runtime 自动适配结果",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 8*time.Second)
			defer cancel()
			mgr := sandbox.DefaultManager()
			fmt.Println("Sandbox runtime probes:")
			for _, p := range mgr.ProbeAll(ctx) {
				status := "unavailable"
				if p.OK {
					status = "available"
				}
				fmt.Printf("- %-16s %-11s memory=%t pids=%t cpu=%t detail=%s\n",
					p.Runtime, status, p.CanMemory, p.CanPids, p.CanCPU, p.Detail)
			}
			selected := mgr.SelectRuntime(ctx, true)
			if selected.OK {
				fmt.Printf("Selected for team verification: %s\n", selected.Runtime)
			} else {
				fmt.Printf("Selected for team verification: none (%s)\n", selected.Detail)
				fmt.Println("Tip: on macOS start Docker/Colima; on Linux run sandbox setup-cgroupv2 or delegate a writable cgroup v2 subtree.")
			}
			return nil
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "列出沙盒容器和日志目录",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()
			if out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--filter", "label=claude-go.sandbox=true", "--format", "table {{.Names}}\t{{.Status}}\t{{.Image}}").CombinedOutput(); err == nil && strings.TrimSpace(string(out)) != "" {
				fmt.Println(string(out))
			} else {
				fmt.Println("Docker sandboxes: unavailable or none")
			}
			cwd, _ := os.Getwd()
			root := basedir.ResolveDefault(stateDir, cwd)
			logDir := filepath.Join(root, "sandboxes")
			entries, err := os.ReadDir(logDir)
			if err != nil {
				fmt.Printf("Log sandboxes: none (%s)\n", logDir)
				return nil
			}
			fmt.Printf("Log sandboxes in %s: %d\n", logDir, len(entries))
			for i, e := range entries {
				if i >= 20 {
					fmt.Printf("... %d more\n", len(entries)-i)
					break
				}
				fmt.Println("-", e.Name())
			}
			return nil
		},
	})

	var cleanupLogs, cleanupForce bool
	cleanupCmd := &cobra.Command{
		Use:   "cleanup",
		Short: "清理 claude-go 标记的沙盒残留（默认 dry-run，仅列出候选；--force 才实际删除）",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, "docker", "ps", "-aq", "--filter", "label=claude-go.sandbox=true").Output()
			if err == nil {
				ids := strings.Fields(string(out))
				if len(ids) > 0 && !cleanupForce {
					fmt.Printf("[dry-run] 候选 docker 沙箱 %d 个（加 --force 实际删除）\n", len(ids))
				} else if len(ids) > 0 {
					rmArgs := append([]string{"rm", "-f"}, ids...)
					if rmOut, rmErr := exec.CommandContext(ctx, "docker", rmArgs...).CombinedOutput(); rmErr != nil {
						return fmt.Errorf("docker cleanup failed: %w\n%s", rmErr, string(rmOut))
					}
					fmt.Printf("Removed docker sandboxes: %d\n", len(ids))
				} else {
					fmt.Println("Removed docker sandboxes: 0")
				}
			}
			if cleanupLogs && !cleanupForce {
				fmt.Println("[dry-run] 未删除 .claude-go/sandboxes 日志目录（加 --force 生效）")
			} else if cleanupLogs {
				cwd, _ := os.Getwd()
				root := basedir.ResolveDefault(stateDir, cwd)
				logDir := filepath.Join(root, "sandboxes")
				if err := os.RemoveAll(logDir); err != nil {
					return fmt.Errorf("remove sandbox logs: %w", err)
				}
				fmt.Printf("Removed sandbox logs: %s\n", logDir)
			}
			return nil
		},
	}
	cleanupCmd.Flags().BoolVar(&cleanupLogs, "logs", false, "同时删除 .claude-go/sandboxes 日志目录（--force 时生效）")
	cleanupCmd.Flags().BoolVar(&cleanupForce, "force", false, "实际执行删除（默认仅 dry-run）")
	cmd.AddCommand(cleanupCmd)

	addSandboxV2Subcommands(cmd, &stateDir)
	return cmd
}

// helpCmd 构造 help 子命令: 打印完整的静态使用指南 (含飞书配置与机器人命令说明)。
func helpCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "help",
		Short:   "查看完整使用指南",
		Long:    "打印包含基础用法、飞书配置、通用参数、机器人命令与多 Agent 协作说明的完整指南。",
		Example: `  claude-go help`,
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Print(fullHelpGuide)
		},
	}
}

// chatCmd 交互式 REPL 模式。
// 对应 TS: 默认的交互式入口
func chatCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "chat",
		Short: "交互式对话 (REPL 模式)",
		Example: `  claude-go chat

  # 指定模型与调试输出
  claude-go chat --model qwen3.5-plus --debug`,
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			eng, err := buildEngine()
			if err != nil {
				return err
			}

			cwd := eng.Config.Cwd
			store, storeErr := session.NewSessionStore(cwd)
			if storeErr == nil {
				eng.SessionStore = store
				defer store.Close()

				if flagResume != "" {
					msgs, err := store.ResumeSession(flagResume)
					if err != nil {
						return fmt.Errorf("resume session %s: %w", flagResume, err)
					}
					eng.Messages = msgs
					fmt.Printf("[已恢复会话 %s, %d 条消息]\n", flagResume, len(msgs))
				} else if flagContinue {
					sid, err := store.MostRecentSessionID()
					if err == nil {
						msgs, err := store.ResumeSession(sid)
						if err == nil {
							eng.Messages = msgs
							fmt.Printf("[已恢复最近会话 %s, %d 条消息]\n", sid, len(msgs))
						}
					}
				}
			}

			// 交互式会话的 trace ctx 与 run span 挂点。
			//
			// 缺 RunID 时, 这一轮里的每一次 llm_call / turn 都会经
			// tracestore.bucketName("") 落进 **trace-orphan** 桶 —— 而 webapp 的轨迹页
			// 只列 trace-run-*(见 pkg/feishu/session_trace.go 的包注释, 那儿有完整的
			// 因果链), 于是整段交互式会话在页面上**不存在**。实测: 一次 chat 往
			// orphan 写 2 条 (llm_call + turn), 而这个桶自 8 月起累积到 1.8 万条 /
			// 10 MB 且一直在涨 —— 它就是这个泄漏的唯一剩余产生方。
			//
			// RunID 在**进程开始时发一次**, 不是每轮一次: REPL 的一次进程就是一个会话
			// (与 pkg/feishu 的 session 语义对齐)。每轮换一个 RunID 会把一次对话撕成
			// N 个桶, "这次会话里到底发生了什么"就再也拼不回来 —— 而这正是轨迹页要
			// 回答的那个问题。
			//
			// defer 的位置与 run 路径同理: 它是唯一"无论从哪条出口退出都会走一遍"的
			// 地方 (/exit、EOF、EOF 后的正常 return 三条)。它按引用读 runID, 所以下面
			// 那句赋值晚于这里也没关系; runID 仍为空时 recordRunSpan 自己的守卫会跳过
			// —— 拿不到 session id 时硬编一个会造出"看起来属于某个会话"的假归属。
			sessionStart := time.Now()
			ctx, runID := beginCLISessionTrace(store)
			defer func() {
				if eng == nil {
					return
				}
				// 状态取自**本函数的返回值**而不是"跑完了就当成功": 成功路径也必须
				// 报数, 但报什么数要由驱动侧决定 (与 run 路径读 errKind 同一纪律)。
				status, errText := tracestore.RunStatusOK, ""
				if retErr != nil {
					status, errText = tracestore.RunStatusFailed, retErr.Error()
				}
				// objective 传空: 一次 REPL 会话没有单一任务目标, 拿第一轮输入冒充
				// 会让"这条 run 干了什么"看起来比实际确定。
				recordCLISessionRunSpan(eng.TraceStore, runID, flagRunLabel, store,
					eng.Config.Model, status, errText, sessionStart)
			}()

			history, _ := session.NewPromptHistory()

			cmdRegistry := commands.NewRegistry()
			commands.RegisterBuiltins(cmdRegistry)

			siCfg := swarmintel.DefaultConfig()
			siCfg.Notify = func(_, msg string) {
				fmt.Println(msg)
			}
			siEngine := swarmintel.NewEngine(eng.APIClient, siCfg)

			shouldExit := false
			cmdCtx := &commands.CommandContext{
				Engine:       eng,
				SessionStore: store,
				History:      history,
				SwarmIntel:   siEngine,
				Cwd:          cwd,
				OnClear: func() {
					// 清空后可选: 创建新 session
				},
				OnExit: func() {
					shouldExit = true
				},
			}

			fmt.Println("Claude Code (Go) - 交互式模式")
			fmt.Println("输入消息开始对话, /help 查看所有命令")
			if store != nil {
				fmt.Printf("Session: %s\n", store.SessionID())
			}
			fmt.Println("---")

			scanner := bufio.NewScanner(os.Stdin)
			scanner.Buffer(make([]byte, 1024*1024), 1024*1024)

			for {
				fmt.Print("\n> ")
				if !scanner.Scan() {
					break
				}
				input := strings.TrimSpace(scanner.Text())
				if input == "" {
					continue
				}

				if strings.HasPrefix(input, "/") {
					cmdName, cmdArgs := commands.ParseSlashCommand(input)
					if cmd := cmdRegistry.Find(cmdName); cmd != nil {
						_ = cmd.Execute(cmdArgs, cmdCtx)
						if shouldExit {
							break
						}
						continue
					}
					fmt.Printf("未知命令: /%s, 输入 /help 查看可用命令\n", cmdName)
					continue
				}

				if history != nil {
					sid := ""
					if store != nil {
						sid = store.SessionID()
					}
					history.Append(input, sid)
				}

				// 用上面那个带 RunID 的 ctx —— 每轮重新 context.Background()
				// 会把 RunID 丢掉, 于是本轮的 Span 又回到 orphan 桶 (这正是改造前
				// 的形态: 有 session 存储、却没有会话级的轨迹归属)。
				streamCh := eng.SubmitStream(ctx, input)

				printStreamEvents(streamCh)

				usage := eng.GetContextUsage()
				if usage.Percentage > 80 {
					fmt.Printf("\033[33m[上下文 %.0f%% — 建议 /compact]\033[0m\n", usage.Percentage)
				}
			}
			return nil
		},
	}
}

// runCmd 一次性执行模式 (对应 claude -p)
func runCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run [prompt]",
		Short: "一次性执行 (Print 模式)",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && strings.TrimSpace(flagPromptFile) == "" {
				return fmt.Errorf("需要 prompt 位置参数，或用 --prompt-file 指定文件")
			}
			return nil
		},
		Example: `  claude-go run "你的问题"
  claude-go run "/go trading-v2 分析英伟达"
  claude-go run "/team create trading-v2 分析英伟达" --permission-mode bypass`,
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			flagNonInteractiveRun = true
			// --event-format 值校验放在最前面: 非法值必须在任何副作用之前失败退出
			// (与未知 flag 走 cobra 非零退出同理, 调度方依赖非零退出识别坏调用)。
			if flagEventFormat != "text" && flagEventFormat != "ndjson" {
				return fmt.Errorf("未知 --event-format: %q (支持 text|ndjson)", flagEventFormat)
			}
			ndjsonMode := flagEventFormat == "ndjson"

			// --prompt-file: 方案规划的设计/复核阶段会把上一版完整方案连同调研
			// checkpoint 拼进 prompt，实测超过 Linux 单个 argv 的 128 KiB 上限
			// (MAX_ARG_STRLEN)，spawn 直接 E2BIG，模型一次都没被调用。文件读取
			// 放在 buildEngine 之前，坏路径在读配置/建引擎之前就失败。
			userPrompt := strings.Join(args, " ")
			if strings.TrimSpace(flagPromptFile) != "" {
				body, err := os.ReadFile(flagPromptFile)
				if err != nil {
					return fmt.Errorf("读取 --prompt-file: %w", err)
				}
				if strings.TrimSpace(string(body)) == "" {
					return fmt.Errorf("--prompt-file 内容为空: %s", flagPromptFile)
				}
				userPrompt = string(body)
			}

			eng, err := buildEngine()
			if err != nil {
				return err
			}

			// H4-3 长程档上限: 在这里 (命令作用域) 读一次 —— agentFactory 闭包与
			// 它同在 runCmd 里, Execute 时的 ctx 拿不到配置。读不到 (无配置文件 /
			// ai 段缺失) 时留 0, cliAgentRunner.Execute 回落到编译期兜底值。
			//
			// 独立读一次而不复用下面那个 jsonCfg: 那一份在 `/` 前缀分支内部, 而
			// 这个值要覆盖的是整条 run 路径。多读一次磁盘的代价是几毫秒, 换来的是
			// "配置读取点"与"使用点"在同一个作用域里 —— 复用会让以后的读者以为
			// 只有 slash 命令才认这个配置。
			cliLongHorizonTurns := 0
			if cfgLong, _, cfgErr := loadRuntimeJSONConfig(); cfgErr == nil && cfgLong != nil && cfgLong.AI != nil {
				cliLongHorizonTurns = cfgLong.AI.LongHorizonMaxTurns
			}

			// --agent: 以单个 agent 的身份跑这一条 prompt。
			//
			// ★ 位置在 slash 分发**之前**, 有两个都不能省的理由:
			//
			//  1. 语义上 `--agent` 是"不要编排, 只要这一个 agent"。让它先进斜杠分支就等于
			//     "某个 agent 的 prompt 以 / 开头时, 它会变成一次团队编排" —— 而那个分支
			//     里 agentFactory 装出来的是**角色**, 与 --agent 指定的那个不是同一个东西。
			//  2. 安全上 --agent 会写 eng.Config 的工具面 (applyAgentToolFace), 而斜杠分支
			//     拥有全量能力。先进去再出来, 白名单可能已经被那条路径的能力面绕过。
			//
			// 这里**不看** eng.Config.AllowedTools: 上面那条闸门管的是"不可信输入里的 /",
			// 而 --agent 是调用方显式给的旗标 (不是 prompt 内容), 且它自己的工具面已经
			// 在 applyAgentToolFace 里与既有白名单求过交 —— 是收窄方向, 不需要再挡。
			if strings.TrimSpace(flagAgent) != "" {
				return runAsAgent(cmd, eng, userPrompt, cliLongHorizonTurns)
			}

			// 受限会话 (--allowed-tools 已设置) 绝不进入 slash-command 分发:
			// /team 等编排路径拥有全量能力, 会绕过白名单 — 不可信输入以 "/"
			// 开头时按普通 prompt 处理 (安全前提: 白名单只对引擎路径强制)。
			if strings.HasPrefix(userPrompt, "/") && eng.Config.AllowedTools == nil {
				cwd := eng.Config.Cwd
				jsonCfg, _, cfgErr := loadRuntimeJSONConfig()
				if cfgErr != nil {
					return fmt.Errorf("加载配置文件失败: %w", cfgErr)
				}
				cmdRegistry := commands.NewRegistry()
				commands.RegisterBuiltins(cmdRegistry)

				siCfg := swarmintel.DefaultConfig()
				siCfg.Notify = func(_, msg string) { runInfoln(msg) }
				siEngine := swarmintel.NewEngine(eng.APIClient, siCfg)

				agentFactory := func(ctx context.Context, role, systemPrompt string) (agent.AgentRunner, error) {
					mcfg, _ := ctx.Value(agent.ModelConfigKey{}).(modelconfig.ResolvedConfig)
					// stage 从**创建时的** ctx 读: RunMetadata 由编排层在装配这个
					// runner 之前写进 ctx (agent.runAgent), Execute 时的 ctx 已被
					// 换过, 拿不到。与 feishu 的 sessionAgentRunner 同一理由。
					meta := agent.RunMetadataFromContext(ctx)
					// 阶段声明的 Hooks/Skills (21.8.12 P4/X1) 同样在**创建时**捕获 ——
					// 与上面两句同一条理由: 声明由 executeStage 写进创建 ctx, Execute
					// 时 ctx 已被换过 (agent.runAgent 会重建), 那时候读回来是空的。
					// 读回是空值不报错, 只是静默不生效 —— 所以必须在这里接入。
					//
					// Model 不在这里捕获: 它的消费点在 runAgent 内部 (那个函数**覆写**
					// ModelConfigKey, 提前塞进 ctx 的值会被整体冲掉, 见其注释), 所以
					// mcfg 读到的已经是"阶段声明解析之后"的最终值。
					decl := agent.StageDeclFromContext(ctx)
					// H4-3 长程档上限 (装配期捕获, Execute 时手边没有 jsonCfg)。
					return &cliAgentRunner{
						eng: eng, role: role, stage: meta.Stage,
						systemPrompt: systemPrompt, systemPromptOnly: flagSystemPromptOnly,
						modelCfg: mcfg, stageDecl: decl,
						transcriptDir:       agent.MemberTranscriptDirFromContext(ctx),
						longHorizonMaxTurns: cliLongHorizonTurns,
					}, nil
				}
				agentPool := agent.NewAgentPool(agentFactory, 8)

				// 任务持久化路径与 feishu bot / dashboard 对齐: <state>/tasks/tasks.json
				// (通过 basedir.Layout 标准化, 避免多处写入多个不同位置)
				stateDirInput := ""
				if jsonCfg != nil {
					stateDirInput = jsonCfg.StateDir
				}
				tasksStateDir := basedir.ResolveDefault(stateDirInput, cwd)
				tasksLayout, _ := basedir.NewLayout(tasksStateDir)
				if tasksLayout != nil {
					_ = os.MkdirAll(tasksLayout.Tasks, 0o755)
				}
				tasksFilePath := filepath.Join(tasksStateDir, "tasks", "tasks.json")
				if tasksLayout != nil {
					tasksFilePath = tasksLayout.TasksFilePath()
				}
				taskStore := builtin.NewTaskStore(tasksFilePath)

				// 信箱后端 (21.8.9-D6): 落在 <state>/statestore 下, 与团队数据同根。
				// 传 nil 会回落到**进程内** MemStore —— CLI 一次 run 结束进程就退, 那条
				// 路径上等于所有消息当场蒸发, 而且不会有任何报错。所以必须显式给。
				teamStateStore := statestore.NewFileStore(filepath.Join(tasksStateDir, "statestore"))
				dagAdapter := agent.NewTaskStoreDAGAdapter(taskStore, func() []agent.DAGTaskSummary {
					raw := taskStore.ReadyTasks()
					out := make([]agent.DAGTaskSummary, len(raw))
					for i, t := range raw {
						out[i] = agent.DAGTaskSummary{
							ID: t.ID, Subject: t.Subject, Description: t.Description,
							Status: t.Status, Owner: t.Owner, DependsOn: t.DependsOn, Priority: t.Priority,
							WriteScopes: t.WriteScopes,
						}
					}
					return out
				}, func() []agent.DAGTaskSummary {
					raw := taskStore.GetAllTasks()
					out := make([]agent.DAGTaskSummary, len(raw))
					for i, t := range raw {
						out[i] = agent.DAGTaskSummary{
							ID: t.ID, Subject: t.Subject, Description: t.Description,
							Status: t.Status, Owner: t.Owner, DependsOn: t.DependsOn, Priority: t.Priority,
							WriteScopes: t.WriteScopes,
						}
					}
					return out
				})

				// 加载模型配置并创建解析器 (层级: role > plan > 全局默认)
				var modelResolver *agent.PlanConfigResolver
				if jsonCfg != nil {
					if registry, resolver, err := modelconfig.LoadFromConfig(jsonCfg.ToModelConfigJSON()); err == nil && resolver != nil {
						modelResolver = agent.NewPlanConfigResolver(resolver)
						_ = registry
					}
				}

				// 加载用户自定义动态工作流 (<state>/workflows/*.json) —— 与飞书 bot 路径对齐
				// (design/02 §六: 工作流应跨入口一致)。此前仅飞书 bot 加载, CLI headless run
				// 无法跑自定义/图模式工作流。
				// 角色表与 dashboard 的校验点用**同一份来源** (21.8.12 W1):
				// 只认 cwd 的话, dashboard 用 <stateDir> 校验通过的工作流, 在这里
				// 会查不到它的角色并静默退化成内联 prompt —— 一个通过了校验的
				// 工作流, 运行时静默地不按它校验时的样子跑。
				// 失败明细与降级明细都要打出来。此前这里把 details 丢成 `_`,
				// 于是"40 个文件里 3 个装载失败"在这条路径上只表现为一个数字,
				// 而那 3 个是谁、为什么, 只有翻日志才知道 (而且日志里也没有)。
				//
				// 装载在这里做一次并把 roles 存下来给下面 teamMgr 用: 装载用的
				// 角色表与执行时用的**必须同一份实例**, 否则"装载时解析得出的结论"
				// 与"执行时解析得出的结论"可以在同一个进程里不同 —— 这是 21.8.12
				// W1 那条"校验通过、运行时静默降级"在进程内部的微型版本。
				runRoles := agent.NewRoleRegistryFor(cwd, tasksStateDir)
				if wfDir := filepath.Join(tasksStateDir, "workflows"); wfDir != "" {
					rep := agent.LoadWorkflowsFromDirReport(wfDir, runRoles)
					if rep.Loaded > 0 || rep.Failed > 0 || len(rep.Deferred) > 0 {
						runInfof("[run] 自定义工作流加载: %s\n", rep.Summary(wfDir))
						for _, d := range rep.Details {
							runInfof("[run][workflow][fail] %s\n", d)
						}
						for _, d := range rep.Deferred {
							runInfof("[run][workflow][degraded] %s\n", d)
						}
					}
				}
				// 内置工作流自检 (21.8.12 W4): 与 bot 路径同一份实现、同一口径。
				// CLI 的单跑是最容易撞上"某个内置 stage 的 agent 名字写错了"的场景
				// —— 因为它不经过任何 dashboard 校验, 直接跑。
				//
				// 这里只打印**有问题**的那几条 (不像 bot 那样无条件打一行汇总):
				// bot 一次启动只走一次, 而 run 是频繁路径 —— 每次 run 都刷一行
				// "全绿"只会把这一整段变成噪声, 而它真正要传递的信息是"有坏的吗"。
				// 需要完整读数时走 `claude-go doctor`。
				for _, is := range agent.AuditBuiltinWorkflows(runRoles) {
					if is.Hard != "" {
						runInfof("[run][workflow][builtin][fail] %s: %s\n", is.Name, is.Hard)
						continue
					}
					for _, w := range is.Warnings {
						runInfof("[run][workflow][builtin][degraded] %s: %s\n", is.Name, w)
					}
				}
				// 进化引擎: headless run 路径与飞书路径同构装配 (design/03 §1.2 开环1 修复)。
				// 此前 CLI 团队路径不实例化 Evolution → workflow.go 全部学习分支被
				// `we.evolution != nil` 守卫跳过, 下游平台流量零学习。
				evoDir := filepath.Join(tasksStateDir, "evolution")
				if tasksLayout != nil {
					evoDir = tasksLayout.Evolution
				}
				evoEngine := agent.NewEvolutionEngine(evoDir, eng.APIClient)
				// 第七章缺口修复: Evolution→Memory 交叉学习接线——MemoryIngestFn
				// 此前全仓零赋值点 (声明 evolution.go:143, 消费 :568), 高质量团队经验
				// (质量≥0.6 且 5 分钟内新提炼) 注入 L1 情景记忆供后续会话检索。
				if eng.MemoryStore != nil {
					ms := eng.MemoryStore
					evoEngine.MemoryIngestFn = func(content, source string, topics []string) {
						ms.Add(&memory.MemoryEntry{Content: content, Source: source, Topics: topics, Importance: 0.7})
					}
				}
				// 统一学习循环 (design/03 §4.3): 此前 NewEvolutionLoop 全仓零生产调用方,
				// submitLearn 永远走回落直调 —— 循环写完了但没通电。挂上它才有去重/预算闸/
				// 空闲期深度整理, 也才有学习器 d/e 的运行相位。
				// 13.8.2: 把 LLM 计量器接进循环, learn_llm_tokens (source=evolution) 才有
				// 记账落点。typed-nil: GlobalLLMCollector 可能返回 nil *Collector, 直接
				// 传接口会把 nil 包成非 nil 接口, l.metrics != nil 误判为真。
				var evoSink agent.MetricsSink
				if c := metrics.GlobalLLMCollector(); c != nil {
					evoSink = c
				}
				evoLoop := agent.NewEvolutionLoop(evoEngine, evoSink, agent.EvolutionLoopConfig{})
				evoLoop.EnableStructureLearning(agent.StructureConfig{
					StateDir: filepath.Dir(evoDir),
					// Reflector 用 fallback 档位模型 —— §4.2 H3 明令禁止拿被评估的主模型
					// 自评。没配 fallback 时为 nil, prompt 进化会跳过并记日志, 不静默降级。
					Reflector: cliEvoReflector(eng.APIClient),
				})
				evoLoop.Start(context.Background())
				teamMgr := agent.NewProductionTeamManager(agent.TeamManagerConfig{
					BaseDir: filepath.Join(tasksStateDir, "teams"),
					Cwd:     cwd,
					Factory: agentFactory,
					Pool:    agentPool,
					Notify:  func(_, msg string) { runInfoln(msg) },
					LLM:     eng.APIClient,
					// 与上面那次装载**同一个实例** (21.8.12 W1): 装载工作流用的是哪张
					// 角色表, 执行时就该是哪张。两处各建一份 (哪怕参数相同) 也会在
					// 装载与执行之间留下一个可观测的窗口 —— 期间自定义角色文件若变了,
					// 两张表就不同, 而差异只在"某个 stage 退化成内联 prompt"上现形。
					Roles:              runRoles,
					TaskTracker:        dagAdapter,
					StateStore:         teamStateStore,
					Concurrency:        eng.APIClient.Guard,
					PlanConfigResolver: modelResolver,
					Evolution:          evoEngine,
					EvolutionLoop:      evoLoop,
					TraceStore:         eng.TraceStore, // gate Span (design/03 §4.1 第 5 种 Kind)
					Dreamer:            &cliDreamAdapter{dreamer: cliDreamer},
					SkillCreator:       cliSkillCreator(tasksLayout, tasksStateDir, eng),
				})

				// 资产索引 (21.8.12 P0/P1): 六种资产按标准布局装载一次, 装进进程级索引。
				// 这是 Agent 工具的 subagent_type 能被查表 (P5) 的前提 —— 没有索引,
				// 清单为空、查表恒 miss, 模型填什么名字都只会走角色名子串猜测。
				runInfof("[run] 资产装载: %s\n", loadAssetCatalog(cwd, tasksStateDir))
				// 与 runAsAgent 同理: 上一行重建了进程级目录, --plugin 合并进去的
				// 插件 agents 要重新合并进这份新目录的副本, 否则团队路径查不到它们。
				if cliPlugins != nil {
					mergePluginAgents(agent.AgentCatalog(), cliPlugins.bundles)
				}

				cmdCtx := &commands.CommandContext{
					Engine:     eng,
					TeamMgr:    teamMgr,
					SwarmIntel: siEngine,
					Cwd:        cwd,
					WaitSync:   true,
					OnClear:    func() {},
					OnExit:     func() {},
				}

				cmdName, cmdArgs := commands.ParseSlashCommand(userPrompt)
				if c := cmdRegistry.Find(cmdName); c != nil {
					// json 模式必须在这条提前 return 的分支上自己发信封: 正常路径的
					// 信封发射点 (下方 emitRunEnvelope) 在 slash 分发之后, 走不到 ——
					// 此前 --output-format json 的调用方在 /go 等工作流命令上永远
					// 拿不到信封 (webapp 评测的 workflow 用例即报 no_envelope)。
					// 命令的"最终答复"经 FinalSink 汇出; 没装汇的命令 (如 /help)
					// final 为空串, 信封如实携带, 不伪造内容。
					slashJSON := flagOutputFormat == "json"
					var slashFinal string
					if slashJSON {
						cmdCtx.FinalSink = func(s string) { slashFinal = s }
					}
					err := c.Execute(cmdArgs, cmdCtx)
					if slashJSON {
						errKind := ""
						if err != nil {
							errKind = "command_error"
						}
						if eerr := emitRunEnvelope(slashFinal, "", errKind, nil, nil, nil); eerr != nil {
							return eerr
						}
					}
					return err
				}
				runInfof("未知命令: %s\n", cmdName)
				if flagOutputFormat == "json" {
					// 未知命令也要给信封: 静默空 stdout 会让调用方把"命令名打错"
					// 误读成"运行没产出"。
					return emitRunEnvelope("", "", "unknown_command", nil, nil, nil)
				}
				return nil
			}

			// 会话持久化: 支持 --resume 续聊与 --emit-session-id (供 webapp 等程序化调用)
			store, storeErr := session.NewSessionStore(eng.Config.Cwd)
			if storeErr == nil {
				eng.SessionStore = store
				defer store.Close()
				if flagResume != "" {
					msgs, err := store.ResumeSession(flagResume)
					if err != nil {
						return fmt.Errorf("resume session %s: %w", flagResume, err)
					}
					eng.Messages = msgs
				}
			}

			// trace 上下文: 装配点 (buildEngine) 已把配置声明的工单/实例索引写进
			// runTraceIDs, 这里把它挂到本次运行的 ctx 上 —— 之后引擎内每一层
			// (TraceCapture / api.setTraceHeaders / 落盘 record) 都从 ctx 读, 不需要
			// 逐层传参。空 IDs 时 trace.With 是恒等操作 (逐字段判空合并), 行为与改造前
			// 逐字节一致。
			ctx := trace.With(context.Background(), runTraceIDs)

			// 会话级轨迹: 把 RunID 补上, 否则本次运行的 Span 会落进 trace-orphan 桶
			// (tracestore.bucketName("") -> trace-orphan), 而 webapp 的轨迹页只列
			// trace-run-*(见 pkg/feishu/session_trace.go 的包注释, 那儿有完整的因果链)。
			//
			// 只补 RunID/SessionID 两个键, **不覆盖** runTraceIDs 里已有的工单/实例索引
			// —— trace.With 逐字段判空合并, 上面那行已经把它们挂上去了, 这里再 With
			// 一次是叠加而不是替换。
			//
			// store 为 nil (没有 home 目录等) 时跳过: 没有 session id 就没有可辨的桶名,
			// 硬编一个会造出"看起来属于某个会话"的假归属。
			// runID 解析顺序 (契约): --run-id > 内部 run-<sid>-<n> > run-anon-<unixnano>。
			// 最后的匿名号**只在 ndjson 模式发**: 事件行必须有 run_id 可填; text/json
			// 模式保持原行为 (无 store 时 runID 为空 → 不写 run span) —— 无 store 时
			// 硬编一个会造出"看着有归属、其实归属错了"的假记录 (与下方注释同一纪律)。
			runID := strings.TrimSpace(flagRunID)
			switch {
			case runID != "":
				// 调用方显式给的 run 身份; 有 store 时一并挂进 trace ctx (下方统一挂)。
			case store != nil:
				runID = fmt.Sprintf("run-%s-%d", store.SessionID(), runTraceSeq.Add(1))
			case ndjsonMode:
				runID = fmt.Sprintf("run-anon-%d", time.Now().UnixNano())
			}
			if store != nil {
				ctx = trace.With(ctx, trace.IDs{RunID: runID, SessionID: store.SessionID()})
			}

			// run span 的挂点。**位置就是全部要害**: defer 是唯一"无论从哪条 return
			// 退出都会走一遍"的地方, 而本 RunE 里有多条提前 return —— 那些恰恰是最
			// 该被看见的失败运行 (与 pkg/agent/run_span.go 文件头第 22-31 行同源论证)。
			//
			// 此前 run span 只有两个产生方: 团队路径 (pkg/agent/run_span.go, 挂在
			// beginRun 的收尾闭包) 与飞书会话路径 (pkg/feishu/session_trace.go)。CLI 的
			// run 路径**一个都没有** —— 而 webapp 的轨迹页只从第一条 kind:"run" 的 span
			// 派生 name/workflow/status/duration (traces.ts:526 summarizeTrace)。缺了它,
			// 这些运行在页面上就是一行裸哈希 + 一个灰点, 按任何关键字都搜不到。
			// 实测: 234 个 trace-run-* 里 24 个如此, mtime 恰好落在 coder 长跑那一晚。
			//
			// 注意这与"桶名对不上"是**两个**问题: 上面那段已经补了 RunID, 所以文件
			// 正确落在 trace-run-* 桶里、被 glob 收得到 —— 缺的是文件里的内容。
			//
			// errKind 提前到这里声明 (下面原本是 `var final, errKind string`), 是为了让
			// 这个 defer 能排在它前面: 延迟闭包按引用捕获, 但被捕获的变量**声明必须在
			// defer 语句之前**才是合法的。
			start := time.Now()
			var errKind string
			defer func() {
				if eng == nil {
					return
				}
				// 显示名在收尾时现算 —— 回落顺序与 pkg/feishu 的 Session.displayName
				// 一致: 显式标签优先, 没有就用 session id。session id 是**有意义**的
				// 身份而不是占位符, 所以不印 "(未命名)" 之类会掩盖真实取值的东西。
				name := strings.TrimSpace(flagRunLabel)
				if name == "" && store != nil {
					name = store.SessionID()
				}
				status := tracestore.RunStatusOK
				if errKind != "" {
					status = tracestore.RunStatusFailed
				}
				recordRunSpan(eng.TraceStore, runID, name, "", eng.Config.Model, status, errKind, userPrompt, start)
			}()

			// ── NDJSON 运行事件 (deck §8 P2 真实过程与心跳, 契约见 run_events.go) ──
			// emitter 在 runID 确定后发 started (seq=1) 与 session (seq=2), 再起心跳
			// 监督 goroutine —— 契约要求 started/session 排在任何 heartbeat 之前。
			// result 发射收敛到 RunE 唯一出口: 正常路径在末尾显式发 (先停心跳, 保证
			// result 是最后一个事件), 任何提前 return 由下面的 defer 补发 is_error 的
			// result —— 消费方永远能拿到终态。best-of-N 的多次 attempt 共用这一个
			// emitter, result 天然只发最后一次 attempt 的结论。
			// final/sessionID 提前到这里声明, 是为了让这个 defer 能捕获它们
			// (与上面 errKind 提前声明同一纪律)。
			var ev *runEventEmitter
			var final string
			var sessionID string
			if ndjsonMode {
				ev = newRunEventEmitter(os.Stdout, runID, strings.TrimSpace(flagRunLabel))
				if store != nil {
					sessionID = store.SessionID()
					ev.emit("session", map[string]any{"session_id": sessionID})
				}
				ev.startHeartbeat()
				// P1 hook 可见性: 内置 hook 链的执行 trace 桥接成 progress(phase:"hook")
				// 事件。观测者是 per-request 的 (挂 ctx, 不挂引擎 —— 挂引擎会让并发
				// run 串台, 见 engine/hooktrace.go 文件头)。
				ctx = engine.WithHookTraceObserver(ctx, newHookTraceBridge(ev))
				defer func() {
					ev.stopHeartbeat()
					if ev.resultWasSent() {
						return
					}
					kind := errKind
					if retErr != nil && kind == "" {
						kind = "run_error"
					}
					ev.emitResult(attachRunUsage(runResultEventData(final, sessionID, kind), eng))
				}()
			}

			attachBlocks, err := ingestAttachments(flagAttach)
			if err != nil {
				return err
			}
			jsonMode := flagOutputFormat == "json"
			// 方案三 L6a: 任务级 best-of-N——配 --verify 时每次尝试跑全新会话,
			// 首个过验收命令的尝试胜出 (Large Language Monkeys 的 pass@k 幂律,
			// 只作用于"最终可验证产物", 步级不做——13.3.3 L6 纪律)。
			attempts := 1
			if flagVerify != "" && flagBestOf > 1 {
				attempts = flagBestOf
				if attempts > 4 {
					attempts = 4
				}
			}
			// errKind 已提前到上面的 run span 挂点处声明 (deferred 闭包要捕获它)。
			verifyPassed := false
			for attempt := 1; ; attempt++ {
				if attempt > 1 {
					eng, err = buildEngine() // 全新会话, 避免上次轨迹污染本次采样
					if err != nil {
						return err
					}
				}
				wmlInjectExperience(eng, userPrompt) // L7 注入半环 (每次尝试一致)
				streamCh := eng.SubmitStreamBlocks(ctx, userPrompt, attachBlocks)
				// progress 挂钩: ndjson 模式下把工具进度转发成 progress 事件;
				// 非 ndjson 传 nil, consumeStreamEvents 行为与改造前逐字节一致。
				var progressHook func(kind string, data map[string]any)
				if ndjsonMode {
					progressHook = func(kind string, data map[string]any) {
						ev.emit(kind, data)
					}
				}
				// ndjson 与 json 一样走 quiet (不往 stdout 印 token —— stdout 只许 NDJSON 行)。
				var ek string
				final, ek = consumeStreamEvents(streamCh, jsonMode || ndjsonMode, progressHook)
				errKind = ek
				if flagVerify == "" || errKind != "" {
					break
				}
				if verr := wmlVerifyRun(eng.Config.Cwd, flagVerify); verr == nil {
					verifyPassed = true
					break
				} else {
					log.Printf("[best-of] 第 %d/%d 次尝试未过验收: %v", attempt, attempts, verr)
				}
				if attempt >= attempts {
					break
				}
			}
			if flagVerify != "" {
				log.Printf("[best-of] 验收结论: passed=%v (attempts=%d)", verifyPassed, attempts)
			}
			if sessionID == "" && store != nil {
				sessionID = store.SessionID()
			}
			// 第七章缺口修复: CLI 单查询 Dreaming 触发 (此前仅团队收尾/飞书会话触发,
			// 单查询路径零触发)。AfterQuery 自带全部门控 (enable/时间/会话数), 幂等安全。
			if cliDreamer != nil {
				cliDreamer.AfterQuery(ctx)
			}
			// 方案三 L7 蒸馏半环: 会话末把轨迹交独立档位反思器蒸馏经验卡。
			// 默认关 (env CLAUDE_GO_WML_EXPERIENCE=1 开): 蒸馏是一次额外的强模型调用,
			// 不能悄悄加在每个 run 末尾。H3: 反思器别名经 CLAUDE_GO_WML_REFLECTOR 指定,
			// 与主模型同名即拒 (不同源纪律)。
			if eng.Config.WeakModel.Enabled && errKind == "" && wmlExperienceEnabled() {
				if reflAlias := strings.TrimSpace(os.Getenv("CLAUDE_GO_WML_REFLECTOR")); reflAlias != "" {
					if reflClient, err := buildClientFromAlias(reflAlias); err == nil && reflClient.Model != eng.Config.Model {
						transcript := summarizeMessagesForDistill(eng.Messages)
						if cards, err := learners.DistillExperience(ctx, reflClient, transcript, "cli-run:"+sessionID); err == nil {
							jsonCfgL, _, _ := loadRuntimeJSONConfig()
							cwdL, _ := os.Getwd()
							sdInput := ""
							if jsonCfgL != nil {
								sdInput = jsonCfgL.StateDir
							}
							if err := learners.AppendExperienceCards(basedir.ResolveDefault(sdInput, cwdL), cards); err == nil {
								log.Printf("[weakmodel] 经验卡蒸馏入库 %d 条", len(cards))
							}
						} else {
							log.Printf("[weakmodel] 经验蒸馏未入库: %v", err)
						}
					}
				}
			}
			// 装配自报的索引字段在此补全: buildEngine 采集时还不知道会话 ID
			// (SessionStore 是它返回之后才建的), 而报告要能被"按会话反查"。
			// 只补索引, 不动任何装配实质 —— 故 fingerprint 不受影响。
			if cliAssembly != nil {
				cliAssembly.SessionID = sessionID
				cliAssembly.TicketID = runTraceIDs.TicketID
				cliAssembly.InstanceID = runTraceIDs.InstanceID
			}
			if ndjsonMode {
				// 先停心跳再发 result —— result 必须是最后一个事件。
				// final/errKind 与上方 envelope 完全同源 (同一变量、同一 sanitize)。
				// usage 段 (P1) 取**最后一次 attempt** 的引擎 —— best-of-N 重建引擎
				// 后旧引擎的账随旧会话作废, 与 final 的口径一致。
				ev.stopHeartbeat()
				ev.emitResult(attachRunUsage(runResultEventData(final, sessionID, errKind), eng))
				// 契约: ndjson 模式下退出码与 is_error 一致 (is_error=true ⇒ 非零退出)。
				if errKind != "" {
					return fmt.Errorf("run error: %s", errKind)
				}
				return nil
			}
			if jsonMode {
				if eerr := emitRunEnvelope(final, sessionID, errKind, cliAssembly, cliAssemblyReconcile, envelopeUsage(eng)); eerr != nil {
					return eerr
				}
				// 与 ndjson/text 分支契约一致：信封照常交付，但出错（errKind 非空）必须非零退出，
				// 供程序化调用方靠 $? 识别失败（此前提前 return emitRunEnvelope 的 nil 导致退出码恒 0）。
				if errKind != "" {
					return fmt.Errorf("run error: %s", errKind)
				}
				return nil
			}
			if flagEmitSession && store != nil {
				fmt.Printf("\n__CLAUDE_GO_SESSION__=%s\n", sessionID)
			}
			return nil
		},
	}
}

// beginCLISessionTrace 给出**交互式会话**这一轮的 trace 上下文: ctx + 本次运行的
// RunID (拿不到会话 id 时为空)。
//
// 抽成函数而不是留在 chat 的 RunE 里, 是为了让它有一条**能测**的判据 —— 这个修复
// 的失效形态恰恰是无声的: 少一句 trace.With, 整段交互式会话就落回 orphan 桶,
// 没有任何一层会报错, 界面也不报错 (只是那一屏什么都没有)。
//
// RunID 在进程开始时发一次, 不是每轮一次: REPL 的一次进程就是一个会话 (与
// pkg/feishu 的 session 语义对齐)。每轮换一个 RunID 会把一次对话撕成 N 个桶,
// "这次会话里到底发生了什么"就再也拼不回来。
//
// store 为 nil 时**刻意不发号**: 没有会话 id 就没有可辨的桶名, 硬编一个会造出
// "看起来属于某个会话"的假归属 (与 run 路径同一条守卫)。
func beginCLISessionTrace(store *session.SessionStore) (context.Context, string) {
	ctx := trace.With(context.Background(), runTraceIDs)
	if store == nil {
		return ctx, ""
	}
	sid := store.SessionID()
	runID := fmt.Sprintf("run-%s-%d", sid, runTraceSeq.Add(1))
	return trace.With(ctx, trace.IDs{RunID: runID, SessionID: sid}), runID
}

// recordCLISessionRunSpan 写交互式会话的自述 run span。
//
// 与 recordRunSpan 同底座同 attrs 键, 差别只有取名回落顺序的输入 (这里直接收
// store 与原始 label, 因为会话 id 只有 store 知道)。抽出来同样是为了可测。
func recordCLISessionRunSpan(ts *tracestore.Store, runID, label string, store *session.SessionStore,
	model, status, errText string, start time.Time) {
	// 回落顺序与 pkg/feishu 的 Session.displayName 一致: 显式标签优先, 没有就用
	// session id。session id 是**有意义**的身份而不是占位符, 所以不印 "(未命名)"。
	name := strings.TrimSpace(label)
	if name == "" && store != nil {
		name = store.SessionID()
	}
	// objective 传空: 一次 REPL 会话没有单一任务目标, 拿第一轮输入冒充会让
	// "这条 run 干了什么"看起来比实际确定。
	recordRunSpan(ts, runID, name, "", model, status, errText, "", start)
}

// recordRunSpan 写本次 CLI run 的自述 span (KindRun)。
//
// 与 pkg/feishu/session_trace.go 的收尾闭包**同形、同 attrs 键** —— 两条路径的运行
// 在轨迹页上应当长得一样, 不能一条有名字一条只有哈希。差异只有一处且是刻意的:
// 那边 InputRef 传空串 (会话路径的 objective 在别处), 这里传真正的 userPrompt。
//
// fail-open 且零分配退出: store 未装配 (裸调/测试/没有 home 目录) 时直接返回, 与
// pkg/agent/run_span.go:50「无 trace 的执行不产 run span, 免得写出挂不上任何桶的
// 孤儿」同一守卫。runID 为空同理 —— 空 TraceID 会被 tracestore 归进 trace-orphan。
func recordRunSpan(ts *tracestore.Store, runID, name, agent, model, status, errText, objective string, start time.Time) {
	if ts == nil || runID == "" {
		return
	}
	attrs := map[string]any{
		// workflow 取 session: 如实描述"这条运行走的是 CLI 会话路径, 不属于任何团队
		// 工作流"。留空会让它落进页面的「(未知工作流)」桶, 与"真的没归因"混在一起。
		"workflow": tracestore.SessionWorkflowLabel,
		"status":   status, // "completed" | "failed" —— 页面的 StatusDot 按这两个字面量判色
		"team":     name,   // 页面按 team 分组, 与 workflow 是两个维度
	}
	// agent 身份独立于显示名: 调用方可以用 --run-label 起一个任务名 (如 coder:<任务>),
	// 此时从 name 推不出 agent。页面「按 Agent」维度优先读这个键, 读不到才回落
	// `agent:<名>` 标签 (兼容历史数据)。空串不写键 —— 与 model 同一纪律。
	if agent != "" {
		attrs["agent"] = agent
	}
	// model 为空时不写这个键而不是写空串: 空串与"模型就是空"在读数上不可分
	// (同 session_trace.go:114)。
	if model != "" {
		attrs["model"] = model
	}
	if errText != "" {
		// 与 pkg/feishu/session_trace.go 的 truncateResult(errText, 500) 输出逐字节相同
		// (那边就是 textutil.Truncate 的本地包装), 只是这里直接用底座的那个,
		// 免得 cmd 包再抄一份同义函数。
		attrs["error"] = textutil.Truncate(errText, 500, "...")
	}
	ts.Write(tracestore.Span{
		TraceID: runID,
		SpanID:  internal_hook.GenerateUUID(),
		Kind:    tracestore.KindRun,
		Name:    name,
		// 刻意不设 ParentID: run 是这棵树的根 (与 run_span.go:88 同一处理)。
		InputRef:  ts.MakeRef(objective),
		OutputRef: ts.MakeRef(errText),
		Attrs:     attrs,
		TS:        start.UnixMilli(),
		DurMS:     time.Since(start).Milliseconds(),
	})
}

// wmlInjectExperience L7 注入半环: 弱模型模式下按任务文本检索经验卡注入 system prompt。
// 检索是确定性关键词重合 (learners.RetrieveExperience), 不多花一次模型调用。
func wmlInjectExperience(eng *engine.QueryEngine, userPrompt string) {
	// DisableMemoryInject (--no-inject): 经验卡注入也是召回注入的一种 —— 对照组
	// 要禁就禁全套, 留一半的对照组比没有对照组更糟 (差异归因会算错对象)。
	if eng == nil || eng.Config.DisableMemoryInject || !eng.Config.WeakModel.Enabled {
		return
	}
	jsonCfgL, _, _ := loadRuntimeJSONConfig()
	cwdL, _ := os.Getwd()
	sdInput := ""
	if jsonCfgL != nil {
		sdInput = jsonCfgL.StateDir
	}
	expStateDir := basedir.ResolveDefault(sdInput, cwdL)
	cards, _ := learners.LoadExperienceCards(expStateDir)
	if len(cards) == 0 {
		return
	}
	top := learners.RetrieveExperience(cards, userPrompt, 3)
	if hints := learners.FormatExperienceHints(top); hints != "" {
		eng.PromptMgr.ExperienceHints = hints
		log.Printf("[weakmodel] 注入经验卡 %d 条 (库共 %d 条)", len(top), len(cards))
	}
}

// wmlVerifyRun L6a 验收命令执行器: cwd 下 sh -c, 3 分钟超时, 零退出码即过。
func wmlVerifyRun(cwd, cmd string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	c.Dir = cwd
	out, err := c.CombinedOutput()
	if err != nil {
		tail := strings.TrimSpace(string(out))
		if len(tail) > 300 {
			tail = tail[:300] + "…"
		}
		return fmt.Errorf("%v: %s", err, tail)
	}
	return nil
}

// wmlExperienceEnabled L7 蒸馏开关 (默认关: 会话末多一次强模型调用必须是显式选择)。
func wmlExperienceEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CLAUDE_GO_WML_EXPERIENCE"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// summarizeMessagesForDistill 把会话消息渲染成蒸馏用摘要 (尾部 20 条, 各截 300 字符)。
func summarizeMessagesForDistill(msgs []types.Message) string {
	var b strings.Builder
	start := 0
	if len(msgs) > 20 {
		start = len(msgs) - 20
	}
	for _, m := range msgs[start:] {
		for _, blk := range m.Content {
			var text string
			switch blk.Type {
			case types.ContentBlockText:
				text = blk.Text
			case types.ContentBlockToolUse:
				text = "调用工具 " + blk.Name + " " + string(blk.Input)
			case types.ContentBlockToolResult:
				text = "工具结果: " + blk.Content
			}
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			if len(text) > 300 {
				text = text[:300] + "…"
			}
			b.WriteString(string(m.Type) + ": " + text + "\n")
		}
	}
	return b.String()
}

// runEnvelope is the --output-format json result: a single parseable object
// carrying the final answer, session id, and error classification, so callers
// no longer scrape free-form stdout (design/09 §8 structured IO contract).
type runEnvelope struct {
	Final     string `json:"final"`
	SessionID string `json:"session_id,omitempty"`
	IsError   bool   `json:"is_error"`
	ErrorKind string `json:"error_kind,omitempty"`
	// ErrorMessage 给出错误原因摘要；失败时 final 置空、原过程文本移入 partial_final，
	// 避免程序化调用方把 "I'll start by..." 这类中间话术当成最终交付结果。
	ErrorMessage string `json:"error_message,omitempty"`
	PartialFinal string `json:"partial_final,omitempty"`
	// Assembly 是本次运行的装配自报 (方案 20.6.4 D0.7)。
	//
	// 随 envelope 一起出而不是单独落一个文件: 平台已经在按 envelope 判定结果, 多一个
	// 文件就多一次"忘了取/取错版本"的机会; 而自我报告的**及时性**正是它的全部价值 ——
	// 它在这一份响应里, 就绝不会与这次运行错位。
	//
	// 指针 + omitempty: 采集失败 (引擎未构造等) 时整段缺席, 而不是给一个空对象假装
	// "装配为空" —— 后者在对账侧会读成"声明了但一项没装上", 把采集失败误报成装配失败。
	Assembly *assembly.Report `json:"assembly,omitempty"`

	// AssemblyReconcile 是**声明**与上面那份自报的对账差异 (方案 20.6.4 D0.7)。
	//
	// 与 Assembly 并排出、且用独立字段而不是塞进 Report 里: 自报是"实际装成了什么"
	// (可观测事实), 对账差异是"两者之差" (结论)。混成一个对象, 消费方就没法只信
	// 事实而不接受结论 —— 而事实与结论的可信度并不相同。差异为空数组与整段缺席也
	// 是两回事: 前者是"对过账, 一致", 后者是"没对账", 面板上必须分得开。
	//
	// 注意本字段是**本进程自比**: 声明来自本进程读到的配置, 实际来自本进程的引擎。
	// 平台手里那份岗位模板是另一份声明, 它要在平台侧拿同一份报告再对一次 ——
	// 两处都报, 才能分出"下发丢了"与"下发到了但没装配上"。
	AssemblyReconcile *assembly.ReconcileResult `json:"assembly_reconcile,omitempty"`

	// Usage 是本次 run 的 LLM 用量聚合 (同 ndjson result 的 usage 段)。
	//
	// 为什么 json 信封也要给: --final-only 的调用方 (webapp 规划审核/审查) 只读
	// 信封, 拿不到 ndjson 的 result 事件。输出被 max_tokens 砍断时上游不报错,
	// 信封里只剩一段写到一半的 final —— 调用方只能猜"模型没写完"还是"预算不够"。
	// 有 truncated_calls/stop_reasons, 才能把"输出被截断"作为事实写进错误与告警。
	Usage map[string]any `json:"usage,omitempty"`
}

// emitRunEnvelope 把一次 run 的结果以单行 JSON 信封写到 stdout (供程序化调用方解析)。
//
// errKind 非空即 IsError 为真 —— 错误种类与"是否失败"共用同一个来源, 避免出现
// isError=false 但 errorKind 有值这种自相矛盾的信封。
func emitRunEnvelope(final, sessionID, errKind string, report *assembly.Report, reconcile *assembly.ReconcileResult, usage map[string]any, errDetail ...string) error {
	env := runEnvelope{
		Final:             final,
		SessionID:         sessionID,
		IsError:           errKind != "",
		ErrorKind:         errKind,
		Assembly:          report,
		AssemblyReconcile: reconcile,
		Usage:             usage,
	}
	if errKind != "" {
		msg := errKind
		if len(errDetail) > 0 && strings.TrimSpace(errDetail[0]) != "" {
			msg = strings.TrimSpace(errDetail[0])
		}
		env.ErrorMessage = msg
		if final != "" {
			env.PartialFinal = final
		}
		env.Final = ""
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// envelopeUsage 取本次 run 的用量段交给 json 信封; 无数据时返回 nil (字段省略),
// 不构造全零段冒充"没有花费"。
func envelopeUsage(eng *engine.QueryEngine) map[string]any {
	if eng == nil {
		return nil
	}
	data := attachRunUsage(map[string]any{}, eng)
	usage, _ := data["usage"].(map[string]any)
	return usage
}

// ingestAttachments 把 --attach 指定的媒体文件转换为内容块 (多模态输入)。
func ingestAttachments(paths []string) ([]types.ContentBlock, error) {
	var blocks []types.ContentBlock
	for _, p := range paths {
		bs, err := media.IngestFile(p)
		if err != nil {
			return nil, fmt.Errorf("处理附件 %s 失败: %w", p, err)
		}
		blocks = append(blocks, bs...)
	}
	return blocks, nil
}

// feishuCmd 飞书长连接后台守护模式。
// 通过 WebSocket 与飞书服务器建立持久连接，
// 接收消息事件，桥接到 QueryEngine 处理，回复结果。
//
// 支持两种配置方式:
//  1. CLI 参数: claude-go feishu --app-id=xxx --app-secret=xxx
//  2. JSON 配置: claude-go feishu --config=claude-go.json
//
// JSON 配置文件会先加载，CLI 参数会覆盖 JSON 中的值。
// 环境变量优先级最低: FEISHU_APP_ID, FEISHU_APP_SECRET, FEISHU_DOMAIN
func feishuCmd() *cobra.Command {
	var (
		appID          string
		appSecret      string
		domain         string
		sessionTimeout int
		maxSessions    int
		mentionOnly    bool
		cwd            string
		configPath     string
		httpPort       int // serve 模式的 HTTP 端口 (覆盖 wiki.apiPort); 支持 --addr host:port 形式
		addr           string
		dispatchMode   string // "" | "queue" (分布式控制面: 挂 cluster 任务队列端点)
		// placementPrefer 阶段执行的放置偏好 (design/01 §4.9 Placement.Prefer):
		// "local"(默认, 行为不变) | "any" | "remote:<worker 名>"。
		placementPrefer string
		// cwd 三档位 (design/02 §3.3): 全部默认关 —— 不声明档位时行为与改造前一字不变。
		workspaceMode   string
		workspaceVolume string
		gitRemote       string
		gitBranch       string
		gitBaseRef      string
		gitMaxFileMB    int
	)

	cmd := &cobra.Command{
		Use:     "feishu",
		Aliases: []string{"serve"},
		Short:   "飞书长连接后台守护模式 (WebSocket); 以 serve 调用时为 headless 全栈模式(不连飞书)",
		Long: `启动飞书机器人守护进程，通过 WebSocket 长连接接收飞书消息。
每个对话(chat_id)维护独立的 AI 会话，支持多轮对话、工具执行、MCP 调用等完整能力。

需要在飞书开发者后台创建企业自建应用，获取 App ID 和 App Secret。
应用需要订阅 im.message.receive_v1 事件，并开启长连接模式。

配置优先级（后者覆盖前者）: 环境变量 < JSON 配置文件 < 本命令标志与全局标志。
AI Key 可来自 --api-key、ANTHROPIC_API_KEY / DASHSCOPE_API_KEY，或 JSON 中 ai.apiKey。

飞书专用参数:
  --config          JSON 配置文件路径，可包含 feishu、ai、mcpServers、hooks、permissionMode 等
  --app-id          飞书应用 App ID；未填时使用 FEISHU_APP_ID
  --app-secret      飞书应用 App Secret；未填时使用 FEISHU_APP_SECRET
  --domain          飞书域名: feishu (国内，默认) 或 lark (国际)；可用 FEISHU_DOMAIN
  --session-timeout 单会话空闲超时，单位分钟 (默认 30)
  --max-sessions    最大并发会话数 (默认 100)
  --mention-only    群聊是否仅响应 @机器人 (默认 true)
  --cwd             工作目录，影响工具与 CLAUDE.md 加载 (默认当前目录)

与根命令相同的全局参数在显式传入时会覆盖 JSON 中的 ai.* 等对应项，例如:
  --model、--api-key、--base-url、--max-tokens、--max-turns、
  --permission-mode、--system-prompt、--debug、--mcp-config

推荐用法示例:
  claude-go feishu --config=claude-go.json
  claude-go feishu --app-id=cli_xxx --app-secret=xxx --api-key=sk-xxx
  FEISHU_APP_ID=cli_xxx FEISHU_APP_SECRET=xxx ANTHROPIC_API_KEY=sk-xxx claude-go feishu

JSON 配置文件示例:
  {
    "feishu": { "appId": "cli_xxx", "appSecret": "xxx" },
    "ai": { "model": "qwen3.5-plus", "apiKey": "sk-xxx", "baseUrl": "https://..." },
    "mcpServers": {
      "my-server": { "command": "npx", "args": ["-y", "some-mcp-server"] }
    },
    "hooks": [{ "event": "PreToolUse", "command": "echo pre" }],
    "permissionMode": "bypass"
  }`,
		Example: `  # 使用配置文件 (推荐)
  claude-go feishu --config=claude-go.json

  # 使用命令行参数（需同时提供 AI Key）
  claude-go feishu --app-id=cli_xxx --app-secret=xxx --api-key=sk-xxx

  # 环境变量
  FEISHU_APP_ID=cli_xxx FEISHU_APP_SECRET=xxx ANTHROPIC_API_KEY=sk-xxx claude-go feishu

  # 国际版 Lark + 自定义工作目录
  claude-go feishu --config=claude-go.json --domain=lark --cwd=/path/to/project`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// 1. 构建默认配置
			config := feishu.DefaultBotConfig()
			if configPath == "" {
				configPath = flagConfig
			}

			// 2. 加载 JSON 配置 (优先级低于 CLI 参数)
			jsonCfg, err := feishu.LoadJSONConfig(configPath)
			if err != nil {
				return fmt.Errorf("加载配置文件失败: %w", err)
			}
			if jsonCfg != nil {
				jsonCfg.ApplyToBot(config)
				// JSON config 中的 mcpServers 和 hooks
				if len(jsonCfg.MCPServers) > 0 {
					config.MCPServers = jsonCfg.MCPServers
				}
				if len(jsonCfg.Hooks) > 0 {
					config.Hooks = jsonCfg.Hooks
				}
				if configPath != "" {
					fmt.Printf("[飞书Bot] 已加载配置文件: %s\n", configPath)
				}
			}

			// 3. CLI 参数覆盖 JSON 配置
			if appID == "" {
				appID = os.Getenv("FEISHU_APP_ID")
			}
			if appSecret == "" {
				appSecret = os.Getenv("FEISHU_APP_SECRET")
			}
			if domain == "" {
				if d := os.Getenv("FEISHU_DOMAIN"); d != "" {
					domain = d
				}
			}
			if appID != "" {
				config.AppID = appID
			}
			if appSecret != "" {
				config.AppSecret = appSecret
			}
			if domain != "" && domain != "feishu" {
				config.Domain = domain
			}

			// serve 别名 = headless 全栈模式 (design/02 §四 单体部署形态):
			// :18080 wiki+dashboard+teams+cron+sync 全量, 不连飞书 WS, 无需飞书凭证。
			if cmd.CalledAs() == "serve" {
				config.Headless = true
			}

			// --addr host:port / --http-port: 覆盖 wiki.apiPort (serve 模式 HTTP 端口)。
			// 默认 18080 (K8s 单体/分布式部署经此暴露服务)。
			if addr != "" {
				if _, portStr, err := net.SplitHostPort(addr); err == nil {
					if p, perr := strconv.Atoi(portStr); perr == nil {
						httpPort = p
					}
				}
			}
			if config.Headless {
				if httpPort == 0 && config.Wiki.APIPort == 0 {
					httpPort = 18080 // headless 默认端口
				}
				if httpPort > 0 {
					config.Wiki.APIPort = httpPort
					config.Wiki.Enabled = true
				}
			} else if httpPort > 0 {
				config.Wiki.APIPort = httpPort
			}
			if !config.Headless && (config.AppID == "" || config.AppSecret == "") {
				return fmt.Errorf("需要飞书应用凭证: 使用 --app-id/--app-secret 或 --config 或设置 FEISHU_APP_ID/FEISHU_APP_SECRET (headless 部署请用 serve 子命令)")
			}

			apiKey := getAPIKey()
			baseURL := flagBaseURL
			modelAlias := flagModel

			// 如果 JSON 配置中已有 providers，优先使用
			// 否则从 CLI 参数/环境变量构建合成 provider
			if len(config.Providers) == 0 {
				if apiKey == "" && config.Headless {
					// headless HTTP-only 部署 (design/02 §四): 无 LLM 凭证时合成占位 provider,
					// 让 :18080 wiki/dashboard/teams 全栈仍可启动 (LLM 调用会失败但 HTTP 端点可用)。
					// 真实 LLM E2E 经 --config 或环境变量提供真凭证。
					config.Providers = map[string]feishu.ProviderConfig{
						"placeholder": {
							Name: "placeholder", BaseURL: "http://127.0.0.1:1", APIKey: "placeholder",
							Models: map[string]feishu.ProviderModelConfig{"placeholder:noop": {}},
						},
					}
					config.ModelAlias = "placeholder:noop"
					log.Printf("[serve] 未配置 LLM 凭证, 使用占位 provider (HTTP 栈可用, LLM 调用不可用)")
				} else if apiKey == "" {
					return fmt.Errorf("需要 AI API Key: 设置 ANTHROPIC_API_KEY 环境变量、--api-key 参数，或在配置文件中设置 providers")
				} else {
					if baseURL == "" {
						baseURL = "https://coding.dashscope.aliyuncs.com/apps/anthropic/v1"
					}
					// 推断 provider 名称
					providerName := "compatible"
					lb := strings.ToLower(baseURL)
					switch {
					case strings.Contains(lb, "dashscope") || strings.Contains(lb, "aliyuncs.com"):
						providerName = "dashscope"
					case strings.Contains(lb, "anthropic.com"):
						providerName = "anthropic"
					case strings.Contains(lb, "openai.com"):
						providerName = "openai"
					}
					// 构建合成 provider
					config.Providers = map[string]feishu.ProviderConfig{
						providerName: {
							Name:    providerName,
							BaseURL: baseURL,
							APIKey:  apiKey,
							Models: map[string]feishu.ProviderModelConfig{
								providerName + ":" + modelAlias: {},
							},
						},
					}
					config.ModelAlias = providerName + ":" + modelAlias
				}
			} else {
				// 有 providers 配置时，若 CLI 指定了 model，覆盖 ModelAlias
				if cmd.Flags().Changed("model") {
					config.ModelAlias = flagModel
				}
			}

			// --cwd 显式给了就**覆盖**配置文件, 与该 flag 的帮助文本("优先级最高,
			// 覆盖配置文件 cwd")一致 —— 改造前是 `if config.Cwd == ""` 才用它, 即配置
			// 文件反过来盖住了命令行。
			//
			// 这不是洁癖: 分布式部署里 distributed.yaml 给控制面传 `--cwd /workspace`
			// (共享 PVC 挂载点), 而 ConfigMap 里通常也写了 cwd。旧优先级下那个 flag 是
			// **空操作**, 团队 cwd 落回配置里的值 ⇒ 任务声明 /workspace 而 worker 声明
			// 配置里的路径, pvc 档的 checkWorkspace 必拒 —— **pvc 档在这类部署下全线
			// 不通**, 且报错说的是"工作区不一致"而不是"你的 --cwd 没生效"。
			// worker 二进制里本来就是 flag 覆盖 config, 只有控制面反着。
			if cwd != "" {
				config.Cwd = cwd
			}
			if config.Cwd == "" {
				config.Cwd, _ = os.Getwd()
			}

			// EDG 审计落盘跟随 stateDir: 容器里 HOME 常是 /tmp, 只靠 HOME 会把
			// 凭据写进临时层, 宿主机上的观测面永远读不到。只设置审计路径,
			// 不动 CLAUDE_GO_STATE_DIR —— 后者还影响任务库等其它数据。
			if os.Getenv("CLAUDE_GO_EDG_AUDIT") == "" {
				sd := basedir.ResolveDefault(config.StateDir, config.Cwd)
				_ = os.Setenv("CLAUDE_GO_EDG_AUDIT", filepath.Join(sd, "edg", "audit.jsonl"))
			}

			// CLI 参数覆盖
			if cmd.Flags().Changed("system-prompt") {
				config.SystemPrompt = flagSystemPrompt
			}
			if cmd.Flags().Changed("debug") {
				config.Debug = flagDebug
			}
			if cmd.Flags().Changed("permission-mode") {
				config.PermissionMode = flagPermission
			}
			if cmd.Flags().Changed("mention-only") {
				config.MentionOnly = mentionOnly
			}
			if cmd.Flags().Changed("mcp-config") {
				config.MCPConfigPath = flagMCPConfig
			}
			if sessionTimeout > 0 && cmd.Flags().Changed("session-timeout") {
				config.SessionTimeout = time.Duration(sessionTimeout) * time.Minute
			}
			if maxSessions > 0 && cmd.Flags().Changed("max-sessions") {
				config.MaxSessions = maxSessions
			}

			// 统一 HTTP 服务: 把 dashboard 挂到 wiki API 同一端口,
			// 避免飞书 bot 运行期间还要单独开 dashboard 进程。
			// 前提: 配置了 Wiki.APIPort。
			// dashTeamAction 延迟绑定: 闭包捕获 botRef，在 HTTP 启动时 bot 已初始化。
			var botRef *feishu.Bot
			var dashCfgRef *dashboard.Config
			var taskSvc *agent.FileQueueTaskService
			// syncBridge 非 nil = sync 的执行体已交 TaskService (design/02 §3.5)。
			var syncBridge *synctask.Bridge
			// 远程 Agent 运行时 (design/02 §3.3): 仅 --dispatch-mode queue 下装配。
			// 见下方 dispatchMode 分支 (挂端点) 与 NewBot 之后的接线 (换执行工厂)。
			var workerBroker *worker.Broker
			var runtimeReg agent.RuntimeRegistry
			// clusterRegRef 分布式控制面 worker 注册表 (13.7.9 池观测注入用):
			// 仅 --dispatch-mode queue 下赋值; dashboard 池聚合经它只读 Alive()。
			var clusterRegRef *cluster.Registry
			// cwd 档位策略 (design/02 §3.3): Broker 与执行工厂必须用**同一份**,
			// 否则会出现"工厂声明了工作区但 Broker 不下发档位"这类半通电状态。
			var wsPolicy *worker.WorkspacePolicy
			if m, mErr := worker.ParseWorkspaceMode(workspaceMode); mErr != nil {
				return mErr
			} else if m != worker.WorkspaceModeUnset {
				wsPolicy = &worker.WorkspacePolicy{
					Mode: m, Volume: workspaceVolume,
					GitRemote: gitRemote, GitBranch: gitBranch, GitBaseRef: gitBaseRef,
					GitMaxFileBytes: int64(gitMaxFileMB) << 20,
				}
				// 策略不自洽在启动时就报错 (缺卷名/缺 remote 会让所有任务永远 pending)。
				if vErr := wsPolicy.Validate(); vErr != nil {
					return vErr
				}
				if dispatchMode != "queue" {
					return fmt.Errorf("--workspace-mode 需要 --dispatch-mode queue (档位只影响远程执行)")
				}
			}

			if config.Wiki.APIPort > 0 {
				// 与 bot 使用相同的 stateDir 解析逻辑，确保 dashboard 读写 metrics 路径一致。
				stateDir := basedir.ResolveDefault(config.StateDir, config.Cwd)
				dashCfg := dashboard.Config{
					StateDir: stateDir,
					TeamAction: func(action, teamName string, payload map[string]interface{}) error {
						if botRef == nil {
							return fmt.Errorf("bot 尚未初始化")
						}
						return botRef.DashboardTeamAction(action, teamName, payload)
					},
					LLMComplete: func(ctx context.Context, sys, user string) (string, error) {
						if botRef == nil {
							return "", fmt.Errorf("bot 尚未初始化")
						}
						return botRef.DashboardLLMComplete(ctx, sys, user)
					},
					MCPServers: func() interface{} {
						if botRef == nil {
							return []interface{}{}
						}
						return botRef.DashboardMCPServers()
					},
					ReloadSkills: func() {
						if botRef != nil {
							botRef.DashboardReloadSkills()
						}
					},
					// 与 ReloadSkills 同形, 但刷的是**另一份**索引 —— 见
					// Bot.DashboardReloadAssets 的注释: 资产索引有两处持有者,
					// 漏一处会让"新建的 agent"只在一个入口上可见。
					ReloadAgents: func() {
						if botRef != nil {
							botRef.DashboardReloadAssets()
						}
					},
				}
				dashCfgRef = &dashCfg

				// 分布式控制面 (design/02 §3.2): --dispatch-mode queue 时挂 cluster 端点,
				// 暴露任务队列 + worker 注册表, 供 worker 拉取执行。
				if dispatchMode == "queue" {
					stateDir := basedir.ResolveDefault(config.StateDir, config.Cwd)
					ss := storedual.OpenForStateDir(filepath.Join(stateDir, "statestore"), os.Getenv) // 双写: 文件+agentDB, 读源 CLAUDE_GO_STATESTORE_READ
					clusterQueue := cluster.NewQueue(ss, 5*time.Minute)
					clusterReg := cluster.NewRegistry(ss, 90*time.Second)
					// Broker 把队列包成 AgentRuntime 的远程实现 (design/02 §3.3):
					// 没有它, 队列只是"能入队但没人派活、执行体是桩"的空管道。
					brk, brkErr := worker.NewBroker(worker.BrokerOptions{
						Queue: clusterQueue, Registry: clusterReg,
						Workspace: wsPolicy,
						Logf:      func(f string, a ...any) { log.Printf(f, a...) },
					})
					if brkErr != nil {
						return fmt.Errorf("装配远程 runtime 失败: %w", brkErr)
					}
					workerBroker = brk
					runtimeReg = agent.NewRuntimeRegistry()
					clusterRegRef = clusterReg
					config.Wiki.APIExtensions = append(config.Wiki.APIExtensions,
						func(mux *http.ServeMux) {
							cluster.Mount(mux, clusterQueue, clusterReg)
							brk.Mount(mux) // /cluster/node-events: worker 的事件回传
							fmt.Printf("[Cluster] 分布式控制面已挂载 (/cluster/*), 任务队列就绪\n")
						})
				}

				// 动作队列消费方 (design/01 §4.12)。改造前 :7777 的动作队列有两处写入
				// (dashboard 的 extra_handlers / v13_handlers) 而**全仓没有消费方** ——
				// "等待 claude-go 主进程消费"那句提示是假承诺, 写进去的动作烂在盘上。
				// 这里就是那个缺失的主进程消费方: 没有它, ConsumeActions 只是建成未通电。
				//
				// Runner 与 ActionExecutor 都走惰性取 botRef, 与 TeamAction/CronController
				// 同一模式 —— 本段在 NewBot 内经 APIExtensions 执行, 早于 `botRef = bot`。
				// Runner 此刻只能留空 (bot 尚未构造), NewBot 返回后经 SetRunner 注入;
				// 在此之前若已有动作被消费, 任务会诚实地停在 pending 而不假装 running。
				taskSvc = agent.NewFileQueueTaskService(agent.TaskServiceOptions{
					Store:      storedual.OpenForStateDir(filepath.Join(stateDir, "statestore"), os.Getenv), // 双写: 文件+agentDB, 读源 CLAUDE_GO_STATESTORE_READ
					ActionsDir: filepath.Join(stateDir, ".dashboard", "actions"),
					ActionExecutor: agent.TeamActionExecutor(func(action, target string, payload map[string]any) error {
						if botRef == nil {
							return fmt.Errorf("bot 尚未初始化")
						}
						return botRef.DashboardTeamAction(action, target, payload)
					}),
				})
				dashboard.SetActionSink(taskSvc)

				// sync (IMA/WeRead) 的执行体交 TaskService (design/02 §3.5 通道表)。
				//
				// 只在真配了知识库时接线: KnowledgeRepo 为空时 registerSyncJobs 本就
				// 直接 return, 端点也没有可写的目标 —— 接了只会让 /sync/* 从 503
				// 变成"能提交但注定失败", 那是把没配置伪装成配置错误。
				//
				// 必须在 NewBot **之前**塞进 config: wikiAPI 在 NewBot 内构造并立即
				// Start, 之后再注入会留一个"已在听但执行体还是老路"的静默窗口。
				if config.Sync.KnowledgeRepo != "" {
					syncBridge = synctask.New(synctask.Options{Tasks: taskSvc, Config: config.Sync})
					config.Wiki.SyncTaskSubmitter = syncBridge
				}

				config.Wiki.APIExtensions = append(config.Wiki.APIExtensions,
					// 会话 HTTP 面 (/api/sessions/*): 建会话 / 发消息 / 轮询回复。
					//
					// 挂在这**同一个 mux** 上而不是自开端口: 鉴权是 httpauth.Middleware
					// 在 wiki API 的 Start 里对整条 mux 统一施加的 (pkg/wiki/api.go:126),
					// 自开 listener 会绕开它 —— dashboard 与 cluster 两组路由历史上就是这么
					// 漏掉的 (api.go 的 Start 注释里记着这件事)。
					//
					// botRef 惰性取: 本闭包在 NewBot 内经 APIExtensions 执行, 早于
					// `botRef = bot`。此刻取一个已构造好的值会拿到 nil 并让装配崩掉。
					func(mux *http.ServeMux) {
						sessionapi.Mount(mux, func() sessionapi.Host {
							if botRef == nil {
								return nil
							}
							sm := botRef.Sessions()
							if sm == nil {
								return nil
							}
							return sm.SessionHost()
						})
						fmt.Printf("[Sessions] 已挂载 /api/sessions 到 wiki API 端口 %d\n",
							config.Wiki.APIPort)
					},
					// Goal v1 core RPC: stateless prepare-eval / decide for the webapp local RC bridge.
					func(mux *http.ServeMux) {
						inner := http.NewServeMux()
						goal.RegisterCoreRPC(inner, goalRuntimeConfig)
						apps := make([]httpauth.AppEntry, 0, len(config.Wiki.APIApps))
						for _, a := range config.Wiki.APIApps {
							apps = append(apps, httpauth.AppEntry{App: a.App, Token: a.Token})
						}
						protected := httpauth.Middleware(httpauth.Config{
							Secret:          config.Wiki.APISecret,
							Apps:            apps,
							ProtectPrefixes: []string{"/internal/goal/"},
						})(inner)
						mux.Handle("/internal/goal/", protected)
						fmt.Printf("[Goal] 已挂载 /internal/goal/v1/{prepare-eval,decide} (httpauth protected)\n")
					},
					// Super Bot 决策台 (/api/bot/*, /api/desk/*): 自带 HMAC 鉴权与 MountLazy 失败可重试缓存，
					// 此处只追加闭包；botRef 在闭包执行期早于赋值，故在 initFn 内请求/预热时才惰性解析。
					func(mux *http.ServeMux) {
						if os.Getenv("BOT_DESK_ENABLED") == "0" {
							fmt.Println("[BotDesk] 跳过挂载：BOT_DESK_ENABLED=0")
							return
						}
						if len(os.Getenv("BOT_HMAC_SECRET")) < 32 {
							fmt.Println("[BotDesk] 跳过挂载：需配置 BOT_HMAC_SECRET(≥32B)")
							return
						}
						botDBPath := os.Getenv("BOT_DB_PATH")
						if botDBPath == "" {
							botDBPath = filepath.Join(stateDir, "bot.db")
						}
						// getBotStack 惰性单例构建 bot store/runtime/http handler：botapi.MountLazy 与统一调度内核
						// 共用同一份实例（同一 bot.db 连接、同一 botruntime.Runtime），失败不缓存以便下次重试。
						type botStack struct {
							handler http.Handler
							rt      *botruntime.Runtime
							srv     *botapi.Server
						}
						var (
							botStackMu sync.Mutex
							botStackV  *botStack
						)
						getBotStack := func() (*botStack, error) {
							botStackMu.Lock()
							defer botStackMu.Unlock()
							if botStackV != nil {
								return botStackV, nil
							}
							if botRef == nil {
								return nil, fmt.Errorf("bot 尚未初始化")
							}
							sm := botRef.Sessions()
							if sm == nil {
								return nil, fmt.Errorf("session manager 尚未初始化")
							}
							host := sm.SessionHost()
							if host == nil {
								return nil, fmt.Errorf("session host 尚未就绪")
							}
							exec, err := sessionapi.NewLocalExecutor(host)
							if err != nil || exec == nil {
								return nil, fmt.Errorf("创建 session executor 失败: %v", err)
							}
							st, err := botstore.Open(botDBPath)
							if err != nil {
								return nil, fmt.Errorf("打开 bot.db 失败: %w", err)
							}
							envInt := func(key string, def int) int {
								if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
									return v
								}
								return def
							}
							modelAlias := os.Getenv("BOT_DEFAULT_MODEL")
							if modelAlias == "" {
								modelAlias = botcontract.DefaultModelAlias
							}
							workerCwd := config.Cwd
							if workerCwd == "" {
								workerCwd = stateDir
							}
							// 同事 bot 默认改走 webapp Remote Control 会话（claude-cli，轮数上限按 MaxTurns / 默认预算执行）；
							// BOT_COLLEAGUE_EXECUTOR=local 可回退本地执行器。头狼仍使用上面的本地 exec。
							var workerExec sessionapi.SessionExecutor
							colleagueMode := strings.ToLower(strings.TrimSpace(os.Getenv("BOT_COLLEAGUE_EXECUTOR")))
							if colleagueMode == "" {
								colleagueMode = "rc"
							}
							if colleagueMode != "local" {
								wsTok := strings.TrimSpace(os.Getenv("CLAUDE_AGENT_WEBAPP_TOKEN"))
								if wsTok == "" {
									wsTok = strings.TrimSpace(os.Getenv("CLAUDE_AGENT_SERVICE_TOKEN"))
								}
								if wsTok != "" {
									workerExec = sessionapi.NewWebappExecutor()
								} else {
									fmt.Println("[BotDesk] 警告：未配置 CLAUDE_AGENT_WEBAPP_TOKEN/CLAUDE_AGENT_SERVICE_TOKEN，同事 bot 回退本地 bot_sess_ 执行器")
								}
							}
							envDur := func(key string, def time.Duration) time.Duration {
								v := strings.TrimSpace(os.Getenv(key))
								if v == "" {
									return def
								}
								if d, err := time.ParseDuration(v); err == nil && d >= 0 {
									return d
								}
								if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
									return time.Duration(n) * time.Millisecond
								}
								return def
							}
							rt, err := botruntime.New(st, exec, botruntime.Config{
								MaxConcurrentRuns:            envInt("BOT_MAX_CONCURRENT_RUNS", 2),
								MaxTurnSlots:                 envInt("BOT_MAX_TURN_SLOTS", 2),
								ModelAlias:                   modelAlias,
								Cwd:                          workerCwd,
								WorkerExecutor:               workerExec,
								PermissionMode:               os.Getenv("BOT_PERMISSION_MODE"),
								ColleagueExecutionTrack:      os.Getenv("BOT_COLLEAGUE_EXECUTION_TRACK"),
								BunnyMaxConcurrentPerSession: envInt("BOT_BUNNY_MAX_INFLIGHT_PER_SESSION", 6),
								RcSlotWaitTimeout:            envDur("BOT_RC_SLOT_WAIT_TIMEOUT", 30*time.Minute),
								// 默认 0 = 不限制同事 RC 回合时长；需要兜底时配置如 BOT_RC_TURN_TIMEOUT=2h
								RcTurnTimeout: envDur("BOT_RC_TURN_TIMEOUT", 0),
								// Super Bot 附件能力门控与 webapp 共用同一份网关模型配置解析器（vision/pdf/video 标注）。
								ModelResolver: botRef.AgentModelResolver(),
							})
							if err != nil {
								_ = st.Close()
								return nil, err
							}
							rt.Start(context.Background())

							orchReg := botorch.NewRegistry(botorch.Deps{Store: st, Host: host, Exec: exec, Runtime: rt, ObserveExtra: func(ctx context.Context, userID string) []botcontract.SubjectObservation {
								return botorch.LiveSessionObservations(ctx, host, st, userID)
							}})
							projector := botdesk.NewProjector(st, orchReg.ObserveAll)
							botMetrics := botmetrics.New(nil)
							srv, err := botapi.New(botapi.Deps{
								Store:             st,
								Runtime:           rt,
								Orch:              orchReg,
								Projector:         projector,
								Metrics:           botMetrics,
								Secret:            os.Getenv("BOT_HMAC_SECRET"),
								DefaultModelAlias: modelAlias,
							})
							if err != nil {
								rt.Stop()
								_ = st.Close()
								return nil, err
							}
							srv.StartBackground(context.Background())
							bs := &botStack{handler: srv.Handler(), rt: rt, srv: srv}
							botStackV = bs
							return bs, nil
						}
						botapi.MountLazy(mux, func() (http.Handler, error) {
							bs, err := getBotStack()
							if err != nil {
								return nil, err
							}
							return bs.handler, nil
						})
						fmt.Printf("[BotDesk] 已挂载 /api/bot 与 /api/desk 到 wiki API 端口 %d（惰性初始化）\n",
							config.Wiki.APIPort)

						// 统一调度内核 (/api/schedules/*): 与 botapi 同端口同 mux，外层套相同 HMAC 鉴权。
						// 执行器复用进程内 botruntime（bot_dispatch/super_bot）与 feishu TriggerSyncNow（builtin_sync）。
						legacyCronPath := os.Getenv("SCHEDULE_LEGACY_CRON_PATH")
						if legacyCronPath == "" {
							legacyCronPath = filepath.Join(stateDir, "cron", "cron_jobs.json")
						}
						schedDBPath := os.Getenv("SCHEDULE_DB_PATH")
						if schedDBPath == "" {
							schedDBPath = filepath.Join(stateDir, "scheduler", "schedule.db")
						}
						schedW := schedwire.New(schedwire.Options{
							DBPath:          schedDBPath,
							LegacyCronPath:  legacyCronPath,
							DefaultTimezone: "Asia/Shanghai",
							HMACSecret:      os.Getenv("BOT_HMAC_SECRET"),
							EnsureStack: func() error {
								_, err := getBotStack()
								return err
							},
							Executor: newScheduleBotExecutor(func() (*botruntime.Runtime, *botapi.Server, error) {
								bs, err := getBotStack()
								if err != nil {
									return nil, nil, err
								}
								return bs.rt, bs.srv, nil
							}),
							BuiltinSync: func(ctx context.Context, source string) (string, error) {
								if botRef == nil {
									return "", fmt.Errorf("bot 尚未初始化")
								}
								return botRef.TriggerSyncNow(ctx, source)
							},
						})
						schedH := schedW.Handler()
						mux.Handle("/api/schedules", schedH)
						mux.Handle("/api/schedules/", schedH)
						schedW.Start(context.Background())
						fmt.Printf("[Schedule] 已挂载 /api/schedules 到 wiki API 端口 %d（Asia/Shanghai 统一调度内核）\n",
							config.Wiki.APIPort)
					},
					func(mux *http.ServeMux) {
						dsrv := dashboard.MountOn(*dashCfgRef, mux)
						// 注入活动定时任务调度器的【解析器】, 启用 /api/cron 写接口(创建/更新/启停/删除)。
						// 关键: 本闭包在 NewBot 内经 APIExtensions 执行, 早于 `botRef = bot`(NewBot 返回后)
						// → 此刻 botRef 尚为 nil。故传解析器请求期再取, 与 TeamAction 等同进程回调同一惰性模式。
						dsrv.SetCronController(func() dashboard.CronController {
							if botRef == nil {
								return nil
							}
							if cs := botRef.CronScheduler(); cs != nil {
								return cs
							}
							return nil
						})
						// 可用模型别名清单 (providers 注册的 alias), 供 /api/models →
						// webapp cron 面板的任务模型下拉。请求期从 Bot 的实时注册表读，
						// 这样配置热加载增删模型后清单立即同步，不会停在启动快照。
						dsrv.SetModelLister(func() []string {
							if botRef != nil {
								if aliases := botRef.AvailableModelAliases(); len(aliases) > 0 {
									return aliases
								}
							}
							aliases := make([]string, 0, 16)
							for _, p := range config.Providers {
								for alias := range p.Models {
									aliases = append(aliases, alias)
								}
							}
							sort.Strings(aliases)
							return aliases
						})
						// 13.7.9 池观测: control 装配时注入 worker 注册表【解析器】, 启用
						// /api/pool 的 workers 段 (clusterRegRef 仅 queue 模式赋值)。
						dsrv.SetPoolLister(func() ([]cluster.WorkerInfo, error) {
							if clusterRegRef == nil {
								return nil, nil
							}
							return clusterRegRef.Alive()
						})
						fmt.Printf("[Dashboard] 已挂载到 wiki API 端口 %d (stateDir=%s)\n",
							config.Wiki.APIPort, stateDir)
					})
			}
			var sdagManager *sdag.Manager
			if config.Wiki.APIPort > 0 {
				registerSDAGExtensions(&config.Wiki.APIExtensions, func() *sdag.Manager { return sdagManager })
			}
			var goalManager *goal.Manager
			// Remote Control (WP5/WP7/WP9): 显式 opt-in —— 仅当 JSON 含 remoteControl 段且未禁用时启用。
			// 未配置 remoteControl 段的部署 (如历史 control 面) 行为完全不变。
			var rcManager *remotecontrol.Manager
			rcEnabled := jsonCfg != nil && jsonCfg.RemoteControl != nil && (jsonCfg.RemoteControl.Enabled == nil || *jsonCfg.RemoteControl.Enabled)
			if rcEnabled && jsonCfg.RemoteControl.OfficialEnvelopeEnabled {
				officialApps := make([]httpauth.AppEntry, 0, len(config.Wiki.APIApps))
				for _, a := range config.Wiki.APIApps {
					officialApps = append(officialApps, httpauth.AppEntry{App: a.App, Token: a.Token})
				}
				config.Wiki.APIExtensions = append(config.Wiki.APIExtensions, func(mux *http.ServeMux) {
					h := httpauth.Middleware(httpauth.Config{
						Secret:          config.Wiki.APISecret,
						Apps:            officialApps,
						ProtectPrefixes: []string{"/"},
					})(remotecontrol.NewOfficialEnvelopeHandler())
					mux.Handle("/v1/code/sessions/", h)
				})
			}
			bot, err := feishu.NewBot(config)
			if err != nil {
				return fmt.Errorf("创建飞书机器人失败: %w", err)
			}
			botRef = bot

			// 会话级多 worker (slots/bunny, 方案: bunny-claude-go-slots-plan.html):
			// 配置带 sseWorkers.enabled=true 时装配 Router/Admission/Workspace 三件套,
			// /api/slots、/api/sessions/{id}/workers、/api/worktrees、/stream 随之通电;
			// 段缺失或 enabled=false → 不装配, 端点 404 (显式 opt-in)。
			if sm := bot.Sessions(); sm != nil {
				feishu.AssembleWorkerRouter(sm, jsonCfg.Slots, jsonCfg.SSEWorkers)
			}

			if rcEnabled && jsonCfg != nil && jsonCfg.RemoteControl != nil {
				rcSection := *jsonCfg.RemoteControl
				entries := make([]httpauth.AppEntry, 0, len(config.Wiki.APIApps))
				for _, a := range config.Wiki.APIApps {
					entries = append(entries, httpauth.AppEntry{App: a.App, Token: a.Token})
				}
				binPath := ""
				if exe, exeErr := os.Executable(); exeErr == nil {
					if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
						binPath = resolved
					} else {
						binPath = exe
					}
				}
				rcStateDir := rcSection.StateDir
				if rcStateDir == "" {
					rcStateDir = filepath.Join(basedir.ResolveDefault(config.StateDir, config.Cwd), "remote-control")
				}
				hostName, _ := os.Hostname()
				rcMgr, rcErr := remotecontrol.NewManager(remotecontrol.ManagerDeps{
					StateDir: rcStateDir,
					Secret:   config.Wiki.APISecret,
					Apps:     entries,
					SM:       func() *feishu.SessionManager { return bot.Sessions() },
					Host: func() sessionapi.Host {
						if botRef == nil || botRef.Sessions() == nil {
							return nil
						}
						return botRef.Sessions().SessionHost()
					},
					Config:     rcSection,
					InstanceID: fmt.Sprintf("%s-%d", hostName, os.Getpid()),
					BinaryPath: binPath,
					Now:        time.Now,
					Logf:       log.Printf,
				})
				if rcErr != nil {
					return fmt.Errorf("初始化 Remote Control Manager 失败: %w", rcErr)
				}
				rcManager = rcMgr
				if sm := bot.Sessions(); sm != nil {
					sm.SetRCHost(rcManager)
				}
				remotecontrol.SetOfficialStreamSource(func(sid string) (remotecontrol.Bus, remotecontrol.Store, bool) {
					if rcManager == nil {
						return nil, nil, false
					}
					return rcManager.SessionBusStore(sid)
				})
				restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 60*time.Second)
				rcManager.RestoreAll(restoreCtx)
				restoreCancel()
				feishu.SetSessionRCToolsHook(func(sm *feishu.SessionManager, chatID string, reg *tool.Registry) {
					if err := remotecontrol.RegisterRCTools(reg, remotecontrol.RCToolsOptions{
						BaseURL:               fmt.Sprintf("http://127.0.0.1:%d", config.Wiki.APIPort),
						TokenFunc:             func() string { return config.Wiki.APISecret },
						DefaultTimeoutSeconds: 300,
						Now:                   time.Now,
					}); err != nil {
						log.Printf("[RemoteControl] register rc_session_* tools failed: %v", err)
					}
					if goalManager != nil {
						for _, t := range goal.NewTools(goalManager, goalManager.Config) {
							reg.Register(t)
						}
					}
				})
				remotecontrol.RegisterRCDirectory(func() []string { return rcManager.SessionIDs() })
				fmt.Printf("[RemoteControl] 已挂载 /api/sessions/{id}/rc/* (stateDir=%s, bridge=%s, officialEnvelope=%v)\n", rcStateDir, rcManager.BridgeURL(), rcSection.OfficialEnvelopeEnabled)
			}

			// Goal v1 Final controller (pkg/goal): RC + Bunny adapters, REST/SSE,
			// core RPC bridge support, tools and restart reconciliation.
			{
				goalCfg := goalRuntimeConfig()
				sm := bot.Sessions()
				var ss statestore.StateStore
				if sm != nil {
					ss = sm.StateStore()
				}
				var goalStore goal.Store
				if ss != nil {
					goalStore = goal.NewKVStore(ss)
				} else {
					goalStore = goal.NewMemStore()
				}
				transcriptFn := func(ctx context.Context, sid string, opts goal.TranscriptOpts) ([]goal.Message, error) {
					return goalTranscriptMessages(ss, sid, opts)
				}
				statusSink := goalTranscriptStatusSink(ss)
				planeOf := func(sid string) goal.Plane {
					if goalManager != nil {
						if st, has, err := goalManager.GetGoal(context.Background(), sid); err == nil && has && !st.Status.Terminal() && st.Plane != "" {
							if st.PendingHandoff != nil && st.PendingHandoff.Phase == "migrated" {
								return st.PendingHandoff.ToPlane
							}
							return st.Plane
						}
					}
					if sm != nil {
						if host := sm.SessionHost(); host != nil {
							if sp, err := host.Get(sid); err == nil && strings.EqualFold(strings.TrimSpace(sp.ExecutionTrack), "bunny") {
								return goal.PlaneBunny
							}
						}
					}
					return goal.PlaneRC
				}
				var rcAdapter *goal.RCAdapter
				if rcManager != nil {
					rcAdapter = goal.NewRCAdapter(goal.RCAdapterDeps{
						RC:            rcManager,
						Transcript:    transcriptFn,
						StatusSink:    statusSink,
						Trusted:       goalWorkspaceTrusted,
						HooksRestrict: goalHooksRestrictedForCwd,
						ActiveWorkers: func(sid string) int {
							if sm == nil {
								return 0
							}
							ws, err := sm.ListWorkers(sid)
							if err != nil {
								return 0
							}
							n := 0
							for _, w := range ws {
								if w.State != "stopped" {
									n++
								}
							}
							return n
						},
					})
				}
				var bunnyAdapter *goal.BunnyAdapter
				if sm != nil {
					bunnyAdapter = goal.NewBunnyAdapter(sm, transcriptFn, statusSink)
				}
				var goalAdapter goal.RuntimeAdapter
				switch {
				case rcAdapter != nil && bunnyAdapter != nil:
					goalAdapter = &goal.MultiAdapter{RC: rcAdapter, Bunny: bunnyAdapter, PlaneOf: planeOf}
				case rcAdapter != nil:
					goalAdapter = rcAdapter
				case bunnyAdapter != nil:
					goalAdapter = bunnyAdapter
				}
				evalClient := &goal.APIClientEval{Client: bot.APIClient()}
				sessionValidator := func(sid string) error {
					if sm == nil {
						return fmt.Errorf("session manager unavailable")
					}
					host := sm.SessionHost()
					if host == nil {
						return fmt.Errorf("session host unavailable")
					}
					_, err := host.Get(sid)
					return err
				}
				sessionGate := func(sid string) (string, string, bool, bool, error) {
					if sm == nil {
						return "", "", true, true, fmt.Errorf("session manager unavailable")
					}
					host := sm.SessionHost()
					if host == nil {
						return "", "", true, true, fmt.Errorf("session host unavailable")
					}
					sp, err := host.Get(sid)
					if err != nil {
						return "", "", true, true, err
					}
					cwd := strings.TrimSpace(sp.Cwd)
					if cwd == "" {
						cwd = goalDefaultWorkspace()
					}
					return cwd, sp.PermissionMode, !goalWorkspaceTrusted(cwd), goalHooksRestrictedForCwd(cwd), nil
				}
				goalManager = goal.NewManager(goal.ManagerDeps{
					Store:            goalStore,
					Adapter:          goalAdapter,
					EvalFunc:         func() goal.EvalHTTPClient { return evalClient },
					ConfigFn:         goalRuntimeConfig,
					Now:              time.Now,
					Logf:             log.Printf,
					PlaneResolver:    planeOf,
					SessionValidator: sessionValidator,
					SessionGate:      sessionGate,
					RejectMemStore:   true,
				})
				if rcManager != nil {
					rcManager.SetTurnHooks(func(sum remotecontrol.TurnSettledSummary) {
						if sdagManager != nil {
							sdagManager.OnTurnSettled(context.Background(), sdag.TurnSettledEvent{
								SessionID: sum.SessionID, WorkerID: sum.WorkerID, TurnID: sum.TurnID,
								TurnKey: sum.TurnKey, Source: sum.Source, Outcome: sum.Outcome, Status: sum.Status,
								Error: sum.Error, Tokens: sum.InputTokens + sum.OutputTokens, ModelCalls: sum.ModelCalls,
							})
						}
						epoch, seq := parseGoalTurnKey(sum.TurnKey)
						turnKey := sum.TurnKey
						source := sum.Source
						if source != "goal" || !strings.HasPrefix(turnKey, "goal:") {
							turnKey = ""
							epoch = 0
							seq = 0
							if source == "" {
								source = "interactive"
							}
						}
						outcome := goal.TurnOutcome(sum.Outcome)
						if sum.Status == "failed" && outcome == goal.OutcomeError {
							cr := strings.ToLower(sum.CancelReason)
							if strings.Contains(cr, "max_turns") || strings.Contains(cr, "max_tokens") ||
								strings.Contains(cr, "wall_timeout") || strings.Contains(cr, "turn_timeout") {
								outcome = goal.OutcomeBudgetExhausted
							}
						}
						ev := goal.TurnSettledEvent{
							SessionID: sum.SessionID, TurnID: sum.TurnID, TurnKey: turnKey,
							Epoch: epoch, Seq: seq,
							Outcome: outcome, ModelCalls: sum.ModelCalls,
							Tokens: int64(sum.InputTokens + sum.OutputTokens), Source: source,
							ToolCalls: sum.ToolCalls, ToolDigest: sum.ToolDigest,
						}
						if sum.Status == "failed" && outcome == goal.OutcomeError {
							ev.Failure = goal.ClassifyTurnFailure(0, nil, sum.Error, nil)
						}
						goalManager.OnTurnSettled(context.Background(), ev)
					}, func(sid string) {
						if sdagManager != nil {
							sdagManager.OnUserMessage(context.Background(), sid)
						}
						goalManager.OnUserMessage(context.Background(), sid, true)
					})
				}
				sessionworker.SetTurnSettledHook(func(ev sessionworker.WorkerTurnSettled) {
					if sdagManager != nil {
						sdagManager.OnTurnSettled(context.Background(), sdag.TurnSettledEvent{
							SessionID: ev.SessionID, WorkerID: ev.WorkerID, TurnID: ev.MessageID,
							TurnKey: ev.TurnKey, Source: ev.Source, Outcome: ev.Outcome, Status: ev.Status,
							Error: ev.Error, Tokens: ev.Tokens, ModelCalls: ev.ModelCalls,
						})
					}
					epoch, seq := parseGoalTurnKey(ev.TurnKey)
					turnKey := ev.TurnKey
					source := ev.Source
					if source != "goal" || !strings.HasPrefix(turnKey, "goal:") {
						turnKey = ""
						epoch = 0
						seq = 0
					}
					gev := goal.TurnSettledEvent{
						SessionID: ev.SessionID, WorkerID: ev.WorkerID, TurnID: ev.MessageID,
						TurnKey: turnKey, Epoch: epoch, Seq: seq,
						Outcome:    goal.TurnOutcome(ev.Outcome),
						ModelCalls: ev.ModelCalls, Tokens: ev.Tokens, Source: source,
						ToolCalls: ev.ToolCalls, ToolDigest: ev.ToolDigest,
					}
					if ev.Status == "failed" {
						gev.Failure = goal.ClassifyTurnFailure(0, nil, ev.Error, nil)
					}
					goalManager.OnTurnSettled(context.Background(), gev)
				})
				feishu.SetGoalUserMessageHook(func(sid string) {
					if goalManager != nil {
						goalManager.OnUserMessage(context.Background(), sid, true)
					}
				})
				feishu.SetGoalWorkerRemovedHook(func(sid, wid string) {
					if bunnyAdapter != nil && (wid == "" || bunnyAdapter.BoundWorker(sid) == wid) {
						bunnyAdapter.BindWorker(sid, "")
					}
					if goalManager != nil {
						goalManager.OnWorkerRemoved(sid, wid)
					}
				})
				feishu.SetClearSessionHook(func(chatID string) {
					if goalManager != nil {
						if err := goalManager.ClearForSession(context.Background(), chatID, "session_cleared"); err != nil {
							log.Printf("[Goal] ClearForSession failed sid=%s: %v", chatID, err)
						}
					}
				})
				feishu.SetGoalWorkerPinProvider(func(sid string) (string, bool) {
					if goalManager == nil {
						return "", false
					}
					st, has, err := goalManager.GetGoal(context.Background(), sid)
					if err != nil || !has || st.Status.Terminal() {
						return "", false
					}
					if st.BindingWorkerID == "" {
						return "", false
					}
					return st.BindingWorkerID, true
				})
				if mgr, serr := initSDAGManager(bot, rcManager, goalManager, config.StateDir, config.Cwd, config.Wiki.APIPort, func(alias string) bool {
					alias = strings.TrimSpace(alias)
					if alias == "" {
						return false
					}
					if botRef != nil {
						for _, a := range botRef.AvailableModelAliases() {
							if a == alias {
								return true
							}
						}
					}
					for _, p := range config.Providers {
						if _, ok := p.Models[alias]; ok {
							return true
						}
					}
					return false
				}); serr != nil {
					log.Printf("[SDAG] init failed (non-fatal): %v", serr)
				} else {
					sdagManager = mgr
				}
				sessionapi.SetGoalRouter(goalManager.HTTPHandler)
				sessionapi.SetGoalV1Enabled(func() bool { return goalManager != nil && goalManager.Config().ControllerEnabled() })
				feishu.SetSessionRCToolsHook(func(sm *feishu.SessionManager, chatID string, reg *tool.Registry) {
					if rcManager != nil {
						if err := remotecontrol.RegisterRCTools(reg, remotecontrol.RCToolsOptions{
							BaseURL:               fmt.Sprintf("http://127.0.0.1:%d", config.Wiki.APIPort),
							TokenFunc:             func() string { return config.Wiki.APISecret },
							DefaultTimeoutSeconds: 300,
							Now:                   time.Now,
						}); err != nil {
							log.Printf("[RemoteControl] register rc_session_* tools failed: %v", err)
						}
					}
					if goalManager != nil && goalCfg.ControllerEnabled() {
						for _, t := range goal.NewTools(goalManager, goalManager.Config) {
							reg.Register(t)
						}
					}
				})
				if !goalCfg.ControllerEnabled() {
					n := goalManager.ApplyControllerOff(context.Background())
					log.Printf("[Goal] controller=off: paused %d active goals", n)
				}
				// RestoreAll staggers per-session goroutines (5-30s); do not cancel
				// the context right away or every restore goroutine exits immediately.
				_ = goalManager.RestoreAll(context.Background())
				fmt.Printf("[Goal] Goal v1 controller 已装配 (controller=%s, modelProposedGoals=%s, planes=%v)\n",
					goalCfg.Controller, goalCfg.ModelProposedGoals, goalManager.Capabilities()["planes"])
			}

			// 真实 webapp Claude 会话节点接线：SessionBinding.Backend=webapp-claude 的
			// 节点走 WebappExecutor 调用 webapp 内部会话服务（真实 sessions 行 + RC 进程）。
			agent.SetWebappSessionExecutor(sessionapi.NewWebappExecutor())

			// 会话节点接线：把 bot 的 sessionapi Host 适配成 SessionExecutor 注入
			// agent 图执行器（dev-flow / 会话节点用）。只在 bot 成功创建后注入；
			// nil/构造失败时明确记录并继续（会话节点会报 session_executor_unavailable，
			// 而不是静默回退到普通 LLM）。非 bot 模式不受影响。
			if sm := bot.Sessions(); sm != nil {
				if host := sm.SessionHost(); host != nil {
					if exec, execErr := sessionapi.NewLocalExecutor(host); execErr == nil && exec != nil {
						agent.SetDefaultSessionExecutor(exec)
					} else {
						log.Printf("[SessionNode] 初始化 LocalExecutor 失败（会话节点将明确失败）: %v", execErr)
					}
				} else {
					log.Printf("[SessionNode] SessionHost 为空，未注入 SessionExecutor")
				}
			} else {
				log.Printf("[SessionNode] bot.Sessions() 为空，未注入 SessionExecutor")
			}

			// 配置热加载: providers/models/ai 改了立即生效, 不必重启控制面。
			// 控制面是 k8s 里长跑的 serve 进程, 重启会打断队列里在跑的任务。
			//
			// 两个 apply 分开调、各自返回错误: 模型段解析失败不该连带吞掉引擎开关
			// 的更新, 反之亦然。WatchConfig 在两个都失败时才报"重载失败", 任一成功
			// 都算这次配置变更已被吸收。
			{
				cfgPath, _ := feishu.ResolveJSONConfigPath(configPath)
				hotreload.WatchConfig(cfgPath, 5*time.Second, "claude-go-serve",
					func(p string) error {
						errModel := bot.ReloadModelConfig(p)
						errSw := bot.ApplyEngineSwitches(p)
						if errModel != nil && errSw != nil {
							return fmt.Errorf("模型配置: %v; 引擎开关: %v", errModel, errSw)
						}
						if errModel != nil {
							log.Printf("[HotReload] 模型配置重载失败 (引擎开关已应用, 继续用旧模型配置): %v", errModel)
						}
						return nil
					})
			}
			_ = dashCfgRef // suppress unused warning when Wiki.APIPort == 0

			// 团队运行器就位后再注入 (bot 构造完才有 TeamManager)。
			//
			// 有 syncBridge 时套一层 KindRunner 按 TaskSpec.Kind 分派: 不套的话那个
			// 唯一的 TeamRunner 会拿到 Kind="sync" 的档案并**按团队跑它** (Spec.Team
			// 是空的), 既不报错也不同步 —— 正是本仓反复吃过的静默错行为。
			// KindRunner 转发 TaskInterrupter, 否则 team 的 Stop/Pause 会静默失效
			// (interrupt 走的是 currentRunner().(TaskInterrupter) 类型断言)。
			if taskSvc != nil {
				var teamRunner agent.TaskRunner
				if bot.TeamManager() != nil {
					teamRunner = agent.NewTeamRunner(bot.TeamManager())
				}
				switch {
				case syncBridge != nil:
					kr := agent.NewKindRunner(teamRunner)
					kr.Register(synctask.Kind, syncBridge)
					taskSvc.SetRunner(kr)
					fmt.Printf("[TaskService] 执行器已接线 (team + kind=%v)\n", kr.Kinds())
				case teamRunner != nil:
					// 无 sync 接线时**不**套 KindRunner: 少一层包装 = 少一处
					// "包装漏转发某个可选接口" 的面。
					taskSvc.SetRunner(teamRunner)
				}
			}

			// 优雅退出: 捕获 SIGINT/SIGTERM
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
			go func() {
				sig := <-sigCh
				fmt.Printf("\n[飞书Bot] 收到信号 %v，正在关闭...\n", sig)
				if rcManager != nil {
					shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
					rcManager.Shutdown(shutCtx)
					shutCancel()
				}
				bot.Shutdown()
				cancel()
			}()

			// 周期消费动作队列。只靠 HTTP 请求内联 drain 不够: 队列里可能有
			// 上一次进程退出时残留的 pending 动作, 没人再发请求就永远不被消费。
			if taskSvc != nil {
				taskSvc.StartActionConsumer(ctx, 2*time.Second)
				fmt.Printf("[TaskService] 动作队列消费方已启动 (间隔 2s)\n")
			}

			// 远程 Agent 运行时接线 (design/02 §3.3 / design/01 §4.9)。
			//
			//   ① 本地执行体收编为 local-session runtime (lease=0 永不过期);
			//   ② 阶段执行工厂换成放置感知的工厂: Pick(Placement) → 本地或远程 worker;
			//   ③ 周期同步 worker 注册表 → RuntimeRegistry (心跳续租, 掉线由租约剔除)。
			//
			// 默认 --placement-prefer=local ⇒ 行为与改造前一致 (仍走本机执行);
			// 设成 remote:<worker 名> 才把阶段派到那个 worker。
			if workerBroker != nil && runtimeReg != nil && bot.TeamManager() != nil {
				localCaps := agent.RuntimeCaps{Bash: true, MaxParallel: 8}
				bot.TeamManager().WrapAgentFactory(func(local agent.CreateAgentFunc) agent.CreateAgentFunc {
					if rt := agent.NewLocalRuntime("local-session", localCaps, local); rt != nil {
						runtimeReg.Register(rt, 0)
					}
					return worker.RuntimeFactory(runtimeReg, &agent.Placement{
						Prefer: placementPrefer, Affinity: "team",
					}, wsPolicy)
				})
				go workerBroker.SyncLoop(ctx, 10*time.Second, runtimeReg, 90*time.Second)
				fmt.Printf("[Cluster] 远程 runtime 已接线 (placement prefer=%s, 每 10s 同步 worker)\n", placementPrefer)
				if wsPolicy != nil {
					fmt.Printf("[Cluster] cwd 档位=%s (要求 worker 具备 %v); 团队 cwd=%s\n",
						wsPolicy.Mode, wsPolicy.RequireCaps(), config.Cwd)
					if wsPolicy.Mode == worker.WorkspaceModeGit {
						fmt.Printf("[Cluster] git 档: remote=%s 分支模板=%s (阶段结束后控制面 ff-only 同步进团队 cwd, 门禁才看得见)\n",
							wsPolicy.GitRemote, wsPolicy.GitBranch)
					}
				}
				// k8s-job runtime (design/01 §4.9 三个内置 runtime 的最后一个):
				// 一个图节点一个一次性 K8s Job, 见 pkg/worker/k8sjob.go。
				// **默认关**: 只有 CLAUDE_GO_K8SJOB=1 才装配, 未启用时一切照旧。
				if worker.K8SJobEnabled() {
					jobRT, jErr := workerBroker.K8SJobRuntime(worker.K8SJobOptionsFromEnv())
					if jErr != nil {
						// 探活不通就**拒绝启动**而不是跳过: 悄悄跳过会让声明了
						// remote:k8s-job 的部署以为自己在用它、实际全落回本地 ——
						// 那是"配置写了但没生效"这类最难发现的问题。
						return fmt.Errorf("装配 k8s-job runtime 失败: %w", jErr)
					}
					runtimeReg.Register(jobRT, 0) // 它不靠心跳存活, 租约=永不过期
					fmt.Printf("[Cluster] k8s-job runtime 已注册 (caps=%+v); "+
						"用 --placement-prefer remote:%s 把阶段派给它\n",
						jobRT.Capabilities(), worker.K8SJobRuntimeName)
				}
			}

			fmt.Println("========================================")
			fmt.Println("  Claude Code (Go) - 飞书长连接模式")
			fmt.Println("========================================")
			fmt.Printf("  App ID:    %s\n", config.AppID)
			fmt.Printf("  Domain:    %s\n", config.Domain)
			fmt.Printf("  Model:     %s\n", config.ModelAlias)
			fmt.Printf("  Cwd:       %s\n", config.Cwd)
			fmt.Printf("  Sessions:  max=%d, timeout=%dm\n", config.MaxSessions, int(config.SessionTimeout.Minutes()))
			fmt.Printf("  @Only:     %v\n", config.MentionOnly)
			if len(config.MCPServers) > 0 || config.MCPConfigPath != "" {
				fmt.Printf("  MCP:       配置文件=%s, 内联=%d个\n", config.MCPConfigPath, len(config.MCPServers))
			}
			if len(config.Hooks) > 0 {
				fmt.Printf("  Hooks:     %d 条规则\n", len(config.Hooks))
			}
			fmt.Println("========================================")
			fmt.Println("正在连接飞书服务器...")

			return bot.Start(ctx)
		},
	}

	cmd.Flags().StringVar(&appID, "app-id", "", "飞书应用 App ID (或设置 FEISHU_APP_ID)")
	cmd.Flags().StringVar(&appSecret, "app-secret", "", "飞书应用 App Secret (或设置 FEISHU_APP_SECRET)")
	cmd.Flags().StringVar(&domain, "domain", "feishu", "飞书域名: feishu (国内) 或 lark (国际)")
	cmd.Flags().IntVar(&sessionTimeout, "session-timeout", 30, "会话超时时间 (分钟)")
	cmd.Flags().IntVar(&maxSessions, "max-sessions", 100, "最大并发会话数")
	cmd.Flags().BoolVar(&mentionOnly, "mention-only", true, "群聊中仅响应 @机器人 的消息")
	cmd.Flags().StringVar(&cwd, "cwd", "", "工作目录 (默认当前目录)")
	cmd.Flags().StringVar(&configPath, "config", "", "JSON 配置文件路径 (包含 feishu/ai/mcpServers/hooks 等)")
	cmd.Flags().IntVar(&httpPort, "http-port", 0, "serve 模式 HTTP 端口 (覆盖 wiki.apiPort; 默认 18080)")
	cmd.Flags().StringVar(&dispatchMode, "dispatch-mode", "", "分布式控制面模式: queue (挂 /cluster/* 任务队列端点)")
	cmd.Flags().StringVar(&placementPrefer, "placement-prefer", "local", "阶段执行放置偏好: local | any | remote:<worker 名> (需 --dispatch-mode queue)")
	cmd.Flags().StringVar(&workspaceMode, "workspace-mode", "", "远程执行的 cwd 档位: local | pvc | git (空=不声明, 行为与单机一致)")
	cmd.Flags().StringVar(&workspaceVolume, "workspace-volume", "", "pvc 档: 共享 RWX 卷名 (worker 必须挂同名卷)")
	cmd.Flags().StringVar(&gitRemote, "workspace-git-remote", "", "git 档: 约定 git 位置 (bare 仓 URL/路径)")
	cmd.Flags().StringVar(&gitBranch, "workspace-git-branch", worker.DefaultGitBranchTemplate, "git 档: 工作区分支模板 (支持 {team}/{run})")
	cmd.Flags().StringVar(&gitBaseRef, "workspace-git-base", "", "git 档: 分支首次创建时的起点 (空=origin/HEAD)")
	cmd.Flags().IntVar(&gitMaxFileMB, "workspace-git-max-file-mb", 32, "git 档: 单文件上限 (MiB); 超限的阶段直接失败而不是悄悄跳过")
	cmd.Flags().StringVar(&addr, "addr", "", "serve 模式监听地址 host:port (等价 --http-port, 便于 K8s 声明)")

	return cmd
}

// doctorCmd 系统诊断
func doctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "doctor",
		Short:   "系统诊断",
		Example: `  claude-go doctor`,
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println("Claude Code (Go) - System Diagnostics")
			fmt.Println("=====================================")

			// 检查 API key
			apiKey := getAPIKey()
			if apiKey != "" {
				fmt.Println("✓ API Key: 已配置")
			} else {
				fmt.Println("✗ API Key: 未配置 (设置 ANTHROPIC_API_KEY 或 --api-key)")
			}

			// 检查工具依赖
			checkCommand("rg", "ripgrep (Grep 工具)")
			checkCommand("git", "Git")
			checkCommand("sh", "Shell")

			// 检查记忆文件
			cwd, _ := os.Getwd()
			loader := prompt.NewManager(cwd)
			files := loader.MemoryLoader.LoadAll()
			fmt.Printf("✓ CLAUDE.md 文件: 发现 %d 个\n", len(files))

			// 角色表与工作流自检 (21.8.12 W1/W3/W4)。
			//
			// doctor 是"这台机器上的东西对不对"的入口, 而这三项恰好都是**静默**
			// 失效的: 角色来源少扫一档 (只看 cwd 不看 stateDir)、落盘工作流的 agent
			// 名不在表里 (退化成内联 prompt)、内置工作流的名字写错。三者都不会报错,
			// 只会在某次运行里给出一个不属于你的结果。
			stateDir := ""
			if jsonCfg, _, err := loadRuntimeJSONConfig(); err == nil && jsonCfg != nil {
				stateDir = basedir.ResolveDefault(jsonCfg.StateDir, jsonCfg.Cwd)
			}
			if stateDir == "" {
				stateDir = resolveStateDir("")
			}
			roles := agent.NewRoleRegistryFor(cwd, stateDir)
			fmt.Printf("✓ 角色表: %s\n", roles.DescribeSources())
			for _, issue := range roles.LoadIssues() {
				fmt.Printf("  ✗ %s\n", issue)
			}

			// doctor **不注册**工作流 —— 装载会写进程内的注册表, 而 doctor 的诊断
			// 动作不该有副作用 (那正是"验收脚本不许改被测对象")。所以这里走的是
			// **只读**自检 inspectWorkflowDir, 而不是会注册的 LoadWorkflowsFromDirReport。
			wfDir := ""
			if stateDir != "" {
				wfDir = filepath.Join(stateDir, "workflows")
			}
			if inspected, hard, degraded := inspectWorkflowDir(wfDir, roles); inspected > 0 {
				fmt.Printf("✓ 落盘工作流自检: 共 %d 条, 硬错 %d, 静默降级 %d\n", inspected, hard, degraded)
			}
			if issues := agent.AuditBuiltinWorkflows(roles); len(issues) > 0 {
				for _, is := range issues {
					if is.Hard != "" {
						fmt.Printf("  ✗ 内置 %s: %s\n", is.Name, is.Hard)
						continue
					}
					for _, w := range is.Warnings {
						fmt.Printf("  ! 内置 %s: %s\n", is.Name, w)
					}
				}
				// unchecked 必须报: 一部分内置的 stage 在图模板里, WorkflowDef.Stages
				// 为空 —— 它们一个 stage 都查不到。不报这个数的话, "全部查过且全绿"与
				// "一大半根本没查"在 doctor 的输出上完全一样, 而 doctor 的全部价值
				// 就是让人相信"内置与角色表没脱节"。
				total, hard, degraded, unchecked := agent.BuiltinAuditSummary(issues)
				fmt.Printf("✓ 内置工作流自检: 共 %d 条, 硬错 %d, 静默降级 %d, stage 不在定义中(无从检查) %d\n",
					total, hard, degraded, unchecked)
			}
		},
	}
}

// inspectWorkflowDir 只读地自检一个工作流目录 (21.8.12 W4 的落盘半边)。
//
// **不注册、不落盘、不改任何全局状态** —— doctor 是诊断入口, 而诊断动作若带副作用,
// 它报出来的结论就不再是"你现在的状态", 而是"我检查过之后的状态"。这条纪律在
// 21.8.12 的验收方法论里写作"验收脚本不许改被测对象"。
//
// 与 LoadWorkflowsFromDirReport 的关系: 那个会注册, 是本函数的写版本。两份都保留
// 是因为它们的**时机**不同 —— 启动装载必须注册, doctor 必须不注册; 而校验收敛在
// ValidateAll 一处, 所以两份给出的判定必然一致 (不会出现"doctor 说好、启动说坏")。
func inspectWorkflowDir(dir string, roles *agent.RoleRegistry) (inspected, hard, degraded int) {
	if strings.TrimSpace(dir) == "" {
		return 0, 0, 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, 0
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var def agent.WorkflowDef
		if err := json.Unmarshal(data, &def); err != nil {
			continue
		}
		inspected++
		warns, verr := def.ValidateAll(roles)
		if verr != nil {
			hard++
			fmt.Printf("  ✗ 工作流 %s: %s\n", e.Name(), verr)
			continue
		}
		for _, w := range warns {
			degraded++
			fmt.Printf("  ! 工作流 %s: %s\n", e.Name(), w)
		}
	}
	return inspected, hard, degraded
}

// toolsCmd 列出可用工具
func toolsCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "tools",
		Short:   "列出所有可用工具",
		Example: `  claude-go tools`,
		Run: func(cmd *cobra.Command, args []string) {
			reg := tool.NewRegistry()
			builtin.RegisterBaseTools(reg, nil)
			ptc.MaybeRegister(reg)

			fmt.Println("Available Tools:")
			fmt.Println("================")
			for _, t := range reg.All() {
				readOnly := ""
				if t.IsReadOnly(nil) {
					readOnly = " [readonly]"
				}
				fmt.Printf("  %-15s %s%s\n", t.Name(), firstLine(t.Description()), readOnly)
			}
		},
	}
}

// skillsCmd 构造 skills 子命令: 不带参数列出全部已加载技能, 带名字则打印该技能详情。
func skillsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "skills [name]",
		Short: "查看已加载技能或某个技能详情",
		Example: `  claude-go skills
  claude-go skills golang-patterns`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, _ := os.Getwd()
			reg := skills.NewRegistry()
			reg.LoadDefaults(cwd)

			if len(args) == 0 {
				allSkills := reg.All()
				if len(allSkills) == 0 {
					fmt.Println("No skills loaded.")
					return nil
				}
				fmt.Println("Loaded Skills:")
				fmt.Println("==============")
				for _, s := range allSkills {
					fmt.Printf("- %-24s %s [%s]\n", s.Name, firstLine(s.Description), s.LoadedFrom)
				}
				return nil
			}

			skill, ok := reg.Get(args[0])
			if !ok {
				return fmt.Errorf("技能 %q 未找到", args[0])
			}
			fmt.Printf("Name: %s\n", skill.Name)
			fmt.Printf("Description: %s\n", skill.Description)
			fmt.Printf("When to use: %s\n", skill.WhenToUse)
			fmt.Printf("Loaded from: %s\n", skill.LoadedFrom)
			if skill.SourcePath != "" {
				fmt.Printf("Source path: %s\n", skill.SourcePath)
			}
			fmt.Println()
			fmt.Println("---")
			fmt.Println()
			fmt.Println(skill.Body)
			return nil
		},
	}
}

// rolesCmd 构造 roles 子命令: 列出角色及各自解析后绑定的技能, 或查单个角色的技能明细。
func rolesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "roles [name]",
		Short: "查看角色以及某个角色最终绑定的技能",
		Example: `  claude-go roles
  claude-go roles coder
  claude-go roles go-reviewer`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, _ := os.Getwd()
			// 来源与 run/飞书/dashboard 一致 (21.8.12 W1): 这个子命令的用途就是
			// "查得到底装了哪些角色", 它列出来的表若与服务时用的那张不同, 它给出的
			// 就是一份会误导排查的答案 —— 而它恰恰是排查时第一个被跑的命令。
			//
			// stateDir 从**运行时配置**里取, 而不是直接 resolveStateDir(""):
			// 后者只看 CLI 旗标与 cwd 回落, 会漏掉配置文件里写的 stateDir ——
			// 而那恰是生产上这份部署真正的状态目录 (见 loadRuntimeJSONConfig)。
			stateDir := ""
			if jsonCfg, _, err := loadRuntimeJSONConfig(); err == nil && jsonCfg != nil {
				stateDir = basedir.ResolveDefault(jsonCfg.StateDir, jsonCfg.Cwd)
			}
			if stateDir == "" {
				stateDir = resolveStateDir("")
			}
			reg := agent.NewRoleRegistryFor(cwd, stateDir)
			fmt.Println(reg.DescribeSources())

			if len(args) == 0 {
				fmt.Println("Available Roles:")
				fmt.Println("================")
				for _, role := range reg.ListByCategory("") {
					resolved := reg.ResolveRoleName(role.Name)
					suffix := ""
					if resolved != role.Name {
						suffix = fmt.Sprintf(" -> %s", resolved)
					}
					fmt.Printf("- %-24s %s%s\n", role.Name, firstLine(role.Description), suffix)
				}
				return nil
			}

			info := reg.DescribeRole(args[0])
			if info == nil {
				return fmt.Errorf("角色 %q 未找到", args[0])
			}
			fmt.Printf("Requested role: %s\n", info.Requested)
			fmt.Printf("Resolved role: %s\n", info.Resolved)
			fmt.Printf("Description: %s\n", info.Description)
			if len(info.Tags) > 0 {
				fmt.Printf("Tags: %s\n", strings.Join(info.Tags, ", "))
			}
			fmt.Printf("File skills: %s\n", formatNameList(info.FileSkills))
			fmt.Printf("Builtin skills: %s\n", formatNameList(info.BuiltinSkills))
			fmt.Printf("Recommended skills: %s\n", formatNameList(info.RecommendedSkills))
			fmt.Printf("Injected skills: %s\n", formatNameList(info.InjectedSkills))
			fmt.Printf("Estimated injected skill chars: %d\n", info.InjectedSkillChars)
			return nil
		},
	}
}

// dashboardCmd 拉起本地只读可视化 dashboard (支持 run/start/stop/status/open)。
// evoCmd 进化操作台 (design/03 §4.7): 检视学习闭环健康度 + shadow 技能审计晋升。
// 子命令: status(默认健康度检视) / audit(技能进化门禁裁决) / promote|rollback(手动改状态)。
// 治理护栏: 审计判据/阈值锁定为常量 (design/03 §4.6 四律, 不可经 CLI 改)。
func evoCmd() *cobra.Command {
	var (
		stateDirFlag string
		jsonOut      bool
	)
	resolveStateDir := func() string {
		if stateDirFlag != "" {
			return stateDirFlag
		}
		jsonCfg, _ := feishu.LoadJSONConfig(flagConfig)
		cwd, _ := os.Getwd()
		sdInput := ""
		if jsonCfg != nil {
			sdInput = jsonCfg.StateDir
		}
		return basedir.ResolveDefault(sdInput, cwd)
	}

	cmd := &cobra.Command{
		Use:   "evo",
		Short: "进化操作台: 学习闭环健康度 + 技能进化门禁 (design/03 §4.7)",
		RunE: func(cmd *cobra.Command, args []string) error {
			rep, err := console.Inspect(resolveStateDir())
			if err != nil {
				return err
			}
			if jsonOut {
				b, _ := json.MarshalIndent(rep, "", "  ")
				fmt.Println(string(b))
			} else {
				fmt.Print(rep.Format())
			}
			return nil
		},
	}
	cmd.PersistentFlags().StringVar(&stateDirFlag, "state-dir", "", "状态目录 (默认从 config/cwd 解析)")
	cmd.PersistentFlags().BoolVar(&jsonOut, "json", false, "JSON 输出")

	// evo audit: 依据 rewards.jsonl 裁决 shadow 技能晋升/退役 (design/03 §4.3c)
	var apply bool
	var improveModel string
	auditCmd := &cobra.Command{
		Use:   "audit",
		Short: "技能进化门禁: 依据奖励证据裁决 shadow 技能晋升/退役 (--apply 生效, 默认 dry-run)",
		RunE: func(cmd *cobra.Command, args []string) error {
			sd := resolveStateDir()
			// 13.8.6 P1: 传 trace log 目录启用配对归因 (policy_decision 留痕);
			// 目录不存在时 readPolicySkills 返回空映射 → 自动回退时序判据。
			res, err := skillaudit.AuditWithTraces(
				filepath.Join(sd, "skills"), filepath.Join(sd, "evolution", "rewards.jsonl"),
				filepath.Join(sd, "statestore", "log"), apply)
			if err != nil {
				return err
			}
			mode := "dry-run (加 --apply 生效)"
			if apply {
				mode = "已应用"
			}
			fmt.Printf("技能进化门禁 [%s]\n  评估 shadow 技能: %d\n  晋升: %v\n  退役: %v\n  保持: %v\n",
				mode, res.Evaluated, res.Promoted, res.Retired, res.Held)
			// 不越权闸拦下的必须单独显示 (design/03 §4.6): "分数够了但权限面越界"与
			// "分数不够先等等"要人做的事完全不同, 混进 Held 会让越权被当成还没攒够样本。
			if len(res.Rejected) > 0 {
				fmt.Printf("  不越权闸拒绝: %v\n", res.Rejected)
				for name, reasons := range res.RejectReasons {
					fmt.Printf("    · %s: %s\n", name, strings.Join(reasons, "; "))
				}
			}
			// 第七章缺口修复: ImproveSkill 接线——审计判低 (退役/拒绝) 的技能
			// 交 LLM 反思改写, 改进产物仍留 shadow 态 (preserveStatus 不越门禁)。
			// 需 --apply 且 --improve-model 显式给出模型别名 (改进是 LLM 调用,
			// 不能在 dry-run 或未知模型下静默发生)。
			if apply && improveModel != "" {
				targets := append(append([]string{}, res.Retired...), res.Rejected...)
				if len(targets) > 0 {
					if ac := buildImproveCreator(sd, improveModel); ac != nil {
						for _, name := range targets {
							reason := "审计裁决: " + name
							if rs, ok := res.RejectReasons[name]; ok {
								reason = strings.Join(rs, "; ")
							}
							if err := ac.ImproveSkill(cmd.Context(), name, reason, false); err != nil {
								fmt.Printf("    改进失败 %s: %v\n", name, err)
							} else {
								fmt.Printf("    已触发改进 %s (仍留 shadow, 待复审)\n", name)
							}
						}
					} else {
						fmt.Println("  ⚠ 改进器构造失败 (模型别名/registry), 跳过 ImproveSkill")
					}
				}
			}
			return nil
		},
	}
	auditCmd.Flags().BoolVar(&apply, "apply", false, "真正改写 SKILL.md 状态 (默认 dry-run)")
	auditCmd.Flags().StringVar(&improveModel, "improve-model", "", "审计判低后触发 ImproveSkill 反思改写的模型别名 (如 ollama:gemma4:26b-a4b-it-qat)")

	// evo promote/rollback: 手动改技能状态 (留痕)
	promoteCmd := &cobra.Command{
		Use:   "promote <skill-name>",
		Short: "手动晋升技能到 active (design/03 §4.6 可回滚)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := filepath.Join(resolveStateDir(), "skills", args[0], "SKILL.md")
			if err := skillaudit.SetStatus(p, "active"); err != nil {
				return err
			}
			fmt.Printf("✅ 技能 %s 已晋升 active\n", args[0])
			return nil
		},
	}
	rollbackCmd := &cobra.Command{
		Use:   "rollback <skill-name>",
		Short: "回退技能到 shadow (design/03 §4.6 一键回滚)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := filepath.Join(resolveStateDir(), "skills", args[0], "SKILL.md")
			if err := skillaudit.SetStatus(p, "shadow"); err != nil {
				return err
			}
			fmt.Printf("↩️ 技能 %s 已回退 shadow\n", args[0])
			return nil
		},
	}
	cmd.AddCommand(auditCmd, promoteCmd, rollbackCmd,
		evoReplayCmd(resolveStateDir), evoGepaStepCmd(resolveStateDir),
		evoGepaLoopCmd(resolveStateDir),   // 方案三 L5: 回放打分 + GEPA 完整版单步/多轮
		evoDistillCmd(),                   // 方案三数据通道: T1 示例/T5 分布/T6 修复模式挖掘
		evoExperienceCmd(resolveStateDir)) // 共享经验库: agentDB 导入/统计/压实
	return cmd
}

// workerCmd 分布式 worker (design/02 §3.3 L3): 连接控制面, 心跳注册, 拉取任务执行回报。
// v1 执行 "stage" 类任务: payload 为图节点描述, 经本地 agent 运行时执行 (无 LLM 凭证时
// 回报占位结果, 证明任务分发链路)。真实分布式执行需 worker 侧完整引擎装配 (R3 后续)。
func workerCmd() *cobra.Command {
	var (
		control    string
		workerName string
		caps       []string
		pollMs     int
	)
	cmd := &cobra.Command{
		Use:   "worker",
		Short: "分布式 worker: 连接控制面拉取任务执行 (design/02 §3.3)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if control == "" {
				control = os.Getenv("CLAUDE_GO_CONTROL")
			}
			if control == "" {
				return fmt.Errorf("需要控制面地址: --control 或 CLAUDE_GO_CONTROL")
			}
			if workerName == "" {
				workerName = os.Getenv("POD_NAME")
			}
			if workerName == "" {
				host, _ := os.Hostname()
				workerName = "worker-" + host
			}
			if pollMs <= 0 {
				pollMs = 1000
			}
			client := cluster.NewClient(control, workerName)
			kinds := []string{"stage"}
			log.Printf("[worker] %s 连接控制面 %s, caps=%v", workerName, control, caps)

			ctx := cmd.Context()
			// 心跳 goroutine (每 30s)
			go func() {
				t := time.NewTicker(30 * time.Second)
				defer t.Stop()
				_ = client.Heartbeat(caps, kinds, nil) // 立即注册一次
				for {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						if err := client.Heartbeat(caps, kinds, nil); err != nil {
							log.Printf("[worker] 心跳失败: %v", err)
						}
					}
				}
			}()

			// 拉取-执行循环
			poll := time.Duration(pollMs) * time.Millisecond
			var done int
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				default:
				}
				task, err := client.PullWithCaps(kinds, caps)
				if err != nil {
					log.Printf("[worker] 拉取失败: %v", err)
					time.Sleep(poll)
					continue
				}
				if task == nil {
					time.Sleep(poll)
					continue
				}
				log.Printf("[worker] 执行任务 %s (kind=%s run=%s node=%s)", task.ID, task.Kind, task.RunID, task.NodeID)
				result, execErr := executeWorkerTask(task, workerName)
				if execErr != nil {
					_ = client.Fail(task.ID, execErr.Error())
					log.Printf("[worker] 任务 %s 失败: %v", task.ID, execErr)
				} else {
					_ = client.Complete(task.ID, result)
					done++
					log.Printf("[worker] 任务 %s 完成 (累计 %d)", task.ID, done)
				}
			}
		},
	}
	cmd.Flags().StringVar(&control, "control", "", "控制面基址 (如 http://claude-go-control:18080)")
	cmd.Flags().StringVar(&workerName, "name", "", "worker 名 (默认 POD_NAME 或主机名)")
	cmd.Flags().StringSliceVar(&caps, "caps", nil, "能力标签 (bash/browser/k8s-sandbox)")
	cmd.Flags().IntVar(&pollMs, "poll-ms", 1000, "无任务时轮询间隔 (毫秒)")
	return cmd
}

// executeWorkerTask 执行一个 stage 任务。v1 简化实现: 回显 payload + worker 标识,
// 证明控制面→worker→控制面的任务分发链路。R3 后续接完整引擎做真实 agent 执行。
func executeWorkerTask(task *cluster.Task, worker string) (json.RawMessage, error) {
	out := map[string]any{
		"worker":  worker,
		"task_id": task.ID,
		"run_id":  task.RunID,
		"node_id": task.NodeID,
		"echo":    json.RawMessage(task.Payload),
		"status":  "completed",
	}
	return json.Marshal(out)
}

// llmGatewayCmd LLM 网关独立进程 (design/02 §3.1 R1, L1 层)。
// 反向代理式: 按 model 路由 provider、注入鉴权、token 双边记账、access.jsonl。
// 多副本/多平台共享同一网关 = 共享配额观测。
func llmGatewayCmd() *cobra.Command {
	var (
		gwAddr       string
		gwConfigPath string
	)
	cmd := &cobra.Command{
		Use:   "llm-gateway",
		Short: "LLM 网关独立进程 (provider 路由/鉴权注入/token 双边记账)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if gwConfigPath == "" {
				gwConfigPath = flagConfig
			}
			botCfg := feishu.DefaultBotConfig()
			jsonCfg, err := feishu.LoadJSONConfig(gwConfigPath)
			if err != nil {
				return fmt.Errorf("加载配置失败: %w", err)
			}
			if jsonCfg != nil {
				jsonCfg.ApplyToBot(botCfg)
			}
			if len(botCfg.Providers) == 0 {
				return fmt.Errorf("配置中无 providers, 网关无路由可用 (--config 指定含 providers 的配置)")
			}
			// 抽成闭包: 启动与热加载共用同一段构建逻辑, 免得两处漂移
			buildRoutes := func(cfg *feishu.BotConfig) ([]llmgw.Route, string) {
				// 先用 modelconfig 注册表解析 aliasOf 继承链（与 anthropic-gateway
				// 共用同一份解析语义：别名继承目标 provider/实际模型名/参数，
				// 非零字段覆盖；悬空/循环别名被丢弃，不参与路由）。
				reg := modelconfig.NewProviderRegistry()
				for _, pc := range feishu.BotConfigToModelConfigJSON(cfg).Providers {
					reg.RegisterProvider(pc)
				}
				var routes []llmgw.Route
				for _, p := range cfg.Providers {
					// 同一 provider 下按 proxy 分组: 配置了 proxy 的模型 (如 muse-spark)
					// 拆成独立 route, 其余保持直连组 —— 保证"没配置代理的模型绝不走代理"。
					type grp struct {
						rt  *llmgw.Route
						key string
					}
					var groups []grp
					for alias := range p.Models {
						entry := reg.GetModel(alias)
						if entry == nil {
							continue // 无效别名（悬空/循环）或格式非法，不建路由
						}
						// 有效配置 = 目标继承 + 本人覆盖（已由注册表合并）。
						mc := entry.Params
						pname := entry.Provider.Name
						apiKey := entry.Provider.APIKey
						// 分组键 = 有效 provider + 代理 + 重试配置 + 网关传输协议 + 有效出站 base。
						// 每一项都是模型级设置, 一条 route 只能承载一份; 只按 Proxy
						// 分组会让同组内后一个模型的配置悄悄覆盖前一个
						// (或反过来, 谁都以为自己的配置生效了)。
						//
						// base 必须进键: 聚合上游把不同 wire 放在不同 base 下
						// (opencode 对话 /zen/go/v1、向量 /inference/go/openai/v1),
						// 同 provider 的两个模型可能指向不同 base, 合并成一条 route
						// 会把请求发错端点。
						base := entry.Provider.BaseURL
						if mc.UpstreamBaseURL != "" {
							base = mc.UpstreamBaseURL
						}
						key := fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%d\x00%v\x00%s\x00%s\x00%d\x00%d", pname, mc.Proxy,
							mc.RetryCount, mc.RetryBaseSec, mc.RetryMaxSec, mc.RetryStatuses,
							mc.GatewayProtocol, base, mc.FirstTokenTimeoutSec, mc.RetryBudgetSec)
						var found *llmgw.Route
						for i := range groups {
							if groups[i].key == key {
								found = groups[i].rt
								break
							}
						}
						if found == nil {
							rt := llmgw.Route{
								Provider: pname, BaseURL: base, APIKey: apiKey, Proxy: mc.Proxy,
								Protocol:   mc.GatewayProtocol,
								RetryCount: mc.RetryCount, RetryBaseSec: mc.RetryBaseSec,
								RetryMaxSec: mc.RetryMaxSec, RetryStatuses: mc.RetryStatuses,
								FirstTokenTimeoutSec: mc.FirstTokenTimeoutSec, RetryBudgetSec: mc.RetryBudgetSec,
							}
							// 环境变量覆盖 key (K8s Secret 注入形态): <PROVIDER>_API_KEY
							if env := os.Getenv(strings.ToUpper(pname) + "_API_KEY"); env != "" {
								rt.APIKey = env
							}
							groups = append(groups, grp{rt: &rt, key: key})
							found = &rt
						}
						if entry.AliasOf != "" {
							// 别名不是新模型：只登记 ModelAliases（完整键 + 裸键），
							// 出站改写回继承到的目标裸模型名。
							if found.ModelAliases == nil {
								found.ModelAliases = make(map[string]string)
							}
							found.ModelAliases[alias] = entry.ProviderName
							if i := strings.IndexByte(alias, ':'); i >= 0 {
								found.ModelAliases[alias[i+1:]] = entry.ProviderName
							} else {
								found.ModelAliases[alias] = entry.ProviderName
							}
							continue
						}
						// 别名 "provider:model" → 裸模型名入路由表
						if i := strings.IndexByte(alias, ':'); i >= 0 {
							found.Models = append(found.Models, alias[i+1:])
						} else {
							found.Models = append(found.Models, alias)
						}
					}
					for _, g := range groups {
						routes = append(routes, *g.rt)
					}
				}
				dp := ""
				if i := strings.IndexByte(cfg.ModelAlias, ':'); i > 0 {
					dp = cfg.ModelAlias[:i]
				}
				return routes, dp
			}
			routes, defaultProvider := buildRoutes(botCfg)
			gwStateDir := basedir.ResolveDefault("", ".")
			if jsonCfg != nil && jsonCfg.StateDir != "" {
				gwStateDir = jsonCfg.StateDir
			}
			srv, err := llmgw.NewServer(routes, defaultProvider, filepath.Join(gwStateDir, "llm-gateway"))
			if err != nil {
				return err
			}
			// 配置热加载: providers / models / proxy / apiKey 改了原地换路由表。
			// 用 SetRoutes 而不是重建 Server —— 重建会丢掉已建的直连与代理连接池。
			{
				cfgPath, _ := feishu.ResolveJSONConfigPath(gwConfigPath)
				hotreload.WatchConfig(cfgPath, 5*time.Second, "llm-gateway", func(path string) error {
					c, e := feishu.LoadJSONConfig(path)
					if e != nil || c == nil {
						return fmt.Errorf("重新加载失败: %v", e)
					}
					nc := feishu.DefaultBotConfig()
					c.ApplyToBot(nc)
					nr, ndp := buildRoutes(nc)
					return srv.SetRoutes(nr, ndp)
				})
			}
			fmt.Printf("[llm-gateway] 监听 %s | providers=%d 默认=%s\n", gwAddr, len(routes), defaultProvider)
			return http.ListenAndServe(gwAddr, srv.Handler())
		},
	}
	cmd.Flags().StringVar(&gwAddr, "addr", "127.0.0.1:18081", "监听地址")
	cmd.Flags().StringVar(&gwConfigPath, "config", "", "JSON 配置文件 (含 providers)")
	return cmd
}

// dashboardCmd 构造 dashboard 父命令: 挂 run/start/stop/status/open 五个子命令。
//
// 无子命令时等价于 run —— 兼容旧行为 (旧版只有 `claude-go dashboard` 一种用法)。
func dashboardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dashboard",
		Short: "本地 Web Dashboard (只读可视化)",
		Long: `本地 Dashboard 聚合展示 claude-go 的运行状态与质量数据:

  • 团队运行 (workflow / stages / 对抗循环 Eval / 时间线 / 产出)
  • 持续观测指标 (team / evolution / dreaming / memory / task, 含趋势与 CSV 导出)
  • Cron 定时任务 (最近执行、成功率)
  • Dreaming 记忆整理 (压缩率、dream 日志、topic treemap)
  • Evolution 进化机制 (经验库、轨迹、质量分布、热力图)
  • 智能诊断 (本地规则, 不经 LLM)
  • 多项目切换 (扫描父级或自定义 root)

默认仅监听 127.0.0.1, 不暴露到外网。所有数据均来自本地 .claude-go/ 目录,
与 feishu bot 共用同一份数据 (通过 basedir.ResolveDefault(stateDir, cwd) 解析)。

Dashboard 写入范围有限且只在自己子目录:
  • .claude-go/backups/            (用户触发的备份归档)
  • .claude-go/.dashboard/actions  (UI 动作队列, 由 bot 消费)
  • .claude-go/.dashboard/triggers (LLM 异步诊断任务)

子命令:
  run       前台运行 (默认, 按 Ctrl+C 退出)
  start     后台启动 (daemon), pid 记录在 .claude-go/.dashboard/dashboard.pid
  stop      停止后台进程
  status    查看后台进程状态
  open      打开浏览器访问当前运行的 Dashboard`,
		Example: `  claude-go dashboard             # 前台运行 (默认)
  claude-go dashboard start       # 后台启动
  claude-go dashboard status      # 查看状态
  claude-go dashboard stop        # 停止
  claude-go dashboard open        # 浏览器打开`,
	}
	cmd.AddCommand(dashboardRunCmd())
	cmd.AddCommand(dashboardStartCmd())
	cmd.AddCommand(dashboardStopCmd())
	cmd.AddCommand(dashboardStatusCmd())
	cmd.AddCommand(dashboardOpenCmd())

	// 兼容旧行为: 无子命令时等价于 run (保留 flags 传参)
	var (
		addr       string
		port       int
		stateDir   string
		noOpen     bool
		configPath string
	)
	cmd.Flags().StringVar(&addr, "addr", "", "监听地址 (如 127.0.0.1:7777), 与 --port 二选一")
	cmd.Flags().IntVar(&port, "port", 7777, "监听端口 (默认绑定 127.0.0.1)")
	cmd.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认从 --config 的 stateDir/cwd 推导, 兜底 <CWD>/.claude-go)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "不自动打开浏览器")
	cmd.Flags().StringVar(&configPath, "config", "", "JSON 配置文件路径 (与 feishu bot 共用同一 stateDir/cwd 解析规则)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		return runDashboardForeground(addr, port, stateDir, noOpen, configPath)
	}
	return cmd
}

// dashboardRunCmd 构造 dashboard run 子命令: 前台运行, 端口被占时自动顺延。
func dashboardRunCmd() *cobra.Command {
	var (
		addr       string
		port       int
		stateDir   string
		noOpen     bool
		configPath string
	)
	c := &cobra.Command{
		Use:   "run",
		Short: "前台运行 Dashboard (Ctrl+C 退出)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDashboardForeground(addr, port, stateDir, noOpen, configPath)
		},
	}
	c.Flags().StringVar(&addr, "addr", "", "监听地址 (如 127.0.0.1:7777)")
	c.Flags().IntVar(&port, "port", 7777, "监听端口 (自动顺延至可用)")
	c.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认从 --config 的 stateDir/cwd 推导, 兜底 <CWD>/.claude-go)")
	c.Flags().BoolVar(&noOpen, "no-open", false, "不自动打开浏览器")
	c.Flags().StringVar(&configPath, "config", "", "JSON 配置文件路径 (与 feishu bot 共用同一 stateDir/cwd 解析规则)")
	return c
}

// dashboardStartCmd 构造 dashboard start 子命令: 以 setsid 派生子进程做后台运行并写 pid 文件。
//
// 就绪判据是轮询 /api/health (最长 5s) 而不是"子进程还活着": 进程起来了但端口没监听
// 是常见的失败形态, 只看进程存在会把这种失败报成启动成功。超时则清掉 pid 文件。
func dashboardStartCmd() *cobra.Command {
	var (
		addr       string
		port       int
		stateDir   string
		noOpen     bool
		configPath string
	)
	c := &cobra.Command{
		Use:   "start",
		Short: "后台启动 Dashboard (daemon)",
		RunE: func(cmd *cobra.Command, args []string) error {
			// 与 feishu bot 完全一致的 stateDir 解析, 保证 daemon 和前台 run 用同一份数据目录。
			info, err := resolveDashStateDir(stateDir, configPath)
			if err != nil {
				return err
			}
			printDashStateDirInfo(info, "Dashboard/start")
			resolved := info.Resolved
			// 已在跑则拒绝
			if st, _ := dashboard.QueryStatus(resolved); st.Running {
				fmt.Printf("已在运行: pid=%d %s\n", st.PID, st.URL)
				return nil
			}
			freePort := dashboard.FindFreePort(port)
			bindAddr := addr
			if bindAddr == "" {
				bindAddr = fmt.Sprintf("127.0.0.1:%d", freePort)
			}
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			logPath := dashboard.LogFilePath(resolved)
			logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				return fmt.Errorf("打开日志: %w", err)
			}
			defer logFile.Close()

			// 启动子进程: claude-go dashboard run --addr ... --state-dir ... --no-open
			args2 := []string{"dashboard", "run",
				"--addr", bindAddr,
				"--state-dir", resolved,
				"--no-open",
			}
			if configPath != "" {
				absConfig, _ := filepath.Abs(configPath)
				args2 = append(args2, "--config", absConfig)
			}
			subCmd := exec.Command(exe, args2...)
			subCmd.Stdout = logFile
			subCmd.Stderr = logFile
			subCmd.Stdin = nil
			// detach: 新 session, 让父退出后子进程继续运行
			subCmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			subCmd.Env = append(os.Environ(), "CLAUDE_GO_DASHBOARD_DAEMON=1")
			if err := subCmd.Start(); err != nil {
				return fmt.Errorf("启动失败: %w", err)
			}
			// 写 pid 文件
			_ = dashboard.WritePIDFile(resolved, dashboard.PIDFile{
				PID:       subCmd.Process.Pid,
				Port:      freePort,
				Addr:      bindAddr,
				StartedAt: time.Now(),
				StateDir:  resolved,
				LogFile:   logPath,
			})
			// 等待子进程就绪 (轮询 /api/health, 最长 5s)
			healthURL := fmt.Sprintf("http://%s/api/health", bindAddr)
			ready := false
			for i := 0; i < 50; i++ {
				time.Sleep(100 * time.Millisecond)
				resp, err := http.Get(healthURL)
				if err == nil && resp.StatusCode == http.StatusOK {
					resp.Body.Close()
					ready = true
					break
				}
				if err == nil {
					resp.Body.Close()
				}
			}
			if !ready {
				// 子进程可能崩溃, 清理 pid 文件
				dashboard.RemovePIDFile(resolved)
				return fmt.Errorf("Dashboard 启动超时, 子进程未就绪 (PID=%d), 请查看日志: %s", subCmd.Process.Pid, logPath)
			}
			fmt.Printf("\n🚀 Dashboard 已后台启动\n")
			fmt.Printf("   URL      : http://%s\n", bindAddr)
			fmt.Printf("   PID      : %d\n", subCmd.Process.Pid)
			fmt.Printf("   StateDir : %s\n", resolved)
			fmt.Printf("   Log      : %s\n", logPath)
			fmt.Printf("   停止     : claude-go dashboard stop\n\n")
			if !noOpen {
				_ = openBrowser("http://" + bindAddr)
			}
			return nil
		},
	}
	c.Flags().StringVar(&addr, "addr", "", "监听地址 (如 0.0.0.0:7777), 与 --port 二选一")
	c.Flags().IntVar(&port, "port", 7777, "期望端口 (占用时自动顺延)")
	c.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认从 --config 的 stateDir/cwd 推导, 兜底 <CWD>/.claude-go)")
	c.Flags().BoolVar(&noOpen, "no-open", false, "不自动打开浏览器")
	c.Flags().StringVar(&configPath, "config", "", "JSON 配置文件路径 (与 bot/run 共用同一 stateDir 解析规则)")
	return c
}

// dashboardStopCmd 构造 dashboard stop 子命令: 按 pid 文件停掉后台进程并清理残留。
func dashboardStopCmd() *cobra.Command {
	var (
		stateDir   string
		configPath string
	)
	c := &cobra.Command{
		Use:   "stop",
		Short: "停止后台 Dashboard 进程",
		RunE: func(cmd *cobra.Command, args []string) error {
			// 必须与 start 用同一份解析逻辑, 否则 pid 文件找不到会导致 "残留" 进程无法清理。
			info, err := resolveDashStateDir(stateDir, configPath)
			if err != nil {
				return err
			}
			resolved := info.Resolved
			st, err := dashboard.StopDaemon(resolved)
			if err != nil {
				return err
			}
			if st.PID == 0 {
				fmt.Println("没有运行中的 Dashboard 后台进程")
				return nil
			}
			fmt.Printf("已停止 Dashboard (pid=%d)\n", st.PID)
			return nil
		},
	}
	c.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认从 --config 的 stateDir/cwd 推导, 兜底 <CWD>/.claude-go)")
	c.Flags().StringVar(&configPath, "config", "", "JSON 配置文件路径 (与 bot/run/start 共用同一 stateDir 解析规则)")
	return c
}

// dashboardStatusCmd 构造 dashboard status 子命令: 打印后台进程状态 (支持 --json)。
//
// 未运行但 pid 文件仍在时**同时报出残留 PID** 并提示用 stop 清理 —— 只报"未运行"会
// 让人以为没有遗留物。
func dashboardStatusCmd() *cobra.Command {
	var (
		stateDir   string
		configPath string
		asJSON     bool
	)
	c := &cobra.Command{
		Use:   "status",
		Short: "查看后台 Dashboard 状态",
		RunE: func(cmd *cobra.Command, args []string) error {
			info, err := resolveDashStateDir(stateDir, configPath)
			if err != nil {
				return err
			}
			resolved := info.Resolved
			st, _ := dashboard.QueryStatus(resolved)
			if asJSON {
				b, _ := json.MarshalIndent(st, "", "  ")
				fmt.Println(string(b))
				return nil
			}
			if !st.Running {
				fmt.Println("状态      : 未运行")
				if st.PID > 0 {
					fmt.Printf("残留 PID  : %d (可能已崩溃, 使用 stop 清理)\n", st.PID)
				}
				fmt.Printf("StateDir  : %s\n", resolved)
				return nil
			}
			fmt.Println("状态      : 运行中")
			fmt.Printf("PID       : %d\n", st.PID)
			fmt.Printf("URL       : %s\n", st.URL)
			fmt.Printf("Uptime    : %s\n", st.Uptime)
			fmt.Printf("StateDir  : %s\n", st.StateDir)
			if st.LogFile != "" {
				fmt.Printf("Log       : %s\n", st.LogFile)
			}
			return nil
		},
	}
	c.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认从 --config 的 stateDir/cwd 推导, 兜底 <CWD>/.claude-go)")
	c.Flags().StringVar(&configPath, "config", "", "JSON 配置文件路径 (与 bot/run/start 共用同一 stateDir 解析规则)")
	c.Flags().BoolVar(&asJSON, "json", false, "以 JSON 输出")
	return c
}

// dashboardOpenCmd 构造 dashboard open 子命令: 用系统默认浏览器打开当前运行的 Dashboard。
func dashboardOpenCmd() *cobra.Command {
	var (
		stateDir   string
		configPath string
	)
	c := &cobra.Command{
		Use:   "open",
		Short: "在浏览器打开当前运行的 Dashboard",
		RunE: func(cmd *cobra.Command, args []string) error {
			info, err := resolveDashStateDir(stateDir, configPath)
			if err != nil {
				return err
			}
			resolved := info.Resolved
			st, _ := dashboard.QueryStatus(resolved)
			if !st.Running {
				return fmt.Errorf("没有运行中的 Dashboard, 请先执行: claude-go dashboard start")
			}
			return openBrowser(st.URL)
		},
	}
	c.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认从 --config 的 stateDir/cwd 推导, 兜底 <CWD>/.claude-go)")
	c.Flags().StringVar(&configPath, "config", "", "JSON 配置文件路径 (与 bot/run/start 共用同一 stateDir 解析规则)")
	return c
}

// backupCmd 备份 / 恢复 .claude-go 运行态关键数据。
//
// 覆盖: teams/, memory/, metrics/, evolution/, swarm_intel/,
//
//	tasks.json, cron_jobs.json, blackboard.json, config.json 等
//
// 归档路径: <stateDir>/backups/<timestamp>-<label>.tar.gz
func backupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "备份与恢复 .claude-go 运行态 (团队/记忆/指标/进化/群体智能)",
		Long: `claude-go backup 是灾难恢复 & 跨机迁移通道:

  create   把关键数据 tar.gz 归档到 .claude-go/backups/
  list     列出已有归档 (时间/大小/label)
  restore  从归档恢复 (默认先产生一个 safety 快照, 再覆盖)
  delete   删除指定归档

设计原则:
  • 纯本地, 无网络依赖
  • 归档可直接拷贝到另一台机器再 restore
  • restore 前默认会自动 safety-before-restore 备份一份当前现场`,
		Example: `  # 创建一次带标签的快照
  claude-go backup create --label weekly-snapshot

  # 只列出
  claude-go backup list

  # 从指定归档恢复 (路径必须在 .claude-go/backups/ 下)
  claude-go backup restore --path .claude-go/backups/20260418-120000-weekly-snapshot.tar.gz

  # 删除归档
  claude-go backup delete --path .claude-go/backups/xxx.tar.gz`,
	}
	cmd.AddCommand(backupCreateCmd())
	cmd.AddCommand(backupListCmd())
	cmd.AddCommand(backupRestoreCmd())
	cmd.AddCommand(backupDeleteCmd())
	return cmd
}

// resolveStateDir 用当前工作目录兜底解析 stateDir (只看 CLI 旗标与 cwd, 不读配置文件)。
//
// 注意：它**看不到** config.json 里写的 stateDir —— 生产上那份配置才是真正的状态目录,
// 所以需要完整语义的调用点应当先走 loadRuntimeJSONConfig 再回落本函数 (见 rolesCmd)。
func resolveStateDir(stateDir string) string {
	cwd, _ := os.Getwd()
	return basedir.ResolveDefault(stateDir, cwd)
}

// backupCreateCmd 构造 backup create 子命令: 把运行态关键数据打包成 tar.gz 归档。
func backupCreateCmd() *cobra.Command {
	var (
		stateDir       string
		label          string
		outPath        string
		includeReports bool
	)
	c := &cobra.Command{
		Use:   "create",
		Short: "创建一次备份归档",
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := runBackupCreate(resolveStateDir(stateDir), label, outPath, includeReports)
			if err != nil {
				return err
			}
			fmt.Printf("\n✅ 已创建备份\n")
			fmt.Printf("   归档     : %s\n", res.Path)
			fmt.Printf("   文件数   : %d\n", res.FileCount)
			fmt.Printf("   大小     : %.2f MB\n", float64(res.Size)/1024.0/1024.0)
			fmt.Printf("   标签     : %s\n", res.Label)
			fmt.Printf("   子系统   : %s\n", strings.Join(res.Targets, ", "))
			return nil
		},
	}
	c.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认 .claude-go)")
	c.Flags().StringVar(&label, "label", "manual", "标签 (只保留 [-_a-zA-Z0-9])")
	c.Flags().StringVar(&outPath, "out", "", "自定义输出路径 (默认 stateDir/backups/<ts>-<label>.tar.gz)")
	c.Flags().BoolVar(&includeReports, "include-reports", true, "是否包含 team/*/REPORT.md")
	return c
}

// backupListCmd 构造 backup list 子命令: 列出已有归档的时间/大小/标签。
func backupListCmd() *cobra.Command {
	var stateDir string
	var asJSON bool
	c := &cobra.Command{
		Use:   "list",
		Short: "列出所有备份归档",
		RunE: func(cmd *cobra.Command, args []string) error {
			list, err := runBackupList(resolveStateDir(stateDir))
			if err != nil {
				return err
			}
			if asJSON {
				b, _ := json.MarshalIndent(list, "", "  ")
				fmt.Println(string(b))
				return nil
			}
			if len(list) == 0 {
				fmt.Println("(暂无备份)")
				return nil
			}
			fmt.Printf("%-30s %-14s %-10s %s\n", "TIME", "SIZE(MB)", "LABEL", "PATH")
			for _, e := range list {
				fmt.Printf("%-30s %-14.2f %-10s %s\n",
					e.CreatedAt.Format(time.RFC3339),
					float64(e.Size)/1024.0/1024.0,
					e.Label,
					e.Path)
			}
			return nil
		},
	}
	c.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认 .claude-go)")
	c.Flags().BoolVar(&asJSON, "json", false, "以 JSON 输出")
	return c
}

// backupRestoreCmd 构造 backup restore 子命令: 从归档恢复, 默认先自动打一份安全快照。
func backupRestoreCmd() *cobra.Command {
	var (
		stateDir    string
		path        string
		skipSafety  bool
		noOverwrite bool
	)
	c := &cobra.Command{
		Use:   "restore",
		Short: "从归档恢复 (默认先 safety 快照再覆盖)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if path == "" {
				return fmt.Errorf("--path 必填 (一般位于 .claude-go/backups/)")
			}
			res, err := runBackupRestore(resolveStateDir(stateDir), path, skipSafety, !noOverwrite)
			if err != nil {
				return err
			}
			fmt.Printf("\n✅ 已恢复\n")
			fmt.Printf("   文件数   : %d\n", res.RestoredFiles)
			if res.SafetyBackup != "" {
				fmt.Printf("   安全快照 : %s\n", res.SafetyBackup)
			}
			if res.Manifest != nil {
				fmt.Printf("   源快照   : %s (label=%s)\n",
					res.Manifest.CreatedAt.Format(time.RFC3339),
					res.Manifest.Label)
			}
			return nil
		},
	}
	c.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认 .claude-go)")
	c.Flags().StringVar(&path, "path", "", "归档路径 (.tar.gz)")
	c.Flags().BoolVar(&skipSafety, "skip-safety-backup", false, "恢复前跳过 safety 快照 (不推荐)")
	c.Flags().BoolVar(&noOverwrite, "no-overwrite", false, "冲突时保留现有文件 (默认覆盖)")
	return c
}

// backupDeleteCmd 构造 backup delete 子命令: 删除指定归档文件。
func backupDeleteCmd() *cobra.Command {
	var stateDir, path string
	c := &cobra.Command{
		Use:   "delete",
		Short: "删除指定备份归档",
		RunE: func(cmd *cobra.Command, args []string) error {
			if path == "" {
				return fmt.Errorf("--path 必填")
			}
			return runBackupDelete(resolveStateDir(stateDir), path)
		},
	}
	c.Flags().StringVar(&stateDir, "state-dir", "", "数据根目录 (默认 .claude-go)")
	c.Flags().StringVar(&path, "path", "", "归档路径")
	return c
}

// ---- backup adapters (使用 pkg/backup) ----

type backupCreateSummary struct {
	Path      string
	Size      int64
	FileCount int
	Label     string
	Targets   []string
}

// runBackupCreate 执行一次备份, 把 backup 包的返回压成 CLI 展示用的摘要。
func runBackupCreate(stateDir, label, out string, includeReports bool) (*backupCreateSummary, error) {
	res, err := backup.Create(backup.CreateOptions{
		StateDir:       stateDir,
		OutPath:        out,
		Label:          label,
		IncludeReports: includeReports,
	})
	if err != nil {
		return nil, err
	}
	return &backupCreateSummary{
		Path:      res.Path,
		Size:      res.Size,
		FileCount: res.Manifest.FileCount,
		Label:     res.Manifest.Label,
		Targets:   res.Manifest.Targets,
	}, nil
}

// runBackupList 列出 stateDir 下的全部备份归档 (backup.List 的薄包装)。
func runBackupList(stateDir string) ([]backup.ListEntry, error) {
	return backup.List(stateDir)
}

// runBackupRestore 从归档恢复 (backup.Restore 的薄包装); skipSafety 跳过恢复前快照, overwrite 允许覆盖。
func runBackupRestore(stateDir, path string, skipSafety, overwrite bool) (*backup.RestoreResult, error) {
	return backup.Restore(backup.RestoreOptions{
		StateDir:         stateDir,
		ArchivePath:      path,
		SkipSafetyBackup: skipSafety,
		Overwrite:        overwrite,
	})
}

// runBackupDelete 删除一个归档文件并在成功后打印路径。
func runBackupDelete(stateDir, path string) error {
	if err := backup.Delete(stateDir, path); err != nil {
		return err
	}
	fmt.Printf("已删除: %s\n", path)
	return nil
}

// dashStateDirInfo 记录 Dashboard StateDir 的解析结果及数据来源,
// 便于启动日志透明展示 "为什么 stateDir 最终是这个值"。
type dashStateDirInfo struct {
	Resolved      string             // 最终路径 (basedir.ResolveDefault 的输出)
	StateDirInput string             // 参与解析的 stateDir (CLI 或 JSON.stateDir)
	StateDirFrom  string             // "cli" / "json.stateDir" / "json.dashboard.stateDir(deprecated)" / ""
	CwdInput      string             // 参与解析的 cwd
	CwdFrom       string             // "json.cwd" / "os.getwd"
	JSONCfg       *feishu.JSONConfig // 预加载的 JSON 配置 (供调用方复用)
	ConfigPath    string             // 实际生效的配置文件路径
	Warnings      []string           // 例如 dashboard.stateDir 废弃提示
}

// botAPIURL 从配置中解析 feishu bot 的 wiki API URL，供 standalone dashboard 转发 team 操作。
// 返回空字符串表示未配置 wiki API 端口。
func botAPIURL(cfg *feishu.JSONConfig) string {
	if cfg == nil || cfg.Wiki == nil || cfg.Wiki.APIPort == 0 {
		return ""
	}
	return fmt.Sprintf("http://127.0.0.1:%d", cfg.Wiki.APIPort)
}

// resolveDashStateDir 统一 Dashboard 所有子命令 (run/start/stop/status/open) 的
// StateDir 解析规则, 与飞书 bot 保持完全一致 (basedir.ResolveDefault(StateDir, Cwd)):
//
//	优先级:
//	  stateDir:  CLI --state-dir
//	             > JSON.stateDir (顶层, 与 bot 共用)
//	             > JSON.dashboard.stateDir (已废弃, 打警告)
//	  cwd:       JSON.cwd (与 bot 共用)
//	             > os.Getwd() (进程当前目录)
//	  resolved:  basedir.ResolveDefault(stateDir, cwd)
//	             → stateDir 非空则直接用; 否则 cwd/.claude-go
//
// 这样可以保证:
//  1. 只设置 config.cwd 时, Dashboard 的 StateDir 与 bot 完全对齐 (cwd/.claude-go)
//  2. 独立运行 `claude-go dashboard run -c xxx.json` 也能正确解析到 bot 的数据目录
//  3. backups/.dashboard/actions/.dashboard/triggers 都落在与 bot 一致的位置
//
// configPath 为空时会沿用 feishu.LoadJSONConfig 的自动发现规则
// (./claude-go.json / ./config/claude-go.json / ~/.claude-go/config/config.json / ~/.claude-go/config.json)。
func resolveDashStateDir(cliStateDir, configPath string) (*dashStateDirInfo, error) {
	if configPath == "" {
		configPath = flagConfig
	}
	jsonCfg, err := feishu.LoadJSONConfig(configPath)
	if err != nil && configPath != "" {
		return nil, fmt.Errorf("加载配置文件失败: %w", err)
	}

	info := &dashStateDirInfo{
		JSONCfg:    jsonCfg,
		ConfigPath: configPath,
	}

	switch {
	case cliStateDir != "":
		info.StateDirInput = cliStateDir
		info.StateDirFrom = "cli"
	case jsonCfg != nil && jsonCfg.StateDir != "":
		info.StateDirInput = jsonCfg.StateDir
		info.StateDirFrom = "json.stateDir"
	case jsonCfg != nil && jsonCfg.Dashboard != nil && jsonCfg.Dashboard.StateDir != "":
		info.StateDirInput = jsonCfg.Dashboard.StateDir
		info.StateDirFrom = "json.dashboard.stateDir(deprecated)"
		info.Warnings = append(info.Warnings,
			"dashboard.stateDir 已废弃, 请改用顶层 stateDir (或留空自动取 cwd/.claude-go), 以便与 feishu bot 共用数据目录")
	}

	// 即使 CLI / 顶层 stateDir 已指定, 如果 dashboard.stateDir 同时存在也要提醒,
	// 避免用户误以为它仍然生效。
	if info.StateDirFrom != "json.dashboard.stateDir(deprecated)" &&
		jsonCfg != nil && jsonCfg.Dashboard != nil && jsonCfg.Dashboard.StateDir != "" {
		info.Warnings = append(info.Warnings,
			fmt.Sprintf("已忽略 dashboard.stateDir=%q (已废弃), 实际使用 %s", jsonCfg.Dashboard.StateDir, info.StateDirFrom))
	}

	if jsonCfg != nil && jsonCfg.Cwd != "" {
		info.CwdInput = jsonCfg.Cwd
		info.CwdFrom = "json.cwd"
	} else {
		info.CwdInput, _ = os.Getwd()
		info.CwdFrom = "os.getwd"
	}

	info.Resolved = basedir.ResolveDefault(info.StateDirInput, info.CwdInput)
	return info, nil
}

// printDashStateDirInfo 把 stateDir 解析过程透明输出到 stderr,
// 便于排查 "bot 和 dashboard 数据目录对不上" 类问题。
// label 用于区分调用者 (dashboard run / dashboard start / ...)。
func printDashStateDirInfo(info *dashStateDirInfo, label string) {
	if info == nil {
		return
	}
	for _, w := range info.Warnings {
		fmt.Fprintf(os.Stderr, "[%s] ⚠️  %s\n", label, w)
	}
	if info.ConfigPath != "" {
		fmt.Fprintf(os.Stderr, "[%s] 配置文件   : %s\n", label, info.ConfigPath)
	}
	if info.StateDirFrom != "" {
		fmt.Fprintf(os.Stderr, "[%s] stateDir   : %s  (来源: %s)\n", label, info.Resolved, info.StateDirFrom)
	} else {
		fmt.Fprintf(os.Stderr, "[%s] stateDir   : %s  (默认: %s/.claude-go, 来源=%s)\n",
			label, info.Resolved, info.CwdInput, info.CwdFrom)
	}
}

// runDashboardForeground 前台阻塞运行 dashboard。
func runDashboardForeground(addr string, port int, stateDir string, noOpen bool, configPath string) error {
	// StateDir / cwd 与飞书 bot 完全一致的解析规则, 避免数据目录错位。
	info, err := resolveDashStateDir(stateDir, configPath)
	if err != nil {
		return err
	}
	jsonCfg := info.JSONCfg

	// 让 dashboard 内部 LLM 解析器能找到配置文件
	if configPath != "" {
		_ = os.Setenv("CLAUDE_GO_CONFIG", configPath)
	}

	// addr/port/noOpen: CLI > JSON.dashboard
	if jsonCfg != nil && jsonCfg.Dashboard != nil {
		if addr == "" && jsonCfg.Dashboard.Addr != "" {
			addr = jsonCfg.Dashboard.Addr
		}
		if port == 7777 && jsonCfg.Dashboard.Port > 0 {
			port = jsonCfg.Dashboard.Port
		}
		if !noOpen && jsonCfg.Dashboard.NoOpen {
			noOpen = true
		}
	}

	resolved := info.Resolved
	printDashStateDirInfo(info, "Dashboard")

	bindAddr := addr
	if bindAddr == "" {
		if port == 0 {
			port = 7777
		}
		free := dashboard.FindFreePort(port)
		bindAddr = fmt.Sprintf("127.0.0.1:%d", free)
	}

	// 启动 LLM 调用指标采集 (全局钩子): 所有 api.Client 的调用都会落盘到
	// {stateDir}/metrics/llm.jsonl, dashboard 展示统一的 LLM token/质量视图。
	metrics.InitGlobalLLMCollector(resolved)

	srv := dashboard.NewServer(dashboard.Config{
		StateDir:  resolved,
		Addr:      bindAddr,
		CacheTTL:  2 * time.Second,
		BotAPIURL: botAPIURL(jsonCfg),
	})

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	url := fmt.Sprintf("http://%s", bindAddr)
	if os.Getenv("CLAUDE_GO_DASHBOARD_DAEMON") == "" {
		fmt.Printf("\n🚀 Claude-Go Dashboard 已启动\n")
		fmt.Printf("   URL       : %s\n", url)
		fmt.Printf("   StateDir  : %s\n", resolved)
		fmt.Printf("   Mode      : 只读\n")
		fmt.Printf("   按 Ctrl+C 退出\n\n")
		if !noOpen {
			_ = openBrowser(url)
		}
	} else {
		fmt.Printf("[dashboard daemon] url=%s stateDir=%s\n", url, resolved)
	}

	select {
	case <-ctx.Done():
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutdownCancel()
		if err := srv.Stop(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		return nil
	case err := <-errCh:
		return err
	}
}

// openBrowser 用系统默认浏览器打开 URL (macOS 走 open, 其余走 xdg-open)。
//
// 只看 /usr/bin/open 是否存在来判平台, 不读 runtime.GOOS —— 在非 macOS 上装了
// 同名工具时会走错分支。返回的 error 只代表"启动器起不来", 不代表浏览器打开了页面。
func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch {
	case fileExists("/usr/bin/open"):
		cmd = exec.Command("open", url)
	case fileExists("/usr/bin/xdg-open"), fileExists("/usr/local/bin/xdg-open"):
		cmd = exec.Command("xdg-open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

// fileExists 判断路径存在 (目录也算); 权限不足等错误一律当作"不存在"。
func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// normalizeProviderModelAlias 剥掉 "provider:" 前缀只留裸模型名; 无前缀或任一段为空时原样返回。
//
// 注意：按**第一个**冒号切分, 故 "ollama:gemma4:26b" 会得到 "gemma4:26b" (正确),
// 而裸名本身就含冒号的本地模型若被误当成前缀形式, 结果会不对 —— 判据是"冒号前段是否
// 等于已路由的 provider 名", 本函数拿不到 provider, 因此不做该判定 (见 llmgw 出站剥壳)。
func normalizeProviderModelAlias(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return model
	}
	parts := strings.SplitN(model, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return model
	}
	return parts[1]
}

// loadRuntimeJSONConfig 按六环查找链解析并加载运行时 JSON 配置, 返回 (配置, 实际路径, 错误)。
//
// 配置不存在是正常情况 (返回 nil 配置而非错误); 只有文件存在但读/解析失败才报错。
func loadRuntimeJSONConfig() (*feishu.JSONConfig, string, error) {
	cfg, path, _, err := loadRuntimeJSONConfigWithOrigin()
	return cfg, path, err
}

// applySearchConfig 把 config.json 的 search 段注入进程级检索数据面。
//
// 数据面是 sync.Once 单例 (builtin.DefaultDataStack), 一旦装配就不再重读配置,
// 所以必须在任何工具注册/搜索调用之前注入。入口刻意有两处:
//   - 根命令 PersistentPreRun: search-mcp-server、tools 等不走 buildEngine 的子命令;
//   - buildEngine: run/chat/continue 的实际运行路径 (测试里直接调 buildEngine 也覆盖)。
//
// 两处注入同一份配置, 幂等。传空值会清除旧值并回退到环境变量, 避免热加载时
// 把上一次配置的 token 留在进程里。
func applySearchConfig(cfg *feishu.JSONConfig) {
	if cfg != nil && cfg.Search != nil {
		search.SetGitHubToken(cfg.Search.GitHubToken)
		return
	}
	search.SetGitHubToken("")
}

// loadRuntimeJSONConfigWithOrigin 同 loadRuntimeJSONConfig, 额外返回命中的环节名。
//
// 环节名只给装配自报用 (pkg/assembly.ConfigSource.Origin): 查找链有六环, 出问题时
// "你改的不是它读的那一份"是最常见的浪费, 而两条路径都是合法存在的文件, 只给路径
// 看不出谁赢了。选哪一份的逻辑只有 ResolveJSONConfigPathWithOrigin 一处, 两条入口
// 不可能在这里分叉。
func loadRuntimeJSONConfigWithOrigin() (*feishu.JSONConfig, string, string, error) {
	path, origin, err := feishu.ResolveJSONConfigPathWithOrigin(flagConfig)
	if err != nil {
		return nil, "", origin, err
	}
	if path == "" {
		return nil, "", origin, nil
	}
	cfg, err := feishu.LoadJSONConfig(path)
	if err != nil {
		return nil, path, origin, err
	}
	return cfg, path, origin, nil
}

// resolveRuntimeModelConfig 从配置的 providers 段解析出本次运行要用的模型; 第二个返回值表示是否真的解析出了 provider。
//
// 三种形态各自处理: preferredModel 为空或等于内置默认值 → 直接用配置里的默认解析结果;
// 不带 ":" 的名字 → 只换别名/provider 名, 保留默认的 baseURL 与凭证 (即"换标签不换连接");
// 带 ":" 的名字 → 把它当默认别名重跑一次解析, 并清空 fallback 与 plans —— 显式指定
// 模型时不该再被配置里的兜底链劫持到别的模型上。
func resolveRuntimeModelConfig(jsonCfg *feishu.JSONConfig, preferredModel string) (modelconfig.ResolvedConfig, bool, error) {
	if jsonCfg == nil || len(jsonCfg.Providers) == 0 {
		return modelconfig.ResolvedConfig{}, false, nil
	}

	cfgJSON := jsonCfg.ToModelConfigJSON()
	_, resolver, err := modelconfig.LoadFromConfig(cfgJSON)
	if err != nil {
		return modelconfig.ResolvedConfig{}, false, err
	}

	preferredModel = strings.TrimSpace(preferredModel)
	defaultResolved := resolver.Resolve("", "")
	if preferredModel == "" || preferredModel == "qwen3.5-plus" {
		return defaultResolved, defaultResolved.ProviderName != "", nil
	}

	if !strings.Contains(preferredModel, ":") {
		if defaultResolved.ProviderName != "" {
			defaultResolved.Alias = preferredModel
			defaultResolved.ProviderName = preferredModel
			defaultResolved.FallbackModels = nil
			defaultResolved.FallbackBaseURL = ""
			defaultResolved.FallbackAPIKey = ""
			return defaultResolved, true, nil
		}
		return modelconfig.ResolvedConfig{Alias: preferredModel, ProviderName: preferredModel}, true, nil
	}

	cfgJSON.AI.GlobalConfig.DefaultModelAlias = preferredModel
	cfgJSON.AI.GlobalConfig.DefaultFallbackAliases = nil
	cfgJSON.AI.Plans = nil
	_, resolver, err = modelconfig.LoadFromConfig(cfgJSON)
	if err != nil {
		return modelconfig.ResolvedConfig{}, false, err
	}
	resolved := resolver.Resolve("", "")
	return resolved, resolved.ProviderName != "", nil
}

// advisorSectionFromConfig 返回配置中的 advisor 段, 优先 config.json, 回退项目级 settings.json。
func advisorSectionFromConfig(jsonCfg *feishu.JSONConfig, projectSettings *settings.Settings) *feishu.AdvisorSection {
	if jsonCfg != nil && jsonCfg.Advisor != nil {
		return jsonCfg.Advisor
	}
	if projectSettings != nil && projectSettings.Advisor != nil {
		return projectSettings.Advisor
	}
	return nil
}

// buildAdvisorClient 按 "--advisor flag > config advisor 段" 的优先级构造 advisor 模型客户端。
// 返回 ok=false 表示 advisor 未启用或配置无效 (无效时打印警告, 不阻断启动)。
func buildAdvisorClient(jsonCfg *feishu.JSONConfig, projectSettings *settings.Settings) (*api.Client, builtin.AdvisorOptions, bool) {
	opts := builtin.AdvisorOptions{}
	alias := ""
	if adv := advisorSectionFromConfig(jsonCfg, projectSettings); adv != nil {
		if adv.Enabled {
			alias = adv.ModelAlias
		}
		opts.MaxCallsPerSession = adv.MaxCallsPerSession
		opts.CooldownTurns = adv.CooldownTurns
		opts.MaxTranscriptTokens = adv.MaxTranscriptTokens
		opts.MaxOutputTokens = adv.MaxOutputTokens
	}
	if flagAdvisor != "" {
		if strings.EqualFold(flagAdvisor, "off") {
			return nil, opts, false
		}
		alias = flagAdvisor
	}
	if alias == "" {
		return nil, opts, false
	}

	advResolved, ok, err := resolveRuntimeModelConfig(jsonCfg, alias)
	if err != nil || !ok || advResolved.BaseURL == "" || advResolved.APIKey == "" || advResolved.ProviderName == "" {
		fmt.Fprintf(os.Stderr, "警告: advisor 别名 %q 解析失败 (请检查 providers 配置), advisor 已禁用\n", alias)
		return nil, opts, false
	}
	var client *api.Client
	if api.IsLocalEndpoint(advResolved.BaseURL) {
		client = api.NewOllamaClient(advResolved.BaseURL, advResolved.ProviderName)
		client.APIKey = advResolved.APIKey
	} else {
		client = api.NewClient(advResolved.BaseURL, advResolved.APIKey, advResolved.OutboundModelName())
	}
	client.Protocol = advResolved.Protocol
	client.ReasoningPlayback = advResolved.ReasoningPlayback
	client.ThinkingPolicy = advResolved.ThinkingPolicy
	client.SetProxy(advResolved.Proxy)
	client.Tag = "advisor"
	if advResolved.CallTimeoutSec > 0 {
		client.CallTimeout = time.Duration(advResolved.CallTimeoutSec) * time.Second
	}
	if advResolved.FirstTokenTimeoutSec != 0 {
		client.FirstTokenTimeout = time.Duration(advResolved.FirstTokenTimeoutSec) * time.Second
	}
	if flagDebug {
		fmt.Fprintf(os.Stderr, "[AdvisorTool] 已启用, advisor 模型: %s\n", alias)
	}
	return client, opts, true
}

// buildPlanClient 构造规划期独立模型客户端 (Tag=plan), 类似 advisor 独立客户端:
// 独立 provider/模型, 会话 plan flag ON (规划期) 时 queryLoop 全程路由到此客户端。
// alias 格式 "provider:model" 或短名; 解析失败时打印警告并返回 nil (不阻断启动)。
func buildPlanClient(jsonCfg *feishu.JSONConfig, alias string) (*api.Client, bool) {
	planResolved, ok, err := resolveRuntimeModelConfig(jsonCfg, alias)
	if err != nil || !ok || planResolved.BaseURL == "" || planResolved.APIKey == "" || planResolved.ProviderName == "" {
		fmt.Fprintf(os.Stderr, "警告: plan 模型别名 %q 解析失败 (请检查 providers 配置), 规划期将沿用主模型\n", alias)
		return nil, false
	}
	var client *api.Client
	if api.IsLocalEndpoint(planResolved.BaseURL) {
		client = api.NewOllamaClient(planResolved.BaseURL, planResolved.ProviderName)
		client.APIKey = planResolved.APIKey
	} else {
		client = api.NewClient(planResolved.BaseURL, planResolved.APIKey, planResolved.OutboundModelName())
	}
	client.Protocol = planResolved.Protocol
	client.ReasoningPlayback = planResolved.ReasoningPlayback
	client.ThinkingPolicy = planResolved.ThinkingPolicy
	client.SetProxy(planResolved.Proxy)
	client.Tag = "plan"
	if planResolved.CallTimeoutSec > 0 {
		client.CallTimeout = time.Duration(planResolved.CallTimeoutSec) * time.Second
	}
	if planResolved.FirstTokenTimeoutSec != 0 {
		client.FirstTokenTimeout = time.Duration(planResolved.FirstTokenTimeoutSec) * time.Second
	}
	if flagDebug {
		fmt.Fprintf(os.Stderr, "[PlanModel] 已启用, 规划期模型: %s\n", alias)
	}
	return client, true
}

// applyRuntimePromptDebug 把 prompt 调试落盘开关装配到 api.Client 上 (配置为底、环境变量覆盖)。
//
// 默认值 (500 文件 / 200MB / 采样率 1.0 / 脱敏开) 只在配置缺项时生效; 未启用时**一个字段
// 都不写**, 使 api.Client 保持零值 = 关闭。目录三级回落: 配置 > <stateDir>/prompt-debug >
// ~/.claude-go/prompt-debug > ./.claude-go/prompt-debug。
func applyRuntimePromptDebug(apiClient *api.Client, jsonCfg *feishu.JSONConfig) {
	if apiClient == nil {
		return
	}
	enabled := false
	dir := ""
	maxFiles := 500
	maxBytes := int64(200 * 1024 * 1024)
	sampleRate := 1.0
	redact := true
	stateDir := ""
	if jsonCfg != nil {
		stateDir = strings.TrimSpace(jsonCfg.StateDir)
		if jsonCfg.Engine != nil {
			if jsonCfg.Engine.PromptDebug != nil {
				enabled = *jsonCfg.Engine.PromptDebug
			}
			dir = strings.TrimSpace(jsonCfg.Engine.PromptDebugDir)
			if jsonCfg.Engine.PromptDebugMaxFiles > 0 {
				maxFiles = jsonCfg.Engine.PromptDebugMaxFiles
			}
			if jsonCfg.Engine.PromptDebugMaxBytes > 0 {
				maxBytes = jsonCfg.Engine.PromptDebugMaxBytes
			}
			if jsonCfg.Engine.PromptDebugSampleRate > 0 {
				sampleRate = jsonCfg.Engine.PromptDebugSampleRate
			}
			if jsonCfg.Engine.PromptDebugRedact != nil {
				redact = *jsonCfg.Engine.PromptDebugRedact
			}
		}
	}
	if env := strings.TrimSpace(os.Getenv("CLAUDE_GO_PROMPT_DEBUG")); env != "" {
		enabled = env == "1" || strings.EqualFold(env, "true") || strings.EqualFold(env, "yes") || strings.EqualFold(env, "on")
	}
	if envDir := strings.TrimSpace(os.Getenv("CLAUDE_GO_PROMPT_DEBUG_DIR")); envDir != "" {
		dir = envDir
	}
	if !enabled {
		return
	}
	if dir == "" {
		if stateDir == "" {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				stateDir = filepath.Join(home, ".claude-go")
			}
		}
		if stateDir == "" {
			stateDir = ".claude-go"
		}
		dir = filepath.Join(stateDir, "prompt-debug")
	}
	apiClient.PromptDebugEnabled = true
	apiClient.PromptDebugDir = dir
	apiClient.PromptDebugMaxFiles = maxFiles
	apiClient.PromptDebugMaxBytes = maxBytes
	apiClient.PromptDebugSampleRate = sampleRate
	apiClient.PromptDebugRedact = redact
}

// applyRuntimeSandboxConfig 把配置里的 sandbox 段与解析出的 stateDir 装进 pkg/sandbox 的全局配置。
//
// 副作用是全局的 (sandbox.Configure), 因此必须在建引擎之前调用 —— 之后所有
// sandbox.Run 都会读到这份配置。
func applyRuntimeSandboxConfig(jsonCfg *feishu.JSONConfig, cwd string) {
	stateDirInput := ""
	var cfg sandbox.Config
	if jsonCfg != nil {
		stateDirInput = jsonCfg.StateDir
		if jsonCfg.Sandbox != nil {
			cfg = *jsonCfg.Sandbox
		}
	}
	cfg.StateDir = basedir.ResolveDefault(stateDirInput, cwd)
	sandbox.Configure(cfg)
	maybeInitDefaultSandboxService()
}

// cliSkillCreator 为 headless run 团队路径构造技能自创建器 (design/03 §1.2 开环2)。
// Registry 传 nil: CLI 是一次性进程, 无需热重载; 新技能落 <state>/skills/ 目录,
// 下一次进程 LoadDefaults 时自然收录。
func cliSkillCreator(layout *basedir.Layout, stateDir string, eng *engine.QueryEngine) agent.SkillAutoCreator {
	if eng == nil || eng.APIClient == nil {
		return nil
	}
	skillDir := filepath.Join(stateDir, "skills")
	if layout != nil {
		skillDir = layout.Skills
	}
	return skills.NewAutoCreator(skillDir, eng.APIClient, eng.APIClient.Model, nil)
}

// cliDreamer 暴露 buildEngine 装配的 Dreamer 给 run 团队路径复用, 使 headless
// 团队完成后也触发 Dreaming 整理 (design/03 §1.2 开环3 修复)。
// P0 过渡方案: P2 分层接口 (design/02 R0) 落地后由显式依赖注入取代。
var cliDreamer *dreaming.Dreamer

// cliPoolPolicy 池个性化 policy 的两段式注入载体 (13.7-P1): buildEngine 装配点
// 先建空 policy 传给包装三件, TraceStore 创建后补 SetStateDir/SetTraceStore。
// 仅在统一池开启时非 nil。
var cliPoolPolicy *builtin.PoolPolicy

// cliAssembly 保存最近一次 buildEngine 的装配自报 (方案 20.6.4 D0.7)。
//
// 与 cliDreamer/cliPoolPolicy 同一套路 (buildEngine 无返回值通道可带, 又要在 callRunE
// 里取用): 装完就存在这里, envelope 与日志再从这里取。
//
// 为什么不在 callRunE 里现采: 采集要读引擎的活对象, 而 best-of-N 会**重建**引擎
// (attempt>1 时 buildEngine 再来一次), 那时早先采集的那份就代表不了最后一次尝试。
// 由 buildEngine 在装配收尾点自己采, 每次构造对应一份, 语义上不会错位。
//
// 每次 buildEngine 覆盖写: 单进程同一时刻只服务一个 run (runCmd 是前台命令),
// 不构成共享状态。团队路径不经过这里, 故为 nil 时一切照旧。
var cliAssembly *assembly.Report

// cliAssemblyReconcile 是本进程自比的对账结论 (方案 20.6.4 D0.7):
// 声明侧取自配置与 Enable* 开关, 实际侧取自 cliAssembly。与 cliAssembly 同生共死,
// 都在 buildEngine 的装配收尾点产出。
var cliAssemblyReconcile *assembly.ReconcileResult

// runTraceIDs 配置声明的运维索引维度 (工单 / 实例), 由 buildEngine 装配点写入。
//
// 与 SessionID 一样是**跨 run 稳定**的业务键, 但不参与会话分片 (那是 SessionID 的
// 职责): 它只回答"这条记录属于哪个工单 / 哪个实例"。两者刻意不合并 —— 一张工单会
// 跨多次运行, 拿它当缓存分片键会让两次运行互相顶掉缓存, 见 pkg/trace.IDs 的说明。
var runTraceIDs trace.IDs

// runTraceSeq 是 `claude-go run` 的 RunID 发号器 (session_trace.go 同款理由)。
//
// 进程内全局递增: 一次 run 进程通常只跑一次, 序号主要为 best-of-N 那几次尝试
// 与将来的常驻调用方留出唯一性 —— 否则同一 session id 的两次尝试会写进同一个
// 桶文件, 而它们本该是两次独立运行 (奖励归因要求 RunID 每次唯一)。
var runTraceSeq atomic.Uint64

// cliDreamAdapter 适配 dreaming.Dreamer → agent.DreamRecorder (与 feishu.dreamAdapter 同构)。
type cliDreamAdapter struct{ dreamer *dreaming.Dreamer }

// RecordSession 把一次会话记录转成 dreaming 的入参登记 (dreamer 为 nil 时静默跳过)。
func (da *cliDreamAdapter) RecordSession(record agent.DreamSessionRecord) {
	if da.dreamer == nil {
		return
	}
	da.dreamer.RecordSession(dreaming.SessionRecord{
		ChatID:  record.ChatID,
		EndTime: record.EndTime,
		Summary: record.Summary,
	})
}

// AfterQuery 转调 dreamer 的查询后整理钩子 (dreamer 为 nil 时静默跳过)。
func (da *cliDreamAdapter) AfterQuery(ctx context.Context) {
	if da.dreamer == nil {
		return
	}
	da.dreamer.AfterQuery(ctx)
}

// buildEngine 装配一次运行所需的全部依赖, 返回可用的 QueryEngine。
//
// 算法解读：
//
//	原理：这是 CLI 侧的**总装配点**。它把六个来源折叠成一份引擎配置 —— 默认值 →
//	      config.json → 项目级 settings.json → 环境变量 → 命令行旗标 → 资产/插件声明,
//	      越靠后优先级越高。沿途顺手完成: 沙箱全局配置、prompt 调试开关、MCP 连接、
//	      技能注册表、hook Runner、trace 底座、装配自报与对账。
//	关键不变量：**装配自报 (cliAssembly) 必须在收尾点采集**。best-of-N 会重建引擎,
//	      在 callRunE 里现采会拿到早先那次尝试的读数, 与"最后一次实际执行"对不上 ——
//	      所以每次 buildEngine 覆盖写一份, 语义上才不错位。
//	代价与边界：每次调用都会真的去连 MCP server、扫技能目录、建 trace store, 是重操作;
//	      中途失败一律返回 error 而不做部分装配 (半个引擎比没有引擎更难排查)。
//	设计权衡：不用依赖注入容器, 而是让本函数按固定顺序手工串起来 —— 顺序本身就是
//	      语义 (例如 applyRuntimeSandboxConfig 必须在建引擎前, 否则本次运行读不到沙箱配置),
//	      容器会把这份顺序藏起来, 而它恰恰是最容易改错的地方。
func buildEngine() (*engine.QueryEngine, error) {
	cwd, _ := os.Getwd()

	jsonCfg, jsonConfigPath, configOrigin, err := loadRuntimeJSONConfigWithOrigin()
	if err != nil {
		return nil, fmt.Errorf("加载配置文件失败: %w", err)
	}
	// 检索数据面的凭据必须在 RegisterBaseTools 之前注入: 那里会经
	// NewWebSearchTool/NewWebFetchTool 触发 DefaultDataStack 的 sync.Once 装配。
	applySearchConfig(jsonCfg)
	// 运维索引维度 (方案 20.6.4): 工单与实例是本次运行的业务归属, 配置里声明一次,
	// 由 buildEngine 在装配点写进 trace.IDs, 之后所有出站请求头 / Span / 落盘记录
	// 都带着它 —— 这是"给一个 instance_id, 30 秒内拉出全部决策链"的地基 (D0.5)。
	// 空 = 交互式使用, 属正常状态而非缺失, 故只在非空时注入。
	if jsonCfg != nil && (jsonCfg.TicketID != "" || jsonCfg.InstanceID != "") {
		runTraceIDs = trace.IDs{TicketID: jsonCfg.TicketID, InstanceID: jsonCfg.InstanceID}
	}
	if jsonCfg != nil && jsonCfg.Cwd != "" {
		cwd = jsonCfg.Cwd
	}
	if flagCwd != "" {
		if abs, err := filepath.Abs(flagCwd); err == nil {
			cwd = abs
		} else {
			cwd = flagCwd
		}
	}
	applyRuntimeSandboxConfig(jsonCfg, cwd)

	// EDG 凭据落盘与 stateDir 对齐 (与 serve/worker 同一规则), 只影响审计路径。
	if os.Getenv("CLAUDE_GO_EDG_AUDIT") == "" && jsonCfg != nil {
		sd := basedir.ResolveDefault(jsonCfg.StateDir, cwd)
		_ = os.Setenv("CLAUDE_GO_EDG_AUDIT", filepath.Join(sd, "edg", "audit.jsonl"))
	}

	projectSettings := settings.LoadProjectSettings(cwd)
	projectSettings.ApplyEnv()

	resolvedModel, hasResolvedModel, err := resolveRuntimeModelConfig(jsonCfg, flagModel)
	if err != nil {
		return nil, fmt.Errorf("解析 providers 配置失败: %w", err)
	}

	apiKey := getAPIKey()
	if apiKey == "" && hasResolvedModel && resolvedModel.APIKey != "" {
		apiKey = resolvedModel.APIKey
	}
	if apiKey == "" && projectSettings.AI != nil && projectSettings.AI.APIKey != "" {
		apiKey = projectSettings.AI.APIKey
	}

	effectiveModel := flagModel
	if hasResolvedModel {
		// 出站模型名取完整别名 (带 provider 前缀)。注意与下面 normalizeProviderModelAlias
		// 的分工: 那条分支跑在 !hasResolvedModel 时, 处理的是"裸 provider:model 字面量";
		// 这里是已解析配置, 别名本身就是权威值, 不能再剥前缀。
		effectiveModel = resolvedModel.PreferredModelName()
	}
	if effectiveModel == "qwen3.5-plus" && projectSettings.Model != "" {
		effectiveModel = projectSettings.Model
	}
	if effectiveModel == "qwen3.5-plus" && projectSettings.AI != nil && projectSettings.AI.Model != "" {
		effectiveModel = projectSettings.AI.Model
	}
	if !hasResolvedModel {
		// 仅对未经 providers 解析的 "provider:model" 形式剥离前缀;
		// 已解析的 ProviderName 是厂商真实模型名, 可能本身含冒号
		// (如 Ollama 的 "gemma4:26b-a4b-it-qat"), 不能二次截断。
		effectiveModel = normalizeProviderModelAlias(effectiveModel)
	}

	baseURL := flagBaseURL
	if baseURL == "" {
		baseURL = os.Getenv("API_BASE_URL")
	}
	if baseURL == "" && hasResolvedModel && resolvedModel.BaseURL != "" {
		baseURL = resolvedModel.BaseURL
	}
	if baseURL == "" && projectSettings.AI != nil && projectSettings.AI.BaseURL != "" {
		baseURL = projectSettings.AI.BaseURL
	}

	// 本机端点 (如 Ollama localhost:11434) 无需 API Key，自动使用占位 key
	if apiKey == "" && api.IsLocalEndpoint(baseURL) {
		apiKey = "ollama"
	}
	if apiKey == "" {
		return nil, fmt.Errorf("需要 API Key: 设置 ANTHROPIC_API_KEY 环境变量、--api-key 参数，或在配置文件 providers 中设置 apiKey (本机 Ollama 端点可免 key)")
	}

	var apiClient *api.Client
	if baseURL != "" {
		trimmed := strings.TrimRight(baseURL, "/")
		if strings.HasSuffix(trimmed, "/anthropic") || strings.HasSuffix(trimmed, "/compatible-mode") {
			trimmed += "/v1"
		}
		if api.IsLocalEndpoint(trimmed) {
			// 本地模型解码受内存带宽限制，复用 Ollama 客户端的宽松超时
			apiClient = api.NewOllamaClient(trimmed, effectiveModel)
			apiClient.APIKey = apiKey
		} else {
			apiClient = api.NewClient(trimmed, apiKey, effectiveModel)
		}
	} else {
		apiClient = api.NewDashScopeClient(apiKey, effectiveModel)
	}
	if hasResolvedModel {
		// 出站 model 值与上面 effectiveModel 的分工: effectiveModel 是**身份**
		// (进 transcript / metrics, 别名带 provider 更利于归因); 这里改的是
		// **发到线上的字节**, 取决于链路形态 —— 经网关发别名 (网关的查找键),
		// 直连 provider 发裸名 (厂商端点不认前缀)。见 OutboundModelName。
		apiClient.Model = resolvedModel.OutboundModelName()
		apiClient.FallbackModels = resolvedModel.FallbackModels
		// P1-5 默认不自动切换模型: 仅当 autoFallbackEnabled 显式开启时才允许回退。
		apiClient.AutoFallbackEnabled = resolvedModel.AutoFallbackEnabled
		if resolvedModel.RetryBudgetSec != 0 {
			apiClient.RetryBudget = time.Duration(resolvedModel.RetryBudgetSec) * time.Second
		}
		apiClient.FallbackBaseURL = resolvedModel.FallbackBaseURL
		apiClient.FallbackAPIKey = resolvedModel.FallbackAPIKey
		apiClient.PromptCacheMode = resolvedModel.PromptCacheMode
		// 出站协议路由: anthropic(/messages) | openai(/chat/completions) | openai-responses(/responses)。
		// 漏设会导致 chat/responses 模型 (glm/mimo/muse-spark) 全部被路由到 /messages 而失败。
		apiClient.Protocol = resolvedModel.Protocol
		apiClient.ReasoningPlayback = resolvedModel.ReasoningPlayback
		apiClient.ThinkingPolicy = resolvedModel.ThinkingPolicy
		// 模型级出站代理: 只有配置了 proxy 的模型 (如 muse-spark 走东京 tinyproxy) 走代理。
		apiClient.SetProxy(resolvedModel.Proxy)
		// 模型级超时覆盖 (本地 Ollama 解码慢, 配置中可调大)
		if resolvedModel.FirstTokenTimeoutSec != 0 {
			apiClient.FirstTokenTimeout = time.Duration(resolvedModel.FirstTokenTimeoutSec) * time.Second
		}
		if resolvedModel.CallTimeoutSec > 0 {
			apiClient.CallTimeout = time.Duration(resolvedModel.CallTimeoutSec) * time.Second
		}
		if resolvedModel.DeadlineRetryBaseSec > 0 {
			apiClient.DeadlineRetryBase = time.Duration(resolvedModel.DeadlineRetryBaseSec) * time.Second
		}
	}
	applyRuntimePromptDebug(apiClient, jsonCfg)

	// 全局 LLM 准入控制器: RPM 令牌桶 + 并发信号量 + AIMD
	// 使用模型配置中的限流参数 (替代硬编码默认值)
	guardCfg := api.DefaultGuardConfig()
	if hasResolvedModel {
		if resolvedModel.RPM > 0 {
			guardCfg.RPM = resolvedModel.RPM
		}
		if resolvedModel.MaxParallel > 0 {
			guardCfg.MaxParallel = resolvedModel.MaxParallel
		}
		if resolvedModel.MinParallel > 0 {
			guardCfg.MinParallel = resolvedModel.MinParallel
		}
	}
	apiClient.Guard = api.NewRateLimitGuard(guardCfg)

	// 为本客户端打上业务标签, 便于 dashboard 按 source 维度聚合指标。
	// 交互/单次执行 → "cli", feishu/team/dashboard 会覆盖此值。
	apiClient.Tag = "cli"

	mcpConfigPath := flagMCPConfig
	if mcpConfigPath == "" && jsonCfg != nil && len(jsonCfg.MCPServers) > 0 {
		mcpConfigPath = jsonConfigPath
	}
	mcpConns, err := connectMCP(context.Background(), mcpConfigPath)
	if err != nil {
		return nil, fmt.Errorf("MCP 配置: %w", err)
	}

	permMode := types.PermissionMode(flagPermission)
	if flagPermission == "bypass" && jsonCfg != nil && jsonCfg.PermissionMode != "" {
		permMode = types.PermissionMode(jsonCfg.PermissionMode)
	}
	if permMode == "bypass" && projectSettings.Permissions.DefaultMode != "" {
		permMode = types.PermissionMode(projectSettings.Permissions.DefaultMode)
	}
	permChecker := permissions.NewChecker(permMode)

	for _, rule := range projectSettings.Permissions.Allow {
		permChecker.AllowRules = append(permChecker.AllowRules, types.PermissionRule{
			ToolName: rule.Tool,
			Pattern:  rule.Pattern,
			Source:   "settings.json",
		})
	}
	for _, rule := range projectSettings.Permissions.Deny {
		permChecker.DenyRules = append(permChecker.DenyRules, types.PermissionRule{
			ToolName: rule.Tool,
			Pattern:  rule.Pattern,
			Source:   "settings.json",
		})
	}

	contextWindow := 200000
	if hasResolvedModel && resolvedModel.ContextWindow > 0 {
		contextWindow = resolvedModel.ContextWindow
	}

	var hookConfigs []types.HookConfig
	if jsonCfg != nil {
		for _, h := range jsonCfg.Hooks {
			hookConfigs = append(hookConfigs, types.HookConfig{
				Event:    types.HookEvent(h.Event),
				HookType: types.HookType(h.HookType),
				Command:  h.Command,
				Timeout:  h.Timeout,
				If:       h.If,
				URL:      h.URL,

				MCPServer:    h.MCPServer,
				MCPTool:      h.MCPTool,
				PluginPath:   h.PluginPath,
				PluginSymbol: h.PluginSymbol,
				OPAPolicy:    h.OPAPolicy,
				OPAQuery:     h.OPAQuery,
				FunctionName: h.FunctionName,
				GRPCService:  h.GRPCService,
				GRPCMethod:   h.GRPCMethod,
			})
		}
	}
	// 外部 hook 的装载点。config 段的 hooks 与飞书路径读的是同一个 JSONConfig
	// 字段, 所以两条入口在这里**逐字节同构** —— 这是修掉装配不对称的一半 (另一半
	// 是下面的 EnableFrontierOptimizations)。
	hookRunner := hooks.NewRunner(hookConfigs, "")
	if n := hookRunner.Count(); n > 0 {
		log.Printf("[assembly] 已装载外部 hook %d 条 (来自 %s)", n, jsonConfigPath)
	}
	// 插件展开 (run --plugin, 实现见 plugin_flags.go)。位置是全部要害: 必须在技能
	// 注册表装载 (下方 skillReg)、池装配 (RegisterPoolTools) 与 runAsAgent 的 agent
	// 解析之前 —— `--plugin foo --agent <来自 foo 的 agent>` 依赖这个顺序。
	// hook 走 Runner 的可装卸组 (装配期装上 = 引擎开跑前生效); 同时并入 hookConfigs
	// 变量 —— deps.hookConfigs 会把它们带给子代理的 nested runner (runNestedAgent
	// 的合并读的是这个切片, 只装组的话插件 hook 在"子代理自己有资产 hook"的那条
	// 分支上会静默消失)。
	if wiring, err := wireFlagPlugins(cwd, jsonCfg, hookRunner); err != nil {
		return nil, err
	} else if wiring != nil {
		cliPlugins = wiring
		hookConfigs = append(hookConfigs, wiring.hookCfgs...)
	}
	compactor := compact.NewCompactor(apiClient, contextWindow)
	promptMgr := prompt.NewManager(cwd)
	// 日期默认不写进系统提示 (见 prompt.Manager.ShowEnvironmentDate):
	// 它每天变一次, 而它之后还有工具说明/记忆/角色指令, 等于让整段前缀天天作废。
	if jsonCfg != nil && jsonCfg.Engine != nil && jsonCfg.Engine.EnvironmentDate != nil {
		promptMgr.ShowEnvironmentDate = *jsonCfg.Engine.EnvironmentDate
	}
	if flagSystemPrompt != "" {
		promptMgr.CustomPrompt = flagSystemPrompt
	} else if jsonCfg != nil && jsonCfg.SystemPrompt != "" {
		promptMgr.CustomPrompt = jsonCfg.SystemPrompt
	} else if projectSettings.SystemPrompt != "" {
		promptMgr.CustomPrompt = projectSettings.SystemPrompt
	}
	skillReg := skills.NewRegistry()
	skillReg.LoadDefaults(cwd)
	// 插件技能 (run --plugin): 在 Skill 工具注册判定与清单渲染 (下方两处) 之前进
	// 注册表, source="plugin" (rank 150 —— 见 skills.SourceRank: 输给项目, 赢过用户级)。
	if cliPlugins != nil {
		loadPluginSkillDirs(skillReg, cliPlugins.bundles)
	}
	if skillReg.Count() > 0 {
		// 0 = 不设软上限, 由描述字符预算约束; 所有技能名称始终可见, 保证 Skill 工具可被正确调用。
		promptMgr.SkillListing = skillReg.FormatShortListingForDirWithBudget(0, cwd, contextWindow) // paths 命中的技能才进清单 (第七章缺口修复)
	}

	effectiveMaxTokens := flagMaxTokens
	if effectiveMaxTokens == 16384 && hasResolvedModel && resolvedModel.MaxTokens > 0 {
		effectiveMaxTokens = resolvedModel.MaxTokens
	}
	if effectiveMaxTokens == 16384 && projectSettings.MaxTokens > 0 {
		effectiveMaxTokens = projectSettings.MaxTokens
	}
	effectiveMaxTurns := flagMaxTurns
	if effectiveMaxTurns == 0 && hasResolvedModel && resolvedModel.MaxTurns > 0 {
		effectiveMaxTurns = resolvedModel.MaxTurns
	}
	if effectiveMaxTurns == 0 && projectSettings.MaxTurns > 0 {
		effectiveMaxTurns = projectSettings.MaxTurns
	}
	// Path B 执行模型 (工具消费回合): 配置优先, flag 覆盖。
	// serve/run 两条路径共用 buildEngine, 此前只认 --execution-model flag,
	// 配置文件里的 ai.executionModel 在此路径被静默丢弃 —— 部署控制面用
	// config.json 而非 flag 注入时, 双模型路由完全不生效。
	effectiveExecutionModel := flagExecutionModel
	if effectiveExecutionModel == "" && jsonCfg != nil && jsonCfg.AI != nil && jsonCfg.AI.ExecutionModel != "" {
		effectiveExecutionModel = jsonCfg.AI.ExecutionModel
	}
	// AutoMode 有效配置: flag > jsonCfg.ai.autoPlan > 默认 (交互式 chat 开, run/-p 非交互默认关)。
	// 非交互一次性 run 若被启发式误判进只读 Plan Mode，会直接拦截 Bash/Edit 且无人确认 ExitPlanMode，
	// 故非交互默认关（仍可用 --auto-plan on 或 config ai.autoPlan.enabled=true 显式开启）。
	nonInteractiveCLI := flagPrint || flagNonInteractiveRun
	autoPlanMode := !nonInteractiveCLI
	complexityMode := "heuristic"
	if jsonCfg != nil && jsonCfg.AI != nil && jsonCfg.AI.AutoPlan != nil {
		if jsonCfg.AI.AutoPlan.Enabled != nil {
			autoPlanMode = *jsonCfg.AI.AutoPlan.Enabled
		}
		if jsonCfg.AI.AutoPlan.Mode != "" {
			complexityMode = jsonCfg.AI.AutoPlan.Mode
		}
	}
	switch flagAutoPlan {
	case "off":
		autoPlanMode = false
	case "on":
		autoPlanMode = true
	}
	if flagComplexityMode != "" {
		complexityMode = flagComplexityMode
	}
	if permMode == types.PermissionModePlan {
		autoPlanMode = false
	}

	// AutoAdvisor: 复杂任务自动咨询 advisor 并注入建议。默认开 (有 advisor 时生效),
	// 可经 config ai.autoPlan.autoAdvisor:false 关闭。真正生效还需下方 advisor 已装配
	// (buildAdvisorClient ok 时 cfg.AutoAdvisor 才置位)。
	autoAdvisor := true
	if jsonCfg != nil && jsonCfg.AI != nil && jsonCfg.AI.AutoPlan != nil && jsonCfg.AI.AutoPlan.AutoAdvisor != nil {
		autoAdvisor = *jsonCfg.AI.AutoPlan.AutoAdvisor
	}

	// 计划文件目录: ExitPlanMode 将计划落盘, 实施阶段模型读取。默认 <stateDir>/plans。
	planDir := ""
	if jsonCfg != nil && strings.TrimSpace(jsonCfg.StateDir) != "" {
		planDir = filepath.Join(jsonCfg.StateDir, "plans")
	} else {
		planDir = filepath.Join(cwd, ".claude-go", "plans")
	}

	// 文件级检查点: Write/StrReplace 每次改动前留一份修订版本, 供回退。
	// stateDir 显式取自配置 (与 planDir 同一口径), 不再让工具侧二次推断 ——
	// 推断规则一旦和这里分叉, 快照会落到另一个目录, 回退时找不到。
	fileHistoryStateDir := ""
	if jsonCfg != nil {
		fileHistoryStateDir = jsonCfg.StateDir
	}
	builtin.SetFileHistory(builtin.NewFileHistory(fileHistoryStateDir, cwd))

	// H3-2 隔离运行的中间态 (RunIsolated 的落盘与断点恢复)。与上面 file-history
	// 同根: 两者都是"这个工作区上发生过什么"的旁路账本, 分到两个根目录只会让清理
	// 与备份漏掉一个。空 StateDir 时按同一套 ResolveDefault 解析 ——
	// NewFileHistory 内部也是这么退化的, 这里显式算一次是为了让两个目录真的落在
	// 同一处, 而不是各自推各自的。
	//
	// 真正的装配在引擎构造之后 (SetRunStateDir 是 *QueryEngine 的方法)。取值先算
	// 在这里, 是因为 fileHistoryStateDir 只在这个作用域里有。
	runStateDir := basedir.ResolveDefault(fileHistoryStateDir, cwd)

	// Plan 模型客户端: 规划期独立模型 (类似 advisor 独立客户端, Tag=plan)。
	// 别名优先级: --plan-model flag > config ai.planModel; 空 = 关闭 (规划期沿用主模型)。
	var planClient *api.Client
	effectivePlanModel := flagPlanModel
	if effectivePlanModel == "" && jsonCfg != nil && jsonCfg.AI != nil && jsonCfg.AI.PlanModel != "" {
		effectivePlanModel = jsonCfg.AI.PlanModel
	}
	if effectivePlanModel != "" {
		planClient, _ = buildPlanClient(jsonCfg, effectivePlanModel)
	}

	cfg := &engine.Config{
		Model:            effectiveModel,
		OutboundModel:    apiClient.Model, // 身份(Model)与出站名分离, 见 engine.Config.OutboundModel
		ExecutionModel:   effectiveExecutionModel,
		MaxTokens:        effectiveMaxTokens,
		MaxTurns:         effectiveMaxTurns,
		ContextWindow:    contextWindow,
		Cwd:              cwd,
		PermissionMode:   permMode,
		IsNonInteractive: nonInteractiveCLI,
		Debug:            flagDebug,
		AllowedTools:     effectiveAllowedTools(flagAllowedTools, jsonCfg),
		DisablePlanNext:  effectiveCLIDisablePlanNext(flagNoPlanNext, effectiveAllowedTools(flagAllowedTools, jsonCfg)),
		SessionID:        "_global",   // EnterPlanMode/ExitPlanMode 写全局会话 plan flag
		Role:             flagAgent,   // --agent: 决策图按角色灰度时用得上
		EDGRole:          flagEDGRole, // 仅审计归因: 无 --agent 的固定/临时入口也要有名字
		EDGTeam:          flagEDGTeam,
		Workflow:         flagEDGWorkflow, // 仅审计与指标标签 (团队 run 会另行覆盖)
		// 单一 plan 状态源: AutoModeHook 自动开启 / 模型工具共用同一 flag。
		DynamicPlanCheck: builtin.NewPlanModeChecker("_global"),
		PlanModeSetter:   func(on bool) { builtin.SetPlanModeForSession("_global", on) },
		AutoPlanMode:     autoPlanMode,
		ComplexityMode:   complexityMode,
		// AutoAdvisor 在 advisor 装配成功后才置位 (见下方 buildAdvisorClient 分支)。
		PlanFileDir: planDir,
		// PlanClient 规划期独立模型客户端 (Tag=plan); nil = 规划期沿用主模型。
		PlanClient: planClient,
	}
	// 记忆注入形态 (配置项 engine.memoryIndexMode)。nil = 未配置, 由
	// QueryEngine.resolvedMemoryIndexMode 回落到 CLAUDE_GO_MEMORY_INDEX_MODE。
	// headless 进程是一次性的: 改配置要下次启动才生效 —— 这正是配置项存在的
	// 意义 (env 要改容器清单并 rollout, 配置改完下次拉起即带上)。
	if jsonCfg != nil && jsonCfg.Engine != nil && jsonCfg.Engine.MemoryIndexMode != nil {
		cfg.MemoryIndexMode = jsonCfg.Engine.MemoryIndexMode
	}
	// 可执行决策图 (engine.edg)。CLI/headless 是一次性进程, 读一次即定型;
	// 单次 run 内不再热改。
	if jsonCfg != nil && jsonCfg.Engine != nil && jsonCfg.Engine.EDG != nil && jsonCfg.Engine.EDG.Enabled != nil {
		cfg.EDG = edg.Config{
			Enabled: *jsonCfg.Engine.EDG.Enabled,
			Roles:   jsonCfg.Engine.EDG.Roles,
		}
	}
	// 方案三 (手册 13.3): 弱模型 harness 增强——本地小模型 (Ollama 接入) 的
	// 低级失败 (schema 违背/选错工具/上下文腐烂/不规划) 用冻结权重的确定性机制消除。
	// 开关解析: CLAUDE_GO_WEAK_MODEL=1|0 显式控制 > 自动 (provider=="ollama" 时开)。
	{
		wmlProvider := ""
		if hasResolvedModel {
			wmlProvider = resolvedModel.Provider
		} else if i := strings.Index(effectiveModel, ":"); i > 0 {
			wmlProvider = effectiveModel[:i]
		}
		cfg.WeakModel = weakmodel.Resolve(wmlProvider, os.Getenv)
		if cfg.WeakModel.Enabled {
			promptMgr.WeakModelHints = cfg.WeakModel.PlanningHints
			log.Printf("[weakmodel] 弱模型增强已启用 (provider=%s): schemaRetry=%v resultPostprocess=%v toolMasking=%v planningHints=%v toolChoiceAny=%v",
				wmlProvider, cfg.WeakModel.SchemaRetry, cfg.WeakModel.ResultPostprocess,
				cfg.WeakModel.ToolMasking, cfg.WeakModel.PlanningHints, cfg.WeakModel.ToolChoiceAny)
		}
	}
	// 方案三 L8: 引擎级 FallbackModel (确定性失败信号升级的目标档位)。
	// 与客户端 FallbackModels 同源; 此前引擎字段从未被装配 (L8 是第一个消费方)。
	if hasResolvedModel {
		cfg.AutoFallbackEnabled = resolvedModel.AutoFallbackEnabled
	}
	if cfg.FallbackModel == "" && hasResolvedModel && resolvedModel.AutoFallbackEnabled && len(resolvedModel.FallbackModels) > 0 {
		cfg.FallbackModel = resolvedModel.FallbackModels[0]
	}
	// llm/hybrid 复杂度判定: 用主 apiClient 的 SimpleComplete + 分类器 system prompt。
	if autoPlanMode && (complexityMode == "llm" || complexityMode == "hybrid") {
		cfg.LLMComplexityFn = cliComplexityClassifier(apiClient)
	}

	// agentDB 语义增强面 (规划 14.1.4.3): --agentdb-url 装配 AgentDBSemanticInjectHook,
	// 使真实引擎经 serve /v1/memory|retrieve|files 跨源检索并注入 system prompt。
	if url := strings.TrimSpace(flagAgentDBURL); url != "" {
		cfg.AgentDBSemantic = agentdbsemantic.New(strings.TrimRight(url, "/"))
		cfg.SemanticTopK = flagAgentDBTopK
		cfg.SemanticTokenBudget = flagAgentDBBudget
		cfg.SemanticReserve = flagAgentDBReserve
		log.Printf("[agentdb] 已装配层2语义增强注入: url=%s topK=%d budget=%d reserve=%d",
			url, flagAgentDBTopK, flagAgentDBBudget, flagAgentDBReserve)
	}

	deps := &engineDeps{
		cfg:         cfg,
		apiClient:   apiClient,
		hookRunner:  hookRunner,
		permChecker: permChecker,
		compactor:   compactor,
		promptMgr:   promptMgr,
		mcpConns:    mcpConns,
		skillReg:    skillReg,
		hookConfigs: hookConfigs,
	}

	reg := tool.NewRegistry()
	todoTool := builtin.RegisterBaseTools(reg, nil)
	// PTC run_code: 默认关闭, CLAUDE_GO_PTC_ENABLED 开启; 子调用与主循环共用
	// 同一条权限/hooks/治理链。
	ptc.MaybeRegister(reg)
	// H1-3: 把待办清单接到压缩器上。压缩会把摘要之前的历史整个折掉 —— 包括模型
	// 写过的 TodoWrite 调用 —— 于是"还剩什么没做完"在压缩后对模型不可见。
	// 传的是 Snapshot (有序) 而不是 GetTodos (map 顺序随机): 这份清单每轮重发,
	// 顺序一抖前缀缓存就从插入点起全废。
	if todoTool != nil {
		cfg.TaskRoster = func() []internal_hook.TaskRosterItem {
			snaps := todoTool.Snapshot()
			out := make([]internal_hook.TaskRosterItem, 0, len(snaps))
			for _, s := range snaps {
				out = append(out, internal_hook.TaskRosterItem{ID: s.ID, Content: s.Content, Status: s.Status})
			}
			return out
		}
	}
	// H6 多档冒烟的真实档位构造器 (design/03 §4.5)。RegisterBaseTools 上一行注册了
	// evo_* 八件套, 但 SetEvoTierFactory 此前**只在飞书 bot 装配** —— CLI 形态下
	// evo_smoke 只有一个确定性"装配档", 而装配档不是模型档位, MinTiers>=2 必然拒绝:
	// 同一个工具在两条入口下能力不同, 那是"CLI 侧建成未通电"。档位取法与
	// FallbackReflector 完全一致 (primary + 配置声明的 fallback), 没配 fallback 时
	// 只给 primary 一档、冒烟照旧拒绝 —— 那是正确行为。
	if f := agent.EvoTierFactory(apiClient); f != nil {
		builtin.SetEvoTierFactory(f)
	}
	mcp.RegisterMCPTools(reg, mcpConns)
	if skillReg.Count() > 0 {
		reg.Register(skills.NewSkillTool(skillReg))
	}

	var runAgent agent.RunAgentFunc
	runAgent = func(ctx context.Context, prompt string, opts agent.RunOptions) (string, error) {
		return runNestedAgent(ctx, deps, runAgent, prompt, opts)
	}
	// 图外派生可见性 (design/01 §4.8): TraceStore 在下面才构造得出来 (要先算 stateDir),
	// 故留引用, 见 `agentTool.SetTraceStore(ts)`。
	agentTool := agent.NewAgentTool(runAgent)
	reg.Register(agentTool)
	reg.Register(agent.NewWorkflowTool(runAgent))
	// delegate_task 子代理分解工具 (Path B): 规划方把工具密集/可并行的子任务拆给
	// 在快速执行模型上运行的独立子代理, 报告回主模型综合。模型固定取
	// tctx.ExecutionModel, 见 pkg/agent/delegate_tool.go。cap=80 为子代理回合数兜底。
	delegateTool := agent.NewDelegateTool(runAgent, 80)
	reg.Register(delegateTool)

	// Advisor 顾问工具 (设计文档 docs/advisor-tool-design.md)
	// 别名优先级: --advisor flag > config advisor 段; "--advisor off" 强制关闭。
	if advisorClient, advisorOpts, ok := buildAdvisorClient(jsonCfg, projectSettings); ok {
		advTool := builtin.NewAdvisorTool(advisorClient, advisorOpts)
		reg.Register(advTool)
		// AdvisorConsultFn 供 AutoModeHook 自动咨询 + AdvisorCheckpointHook 周期咨询共用。
		// 只要 advisor 已装配就接上; 周期触发 (checkpoint) 与 AutoAdvisor 各按自己的开关生效。
		cfg.AdvisorConsultFn = advTool.Consult
		cfg.AutoAdvisor = autoAdvisor // 复杂任务自动咨询 advisor 并注入建议
		if adv := advisorSectionFromConfig(jsonCfg, projectSettings); adv != nil && (adv.CheckpointEveryTurns > 0 || adv.CheckpointOnLoop) {
			cfg.AdvisorCheckpointEveryTurns = adv.CheckpointEveryTurns
			cfg.AdvisorCheckpointOnLoop = adv.CheckpointOnLoop
		}
	}

	// 工具池「注册不懒、广告懒」：默认在 CLI 开启精简首轮工具面（保留 ~23 个核心工具 +
	// pool_search/pool_load/pool_release 按需发现入口；其余工具仍可执行、可按名直调或入池加载）。
	// 显式 --allowed-tools 白名单默认不开池，确保白名单跑的工具数与名单严格一致；
	// CLAUDE_GO_TOOLS_POOL 显式设 1/true/on 强制开池（即使带白名单），设 0/false/off 强制关池。
	if cliDefaultToolsPoolEnabled(os.Getenv, cfg.AllowedTools != nil) {
		pp := builtin.NewPoolPolicy("", nil)
		pool := builtin.RegisterPoolToolsWithExtra(reg, skillReg, agent.AgentCatalog(), cfg.DisabledTools, cfg.AllowedTools,
			builtin.CLIDefaultPoolDefaultExtraDeferred(), pp)
		pool.SetAlways(builtin.CLIDefaultPoolCoreAlways()...)
		skillReg.SetRanker(pp.RankScore)
		log.Printf("[toolpool] CLI 精简工具面已启用: 池内 %d 项资产可 pool_search/pool_load 按需加载，首轮广告为核心常驻+包装三件 (设 CLAUDE_GO_TOOLS_POOL=off 恢复全量广告)",
			len(pool.MemberNames()))
		cliPoolPolicy = pp // 存活到 TraceStore 创建后补注入
	}

	eng := engine.NewQueryEngine(cfg, apiClient, reg, hookRunner, permChecker, compactor, promptMgr)

	// H3-2 中间态通电。团队 stage 的引擎在 cliAgentRunner.Execute 里**复用这一个**
	// eng (见 agentFactory), 所以这里装配一次就覆盖了整条 CLI 团队路径。
	eng.SetRunStateDir(runStateDir)

	// Path B 子代理分解引导: 配置了执行模型时, 提示规划方把工具密集/可并行子任务
	// 拆给 delegate_task 在快速执行模型上跑, 报告由主模型综合。TaskInstruction 由
	// engine 每回合追加到 system prompt 尾部 (engine.go Phase 2); 子代理新建引擎
	// 无此引导 (它们是被委派的执行者)。
	if cfg.ExecutionModel != "" {
		eng.TaskInstruction = fmt.Sprintf(`
## 子代理分解
你运行在主模型 %s, 本机配置了快速执行模型 %s。
遇到工具密集/重复性/可并行的子任务时, 用 %s 工具拆给在 %s 上运行的独立子代理执行:
- 子代理有全新上下文、自带工具循环, 但看不到本对话历史 → 子任务描述必须自包含 (目标+约束+验收标准)。
- 相互独立的子任务放进 tasks 数组一次并行委派。
- 委派只做执行, 综合判断与最终回答由你完成。简单任务不要委派。`,
			cfg.Model, cfg.ExecutionModel, tool.DelegateToolName, cfg.ExecutionModel)
	}

	// V3 Anti-Amnesia: CLI 模式统一接入记忆系统
	stateDirInput := ""
	if jsonCfg != nil {
		stateDirInput = jsonCfg.StateDir
	}
	stateDir := basedir.ResolveDefault(stateDirInput, cwd)
	memDir := filepath.Join(stateDir, "memory")
	_ = os.MkdirAll(memDir, 0755)

	// L1: TieredStore (情景记忆)
	tieredStore := memory.NewTieredStoreWithPersist(memDir)
	// 第七章缺口修复: 记忆检索向量化可选后端 (默认关=纯 BM25 现状;
	// CLAUDE_GO_MEMORY_EMBEDDER=ollama:bge-m3 开启 BM25+余弦混合检索)。
	if emb := memory.EmbedderFromEnv(os.Getenv); emb != nil {
		tieredStore.SetEmbedder(emb)
		log.Printf("[memory] 向量化混合检索已启用 (embedder=%s)", os.Getenv("CLAUDE_GO_MEMORY_EMBEDDER"))
	}
	eng.MemoryStore = tieredStore

	// memd 只读跨宿主 (design M1, §10.2)。灰度开关 CLAUDE_GO_MEMORY_BACKEND:
	//   local (缺省) → NewFromEnv 返回 nil, 下行全部走本地, 行为与改造前一致;
	//   memd/auto    → 且 MEMD_URL 非空时才接入, 未配 URL 等同于 local。
	// 构造期不发任何网络请求: auto 的"启动不阻塞"由这一点保证。
	memRemote := memclient.NewFromEnv(os.Getenv)
	if memRemote != nil {
		// cue 注入由引擎内部的 MemoryInjectHook 执行; engine.go 不在本次改动
		// 边界内, 所以通过包级缺省值在 RefreshHooks(下方) 构造 hook 时取走。
		// 必须在 RefreshHooks 之前设置。
		internal_hook.SetDefaultMemCue(memRemote, cwd)
		builtin.RegisterMemoryToolsWithRemote(reg, tieredStore, memRemote)
		log.Printf("[memory] memd 后端已接入 (backend=%s url=%s owner=%q): memory_search/read 优先共享库, 失败回退本地; cue 首轮注入",
			memRemote.Backend, memRemote.BaseURL, memRemote.OwnerID)
	} else {
		if memclient.BackendFromEnv(os.Getenv) != memclient.BackendLocal {
			log.Printf("[memory] CLAUDE_GO_MEMORY_BACKEND=%s 但 %s 为空, 保持纯本地记忆",
				os.Getenv(memclient.EnvMemoryBackend), memclient.EnvMemdURL)
		}
		// 按需取回两件套 (memory_search / memory_read)。注册在这里而不是 RegisterBaseTools
		// 那一段: 那时 tieredStore 还没建出来 (要先解析 stateDir 才知道记忆目录), 拿不到
		// 句柄就只能注册两个永远报"不可用"的空工具。工具必须指向**活的** store ——
		// 记忆在运行期一直在增长, 构造时快照一份绕不开这个顺序问题。
		builtin.RegisterMemoryTools(reg, tieredStore)
	}

	// L2: FactStore (结构化记忆)
	factStore := memory.NewFactStore(memDir)
	eng.FactStore = factStore

	// Ingestor (自动摄入)
	ingestor := memory.NewIngestor(factStore, tieredStore)
	eng.Ingestor = ingestor

	// Dreaming (记忆整理)
	dreamCfg := dreaming.DefaultDreamConfig()
	dreamCfg.MemoryDir = filepath.Join(cwd, ".claude", "memory")
	dreamer := dreaming.NewDreamer(dreamCfg, cwd)
	dreamer.SetAPIClient(apiClient)
	cliDreamer = dreamer // 供 run 团队路径接入 TeamManagerConfig.Dreamer (headless dreaming 触发)

	// V3: 增强整合器
	consolidator := dreaming.NewConsolidator(factStore, apiClient, nil)
	dreamer.SetConsolidator(consolidator)

	// Dreaming 记忆目录注入 PromptMgr
	promptMgr.DreamMemoryDir = dreamer.Stats().MemoryDir

	// Decay Manager: 启动时执行一次衰减周期
	decayMgr := memory.NewDecayManager(factStore)
	go decayMgr.RunCycle()

	// PreCompact 蒸馏接入
	compactor.SetPreCompactFn(func(facts []string, source string) {
		ingestor.IngestFacts(facts, source)
	})

	// TraceStore 轨迹底座 (design/03 §4.1 E1): 落 <state>/statestore/, 采集 turn/tool_call Span。
	// 采样率由 CLAUDE_GO_TRACE_SAMPLE 控制 (默认全采); TTL 由 CLAUDE_GO_TRACE_TTL
	// 控制 (默认不清理, 保持既有语义)。此前两者都是"有能力无调用方"。
	ss := storedual.OpenForStateDir(filepath.Join(stateDir, "statestore"), os.Getenv) // 双写: 文件+agentDB, 读源 CLAUDE_GO_STATESTORE_READ
	ts := tracestore.New(ss)
	eng.TraceStore = ts
	// 图外派生 (Agent 工具 → runNestedAgent 的裸 QueryEngine) 的可见性两件套
	// (design/01 §4.8): ① 派生本身写 subagent Span; ② 子代理引擎自己的 llm_call
	// Span —— 改造前 nested 引擎的 TraceStore 恒 nil, 子代理烧的 token 在轨迹上无痕。
	agentTool.SetTraceStore(ts)
	delegateTool.SetTraceStore(ts)
	deps.traceStore = ts
	// 13.7-P1 池 policy 后置注入第二段: stateDir/ts 此刻已就绪, 补齐 bandit 持久化
	// (<state>/evolution/poolbandit.json + trace 回灌) 与选择留痕 Span (两段式, 见
	// 上方池装配点)。
	if cliPoolPolicy != nil {
		cliPoolPolicy.SetStateDir(stateDir)
		cliPoolPolicy.SetTraceStore(ts)
		// 13.7-P2 L1 配给第二段: coldStart 回灌后后验可见, SkillListing 重渲染
		// (启动时快照 + 逐轮重建读同一字段, 引擎下轮即用新序)。
		promptMgr.SkillListing = skillReg.FormatShortListingForDirWithBudget(0, cwd, contextWindow)
	}
	if ttl := tracestore.TTLFromEnv(); ttl > 0 {
		// 每小时扫一次足够: trace 文件按 run 落, 清理粒度是"整个文件过期"。
		tracestore.StartJanitor(context.Background(), filepath.Join(stateDir, "statestore", "log"), ttl, time.Hour)
	}

	// 13.6-P1 F4: 技能目录热刷新 (长驻 REPL 期间增删改 SKILL.md 即时生效)。
	// 清单/快照型消费方 (promptMgr.SkillListing) 不在此刷新 —— 下轮 runIsolated
	// 的引擎各自现读注册表; 进程退出随进程结束, 无需显式 Stop。失败降级不阻塞。
	skillWatcher := skills.NewDirWatcher(skillReg)
	if err := skillWatcher.Start(); err != nil {
		log.Printf("[Skills] 热刷新未启用 (%v), 手动 /skill reload 仍可用", err)
	}

	// --no-inject (P1 评测对照组): 必须在 RefreshHooks **之前**落进 Config ——
	// registerInternalHooks 按当时的 Config 决定注不注册 MemoryInject /
	// AgentDBSemanticInject, 之后改字段不会补票 (与下面前沿组件同一时序纪律)。
	eng.Config.DisableMemoryInject = flagNoInject
	if promptMgr != nil {
		// 评测干净对照：技能目录清单同样是召回/目录注入（非人设基础指令），--no-inject 一并关闭，
		// 避免 ~5KB 的 <available_skills> 进入「无注入对照组」。
		promptMgr.DisableSkillListing = flagNoInject
	}
	if promptMgr != nil {
		// 评测干净对照：技能目录清单同样是召回/目录注入（非人设基础指令），--no-inject 一并关闭，
		// 避免 ~5KB 的 <available_skills> 进入「无注入对照组」。
		promptMgr.DisableSkillListing = flagNoInject
	}

	// 组件是在 NewQueryEngine **之后**赋的, 必须重建一次 HookChain。
	// 带 nil 守卫的 hook (MemoryInject 要 MemoryStore/FactStore、TraceCapture 要
	// TraceStore) 在构造时这些字段还是 nil, 不补这一次就静默缺席——而下游平台
	// 的全部流量走的正是本路径 (CLI headless)。见 design/03 §4.1/§4.4 标注与
	// pkg/engine/hook_registration_order_test.go。
	eng.RefreshHooks()

	// 前沿优化组件的装配 —— **必须在 RefreshHooks 之后**。
	//
	// 这是修掉 "CLI 路径六个组件为 nil" 的那一半。改造前 EnableFrontierOptimizations
	// 只在飞书路径 (pkg/feishu/session.go) 被调用, 于是下游平台走的 CLI headless 下:
	// error_classifier / json_repair / loop_detector / prompt_cache / budget_degrade
	// 的组件字段全是 nil, 对应的内置 hook **从未注册**, 而 `--output-format json` 的
	// 响应与退出码一切正常 —— 看板上"配置已下发", 实际装配里那一半是空的。
	//
	// 范围刻意与飞书**主会话**路径 (session.go:923) 逐字对齐: 只调
	// EnableFrontierOptimizations, 不额外开 EnableStopSignal —— 后者是实验性的
	// CaRT 停止信号, 连飞书侧也只有团队 agent 路径显式打开 (session.go:1550)。
	// 借这次修复顺手把它也开了, 是搭便车的行为变更, 不是接线修复。
	//
	// 顺序要紧: applyFeatureFlags 会懒初始化组件, 而注册这些组件的 hook 认的是**构造
	// 时**的字段状态。先 RefreshHooks 再开开关的话, 那批 hook 也已经错过了这一趟 ——
	// 所以下面还要再 RefreshHooks 一次 (幂等, 重建 HookChain)。
	//
	// 开关读 config 的同名字段 (EngineSection.EnableFrontierOptimizations), 缺省 true
	// —— 与飞书路径的默认值一致。默认开是因为这几个组件都是**护栏性质**的: 错误分类、
	// JSON 修复、循环检测、前缀缓存、预算降级。关掉它们不会让 Agent 更聪明, 只会让它
	// 更不受约束。要省成本应当调预算, 不该拆护栏。
	if jsonCfg == nil || jsonCfg.Engine == nil || jsonCfg.Engine.EnableFrontierOptimizations == nil ||
		*jsonCfg.Engine.EnableFrontierOptimizations {
		// CaRT 停止信号不在一键包里 (实验性), 此前只有飞书团队路径开、CLI 永不开。
		// 现在由配置显式声明: 平台想让岗位带上它就置 true, 缺省仍按 CLI 原行为 (不开)
		// —— 加这个开关不改变任何现网默认值, 只是把"哪条路径开"从代码里的分支
		// 变成配置里的一句声明 (方案 20.6.5 项 2: 修掉两条路径的装配不对称)。
		if jsonCfg != nil && jsonCfg.Engine != nil && jsonCfg.Engine.EnableStopSignal != nil {
			eng.Config.EnableStopSignal = *jsonCfg.Engine.EnableStopSignal
		}
		// 必须在 EnableFrontierOptimizations 之前设好: 该函数内部的 applyFeatureFlags
		// 按构造时的字段状态懒初始化组件, 事后再改开关组件不会被补建。
		eng.EnableFrontierOptimizations()
		eng.RefreshHooks()
		log.Printf("[assembly] 前沿优化组件已装配 (CLI 路径, stop_signal=%v); 实际内置 hook: %d 个相位有注册",
			eng.Config.EnableStopSignal, len(eng.InternalHookPhases()))
	} else {
		log.Printf("[assembly] 前沿优化组件被配置显式关闭 (enableFrontierOptimizations=false): " +
			"错误分类 / JSON 修复 / 循环检测 / 前缀缓存 / 预算降级 均不启用")
	}

	// 装配自报 (方案 20.6.4 D0.7): 在**装配收尾点**采集, 且必须在上面那次
	// EnableFrontierOptimizations + RefreshHooks **之后** —— 报告的职责是照出
	// "实际装了什么", 提前采会把刚补上的那六个组件报成缺席, 那是自报造假。
	//
	// 采集只读引擎字段, 不改任何开关 (见 assembly_report.go 的包注释)。
	cliAssembly = engine.CollectAssemblyReport(eng, engine.AssemblyReportInput{
		DeclarationVersion: declarationVersionOf(jsonCfg),
		Config: &assembly.ConfigSource{
			Path:   jsonConfigPath,
			Origin: configOrigin,
			Found:  jsonConfigPath != "",
		},
		StateDir: stateDir,
	})
	if cliAssembly != nil {
		visible, registered := 0, 0
		if cliAssembly.Tools != nil {
			visible, registered = len(cliAssembly.Tools.Visible), cliAssembly.Tools.Registered
		}
		log.Printf("[assembly] 装配自报已采集: fingerprint=%s config=%s 工具可见 %d/%d 内置 hook %d 相位 外部 hook %d 条",
			cliAssembly.Fingerprint(), configOrigin,
			visible, registered,
			len(cliAssembly.InternalHooks), len(cliAssembly.ExternalHooks))
		for _, w := range cliAssembly.Warnings {
			log.Printf("[assembly][warn] %s", w)
		}

		// 自报之后立刻对账 (方案 20.6.4 的顺序: 先自报, 再对账, 最后才是面板)。
		// 对账只比"声明 vs 实际", 不产生新的观测 —— 所以它必须紧跟采集, 且拿的是
		// 同一份刚采下来的报告, 而不是回头再采一次 (再采一次就可能与面板看到的不是
		// 同一份, 那正是 20.6 要消灭的错位)。
		//
		// 声明侧只认平台的装配描述符 (20.6.3)。没有描述符就如实报"未对账" ——
		// 而不是退回"用配置推断一份声明": 那样得到的是一份**恒等**的对账 (配置与
		// 它自己比), 看起来全绿, 而真正要照的那条缝恰好被盖住了。
		if decl := declarationFromProfile(jsonCfg); decl != nil {
			cliAssemblyReconcile = assembly.NewReconcileResult(decl, cliAssembly)
			if len(cliAssemblyReconcile.Diffs) > 0 {
				log.Printf("[assembly] 对账 (描述符版本 %s): %s",
					jsonCfg.AssemblyProfile.Version, cliAssemblyReconcile.Summary)
				for _, diff := range cliAssemblyReconcile.Diffs {
					log.Printf("[assembly][diff] %s %s/%s 声明=%q 实际=%q",
						diff.Kind, diff.Facet, diff.Item, diff.Declared, diff.Actual)
				}
			} else {
				log.Printf("[assembly] 对账 (描述符版本 %s): %s",
					jsonCfg.AssemblyProfile.Version, cliAssemblyReconcile.Summary)
			}
		} else {
			log.Printf("[assembly] 未对账: 本次配置没有 assemblyProfile (装配描述符); " +
				"声明侧只能由平台签发, harness 不自行推断")
		}
	}

	return eng, nil
}

// getAPIKey 按 --api-key > ANTHROPIC_API_KEY > DASHSCOPE_API_KEY 的顺序取密钥; 都没有则返回空串。
func getAPIKey() string {
	if flagAPIKey != "" {
		return flagAPIKey
	}
	if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
		return key
	}
	if key := os.Getenv("DASHSCOPE_API_KEY"); key != "" {
		return key
	}
	return ""
}

// checkCommand 在 PATH 里探测一条外部命令并打印 ✓/✗ (doctor 子命令用)。
func checkCommand(name, desc string) {
	_, err := exec.LookPath(name)
	if err == nil {
		fmt.Printf("✓ %s: 已安装\n", desc)
	} else {
		fmt.Printf("✗ %s: 未安装\n", desc)
	}
}

// printMessage 把一条消息渲染到 stdout: 助手文本直接打印, 工具调用仅在 --debug 下展开入参。
//
// 非助手类型的消息在本函数里没有分支, 即被静默忽略 —— 渲染用户/系统消息是调用方的事。
func printMessage(msg types.Message) {
	switch msg.Type {
	case types.MessageTypeAssistant:
		for _, block := range msg.Content {
			switch block.Type {
			case types.ContentBlockText:
				fmt.Print(block.Text)
			case types.ContentBlockToolUse:
				if flagDebug {
					fmt.Printf("\n[调用工具: %s]\n", block.Name)
					if len(block.Input) > 0 {
						var pretty json.RawMessage
						if json.Unmarshal(block.Input, &pretty) == nil {
							out, _ := json.MarshalIndent(pretty, "  ", "  ")
							fmt.Printf("  输入: %s\n", string(out))
						}
					}
				}
			}
		}
		fmt.Println()
	case types.MessageTypeUser:
		for _, block := range msg.Content {
			if block.Type == types.ContentBlockToolResult {
				if flagDebug {
					status := "✓"
					if block.IsError {
						status = "✗"
					}
					content := block.Content
					if len(content) > 200 {
						content = content[:200] + "..."
					}
					fmt.Printf("[%s 工具结果] %s\n", status, content)
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// --agent: 让"一个 agent"成为可运行的实体 (能力中心调试台的后端)
// ---------------------------------------------------------------------------

// agentRunSpec 是"以某个 agent 身份跑一次"所需的全部参数, 已从资产层/角色层解析完毕。
//
// 它是**只读读数** (解析结果), 不含任何运行时对象 —— 同一份 spec 可以被打印、
// 落库、喂给 runner, 三条路看到的是同一个东西。把 eng/client 之类塞进来会让
// "这台机器上会怎么跑"与"声明说要怎么跑"再次分成两个真相源。
type agentRunSpec struct {
	// Name 请求的名字 (原样保留, 即使只命中了一层)。
	Name string
	// Source 命中哪一层: "asset" | "role"。UI 要如实显示 —— 这两层的优先级、
	// 可覆盖字段、失效方式都不同, 合并成一个"已命中"会让用户以为自己在改资产。
	Source string
	// SystemPrompt 该 agent 的人格正文 (含其专属 skills 内容)。
	SystemPrompt string
	// Model 声明的模型 (空 = 跟随外层/全局默认)。
	Model string
	// MaxTurns 声明的回合上限 (0 = 跟随外层长程档)。
	MaxTurns int
	// MaxTokens 声明的单次模型调用输出预算 (0 = 跟随模型/引擎默认)。
	MaxTokens int
	// FinalizeTurns 最后 N 轮强制收口 (0 = 不收口), 由角色声明搬运。
	FinalizeTurns int
	// MergeBashTargets 启用 run 级 Bash 目标合并闸, 由角色声明搬运。
	MergeBashTargets bool
	// RestrictWritesToCwd 把写类工具限制在当前工作目录内, 由角色声明搬运。
	RestrictWritesToCwd bool
	// CitationGate 交付前做一次引用核验, 由角色声明搬运。
	CitationGate bool
	// NormalizeEvidence 把 evidence.md 的 URL 列"同上"机械展开, 由角色声明搬运。
	NormalizeEvidence bool
	// PermissionMode 声明的权限档 (空 = 不覆盖)。
	PermissionMode string
	// ToolProfile / HasToolProfile 声明的工具档位。
	//
	// 与 AssetBinding 一样必须**配对读**: 空档位与"没声明档位"是两回事。
	ToolProfile    builtin.ToolProfile
	HasToolProfile bool
	// Tools / HasTools 显式白名单。
	//
	// ★ HasTools 这一位不能省。`tools: []` 是**显式空白名单** (fail-closed, 拒绝
	// 一切工具), 它解析出来的切片与"根本没写 tools:"一样长都是 0。少了存在性这一位,
	// 一份 fail-closed 声明会在下游静默退化成完全放行 —— 见
	// AssetBinding.AssemblyDeclaration 里同一段论证。
	Tools    []string
	HasTools bool
	// DisallowedTools / HasDisallowedTools 显式黑名单。
	DisallowedTools    []string
	HasDisallowedTools bool
	// Skills 声明解析出的技能名 (资产层已与技能池对过账)。
	Skills []string
	// Hooks 声明解析出的外部 hook。
	Hooks []types.HookConfig
	// Plugins 声明依赖的插件包名 (frontmatter `plugins:`), 由 runAsAgent 在解析后
	// 展开并与 --plugin 旗标去重合并 (pkg/pluginrun)。
	Plugins []string
}

// resolveAgentRunSpec 按名字解析出运行规格。
//
// 查表顺序 (高 → 低):
//
//  1. agent 资产 (asset.Meta, 经 agentbind.BindAgentAsset) —— 它是"这个 agent"最强的
//     身份声明: 有正文、有档位、有权限档, 且可被下游按目录覆盖。
//  2. 角色注册表 (pkg/agent.RoleRegistry) —— 93 个内置人格, 只有正文与技能。
//
// 两层都没命中就**报错**。绝不静默回落成"普通 run":
// 回落会让一个拼错的 agent 名与一个正确的 agent 名从外面**完全不可区分** ——
// 两种情况都是"跑起来了, 输出了一段文本", 而唯一能区分它们的证据被那条回落吃掉了。
// 与 21.8.12 里"档位写错静默掰成 chat"是同一类缺陷, 不在这里重犯。
func resolveAgentRunSpec(name string, roles *agent.RoleRegistry, skillReg *skills.Registry) (*agentRunSpec, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("--agent 的名字为空")
	}

	spec := &agentRunSpec{Name: name}

	// 1) 资产层。
	if b := cliBindAgentAsset(name, skillReg); b != nil && b.Asset != nil {
		if !b.Active {
			// 影子/归档资产一律不装配 —— 与 P5 的查表口径一致 (清单里没有它,
			// 运行时也不该能被激活; 两句话必须是同一句)。
			return nil, fmt.Errorf("agent 资产 %q 不是 active 状态 (shadow/archived), 不能作为运行身份", name)
		}
		spec.Source = "asset"
		spec.SystemPrompt = b.Prompt
		spec.Model = b.Model
		spec.MaxTurns = b.MaxTurns
		if b.HasPermissionMode {
			spec.PermissionMode = string(b.PermissionMode)
		}
		spec.ToolProfile = b.ToolProfile
		spec.HasToolProfile = b.HasToolProfile
		spec.Tools = append([]string(nil), b.Tools...)
		spec.HasTools = b.HasTools
		spec.DisallowedTools = append([]string(nil), b.DisallowedTools...)
		spec.HasDisallowedTools = b.HasDisallowedTools
		spec.Skills = append([]string(nil), b.Skills...)
		spec.Hooks = b.Hooks
		// 插件依赖原样带上 —— 展开发生在 runAsAgent (那时引擎与目录都已就绪),
		// 这里只负责"声明了哪些名字"。
		spec.Plugins = append([]string(nil), b.Asset.MetaList("plugins")...)
		return spec, nil
	}

	// 2) 角色注册表。
	if roles != nil {
		if rd := roles.Get(name); rd != nil {
			spec.Source = "role"
			// MergedPrompt 的 objective/prevResult 传空: 这里的 prompt 是**人格底座**,
			// 任务正文由调用方作为 user 消息传 (与 executeStage 把 objective 作为
			// 第三参传进来同构)。在解析层就把任务拼进系统提示词, 会让同一份 spec
			// 与某一次具体的运行绑死, 而这正是"运行时配置"要解耦的东西。
			spec.SystemPrompt = roles.MergedPrompt(rd.Name, "", "")
			spec.MaxTurns = rd.MaxTurns
			spec.MaxTokens = rd.MaxTokens
			spec.FinalizeTurns = rd.FinalizeTurns
			spec.MergeBashTargets = rd.MergeBashTargets
			spec.RestrictWritesToCwd = rd.RestrictWritesToCwd
			spec.CitationGate = rd.CitationGate
			spec.NormalizeEvidence = rd.NormalizeEvidence
			// Tools 的三态语义与资产层一致: nil = 不限制, 非 nil (含空切片) =
			// 显式白名单 (空切片即 fail-closed)。HasTools 单独存, 不能靠 len()==0
			// 判断 —— 那会把"显式拒绝一切"读成"没声明"。
			spec.Tools = append([]string(nil), rd.Tools...)
			spec.HasTools = rd.Tools != nil
			spec.Skills = append([]string(nil), rd.BuiltinSkills...)
			return spec, nil
		}
	}

	// 两层都空: 把"查过哪两层"写进错误里 —— 只报"没找到"会让人以为只有一层可查。
	hint := ""
	if roles != nil {
		if names := roles.Names(); len(names) > 0 {
			hint = fmt.Sprintf(" (角色注册表里有 %d 个角色可用, 例: %s)", len(names), strings.Join(firstN(names, 3), ", "))
		}
	}
	return nil, fmt.Errorf("找不到 agent %q: 既不是 agent 资产, 也不在角色注册表里%s", name, hint)
}

// firstN 返回切片前 n 项 (不足则全给)。仅用于把候选写进错误信息。
func firstN(s []string, n int) []string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// agentTurnCap 摘出"这次跑的回合上限声明"。
//
// ★ 显式旗标 --max-turns 优先于 agent 自身的声明。这条优先级是必须的, 不是口味:
//
//	实测在 --agent 路径上, --max-turns 2 / 5 / 不传 三种跑法发出的请求数**完全相同**
//	(都是 151 = 150 轮兜底 + 1 次收尾), 也就是说缺了这一步时, 旗标在这条路径上
//	是个只显示不生效的字段 —— 而调试台上它恰恰是用户最主要的调参手段。
//	与 run 路径的 effectiveMaxTurns 同一条"flag 覆盖配置"纪律。
//
//	思考型角色的 1 轮短路仍在最前面 (由 cliStageMaxTurns 保证): 那条短路同时关掉
//	工具循环, 绕开它会让 architect 这类角色拿到一个开着工具的多轮循环。
func agentTurnCap(spec *agentRunSpec, longHorizonTurns int) int {
	if flagMaxTurns > 0 {
		return flagMaxTurns
	}
	return spec.MaxTurns
}

// buildAgentRunner 把一份解析好的 agent 规格装成一个可执行的 runner。
//
// 直接构造包级的 cliAgentRunner, **不绕 agentFactory 闭包** —— 那个闭包被限在
// runCmd 的 `/` 前缀分支内部 (它依赖 commands.Registry / swarmintel / 持久化任务库
// 那一整套斜杠编排设施), 而 `--agent` 恰恰是"不要编排、只要一个 agent"。把
// agentFactory 提到分支外面会让一次普通 run 也去构造整套编排设施。
//
// 复用 cliAgentRunner 而不是新写一个 runner, 是为了让两条路径共用同一段执行语义:
// 回合上限的判定链 (cliStageMaxTurns)、思考型角色的关工具规则、阶段技能的并入方式、
// 中途注入队列 —— 各写一份的结果是"同一个 agent 在两条路径上跑出不同轮数/不同工具面",
// 而那种差异从任何单侧看都是不可见的。
func buildAgentRunner(eng *engine.QueryEngine, spec *agentRunSpec, mcfg modelconfig.ResolvedConfig, longHorizonTurns int) *cliAgentRunner {
	finalizeTurns := spec.FinalizeTurns
	if flagFinalizeTurns > 0 {
		finalizeTurns = flagFinalizeTurns
	}
	finalizeInstruction := strings.TrimSpace(flagFinalizeInstruction)
	if finalizeInstruction != "" && finalizeTurns <= 0 {
		// 显式给了交付契约却没给轮数时，最少保留最后一轮；不能让旗标看起来
		// 生效、实际因 FinalizeTurns=0 整段静默跳过。
		finalizeTurns = 1
	}
	r := &cliAgentRunner{
		eng:              eng,
		role:             spec.Name,
		systemPrompt:     spec.SystemPrompt,
		systemPromptOnly: flagSystemPromptOnly,
		modelCfg:         mcfg,
		// stage 用 agent 名: 它进 trace span 的 Stage 字段与日志前缀, 是"这次跑的是谁"
		// 在产物上唯一的落点。留空会让中间态退化成按 Role+Cwd 分账 (见 withStage)。
		stage:               spec.Name,
		longHorizonMaxTurns: longHorizonTurns,
		finalizeTurns:       finalizeTurns,
		finalizeInstruction: finalizeInstruction,
		mergeBashTargets:    spec.MergeBashTargets,
		restrictWritesToCwd: spec.RestrictWritesToCwd,
		citationGate:        spec.CitationGate,
		normalizeEvidence:   spec.NormalizeEvidence,
	}
	if cap := agentTurnCap(spec, longHorizonTurns); cap > 0 {
		// 回合上限接进**既有**判定链: cliStageMaxTurns(role, modelTurns, longTurns)
		// 里 modelTurns 的语义就是"这次跑的回合上限", 且它是最优先的一档
		// (思考型角色的 1 轮短路仍在最前面)。不在这里另加一条分支 —— 另加就会与它
		// 分叉成"同一个 agent 在两条路径上跑不同轮数"。
		//
		// 取值走 agentTurnCap (旗标 > agent 声明), 与 runAsAgent 印日志时用的是
		// 同一个函数: 两处各写一遍的话, 日志会印一个数、实际跑另一个数。
		r.modelCfg.MaxTurns = cap
	}
	// 资产声明的技能交给既有渲染路径 (stageDeclSkillListing → FormatShortListingForNames)。
	// 只对资产层设: 角色层的 MergedPrompt **已经把** Skills/BuiltinSkills 的正文拼进
	// 人格里了 (见 RoleRegistry.MergedPrompt), 再设一遍等于同一份技能在提示词里出现两次。
	if spec.Source == "asset" {
		r.stageDecl.Skills = spec.Skills
	}
	// 资产 hook 已是解析结果 (types.HookConfig), 不能塞进 stageDecl.Hooks —— 那个字段
	// 的契约是**声明原文** (<event>:<type>:<target>[:<if>]), 交给 hooksFromDecl 再解析
	// 一次会把一个合法的 HookConfig 当成拼错的声明丢掉。故单开一个字段原样带上。
	r.declHooks = spec.Hooks
	return r
}

// engineSkillRegistry 从引擎身上取当前真正在服务这次调用的技能注册表。
//
// 路径与 cliAgentRunner.stageDeclSkillListing **完全一致** (从 Skill 工具自己身上拿,
// 而不是包级变量): 引擎里那个 SkillTool 是装配时按本次运行的工具面注册的, 只有它
// 知道"哪一份技能库在服务这次调用"。用另一份去解析资产声明的技能名, 会让
// "资产里 skills: 写了但没生效"与"写了、生效了"从外面分不出来。
//
// 取不到时返回 nil —— 调制解调器会把它当成"这条路径上没有技能池可查"并如实留痕
// (AssetBinding.bindSkills 的 SkillPool==nil 分支), 不是静默当作"没有技能"。
func engineSkillRegistry(eng *engine.QueryEngine) *skills.Registry {
	if eng == nil || eng.Tools == nil {
		return nil
	}
	raw, ok := eng.Tools.Get("Skill")
	if !ok {
		return nil
	}
	st, ok := raw.(*skills.SkillTool)
	if !ok || st.Registry() == nil {
		return nil
	}
	return st.Registry()
}

// modelCfgForAgentRun 解析本次 agent 运行要用的模型配置。
//
// 返回零值表示"跟随引擎默认客户端" (cliAgentRunner.Execute: modelCfg.ProviderName
// 为空时不克隆, 直接用 eng.APIClient) —— agent 没声明模型时的正确行为是跟随外层,
// 而不是在这里替它挑一个。
func modelCfgForAgentRun(spec *agentRunSpec) (modelconfig.ResolvedConfig, error) {
	name := strings.TrimSpace(spec.Model)
	if name == "" {
		return modelconfig.ResolvedConfig{}, nil
	}
	jsonCfg, _, err := loadRuntimeJSONConfig()
	if err != nil {
		return modelconfig.ResolvedConfig{}, fmt.Errorf("agent %q 声明了模型 %q, 但读配置失败: %w", spec.Name, name, err)
	}
	mcfg, ok, err := resolveRuntimeModelConfig(jsonCfg, name)
	if err != nil {
		return modelconfig.ResolvedConfig{}, fmt.Errorf("agent %q 声明的模型 %q 解析失败: %w", spec.Name, name, err)
	}
	if !ok {
		// 解析不出来时**报错**而不是回落: 一个写错的模型名与一个正确的模型名,
		// 在"跑起来了, 输出了一段文本"这个读数上完全同形 —— 回落会把唯一的证据吃掉。
		return modelconfig.ResolvedConfig{}, fmt.Errorf("agent %q 声明的模型 %q 在 providers 配置里解析不出结果", spec.Name, name)
	}
	return mcfg, nil
}

// applyAgentTokenBudget 把角色输出预算接到 --agent 路径。
// 显式旗标优先于角色声明；不能用 flagMaxTokens != 16384 判断显式与否，
// 否则用户显式写 --max-tokens 16384 时会被角色声明静默盖掉。
func applyAgentTokenBudget(spec *agentRunSpec, mcfg modelconfig.ResolvedConfig, flagValue int, flagExplicit bool) modelconfig.ResolvedConfig {
	if spec != nil && spec.MaxTokens > 0 {
		mcfg.MaxTokens = spec.MaxTokens
	}
	if flagExplicit && flagValue > 0 {
		mcfg.MaxTokens = flagValue
	}
	return mcfg
}

// runAsAgent 是 `--agent` 的整条执行路径: 解析 → 应用工具面 → 跑一次 → 出结果。
//
// 独立成函数而不是内联在 runCmd 的 RunE 里, 是因为它要**自己**建会话存储与 trace
// 上下文: runCmd 里那一段 (session.NewSessionStore + trace.With(RunID)) 排在斜杠
// 分支**之后**, 而 --agent 在它之前就 return 了。不自己建的话, 本次运行的 span
// 会因为没有 RunID 落进 trace-orphan 桶 (tracestore.bucketName("")), 而轨迹页只列
// trace-run-* —— 那正是这个调试台首先要解决的"看不见"。
func runAsAgent(cmd *cobra.Command, eng *engine.QueryEngine, userPrompt string, longHorizonTurns int) error {
	cwd := eng.Config.Cwd
	// stateDir 的算法与斜杠分支**逐字一致** (jsonCfg.StateDir 优先, 否则按 cwd 推)。
	//
	// 传空串会少掉一个资产根 (state) —— 而部署里 agent 资产正是放在 stateDir 下的
	// (/mnt/data/claude-go/agents)。少这一个根的表现是"资产明明在磁盘上, 却查不到",
	// 于是所有 --agent 都会静默退到角色层, 从外面完全看不出资产层从来没被查过。
	stateDirInput := ""
	if jsonCfg, _, cfgErr := loadRuntimeJSONConfig(); cfgErr == nil && jsonCfg != nil {
		stateDirInput = jsonCfg.StateDir
	}
	stateDir := basedir.ResolveDefault(stateDirInput, cwd)

	// 资产目录: 必须在 resolveAgentRunSpec **之前**装载 —— 它读的是包里那份全局索引
	// (agent.LookupAgentAsset), 没装载过时资产层恒为空, 于是所有资产名都会"查不到"
	// 而静默退到角色层, 表现是"资产总是没命中"。runCmd 的另一处 (斜杠分支) 也调它。
	log.Printf("[agent] 资产装载: %s", loadAssetCatalog(cwd, stateDir))
	// 上面那行**重建**了进程级目录: buildEngine 展开 --plugin 时合并进去的插件
	// agents 随旧目录一起被换掉, 这里把同一批 agents 重新合并进新目录的副本
	// (仍是复制合并, 共享目录不被改污)。技能与 hook 已装在同一个引擎上, 不重复装。
	if cliPlugins != nil {
		mergePluginAgents(agent.AgentCatalog(), cliPlugins.bundles)
	}

	rr := agent.NewRoleRegistryFor(cwd, stateDir)
	spec, err := resolveAgentRunSpec(flagAgent, rr, engineSkillRegistry(eng))
	if err != nil {
		return err
	}
	// 显式 --system-prompt 覆盖 agent 自身的人格 —— 与 run 路径同一条纪律
	// (那里是 flagSystemPrompt → promptMgr.CustomPrompt, 也是整段替换)。
	//
	// ★ 实测: 不加这一步时, `--agent researcher --system-prompt <标记>` 发出的请求里
	//   system 字段**只有 researcher 的人格**, 标记一个字都没有 —— 而同一个旗标不带
	//   --agent 时是生效的 (对照实测 system 长度 19 = 只有标记)。也就是说这是个
	//   只显示不生效的字段。调试台上"覆盖 system prompt"是最主要的试验手段之一:
	//   用户改一版提示词、跑一次、看产出变没变 —— 而这条路径会让他每次都看到**同一个**
	//   结果, 从而得出"提示词对行为没影响"这个完全错误的结论。
	if strings.TrimSpace(flagSystemPrompt) != "" {
		spec.SystemPrompt = flagSystemPrompt
	}
	// agent 资产 frontmatter `plugins:` 声明的插件: 与 --plugin 旗标去重后展开。
	// 引擎已在 buildEngine 建好, 三条成员各走自己的接缝: agents 仍合并进目录副本,
	// skills 走引擎里真正服役的那份注册表 (engineSkillRegistry —— 包级变量可能是
	// 另一份), hooks 走 Runner 的可装卸组。找不到的插件名直接报错退出, 不静默跳过。
	if extra := pluginNamesDifference(spec.Plugins, flagPlugins); len(extra) > 0 {
		bundles, err := expandRunPlugins(agent.AgentCatalog(), extra)
		if err != nil {
			return err
		}
		mergePluginAgents(agent.AgentCatalog(), bundles)
		loadPluginSkillDirs(engineSkillRegistry(eng), bundles)
		installPluginHookGroups(eng.HookRunner, bundles)
	}
	if err := applyAgentToolFace(eng, spec); err != nil {
		return err
	}
	mcfg, err := modelCfgForAgentRun(spec)
	if err != nil {
		return err
	}
	mcfg = applyAgentTokenBudget(spec, mcfg, flagMaxTokens, cmd.Flags().Changed("max-tokens"))

	// 会话存储 + trace 上下文 (与 runCmd 的默认路径同一套语义, 见那里的长注释)。
	ctx := trace.With(context.Background(), runTraceIDs)
	sessionID := ""
	runID := ""
	if store, storeErr := session.NewSessionStore(cwd); storeErr == nil {
		eng.SessionStore = store
		defer store.Close()
		sessionID = store.SessionID()
		runID = fmt.Sprintf("run-%s-%d", sessionID, runTraceSeq.Add(1))
		ctx = trace.With(ctx, trace.IDs{RunID: runID, SessionID: sessionID})
	}
	// store 拿不到时不发号 (与默认路径同一条守卫): 硬编一个 RunID 会造出"看着有归属、
	// 其实归属错了"的假记录。

	// run span 的挂点。与默认路径同为 defer —— 位置就是全部要害: 无论从哪条 return
	// 退出都会走一遍, 而那些提前 return 恰恰是最该被看见的失败运行。
	start := time.Now()
	var errKind string
	defer func() {
		name := strings.TrimSpace(flagRunLabel)
		if name == "" {
			name = spec.Name
		}
		status := tracestore.RunStatusOK
		if errKind != "" {
			status = tracestore.RunStatusFailed
		}
		// agent 与显示名分开传: 调用方显式给了 --run-label 时 name 是任务名
		// (coder:<任务>), 从它推不出 agent; 而这一整个分支就是 --agent 直跑。
		recordRunSpan(eng.TraceStore, runID, name, spec.Name, eng.Config.Model, status, errKind, userPrompt, start)
	}()

	// 轨迹页要按 agent 名检索: 调用方没给 --run-label 时自动填, 与 coder 的
	// "coder:<任务名>" 同一套机制。显式给了就不覆盖 —— 调用方的标注更具体。
	if strings.TrimSpace(flagRunLabel) == "" {
		flagRunLabel = "agent:" + spec.Name
	}

	// ── NDJSON 运行事件 (与 run 默认路径同一协议, 契约见 run_events.go) ──
	// started 的 label 用上面刚落定的 flagRunLabel (显式 --run-label 或
	// "agent:<名>"); session/result 的数据源与 --output-format json 的信封同源。
	// 放在这里 (store/ctx 就绪、label 落定之后, Execute 之前) 是因为这段没有提前
	// return: started 之后的出口都经过下面的终态处理, result 天然只发一次。
	ndjsonMode := flagEventFormat == "ndjson"
	var ev *runEventEmitter
	if ndjsonMode {
		if rid := strings.TrimSpace(flagRunID); rid != "" {
			runID = rid
			ctx = trace.With(ctx, trace.IDs{RunID: runID, SessionID: sessionID})
		} else if runID == "" {
			// 无 store 且未显式给号: 事件行必须有 run_id 可填 (ndjson 才发的匿名号)。
			runID = fmt.Sprintf("run-anon-%d", time.Now().UnixNano())
		}
		ev = newRunEventEmitter(os.Stdout, runID, strings.TrimSpace(flagRunLabel))
		if sessionID != "" {
			ev.emit("session", map[string]any{"session_id": sessionID})
		}
		ev.startHeartbeat()
		// P1 hook 可见性: 与默认路径同一个桥 (agent 路径的 RunIsolated 同样过
		// 内置 hook 链, trace 观测者挂 ctx 即到)。
		ctx = engine.WithHookTraceObserver(ctx, newHookTraceBridge(ev))
		defer ev.stopHeartbeat()
	}

	// 印的是**实际生效**的回合上限, 不是 agent 的声明值。
	//
	// ★ 这里曾经印 spec.MaxTurns, 那是个会说谎的读数: 一个 agent 没声明 maxTurns
	//   时它印 0, 而实际跑的是 150 轮 (longHorizonMaxTurnsOr 的兜底)。声明了 maxTurns
	//   而角色恰好是思考型时, 它印声明的值, 而实际是 1。调试台上"实际生效值"面板
	//   直接吃这一行, 印错了就是让用户拿着一个从没生效过的数字去调优。
	//   取值走与 Execute 同一个 cliStageMaxTurns —— 两处各算一遍迟早分叉。
	effectiveTurns := cliStageMaxTurns(spec.Name, agentTurnCap(spec, longHorizonTurns), longHorizonMaxTurnsOr(longHorizonTurns))

	log.Printf("[agent] 以 %q 运行 (来源: %s, 模型: %q, 回合上限: %d, 工具档位: %s)",
		spec.Name, spec.Source, spec.Model, effectiveTurns, spec.ToolProfile)
	checkerMode := eng.Config.PermissionMode
	if eng.PermChecker != nil {
		checkerMode = eng.PermChecker.ModeValue()
	}
	log.Printf("[agent] 实际权限档: config=%s checker=%s", eng.Config.PermissionMode, checkerMode)
	// 印的是**实际发给模型的**工具数, 不是注册表里的工具总数。
	//
	// ★ 这一行与上面那行是同一类错误的两半, 一起修的: 原先无条件印
	//   len(eng.VisibleTools()) —— 而 Execute 里 disableTools(= 思考型角色) 会把
	//   apiTools 直接置空 (pkg/engine/runner.go:241), **一个工具描述都不发给模型**。
	//   实测: researcher 发出的请求体里 tools 字段**整个不存在**, 而这一行印 433。
	//   调试台的"实际生效值"面板直接吃这个数, 于是对一个根本没拿到工具的 agent
	//   显示"可见工具 433 个" —— 用户会据此以为工具是通的, 转而去查别的方向。
	//
	//   判据必须是驱动实际行为的那个谓词 IsThinkingRole, 与 Execute 里
	//   disableTools 用的是同一个函数 —— 这里再列一遍"哪些算思考型"迟早分叉。
	//   工具面的**档位**(spec.ToolProfile / --allowed-tools 白名单)是另一层,
	//   它改的是 VisibleTools() 的内容, 与这里的置空是叠加关系。
	toolsDisabled := modelconfig.IsThinkingRole(spec.Name)
	if toolsDisabled {
		log.Printf("[agent] 本次可见工具 0 个 (思考型角色 %q: 该角色关闭工具循环, 不向模型暴露任何工具)", spec.Name)
	} else {
		vis := eng.VisibleTools()
		log.Printf("[agent] 本次可见工具 %d 个: %s", len(vis), strings.Join(firstN(vis, 20), ", "))
	}

	runner := buildAgentRunner(eng, spec, mcfg, longHorizonTurns)
	final, runErr := runner.Execute(ctx, userPrompt)
	// agent 路径不走 consumeStreamEvents, 这里单独清一次写作计划前缀/重复稿; 否则
	// --output-format json 的 final 会把“Now write / Structure / 字数目标”当成报告。
	final = sanitizeFinalText(final)
	if runErr != nil {
		errKind = "agent_run_error"
		// 产物一并带回: RunIsolated 在出错时已经把收集到的文本给了, 丢掉它等于让
		// 调试台只能看到"失败了"而看不到失败前跑到了哪一步。
		if final != "" {
			log.Printf("[agent] 失败前的部分产出 (%d 字节): 见 --output-format json 的 final 字段", len(final))
		}
	}

	if ndjsonMode {
		// 先停心跳再发 result —— result 必须是最后一个事件。
		ev.stopHeartbeat()
		ev.emitResult(attachRunUsage(runResultEventData(final, sessionID, errKind), eng))
		// 契约: ndjson 模式下退出码与 is_error 一致 —— runErr 非零本来就走
		// 非零退出, 原样返回即可 (errKind 只在 runErr 非空时置位, 二者同源)。
		if runErr != nil {
			return runErr
		}
		return nil
	}
	if flagOutputFormat == "json" {
		// 用默认路径同一个信封 —— 调试台按 final/is_error/error_kind/session_id
		// 四个字段解析, 两条路径的信封形状必须一致, 否则前端要写两套解析。
		detail := errKind
		if runErr != nil {
			detail = runErr.Error()
		}
		if eerr := emitRunEnvelope(final, sessionID, errKind, nil, nil, envelopeUsage(eng), detail); eerr != nil {
			return eerr
		}
	} else if !flagFinalOnly {
		fmt.Println(final)
	}
	if flagEmitSession && sessionID != "" {
		fmt.Printf("\n__CLAUDE_GO_SESSION__=%s\n", sessionID)
	}
	// 出错时把错误原样返回: 退出码要非零。**但产物已经打出去了** —— 调试台需要
	// 两样都拿到 (is_error 为真 + final 有内容), 只给其一都不足以定位。
	if runErr != nil {
		return runErr
	}
	return nil
}

// applyAgentToolFace 把 agent 声明的工具面/权限档写进引擎, 并重建 hook 链。
//
// ★ 前提: 只在"构造引擎 → 跑一次 → 进程退出"的用法下安全。它改的是 eng.Config
// (进程级状态), 同一进程内第二次 run 会带着上一次的残留。v1 的 `--agent` 是单次
// 运行即退出, 所以成立; **长驻进程 (serve / dashboard / feishu) 里不要复用这个函数** ——
// 那样一个 agent 的工具面会漏到下一个请求上, 而漏的方向可能是放宽。
//
// RefreshHooks 是赋值语义 (registerInternalHooks 里 `e.HookChain = NewHookChain()`,
// 不是追加), 所以重复调用安全。不改工具面时**也必须调它**: ToolGateHook 是在那里面
// 按当前的 AllowedTools/DisabledTools 决定要不要注册的, 顺序反了就是"白名单写进去了
// 但那条闸门没通电", 表现是 agent 的工具面看起来生效了、实际全放行。
func applyAgentToolFace(eng *engine.QueryEngine, spec *agentRunSpec) error {
	if eng == nil || eng.Config == nil {
		return fmt.Errorf("引擎未就绪, 无法应用 agent %q 的工具面", spec.Name)
	}

	// 1) 档位 → 黑名单 (只削**内置**工具)。
	//
	// 用 DisabledTools 而不是 AllowedTools, 理由是这个档位的语义: profile 决定的是
	// "注册哪些内置工具", 而引擎的注册表里除内置工具外还有 Skill / 池工具 / 记忆工具 /
	// MCP —— 飞书那条路径也是先按档位注册、**再把这几类添上去**的。若改用白名单
	// (AllowedTools = 该档注册的内置工具名), 一个 `tool-profile: coding` 的 agent
	// 会连 Skill 工具一起丢掉, 与飞书路径同名的 agent 行为不一致。
	//
	// 求差而不是替换 DisabledTools: 配置里那份可能已经含弱模型掩码 (L4) 等既有禁用,
	// 覆盖会把它们悄悄放开。
	if spec.HasToolProfile {
		allowedByProfile := map[string]bool{}
		for _, n := range builtin.ToolNameCatalog(spec.ToolProfile) {
			allowedByProfile[n] = true
		}
		// 问 admin 档要"全部内置工具"当分母 —— 它等于 RegisterBaseTools 注册的集合,
		// 也就是本引擎写入 reg 的那一批 (见 buildEngine)。ToolNameCatalog 的注释
		// 明确要求判"是不是真工具"问 admin 档。
		for _, n := range builtin.ToolNameCatalog(builtin.ToolProfileAdmin) {
			if allowedByProfile[n] {
				continue
			}
			if eng.Config.DisabledTools == nil {
				eng.Config.DisabledTools = map[string]bool{}
			}
			eng.Config.DisabledTools[n] = true
		}
	}

	// 2) 显式白名单。
	//
	// ★ 与既有白名单**求交**, 不是替换。`--allowed-tools` 已经把引擎限死时, 替换会让
	// 一次受限会话被一个 `--agent` 悄悄放宽 —— 而这是调试入口, 恰恰最可能被喂来路
	// 不明的名字。求交是唯一fail-closed 的方向。
	if spec.HasTools {
		declared := make(map[string]bool, len(spec.Tools))
		for _, t := range spec.Tools {
			if t = strings.TrimSpace(t); t != "" {
				declared[t] = true
			}
		}
		// 注意 HasTools 为真但列表为空 = **显式空白名单** (拒绝一切)。上面那个循环
		// 留下的空 map 正是这个语义, 不要因为它"看起来是空的"就跳过分派。
		if eng.Config.AllowedTools != nil {
			for name := range eng.Config.AllowedTools {
				if !declared[name] {
					delete(eng.Config.AllowedTools, name)
				}
			}
		} else {
			eng.Config.AllowedTools = declared
		}
	}

	// 3) 显式黑名单。
	if spec.HasDisallowedTools {
		for _, t := range spec.DisallowedTools {
			if t = strings.TrimSpace(t); t != "" {
				if eng.Config.DisabledTools == nil {
					eng.Config.DisabledTools = map[string]bool{}
				}
				eng.Config.DisabledTools[t] = true
			}
		}
	}

	// 4) 权限档。两处都要改: Config.PermissionMode 是引擎自己读的 (Plan Mode 判定
	// 等), PermChecker.Mode 是工具执行路径读的。只改一处会让"引擎以为自己是什么档"
	// 与"闸门按什么档放行"分叉, 而那正是权限类缺陷最典型的形态。
	if spec.PermissionMode != "" {
		mode := types.PermissionMode(spec.PermissionMode)
		eng.Config.PermissionMode = mode
		if eng.PermChecker != nil {
			eng.PermChecker.SetMode(mode)
		}
	}

	eng.RefreshHooks()
	return nil
}

// cliAgentRunner 为 CLI run 模式提供的简单 AgentRunner。
type cliAgentRunner struct {
	eng          *engine.QueryEngine
	role         string
	systemPrompt string
	// systemPromptOnly 只注入 systemPrompt，不追加全局 PromptMgr (见 IsolatedRunOptions.DisabledDefaultPrompt)。
	// 由 --system-prompt-only 设置；默认 false = 改造前行为。
	systemPromptOnly bool
	// stage 稳定阶段标识 (agent.RunMetadata.Stage), 供 H3-2 中间态按阶段分账。
	stage string
	// finalizeTurns 最后 N 轮强制收口 (0 = 不收口), 来自角色声明或显式旗标。
	finalizeTurns int
	// finalizeInstruction 收口时保留的调用方输出契约 (空 = 默认 Markdown 报告)。
	finalizeInstruction string
	// mergeBashTargets 启用 run 级 Bash 目标合并闸, 来自角色声明。
	mergeBashTargets bool
	// restrictWritesToCwd 把写类工具限制在当前工作目录内, 来自角色声明。
	restrictWritesToCwd bool
	// citationGate 交付前做一次引用核验, 来自角色声明。
	citationGate bool
	// normalizeEvidence 展开 evidence.md 的"同上"引用, 来自角色声明。
	normalizeEvidence bool
	modelCfg          modelconfig.ResolvedConfig // 为空则使用 eng.APIClient 默认
	// longHorizonMaxTurns 长程档的回合上限 (H4-3), 来自 ai.longHorizonMaxTurns。
	// 0 = 未配置, Execute 用编译期兜底 (与改造前硬编码的 150 同值)。
	longHorizonMaxTurns int
	// stageDecl 本阶段声明的 Hooks / Skills (21.8.12 P4/X1)。
	//
	// 装配期从创建 ctx 捕获 (见 agentFactory), 因为 Execute 的 ctx 是另一份。
	// Model 不在这里 —— 它在 agent.runAgent 内部就被消费掉了 (那条路径覆写
	// ModelConfigKey), 到这里时已经体现在 modelCfg 里。
	stageDecl agent.StageDecl

	// declHooks 装配期就已解析好的 hook 配置 (types.HookConfig), 来自 --agent 的资产声明。
	//
	// 单开一个字段而不是塞进 stageDecl.Hooks: 后者的契约是**声明原文**
	// (<event>:<type>:<target>[:<if>]), 由 hooksFromDecl 在 Execute 里解析。把一份
	// 已解析的 HookConfig 放进去, 会被当成一条拼错的声明整条丢掉 —— 而丢的表现是
	// "资产声明的 hook 没跑", 不报任何错。
	declHooks []types.HookConfig

	// transcriptDir 成员 transcript 的落盘目录 (装配期从 ctx 捕获)。
	// 空 = 不落盘 (单跑路径没有团队目录), 维持旧行为。
	transcriptDir string

	// mu 保护 inject 与 sessionID。中继 (agent 包的 startMidRunMailRelay) 在另一个
	// goroutine 上读 inject, 而 Execute 在起/收时写它 —— 不锁就是数据竞态。
	mu        sync.Mutex
	inject    *engine.InjectQueue // 仅在 Execute 进行中非 nil (21.8.12 P5)
	sessionID string              // 本次 Execute 落盘的 transcript 会话 id
}

// SessionID 实现 agent.SessionIDProvider: 由 agent.runAgent 收进 team.json 的
// memberSessions。空值 = 本次没有落盘。
func (r *cliAgentRunner) SessionID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionID
}

// CanInjectMidRun / InjectMidRun 实现 agent.MidRunMailInjector (21.8.12 P5)。
//
// ★ 队列在这里**每次 Execute 新建一个**, 而不是复用 r.eng 上那个 (main.go 里
// cliAgentRunner 持有的 eng 是全进程共享的一个):
//
//	agentPool 8 并发共用同一个 eng (见 agentFactory 的注释), 引擎级队列下
//	"A 阶段的更正"会被"B 阶段"收走 —— 而两边都看不出异常: 收到的那个当真去做,
//	没收到的那个以为没人给它发信。队列的身份必须是**这次运行**。
func (r *cliAgentRunner) CanInjectMidRun() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inject != nil && r.inject.Active()
}

// InjectMidRun 把一段正文投进本次运行的入站队列; 队列未装配或已失活时返回 false。
//
// 先取局部变量 q 再释放锁, 是因为 Inject 本身可能阻塞 —— 持锁调用会把并发的
// CanInjectMidRun 一起卡住。
func (r *cliAgentRunner) InjectMidRun(text string) bool {
	r.mu.Lock()
	q := r.inject
	r.mu.Unlock()
	if q == nil {
		return false
	}
	return q.Inject(midRunMessage(text))
}

// midRunMessage 把一段注入正文包成 user 消息 (与 pkg/feishu 的同名助手逐字同形)。
//
// 两处各写一份的代价落在 role 上: InjectQueue 按 role 拒, 而拒的表现只是"没送出去" ——
// 一个 role 写错的副本会静默地永不投递, 且没有任何报错指向它。
func midRunMessage(text string) types.Message {
	return types.Message{
		Type:      types.MessageTypeUser,
		UUID:      internal_hook.GenerateUUID(),
		CreatedAt: time.Now(),
		Content:   []types.ContentBlock{{Type: types.ContentBlockText, Text: text}},
	}
}

// cliStageMaxTurns 决定 CLI 路径一个 stage 的回合上限 (H4-3)。
//
// 抽成纯函数是为了能被直接断言: 这段逻辑此前是三个互相覆盖的赋值
// (先 150 → 再被模型级覆盖 → 再被思考型覆盖成 1), 顺序错一次就是一处静默偏差,
// 而它的外部表现只有"某类 stage 多跑或少跑了几十轮"。
//
// 判据与 pkg/feishu 的 stageMaxTurns **同序**:
//  1. 思考型 ⇒ 1 (它与"关工具"是同一个决定, 关工具之后多一轮都没有意义)
//  2. 模型级 maxTurns ⇒ 原样 (kimi 系配的 40 是按那个模型的回合开销定的)
//  3. 长程档
//
// longTurns 由调用方兜到 150 之后再传进来 (见 longHorizonMaxTurnsOr) ——
// 本函数不关心"没配置时用什么", 只关心优先级。
func cliStageMaxTurns(role string, modelTurns, longTurns int) int {
	if modelconfig.IsThinkingRole(role) {
		return 1
	}
	if modelTurns > 0 {
		return modelTurns
	}
	return longTurns
}

// longHorizonMaxTurnsOr 长程档上限, 未配置 (=0) 时取编译期兜底。
//
// 兜底值是 150 —— 与 pkg/feishu 的 stageMaxTurns **不同**: 那里未配置时回落到
// 基线 (不动), 这里回落到 150 (等于改造前 CLI 路径的硬编码值)。两处刻意不一致,
// 因为两条路径的**改造前行为**本来就不一致: 团队侧是 40, CLI 侧是 150。
// "未配置 = 改造前" 是这一整项的唯一纪律, 各自对各自的改造前负责。
func longHorizonMaxTurnsOr(n int) int {
	if n > 0 {
		return n
	}
	return modelconfig.DefaultLongHorizonMaxTurns
}

// maxTokensOrDefault 取一个 >0 的 maxTokens, 否则回落默认。
func maxTokensOrDefault(n, def int) int {
	if n > 0 {
		return n
	}
	return def
}

// hooksFromDecl 把阶段声明的 hook 原文解析成引擎可用的配置 (21.8.12 P4/X1)。
//
// 解析走 hooks.ParseHookDecls —— 与资产 hooks: 段**同一份实现**。在这里再写一遍
// `<event>:<type>:<target>[:<if>]` 的切分, 就是同一套取值域有两个真相源, 而漂移的
// 表现是"同一种写法在资产里读得出、在 stage 里读不出", 不报错。
//
// 解析问题逐条点名、其余照常生效: 一份声明里三条 hook 两条合法一条拼错时, 合法的
// 两条该跑, 拼错的那条该被看见 —— 整份作废会让作者以为"格式整个没写对"。
// effectiveHooks 汇总本次执行要并入引擎 Runner 的外部 hook。
//
// 两条来源**相加**而不是二选一: 资产声明的 hook (declHooks, 已解析) 与阶段声明的
// hook (stageDecl.Hooks, 待解析)。只取一条的后果是"某一种写法在资产里读得出、
// 在 stage 里读不出", 且不报错。
func (r *cliAgentRunner) effectiveHooks() []types.HookConfig {
	out := hooksFromDecl(r.stageDecl, r.stage)
	if len(r.declHooks) == 0 {
		return out
	}
	// append 到新切片: out 可能直接持有 hooksFromDecl 的返回值, 原地追加会让
	// 两次 Execute 共用同一段底层数组 (本 runner 是可复用的)。
	merged := make([]types.HookConfig, 0, len(out)+len(r.declHooks))
	merged = append(merged, out...)
	merged = append(merged, r.declHooks...)
	return merged
}

// hooksFromDecl 解析阶段声明的 hook 串, 返回可用的 hook 配置; 解析问题只记日志、不中断。
//
// 声明写错时**不报错也不生效** —— 这是刻意的: 一个 hook 写法有误不该让整个 stage 跑不起来。
// 代价是这类问题只能从日志里发现 (stage 参数就是为了让日志能指回是哪一段声明)。
func hooksFromDecl(decl agent.StageDecl, stage string) []types.HookConfig {
	if len(decl.Hooks) == 0 {
		return nil
	}
	cfgs, probs := hooks.ParseHookDecls(decl.Hooks)
	for _, p := range probs {
		log.Printf("[Hooks] 阶段 %q 声明的 hook 问题: %s", stage, p)
	}
	return cfgs
}

// stageDeclSkillListing 把阶段声明的技能名渲染成短清单 (21.8.12 P4/X1)。
//
// 取注册表的路径是**这一处最讲究的地方**: 从 Skill 工具自己身上拿
// (skills.SkillTool.Registry), 而不是用包级的 deps.skillReg。
//
// 理由是"哪一份技能库真正在服务这次调用"只有工具知道: 嵌套子代理路径
// (runNestedAgent) 会另造一个 nestedReg 并注册一个新 SkillTool, 那时包级变量指向
// 的仍是**父**的那一份 —— 用包级变量渲染出来的清单与模型按名字 load 得出来的结果
// 不是同一份注册表, 而两者的失配不报错, 只表现为"清单里有、load 说没有"。
// 让工具自答则必然一致。
//
// 渲染不出清单的三条路各自点名: 没有 Skill 工具 (被白名单挡了 / 思考型关工具)、
// 注册表为空、名字没注册。三者都表现为"声明了却什么都没发生", 只有日志能分开它们 ——
// 与 pkg/feishu 的 stageSkillListing 同一口径。
func (r *cliAgentRunner) stageDeclSkillListing() string {
	if len(r.stageDecl.Skills) == 0 {
		return ""
	}
	if r.eng == nil || r.eng.Tools == nil {
		log.Printf("[Skills] 阶段 %q 声明了技能 %v, 但引擎没有工具注册表, 这部分声明不生效",
			r.stage, r.stageDecl.Skills)
		return ""
	}
	raw, ok := r.eng.Tools.Get("Skill")
	if !ok {
		// 思考型角色 (DisableTools) 与 --allowed-tools 白名单都会走到这里, 而两者的
		// **都是**"这条路径上技能面整个不存在" —— 声明无效是必然的, 值得点名的是
		// 作者在关工具的 stage 上声明了技能这个组合本身。
		log.Printf("[Skills] 阶段 %q 声明了技能 %v, 但本次执行没有 Skill 工具 (思考型关工具 / 白名单挡下), 这部分声明不生效",
			r.stage, r.stageDecl.Skills)
		return ""
	}
	st, ok := raw.(*skills.SkillTool)
	if !ok || st.Registry() == nil || st.Registry().Count() == 0 {
		log.Printf("[Skills] 阶段 %q 声明了技能 %v, 但 Skill 工具背后的注册表为空, 这部分声明不生效",
			r.stage, r.stageDecl.Skills)
		return ""
	}
	reg := st.Registry()
	var unknown []string
	for _, n := range r.stageDecl.Skills {
		if _, known := reg.GetAny(n); !known {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) > 0 {
		// "没注册" 与 "注册了但不可注入 (shadow/archived)" 在清单上同形, 所以这里
		// 只报前者 —— 后者是运维已知的状态, 前者一定是打错了字 (与 pkg/feishu 同口径)。
		log.Printf("[Skills] 阶段 %q 声明的技能未在注册表里, 这部分声明不生效: %s",
			r.stage, strings.Join(unknown, ", "))
	}
	contextWindow := 0
	if r.eng != nil && r.eng.Config != nil {
		contextWindow = r.eng.Config.ContextWindow
	}
	return reg.FormatShortListingForNamesWithBudget(r.stageDecl.Skills, contextWindow)
}

// isolatedPositiveEnv 读取规划调用方显式下发的正整数；缺失/非法/负数都回到
// 原客户端默认值。上限 int32 同时避免毫秒转换成 time.Duration 时溢出。
func isolatedPositiveEnv(name string) int {
	n, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(name)), 10, 32)
	if err != nil || n <= 0 {
		return 0
	}
	return int(n)
}

// Execute 以某个 stage/角色的身份跑一次隔离的 agent 执行, 返回最终文本。
//
// 走 engine.RunIsolated 的完整工具循环 (支持原生 tool_use 与 XML/[TOOL_CALL] 回退),
// 而不是裸 SendMessage —— 后者会让模型在文本里塞的工具调用永远不执行, stage 形同空转。
//
// 每次 Execute 新建一个入站队列并 defer 置回 nil: 8 个并发 stage 共用同一个 eng,
// 引擎级队列会让"A 阶段的更正"被 B 阶段收走 (见 CanInjectMidRun 的论证)。
func (r *cliAgentRunner) Execute(ctx context.Context, userPrompt string) (string, error) {
	// 走完整的工具循环 (engine.RunIsolated): 这里既支持 Anthropic 原生 tool_use,
	// 也支持 XML / [TOOL_CALL] bracket 风格的工具调用回退.
	// 之前的实现直接走 client.SendMessage 没有工具循环, 导致 MiniMax 等模型在文本里塞
	// 的 <minimax:tool_call>... 永远不会被执行, 整个 team stage 形同空转.
	//
	// 角色策略: 思考型 (architect/researcher/planner) 关闭工具, 强制单轮产出文档.
	// 操作型 (coder/tester/reviewer) 开放工具循环, 让它真的去读/写/编译代码.
	client := r.eng.APIClient
	if r.modelCfg.ProviderName != "" {
		// 出站模型名走 OutboundModelName —— 与 feishu 侧一致,
		// 见 modelconfig.ResolvedConfig.OutboundModelName。
		client = client.ConfiguredCloneFull(
			r.modelCfg.BaseURL, r.modelCfg.APIKey, r.modelCfg.OutboundModelName(),
			r.modelCfg.FallbackModels, r.modelCfg.FallbackBaseURL, r.modelCfg.FallbackAPIKey,
		)
	}
	role := strings.ToLower(strings.TrimSpace(r.role))

	// 回合上限 (H4-3): 判定顺序与取值收在 cliStageMaxTurns 里, 见那里的注释。
	//
	// 改动前后各有一条要交代:
	//   - **改前**: 这里无条件给 150, 之后再也没有读过 r.modelCfg.MaxTurns ——
	//     模型配置里写的 maxTurns 在这条路径上**从来不起作用** (kimi 系配的 40
	//     也被一起丢掉)。现在它原样优先。
	//   - **改后**: 未配置 ai.longHorizonMaxTurns 时仍是 150
	//     (longHorizonMaxTurnsOr 的兜底), 与改造前逐字相同。
	maxTokens := maxTokensOrDefault(r.modelCfg.MaxTokens, 16384)
	maxTurns := cliStageMaxTurns(role, r.modelCfg.MaxTurns, longHorizonMaxTurnsOr(r.longHorizonMaxTurns))
	// 思考型角色 = 关工具 = 单轮。判据与名单走 modelconfig 的同一份定义 ——
	// "思考型" 是一个集合成员判断, 而这个集合在团队路径上也要用 (见 pkg/feishu
	// 的档位分类)。两处各列一遍名单迟早分叉成"同一个角色在两条路径上跑不同的轮数"。
	disableTools := modelconfig.IsThinkingRole(role)
	if disableTools {
		// 思考型一次性吐完整设计稿; 优先使用模型配置里的 maxTokens
		maxTokens = maxTokensOrDefault(r.modelCfg.MaxTokens, 65536)
	}
	// 阶段专属技能并入 system prompt (21.8.12 P4/X1)。**追加**在装配期那一段之后,
	// 不替换 —— 见 stageDeclSkillListing 的论证。
	stageSystem := r.stageDeclSkillListing()
	systemPrompt := r.systemPrompt
	if stageSystem != "" {
		if strings.TrimSpace(systemPrompt) == "" {
			systemPrompt = stageSystem
		} else {
			systemPrompt = systemPrompt + "\n" + stageSystem
		}
	}

	// 运行中入站队列 (21.8.12 P5 / D6-3 缺口 2 级 2)。每次 Execute 一个 —— 见
	// cliAgentRunner 上那两个方法关于"不能用引擎级队列"的论证 (8 并发共用一个 eng)。
	inject := engine.NewInjectQueue()
	r.mu.Lock()
	r.inject = inject
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.inject = nil
		r.mu.Unlock()
	}()

	// 成员 transcript: 每次 Execute 单独一份 (8 路并发共用同一个 eng, 挂
	// eng.SessionStore 会串台)。目录由 agent.runAgent 写进 ctx; 空目录不落盘。
	var transcriptSink engine.SessionStoreInterface
	if r.transcriptDir != "" {
		// 团队层已发号时沿用它: 放置感知工厂包了一层 runtimeRunner, 外层读不到
		// 内层 runner 的 SessionID(), team.json 只能引用提前下发的那个 id。
		var st *session.SessionStore
		var err error
		if sid := agent.MemberSessionIDFromContext(ctx); sid != "" {
			st, err = session.NewSessionStoreAtID(r.transcriptDir, sid)
		} else {
			st, err = session.NewSessionStoreAt(r.transcriptDir)
		}
		if err == nil {
			transcriptSink = st
			r.mu.Lock()
			r.sessionID = st.SessionID()
			r.mu.Unlock()
			defer st.Close()
		} else {
			log.Printf("[Teams] 成员 transcript 落盘目录不可用 (%s): %v", r.transcriptDir, err)
		}
	}

	var finalResponse *engine.FinalResponseContract
	if role == "ops-rca" {
		finalResponse = &engine.FinalResponseContract{
			RequiredSections:  []string{"## 结论", "## 关键证据", "## 矛盾与缺口", "## 下一步"},
			RequireEvidenceID: true,
			RepairInstruction: "固定保留结论、关键证据、矛盾与缺口、下一步四节；关键证据最多 3 条，下一步只保留一个最高信息增益动作，并按采集能力标注“工具支持/需人工/采集面不支持”。不要复述完整证据表或时间线。",
		}
	}

	// EDG 探针标记: CLAUDE_GO_EDG_FIXTURE 是进程级变量, 在**入口**把它转成本 run
	// 的覆盖 —— 凭据打标的作用域从"整个进程"收窄到"这一次运行", 探针进程里的
	// 其它 run 不会被连坐。已有覆盖 (白名单/预算等) 原样保留, 只补 Fixture。
	if tag := strings.TrimSpace(os.Getenv("CLAUDE_GO_EDG_FIXTURE")); tag != "" {
		ov, _ := engine.RunOverridesFromContext(ctx)
		ov.Fixture = tag
		ctx = engine.WithRunOverrides(ctx, ov)
	}

	out, err := r.eng.RunIsolated(ctx, userPrompt, engine.IsolatedRunOptions{
		SystemPrompt:         systemPrompt,
		DisableDefaultPrompt: r.systemPromptOnly,
		MaxTurns:             maxTurns,
		MaxTokens:            maxTokens,
		Client:               client,
		Stream:               os.Getenv("CLAUDE_GO_ISOLATED_STREAM") == "1",
		RequestTimeout:       time.Duration(isolatedPositiveEnv("CLAUDE_GO_LLM_REQUEST_TIMEOUT_MS")) * time.Millisecond,
		MaxAttempts:          isolatedPositiveEnv("CLAUDE_GO_LLM_MAX_ATTEMPTS"),
		RequestMetrics:       os.Getenv("CLAUDE_GO_LLM_METRICS_JSON") == "1",
		DisableTools:         disableTools,
		FinalizeTurns:        r.finalizeTurns,
		FinalizeInstruction:  r.finalizeInstruction,
		MergeBashTargets:     r.mergeBashTargets,
		RestrictWritesToCwd:  r.restrictWritesToCwd,
		CitationGate:         r.citationGate,
		RequireWebSearch:     r.stageDecl.RequireWebSearch,
		RequireCodeIntel:     r.stageDecl.RequireCodeIntel,
		FinalResponse:        finalResponse,
		NormalizeEvidence:    r.normalizeEvidence,
		Stage:                r.stage, // H3-2 中间态身份; 空 = 身份退化为 Role+Cwd
		Inject:               inject,
		// 阶段声明的 hook 交给引擎并入它既有的 Runner (见 IsolatedRunOptions.Hooks):
		// 这里手上没有那份基线配置 (Runner 构造完就把入参丢了), 而且**替换**会让
		// 平台侧的审计/门禁 hook 在这条执行路径上静默消失。解析与资产 hooks: 段
		// 走同一份实现 —— 两处各写一份的话, `<event>:<type>:<target>[:<if>]` 的
		// 切分规则会漂移成"同一种写法在资产里读得出、在 stage 里读不出"。
		Hooks:      r.effectiveHooks(),
		Transcript: transcriptSink,
	})
	if err != nil {
		// 把目前为止收集到的文本一并带回, 方便上游写 checkpoint / debug.
		if out != "" {
			return out, err
		}
		return "", err
	}
	return out, nil
}

// printStreamEvents 消费 StreamEvent 通道，实现 token-by-token 实时输出。
func printStreamEvents(ch <-chan types.StreamEvent) {
	consumeStreamEvents(ch, false, nil)
}

// consumeStreamEvents 消费 StreamEvent 通道。quiet=false 时 token-by-token 实时
// 输出 (原 printStreamEvents 行为); quiet=true 时不打印, 仅累积最终 (非 thinking)
// 文本与错误分类, 供 --output-format json 的 envelope 使用。
//
// hook 是可选的运行事件挂钩 (nil 安全; 传 nil 时行为与改造前逐字节一致):
//   - StreamEventToolStart/ToolDone 时以 hook("progress", {...}) 上报工具进度
//     (P1 起 data 带 tool/tool_use_id/args_hash/result_bytes, 全部无原文);
//   - thinking 块完成时上报 phase:"thinking" 摘要 (≤200 字符, 纪律同工具摘要;
//     quiet 模式下 thinking 本来整条丢弃, 只有 hook 非 nil 才累积摘要);
//     供 --event-format ndjson 的 progress 事件消费。hook 在流式消费循环内同步调用,
//     实现必须轻量 (emitter.emit 持锁写一行, 不阻塞消费)。
func consumeStreamEvents(ch <-chan types.StreamEvent, quiet bool, hook func(kind string, data map[string]any)) (finalText, errKind string) {
	inThinking := false
	hasOutput := false
	var final strings.Builder
	// thinkingSummary 累积当前 thinking 块的摘要素材 (P1)。只在 hook 非 nil 时
	// 累积, 且封顶 256 字节 —— 摘要只要前 200 字符, 长思考的剩余部分没有意义,
	// 不封顶等于把整段思考留在内存里。
	var thinkingSummary strings.Builder
	flushThinking := func() {
		if hook == nil || thinkingSummary.Len() == 0 {
			return
		}
		hook("progress", map[string]any{
			"phase": "thinking",
			"text":  runProgressText("", thinkingSummary.String()),
		})
		thinkingSummary.Reset()
	}
	for ev := range ch {
		switch ev.Kind {
		case types.StreamEventDelta:
			if ev.IsThinking {
				if hook != nil && thinkingSummary.Len() < 256 {
					thinkingSummary.WriteString(ev.DeltaText)
				}
				if flagFinalOnly || quiet {
					continue // --final-only / json: thinking 过程不输出
				}
				if !inThinking {
					fmt.Print("\033[2m") // dim
					inThinking = true
				}
				fmt.Print(ev.DeltaText)
			} else {
				final.WriteString(ev.DeltaText)
				if quiet {
					hasOutput = true
					continue
				}
				if inThinking {
					fmt.Print("\033[0m") // reset
					inThinking = false
				}
				fmt.Print(ev.DeltaText)
			}
			hasOutput = true
		case types.StreamEventBlockDone:
			// thinking 块完成 → 发摘要事件 (P1)。BlockDone 对每个块都发, 用
			// "有没有累积到 thinking" 当闸门 —— 文本块的 BlockDone 到来时
			// thinkingSummary 是空的, 自然不发。
			flushThinking()
			if inThinking && !quiet {
				fmt.Print("\033[0m")
				inThinking = false
			}
		case types.StreamEventToolStart:
			if hook != nil {
				data := map[string]any{
					"phase": "tool",
					"text":  runProgressText(ev.ToolName, ev.ToolInput),
				}
				// P1 扩展字段: 名字/协议 ID 单列 (消费方不再从 text 首词猜名字),
				// args_hash 是"两次调用是否同一个"的等值判据 (无原文)。
				if ev.ToolName != "" {
					data["tool"] = ev.ToolName
				}
				if ev.ToolUseID != "" {
					data["tool_use_id"] = ev.ToolUseID
				}
				if ev.ToolArgsHash != "" {
					data["args_hash"] = ev.ToolArgsHash
				}
				hook("progress", data)
			}
			if flagDebug && !quiet {
				fmt.Printf("\n[调用工具: %s]\n", ev.ToolName)
			}
		case types.StreamEventToolDone:
			if hook != nil {
				data := map[string]any{
					"phase": "tool",
					"text":  runProgressText(ev.ToolName, ev.ToolResult),
				}
				if ev.ToolName != "" {
					data["tool"] = ev.ToolName
				}
				if ev.ToolUseID != "" {
					data["tool_use_id"] = ev.ToolUseID
				}
				// result_bytes 恒发 (0 也是真实读数: 空结果就是 0 字节) ——
				// 它与 args_hash 配对区分卡死 (同参同果) 与轮询 (同参果在变)。
				data["result_bytes"] = ev.ToolResultBytes
				hook("progress", data)
			}
			if flagDebug && !quiet {
				result := ev.ToolResult
				if len(result) > 200 {
					result = result[:200] + "..."
				}
				fmt.Printf("[工具完成] %s\n", result)
			}
		case types.StreamEventMessageDone:
			// MessageDone 标志一轮 assistant 完成
		case types.StreamEventError:
			if ev.Error != nil {
				errKind = classifyRunError(ev.Error)
				if !quiet {
					fmt.Fprintf(os.Stderr, "\n[Error] %v\n", ev.Error)
				}
			}
		}
	}
	// 流断在 thinking 块中间 (错误/截断) 时 BlockDone 不会来 —— 收尾补发,
	// 摘要丢了比晚到更糟 (混乱思考分析要的正是异常 run 的思考)。
	flushThinking()
	if hasOutput && !quiet {
		fmt.Println()
	}
	return sanitizeFinalText(strings.TrimSpace(final.String())), errKind
}

// sanitizeFinalText 同时清掉两类常见污染: 报告前的写作计划, 以及模型把同一份
// 报告写了两遍 (第二遍通常才是完成稿)。两者都只做结构性裁剪, 不改正文。
func sanitizeFinalText(s string) string {
	return keepLastCompleteReport(stripReportPreamble(s))
}

// keepLastCompleteReport 在输出里出现两份完整报告时保留最后一份。
//
// 触发条件很窄: 至少两个一级标题 (# ), 或至少两个“## 一、结论”式章节。
// 正常报告只有一个一级标题, 不会被裁; 末尾的“附录/参考文献”一级标题不算
// 完成稿, 会被跳过。
func keepLastCompleteReport(s string) string {
	lines := strings.Split(s, "\n")
	// 先按最后一个“像标题”的一级标题切; 附录/参考文献不当作正文起点。
	lastTitle := -1
	titleCount := 0
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "# ") {
			continue
		}
		title := strings.TrimSpace(strings.TrimLeft(t, "#"))
		if containsAnyFold(title, "附录", "appendix", "参考文献", "references") {
			continue
		}
		titleCount++
		lastTitle = i
	}
	if titleCount >= 2 && lastTitle > 0 {
		return strings.TrimLeft(strings.Join(lines[lastTitle:], "\n"), "\n")
	}
	// 没有多个 H1 时, 再按重复的“结论”章节切 (有些报告用 ## 当一级)。
	lastConclusion := -1
	conclusionCount := 0
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "## ") && strings.Contains(t, "结论") {
			conclusionCount++
			lastConclusion = i
		}
	}
	if conclusionCount >= 2 && lastConclusion > 0 {
		// 第二稿常省略 H1, 只剩一个 H1 时上一分支不会触发; 若直接切到
		// 最后一个“## 结论”, 报告会丢掉唯一的标题。把最后一个结论之前的
		// 那个 H1 带上, 保留“标题 + 最后一稿”的形状。
		start := lastConclusion
		if titleCount == 1 && lastTitle >= 0 && lastTitle < lastConclusion {
			return strings.TrimLeft(strings.Join(lines[lastTitle:lastTitle+1], "\n")+"\n\n"+
				strings.Join(lines[lastConclusion:], "\n"), "\n")
		}
		return strings.TrimLeft(strings.Join(lines[start:], "\n"), "\n")
	}
	return s
}

// stripReportPreamble 去掉模型在报告正文前输出的“写作计划”段落。
//
// 为什么需要它: 调研角色要求“最终回答只输出报告正文”, 但弱模型/部分网关
// 仍会把 “Now write the report / Structure: / 字数目标” 当成正文流出来。
// 这些内容会污染 --output-format json 的 final, 也会让下游把计划当结论。
//
// 判据刻意保守: 只在“计划段 + 第一个 Markdown 标题”同时成立时裁剪, 且计划段
// 不超过 16KB; 正常报告开头的摘要段没有这些词, 不会被误删。计划标题 (Plan/
// Structure/Outline/步骤/计划) 会被跳过, 继续找下一个标题。
//
// 4KB 的上限实测不够: CBAM 的一次运行把“要写什么 + 数字复核 + 口径提醒”写了
// 4.2KB 才出第一个标题, 于是整段计划原样进了 final。16KB 仍能挡住“把半篇正文
// 误当计划”的情况, 同时覆盖弱模型的长计划段。
//
// stripReportPreamble removes a model's pre-report planning block when it is
// followed by a Markdown heading. The heuristic is intentionally narrow so a
// normal executive-summary paragraph is never mistaken for planning.
func stripReportPreamble(s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	lines := strings.Split(s, "\n")
	meta := []string{
		"now write", "let me", "i'll write", "i will write", "write the report",
		"final report", "draft report", "structure:", "word count", "body 1500",
		"evidence.md written", "evidence.md 已写入", "now produce", "字数目标",
		"让我", "现在写", "开始写", "已写入", "写作计划",
	}
	planningHeading := []string{"plan", "structure", "outline", "steps", "计划", "结构", "步骤", "提纲"}
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if !(strings.HasPrefix(t, "# ") || strings.HasPrefix(t, "## ") || strings.HasPrefix(t, "### ")) {
			continue
		}
		prefix := strings.Join(lines[:i], "\n")
		if len(prefix) > 16384 || !containsAnyFold(prefix, meta...) {
			return s
		}
		title := strings.TrimSpace(strings.TrimLeft(t, "#"))
		if containsAnyFold(title, planningHeading...) {
			continue
		}
		return strings.TrimLeft(strings.Join(lines[i:], "\n"), "\n")
	}
	return s
}

// containsAnyFold 判断 s 是否包含任意一个子串 (大小写不敏感)。
func containsAnyFold(s string, subs ...string) bool {
	lower := strings.ToLower(s)
	for _, sub := range subs {
		if strings.Contains(lower, strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

// classifyRunError 把流式错误粗分成种类 (timeout/rate_limit/overloaded/prompt_too_long/error),
// 写进 JSON 信封供调用方决定重试策略, 免得去解析自由文本。
//
// 判据是**子串匹配错误消息**: 上游改一次措辞就会静默落进 default 分支。分类结果只用于
// 选择重试策略, 不用于判定成败 (成败看 err 本身), 因此误判的代价是"重试方式不最优",
// 不是"错误被吞掉"。
//
// classifyRunError maps a stream error to a coarse kind for the JSON envelope
// so callers can pick a retry strategy without parsing free-form messages.
func classifyRunError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "context deadline") || strings.Contains(msg, "timeout"):
		return "timeout"
	case strings.Contains(msg, "rate limit") || strings.Contains(msg, "429"):
		return "rate_limit"
	case strings.Contains(msg, "overloaded") || strings.Contains(msg, "529"):
		return "overloaded"
	case strings.Contains(msg, "too long") || strings.Contains(msg, "context length") || strings.Contains(msg, "max tokens"):
		return "prompt_too_long"
	default:
		return "error"
	}
}

// parseAllowedTools 把逗号分隔的工具白名单解析成集合, 三态语义见 effectiveAllowedTools。
//
// 算法解读：
//
//	原理：nil 与"非 nil 空集"在这里是**两个不同的值**, 分别表示"没人声明白名单"与
//	      "有人声明了一个空白名单"。前者放行全部工具, 后者拒绝全部工具 (fail-closed)。
//	关键不变量：只有**完全为空**的旗标才返回 nil。一个非空但解析不出任何有效项的值
//	      (如 " , ") 必须返回非 nil 空集 —— 否则调用方模板渲染成空白时会静默地
//	      把全部工具暴露出去, 而"模板渲染成空"恰恰是最需要 fail-closed 的情形。
//	代价与边界：只做去空白与切分, 不校验工具名是否存在; 不存在的名字会被引擎当作
//	      "没有这个工具"而不是"白名单里有笔误"。
//	设计权衡：不做"友好化" (例如把空集当成 nil), 因为那会把一次真实的声明收紧
//	      悄悄变成完全放行 —— 两个方向的错都不可接受时, 选 fail-closed 那一侧。
//
// parseAllowedTools splits a comma-separated whitelist into a set. Only a
// fully-empty flag ("") yields nil (no whitelist). A non-empty flag that parses
// to zero valid entries (e.g. " , ") returns a non-nil EMPTY set, which the
// engine treats as deny-all — fail-closed, so a caller template that renders
// blank never silently exposes every tool.
func parseAllowedTools(csv string) map[string]bool {
	csv = strings.TrimSpace(csv)
	if csv == "" {
		return nil
	}
	set := make(map[string]bool)
	for _, t := range strings.Split(csv, ",") {
		if t = strings.TrimSpace(t); t != "" {
			set[t] = true
		}
	}
	return set
}

// effectiveAllowedTools 合并工具白名单的两个来源, 优先级 flag > config。
//
// 为什么需要 config 这一侧: 托管 Agent 的部署态由平台下发岗位的工具面, 而此前
// 白名单只能拼命令行 —— 命令行参数**不可回读** (进程起来后没人知道当时传了什么)、
// **不可版本化** (改一次没法 diff / 回滚)、**不可对账** (只有下发没有生效的回程)。
// 平台 launcher 传的正是空 --allowed-tools 加一份 config, 所以这一侧不通就等于
// 岗位模板下发不了工具面。
//
// 三态语义 (与 engine.Config.AllowedTools 逐字一致, 不做任何"友好化"):
//
//	flag 非空          → 用 flag 解析结果 (非 nil, 空串" , "会解析成空集 = 拒绝一切)
//	flag 空, config 有 → 用 config 那份 (非 nil; 空数组同样是拒绝一切)
//	两边都空           → nil = 不设白名单 (全部工具可见)
//
// 最后一行的区分是**实质**的: 前两种是"有人声明了白名单" (哪怕声明成空), 第三种是
// "没人声明"。把第三种也当成拒绝一切, 会让每一次没配白名单的交互式运行一个工具都
// 调不动 —— fail-closed 要防的是"岗位模板渲染成空却当成全放行", 不是"本来就没设限"。
// effectiveCLIDisablePlanNext 让 CLI 显式白名单对 plan_next 入口同样生效。
//
// 引擎层 Config.AllowedTools 默认豁免 plan_next 是留给托管 agent 的 EDG 契约；
// 但用户在 CLI 上显式写 --allowed-tools Read,Bash 时，合理预期是「只有这些工具可见」。
// 这里在 CLI 装配层把「非 nil 白名单且不含 plan_next」翻译成 DisablePlanNext=true，
// 既不改引擎默认契约，也能让 runner/engine 同步裁掉 plan_next 使用说明段。
func effectiveCLIDisablePlanNext(noPlanNext bool, allow map[string]bool) bool {
	if noPlanNext {
		return true
	}
	if allow != nil {
		for name := range allow {
			if name == "plan_next" {
				return false
			}
		}
		// 非 nil 但不含 plan_next（含空集 fail-closed）→ 关闭入口。
		return true
	}
	return false
}

func effectiveAllowedTools(flagCSV string, jsonCfg *feishu.JSONConfig) map[string]bool {
	if strings.TrimSpace(flagCSV) != "" {
		return parseAllowedTools(flagCSV)
	}
	if jsonCfg == nil || jsonCfg.AllowedTools == nil {
		return nil
	}
	set := make(map[string]bool, len(jsonCfg.AllowedTools))
	for _, t := range jsonCfg.AllowedTools {
		set[t] = true
	}
	return set
}

// cliDefaultToolsPoolEnabled 解析 CLI 默认精简工具池开关：
// env 显式真值优先，显式假值次之；未设置时，无白名单默认开、有非 nil 显式白名单默认关。
func cliDefaultToolsPoolEnabled(getenv func(string) string, hasExplicitWhitelist bool) bool {
	if getenv != nil {
		switch strings.ToLower(strings.TrimSpace(getenv(tool.EnvToolsPool))) {
		case "1", "true", "on", "yes":
			return true
		case "0", "false", "off", "no":
			return false
		}
	}
	return !hasExplicitWhitelist
}

// firstLine 取字符串第一行 (无换行时原样返回), 用于把多行描述压成一行展示。
func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx]
	}
	return s
}

// formatNameList 把名字列表拼成逗号分隔串; 空列表返回 "(none)" (而不是空串, 以便区分"没有"与"没打印")。
func formatNameList(items []string) string {
	if len(items) == 0 {
		return "(none)"
	}
	return strings.Join(items, ", ")
}

// engineDeps shared dependencies for the root engine and nested Agent runs.
type engineDeps struct {
	cfg         *engine.Config
	apiClient   *api.Client
	hookRunner  *hooks.Runner
	permChecker *permissions.Checker
	compactor   *compact.Compactor
	promptMgr   *prompt.Manager
	mcpConns    []*mcp.Connection
	skillReg    *skills.Registry
	// hookConfigs 是构造 hookRunner 用的那一份配置, 与 hookRunner 并排留着是因为
	// 子代理要给自己的 Runner **追加**资产声明的 hook (21.8.12 P2): 只留 Runner 的话
	// 那份配置在构造完之后就取不回来了, 于是子代理只能要么复用父 Runner (资产 hook
	// 装到父会话身上, 而父引擎同时在跑自己的轮次) 要么丢掉继承来的 hook。两者都错。
	hookConfigs []types.HookConfig
	// traceStore 供嵌套子代理引擎共用同一份轨迹底座 (design/01 §4.8)。
	// 在 deps 构造之后才被赋值 (TraceStore 要先算出 stateDir), 故可为 nil。
	traceStore *tracestore.Store
}

// mcpConnectTimeout 是单个 MCP server 的握手预算 (initialize → initialized → tools/list)。
//
// 为什么必须有: connectMCP 的调用方传的是 context.Background(), 而 connectStdio 全程
// 继承这个 ctx 起子进程 —— 一个**哑掉的** server (npx 拉包卡住、stdio 前半死不回
// initialize) 会把 buildEngine 永久挂住, 卡在事件发射器创建之前, 于是整个 run 一条
// 输出都没有, 看起来像"claude-go 死了"。MCP 是可选依赖, 可选依赖坏掉必须降级,
// 不能连坐主流程 (同"首字节超时"与看门狗的纪律)。
//
// 默认 20s 是 npx 冷启动 + 拉包的量级; 用 CLAUDE_GO_MCP_CONNECT_TIMEOUT 覆盖
// (Go duration 语法), 设成 0 或负数 = 关掉超时 (退回旧行为, 调试握手用)。
const defaultMCPConnectTimeout = 20 * time.Second

func mcpConnectTimeout() time.Duration {
	v := os.Getenv("CLAUDE_GO_MCP_CONNECT_TIMEOUT")
	if v == "" {
		return defaultMCPConnectTimeout
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "CLAUDE_GO_MCP_CONNECT_TIMEOUT=%q 解析失败, 用默认 %s\n", v, defaultMCPConnectTimeout)
		return defaultMCPConnectTimeout
	}
	return d
}

// connectMCP 按 MCP 配置文件的 mcpServers 段逐个建立连接, 返回成功的连接列表。
//
// 单个 server 连接失败/超时只告警并跳过, 不让整次启动失败; path 为空直接返回 (nil, nil) ——
// "没配 MCP"是常态而非错误。
func connectMCP(ctx context.Context, path string) ([]*mcp.Connection, error) {
	if path == "" {
		return nil, nil
	}
	cfgs, err := mcp.LoadServerConfigsFromFile(path)
	if err != nil {
		return nil, err
	}
	budget := mcpConnectTimeout()
	out := connectMCPBatch(ctx, cfgs, budget, func(ctx context.Context, cfg mcp.ServerConfig, b time.Duration) (*mcp.Connection, error) {
		// 每个并发握手使用独立 Client 实例，杜绝共享 Client 内部状态竞争。
		return connectMCPOne(ctx, mcp.NewClient(), cfg, b)
	})
	return out, nil
}

type mcpDialFunc func(ctx context.Context, cfg mcp.ServerConfig, budget time.Duration) (*mcp.Connection, error)

// connectMCPBatch 并发发起 MCP 握手（原来逐个串行等待 20s 预算，N 个卡死的 server 会把
// run 冷启动拖到 N×20s）；总耗时上限收敛为单个最慢 server 的预算。返回结果保持配置顺序，
// stderr 告警也在主协程按序输出，避免并发交错。
func connectMCPBatch(ctx context.Context, cfgs []mcp.ServerConfig, budget time.Duration, dial mcpDialFunc) []*mcp.Connection {
	type slot struct {
		name    string
		skipped bool
		conn    *mcp.Connection
		err     error
	}
	slots := make([]slot, len(cfgs))
	var wg sync.WaitGroup
	for i, cfg := range cfgs {
		slots[i].name = cfg.Name
		if cfg.Command == "" {
			slots[i].skipped = true
			continue
		}
		wg.Add(1)
		go func(i int, cfg mcp.ServerConfig) {
			defer wg.Done()
			conn, err := dial(ctx, cfg, budget)
			slots[i].conn, slots[i].err = conn, err
		}(i, cfg)
	}
	wg.Wait()

	out := make([]*mcp.Connection, 0, len(cfgs))
	for _, s := range slots {
		if s.skipped {
			fmt.Fprintf(os.Stderr, "skip MCP server %q: empty command\n", s.name)
			continue
		}
		if s.err != nil {
			fmt.Fprintf(os.Stderr, "MCP %q: %v\n", s.name, s.err)
			continue
		}
		out = append(out, s.conn)
	}
	return out
}

// connectMCPOne 给单个 server 的握手套上独立预算。budget<=0 = 不限时。
func connectMCPOne(ctx context.Context, c *mcp.Client, cfg mcp.ServerConfig, budget time.Duration) (*mcp.Connection, error) {
	if budget <= 0 {
		return c.Connect(ctx, cfg)
	}
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	conn, err := c.Connect(cctx, cfg)
	if err != nil {
		// 超时是最常见也最难自诊的一类: 文案里点明"握手超时"与怎么放宽,
		// 否则用户只看到一句 stdio 连接失败。
		if cctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("握手超时 %s (initialize 无应答); 该 server 已跳过, 不影响本次运行。放宽: CLAUDE_GO_MCP_CONNECT_TIMEOUT=60s", budget)
		}
		return nil, err
	}
	return conn, nil
}

// ==================== P5: subagent_type 的资产查表 (21.8.12) ====================
//
// 与 pkg/feishu/session.go 同名的两个函数是**故意的重复**, 不是抄漏——但它们的重复
// 方式值得写清楚: 飞书那侧返回的档位经 ConstraintSet (ProfileSourceExplicit, 有来源
// 可审计), 这侧的 CLI 没有约束体系, 直接决定注册哪个档位。两处都只做同一件事:
// 查表 + 校验声明取值是否合法, 非法就留痕并当作"没声明"。
//
// 判据是 cmd/claude-go/p5_asset_wiring_test.go: 它直接调 runNestedAgent, 从
// 出站请求里数工具集。

// cliBindAgentAsset 按 subagent_type 装配出这份 agent 的全部声明 (21.8.12 P2)。
//
// 与飞书那条路径**共用同一个组装器** (pkg/agentbind): 档位合法性、技能对池、
// hook 解析、权限档宽严判定这几条规则只有一处定义。分成两份会让"同一样的 .md 在
// 两条路径上装出不同结果", 而那种差异从任何单侧看都是不可见的。
//
// 返回 nil 表示"没查到 / 非 active", 调用方照旧走各自的基线。
func cliBindAgentAsset(subagentType string, skillReg *skills.Registry) *agentbind.AssetBinding {
	if strings.TrimSpace(subagentType) == "" {
		return nil
	}
	b := agentbind.BindAgentAsset(subagentType, skillReg)
	for _, w := range b.Warnings() {
		log.Printf("[P2][warn] %s", w)
	}
	return b
}

// loadAssetCatalog 装载资产索引 (21.8.12 P0/P1), 返回一行摘要供调用方打日志。
//
// CLI 与飞书两条启动路径都要调它: 资产目录的读取方此前**一处都没有**, 只在其中
// 一条路径上补, 会让"CLI 里能用的 agent 定义, 飞书里查不到"成为一条没人知道的规则。
func loadAssetCatalog(cwd, stateDir string) string {
	roots := asset.DefaultRoots(cwd, stateDir)
	set := asset.LoadStandard(roots)
	agent.SetAgentCatalog(set)
	for _, p := range set.DedupReport() {
		log.Printf("[asset][warn] %s", p)
	}
	return set.Describe(roots)
}

// runNestedAgent 以嵌套子代理的身份跑一次执行: 独立工具注册表 + 资产声明的档位/权限/工具面。
//
// 算法解读：
//
//	原理：子代理的工具面由**基线 + 收窄**两步决定 —— 资产声明了 tool-profile 就按档位
//	      注册, 否则注册全量内置工具; 之后无论走哪条分支都补上 Agent/delegate_task/MCP/Skill
//	      四个工具 (档位收窄不该切断递归派生能力)。
//	关键不变量：资产声明只能**收窄**权限与工具面。权限档走 permissions.Widens 显式判宽,
//	      更宽的声明被拒绝并记日志; 工具名单则照 ApplyConstraints 的两条规则 ——
//	      黑名单取并集、白名单取**交集** (nestedCfg 从父引擎拷来, 整个覆盖等于把父会话的
//	      白名单放宽成资产那份, 那是权限提升)。门槛用 HasTools (键写没写) 而不是
//	      长度: `tools: []` 的语义是拒绝一切, 用长度当门槛会把它静默吃掉、退化成全放行。
//	代价与边界：每次派生都新建一个 Registry 并重放全部注册, 深递归下开销可观;
//	      模型确定化烘焙会清空 ExecutionModel/PlanClient, 子代理全程单模型。
//	设计权衡：不做 ProfileNarrows 收窄判定 —— 这条路径的基线是全量内置工具集,
//	      六个档位都在它的子集里, 该判定恒真因而无信息, 加一道恒真的闸只会制造
//	      "看起来有防护"的假象。
func runNestedAgent(ctx context.Context, deps *engineDeps, runAgent agent.RunAgentFunc, agentPrompt string, opts agent.RunOptions) (string, error) {
	nestedReg := tool.NewRegistry()
	// P5 查表 (21.8.12): subagent_type 先按 agent 资产查表, 查到就用资产声明的档位。
	//
	// 这条路径改造前比飞书那条更彻底: 它**根本不按档位装配**, 一律 RegisterBaseTools
	// (全量内置工具)。所以资产声明的 tool-profile 在这里原本连一个可能的落点都没有。
	//
	// 这里**不做 ProfileNarrows 收窄判定**, 理由不是"不想做"而是"在这条路径上它恒
	// 成立因此没有信息": 基线是全量内置工具集, 六个档位注册的每一件都在它的子集里,
	// 没有任何一份声明能放宽。反过来说, 加一道恒真的闸只会制造一种"看起来有防护"的
	// 假象 —— 而它还会真的挡掉合法声明: 我第一版就是拿 coding 当基线去判, 结果
	// `analysis` 与 `coding` 互不包含 (analysis 有 WebSearch、coding 有 Bash/Write),
	// ProfileNarrows 两个方向都返回 false, 于是最该生效的那份声明被静默拒掉了。
	//
	// 真正该挡的是**取值不认识**: 那由 cliAgentAssetProfile 负责 (它把非法取值当作
	// "没声明"并记日志) —— 不挡的话 NormalizeToolProfile 会把 `codign` 静默掰成 chat,
	// 子代理会突然什么都没有, 而日志上一个字都没有。
	//
	// 注意下面几个注册 (Agent/delegate_task/MCP/Skill) 在**两种分支之外**, 无论走哪个
	// 档位都注册 —— 档位收窄不该切断递归派生能力 (那是"削错了东西")。
	assetBind := cliBindAgentAsset(opts.SubagentType, deps.skillReg)
	if assetBind == nil {
		assetBind = &agentbind.AssetBinding{} // 空读数: 下面的声明一律空, 走基线
	}
	if assetBind.HasToolProfile {
		nestedProfile := assetBind.ToolProfile
		if opts.MetricsSource == "dynamic_workflow" && !builtin.ProfileHasBash(nestedProfile) {
			// Dynamic Workflow read-only subagents keep Bash (data processing);
			// explicit tool allow/deny lists still apply below.
			nestedProfile = builtin.ToolProfileWorkflow
		}
		builtin.RegisterProfileToolsWithStore(nestedReg, nil, nil, nestedProfile)
	} else {
		builtin.RegisterBaseTools(nestedReg, nil)
	}
	// Workflow subagents use the working-state ledger; base-tools registration
	// does not include working_state yet, so register it explicitly.
	if opts.MetricsSource == "dynamic_workflow" || opts.WorkingState {
		if _, ok := nestedReg.Get(builtin.WorkingStateToolName); !ok {
			nestedReg.Register(builtin.NewWorkingStateTool())
		}
	}
	ptc.MaybeRegister(nestedReg)
	mcp.RegisterMCPTools(nestedReg, deps.mcpConns)
	if deps.skillReg != nil && deps.skillReg.Count() > 0 {
		nestedReg.Register(skills.NewSkillTool(deps.skillReg))
	}
	// 子代理自己也带轨迹底座: 本条路径**给子代理又注册了一次 Agent 工具**(飞书那条
	// 不注册), 递归可以很深。这里若用裸 NewAgentTool, 第 2 层及以下的派生就再次不可见,
	// 而恰恰是深层递归最需要被看见。delegate_task 同样注册, 子代理也能继续分解。
	nestedReg.Register(agent.NewAgentToolWithTrace(runAgent, deps.traceStore))
	nestedReg.Register(agent.NewDelegateToolWithTrace(runAgent, deps.traceStore, 80))

	nestedCfg := *deps.cfg
	if strings.TrimSpace(opts.Cwd) != "" {
		nestedCfg.Cwd = opts.Cwd
	}
	client := deps.apiClient
	// P2 声明: 资产声明的模型 / 回合上限 —— 只在真的声明了时才生效, 且**弱于**
	// 调用方显式传的 opts (显式参数 > 资产默认: 一个派生点说"这个子任务用快模型"
	// 比资产里那句常驻默认更具体)。
	if assetBind.Model != "" && opts.Model == "" {
		opts.Model = assetBind.Model
	}
	if assetBind.MaxTurns > 0 && opts.MaxTurns <= 0 {
		opts.MaxTurns = assetBind.MaxTurns
	}
	if opts.Model != "" {
		// 子代理模型确定化烘焙: 既改 Config.Model 标签, 又把模型写进 client 副本,
		// 并清空 ExecutionModel/PlanClient —— 子代理全程单模型, 不套用主会话的
		// 相位路由 (含规划期 plan 模型路由, 否则 delegate_task 在规划期会被 plan
		// 客户端劫持, 违背"子代理固定取指定模型"契约)。
		// (原实现只改 nestedCfg.Model 标签, 实际 client 仍是规划方模型, 靠首回合
		// WithModel 恰好救回; 这里把"恰好"变成"确定"。)
		nestedCfg.Model = opts.Model
		nestedCfg.ExecutionModel = ""
		nestedCfg.PlanClient = nil
		if opts.Model != client.Model {
			client = client.WithModel(opts.Model)
		}
	}
	if opts.MaxTurns > 0 {
		nestedCfg.MaxTurns = opts.MaxTurns
	}
	if opts.MaxToolResultChars > 0 {
		nestedCfg.MaxToolResultChars = opts.MaxToolResultChars
	}
	if opts.ReadCache != nil {
		nestedCfg.ReadCache = opts.ReadCache
	}
	// Runtime observation/context features are opt-in per nested agent. Always
	// assign (including false/zero) so parent session flags never leak in.
	nestedCfg.FreezePrefix = opts.FreezePrefix
	nestedCfg.AutoHandoff = opts.AutoHandoff
	nestedCfg.AutoHandoffContextTokens = opts.AutoHandoffContextTokens
	nestedCfg.AutoHandoffToolCalls = opts.AutoHandoffToolCalls
	nestedCfg.WorkingState = opts.WorkingState
	nestedCfg.RunawayGuard = opts.RunawayGuard
	nestedCfg.GoalContinuation = opts.GoalContinuation
	nestedCfg.GoalContinuationMax = opts.GoalContinuationMax
	if opts.MetricsWorkflow != "" {
		nestedCfg.MetricsWorkflow = opts.MetricsWorkflow
	}
	if opts.MetricsRole != "" {
		nestedCfg.MetricsRole = opts.MetricsRole
	}
	if opts.MetricsSource != "" {
		nestedCfg.MetricsSource = opts.MetricsSource
	}
	if opts.MetricsPurpose != "" {
		nestedCfg.MetricsPurpose = opts.MetricsPurpose
	}
	perm := deps.permChecker
	if opts.ReadOnly {
		nestedCfg.PermissionMode = types.PermissionModePlan
		perm = permissions.NewChecker(types.PermissionModePlan)
	}
	// P2 权限档声明: **只许收窄**。资产目录是 state/project/user 三层都写得进去的
	// 地方, 一份 .md 里写 `permission-mode: bypass` 若无条件生效, 就是一条从文件到
	// 权限的提升路径 —— 而且完全静默。口径与飞书那条路径、与 ApplyConstraints 的
	// "约束按构造只会收窄"一致。
	if assetBind.HasPermissionMode {
		if permissions.Widens(nestedCfg.PermissionMode, assetBind.PermissionMode) {
			log.Printf("[P2][warn] agent 资产 %q 声明的 permission-mode=%q 比外层 (%q) 更宽, 已拒绝"+
				" —— 声明只能收窄权限面", assetBind.Name, assetBind.PermissionMode, nestedCfg.PermissionMode)
		} else {
			nestedCfg.PermissionMode = assetBind.PermissionMode
			perm = permissions.NewChecker(assetBind.PermissionMode)
		}
	}

	// 工具名单 (P2′): 资产声明的 `tools:` 白名单与 `disallowed-tools:` 黑名单。
	//
	// ★ 这里补的是一个**已经存在的洞**, 不是新功能。改造前 assetBind 已经把这两份名单
	// 解析出来、也写进了装配读数 (Binding.Declared), 但**没有任何一行把它们送进运行时**
	// —— 于是 `disallowed-tools: [Bash]` 的效果是"报告里写着挡了, 实际一个没挡"。
	//
	// 本条路径不用 ConstraintSet (那是飞书路径的机制), 所以直接写 cfg 的两个字段 ——
	// 但仍然照 ApplyConstraints 的**同两条规则**: 黑名单取并集, 白名单取交集。
	// 只按自己的来源"放行"是权限提升: nestedCfg 是从父引擎拷来的, 它的 AllowedTools
	// 是父会话的有效约束, 拿资产那份整个盖上去等于把父会话的白名单**放宽**成资产的。
	//
	// ★ 门槛是 HasTools (键写没写), **不是** `Tools != nil` 也不是 `len(Tools) > 0`。
	//
	// 这两个更"自然"的写法都会把 `tools: []` 吃掉: 依赖 nil-ness 就等于依赖
	// bindTools 记得把空名单补成非 nil 空切片 (一条别处一改就悄悄失效的隐式约定),
	// 用长度当门槛则连"空名单"这个分支都进不来。而 `tools: []` 的语义正是
	// fail-closed 拒绝一切 —— 它被吃掉之后, 这份声明在运行时的效果与"没写 tools:"
	// 逐字相同: 子代理拿到父会话的全部工具。一份刻意收紧的声明静默变成完全放行,
	// 是本条分支最不能出的错。
	if assetBind.HasTools {
		if nestedCfg.AllowedTools == nil {
			next := make(map[string]bool, len(assetBind.Tools))
			for _, n := range assetBind.Tools {
				next[n] = true
			}
			nestedCfg.AllowedTools = next
		} else {
			next := make(map[string]bool, len(assetBind.Tools))
			for _, n := range assetBind.Tools {
				if nestedCfg.AllowedTools[n] {
					next[n] = true
				}
			}
			// 交集之后的空 map 是**合法**的 (父会话白名单与资产白名单不相交 ⇒
			// 这个子代理什么工具都不给)。这不是误配, 但它是"什么都不给", 必须
			// 让人看得见 —— 否则下一个现象是"子代理一个工具都没调, 也没有报错"。
			//
			// 两条成因分开关照: 显式空白名单是**作者要求**的拒绝一切 (设计如此),
			// 交集为空才是"两份名单各写各的、恰好不相交"(通常是要修的配置)。
			if len(next) == 0 {
				if len(assetBind.Tools) == 0 {
					log.Printf("[P2] agent 资产 %q 声明了显式空白名单 (tools: []), 子代理 %q 将按声明拒绝一切工具",
						assetBind.Name, opts.SubagentType)
				} else {
					log.Printf("[P2][warn] agent 资产 %q 的 tools 白名单与父会话白名单不相交, "+
						"子代理 %q 将**没有任何工具可用** (资产=%v)", assetBind.Name, opts.SubagentType, assetBind.Tools)
				}
			}
			nestedCfg.AllowedTools = next
		}
	}
	// 黑名单这一维用 HasDisallowedTools 而不是 len()>0: `disallowed-tools: []` 是
	// "声明了一份空黑名单" (一处都不挡), 与"没写这一行"在本条路径上**行为**确实一样
	// (空集合的并集是空), 但存在那一侧不同 —— 对账要拿它去回答"这份声明到底管了没有"。
	// 用长度当门槛会让这份声明在对账里彻底隐形。行为相同、读数不同, 正是这类键的共性。
	if assetBind.HasDisallowedTools {
		if nestedCfg.DisabledTools == nil {
			nestedCfg.DisabledTools = make(map[string]bool, len(assetBind.DisallowedTools))
		}
		for _, n := range assetBind.DisallowedTools {
			nestedCfg.DisabledTools[n] = true
		}
	}

	nestedPromptMgr := prompt.NewManager(nestedCfg.Cwd)
	nestedPromptMgr.CustomPrompt = deps.promptMgr.CustomPrompt
	nestedPromptMgr.AppendPrompt = deps.promptMgr.AppendPrompt
	// P2: 资产正文追加在**继承来的** AppendPrompt 之后, 而不是替换它 —— 父会话经
	// --append-system-prompt 传下来的指令与这份 agent 自己的角色指令是两回事, 一份
	// 都不该吃掉另一份。
	if p := assetBind.Prompt; p != "" {
		if nestedPromptMgr.AppendPrompt != "" {
			nestedPromptMgr.AppendPrompt = nestedPromptMgr.AppendPrompt + "\n\n" + p
		} else {
			nestedPromptMgr.AppendPrompt = p
		}
	}
	nestedPromptMgr.OverridePrompt = deps.promptMgr.OverridePrompt
	nestedPromptMgr.CoordinatorPrompt = deps.promptMgr.CoordinatorPrompt
	nestedPromptMgr.AgentPrompt = deps.promptMgr.AgentPrompt
	nestedPromptMgr.Model = nestedCfg.Model
	nestedPromptMgr.SkillListing = deps.promptMgr.SkillListing
	// P2 skill 绑定: 资产声明的技能并进这份子代理的技能清单。并进而非替换 ——
	// 继承来的那份是父会话的池视图, 整个换掉等于资产声明顺带撤销了父会话的技能面。
	// 没有技能池 (deps.skillReg 为空) 时组装器已经报过 unknown_name, 这里不重复留痕。
	if len(assetBind.Skills) > 0 && deps.skillReg != nil {
		if extra := deps.skillReg.FormatShortListingForNamesWithBudget(assetBind.Skills, nestedCfg.ContextWindow); strings.TrimSpace(extra) != "" {
			if nestedPromptMgr.SkillListing != "" {
				nestedPromptMgr.SkillListing = nestedPromptMgr.SkillListing + "\n" + extra
			} else {
				nestedPromptMgr.SkillListing = extra
			}
		}
	}
	nestedPromptMgr.ShowEnvironmentDate = deps.promptMgr.ShowEnvironmentDate

	// P2 hook 绑定: 资产声明的外部 hook **追加**在继承来的 Runner 的配置之后。
	//
	// Runner 是 per-调用 构造的 (deps.hookRunner 属于父引擎), 所以这里要给子代理
	// 单独建一个 —— 复用父的那个会让资产 hook 装到父会话身上 (而那个引擎同时还在
	// 跑父会话自己的轮次)。没有声明时**逐字节复用** deps.hookRunner: 这是常态路径,
	// 不该因为多了一次无意义的构造而改变任何行为。
	nestedHookRunner := deps.hookRunner
	if len(assetBind.Hooks) > 0 {
		merged := make([]types.HookConfig, 0, len(deps.hookConfigs)+len(assetBind.Hooks))
		merged = append(merged, deps.hookConfigs...)
		merged = append(merged, assetBind.Hooks...)
		nestedHookRunner = hooks.NewRunnerWithContext(ctx, merged, "")
	}

	// 生命周期 hook 的**开始**两拍 (与 pkg/feishu/session.go 的 runNestedAgent 逐条对齐)。
	//
	// 只把资产声明的 hook 装进 Runner 而从不触发, 它就是一个装配读数上的 wired、
	// 对账上的干净、运行上永远不跑的脚本 —— 声明了但没人读。
	//
	// 为什么放在这里而不是更早: SessionStart/SubagentStart 必须发生在**本轮引擎开始
	// 跑之前**、且只发生一次。放在 SubmitMessage 之前是这个函数里唯一同时满足这两条
	// 的位置。
	//
	// 只对**新构造的** Runner 触发 (deps.hookRunner 由父引擎创建并会在父会话的各轮里
	// 重复使用, 在这里再触发一次会让父会话的 SessionStart 变成每个子代理一次)。
	// 没有资产声明时逐字节维持改造前的行为 —— 存量部署 (config.json 无 hooks 键) 零变化。
	if nestedHookRunner != deps.hookRunner && nestedHookRunner != nil {
		if hookOut := nestedHookRunner.ExecuteSessionHooks(types.HookEventSessionStart); hookOut != nil &&
			(hookOut.Decision == "block" || hookOut.Decision == "deny") {
			return "", fmt.Errorf("SessionStart blocked by hook: %s", hookOut.Reason)
		}
		// 角色名取 opts.SubagentType —— 与上面查资产用的键**同一个来源**。这里不能
		// 回落到 nestedCfg.Role: 那条路径上它是从父引擎继承的 (本函数一处都不改它),
		// 于是 SubagentStart 会报出父会话的角色, 而 hook 里写的 If 判据正是拿这个名字
		// 匹配的 —— 一个报错名字的 hook 与不触发在运维上分不出来。
		if hookOut := nestedHookRunner.ExecuteSubagentStartHooks(opts.SubagentType, agentPrompt); hookOut != nil &&
			(hookOut.Decision == "block" || hookOut.Decision == "deny") {
			return "", fmt.Errorf("SubagentStart blocked by hook: %s", hookOut.Reason)
		}
	}

	nested := engine.NewQueryEngine(&nestedCfg, client, nestedReg, nestedHookRunner, perm, deps.compactor, nestedPromptMgr)
	nested.TraceStore = deps.traceStore // design/01 §4.8: 子代理的 llm_call 轨迹, 改造前恒缺席

	// P2 对账: 装完之后立刻把"这份资产声明要什么"与"这台引擎实际装成了什么"比一次
	// (先自报, 再对账, 最后才轮到面板)。自报取自**活引擎** —— 读配置得到的报告会
	// 一路全绿, 而那正是本仓修过的那个缺陷 (配置里都有, 引擎里那一半是空的)。
	//
	// Config 留 nil: 这是一个程序化装配出来的子引擎, 不是从配置查找链读出来的。
	if decl := assetBind.AssemblyDeclaration(); decl != nil {
		_, rec := engine.ReconcileAssembly(nested, engine.AssemblyReportInput{}, decl)
		if rec != nil {
			log.Printf("[P2] agent 资产 %q 的装配对账: %s", assetBind.Name, rec.Summary)
			for _, d := range rec.Diffs {
				log.Printf("[P2][diff] %s %s/%s 声明=%q 实际=%q", d.Kind, d.Facet, d.Item, d.Declared, d.Actual)
			}
		}
	}

	var contextAsm *contextasm.Stats
	if opts.ContextAssemble {
		assembled, st := contextasm.Assemble(agentPrompt, opts.ContextAssembleOptions)
		agentPrompt = assembled
		contextAsm = &st
	}
	if opts.OnEvent != nil || opts.ReturnFinalText {
		compactionsBefore := int64(0)
		if deps.compactor != nil {
			compactionsBefore, _ = deps.compactor.Stats()
		}
		res := agent.ConsumeNestedStream(nested.SubmitStream(ctx, agentPrompt), opts)
		if contextAsm != nil {
			res.ContextAssembly = contextAsm
		}
		if res.Err == nil {
			if term := nested.LastTerminal(); term.Error != nil {
				res.Err = term.Error
			} else if term.Reason != "" && term.Reason != "completed" {
				res.Err = fmt.Errorf("subagent ended with %s", term.Reason)
			}
		}
		if deps.compactor != nil {
			if now, _ := deps.compactor.Stats(); now > compactionsBefore {
				res.Compactions = int(now - compactionsBefore)
			}
		}
		res.PrefixFreeze = nested.PrefixFreezeStats()
		res.AutoHandoff = nested.AutoHandoffStats()
		res.WorkingState = nested.WorkingStateStats()
		res.Runaway = nested.RunawayStats()
		res.GoalContinuation = nested.GoalContinuationStats()
		if opts.OnResult != nil {
			opts.OnResult(res)
		}
		if res.Err != nil {
			return "", res.Err
		}
		return res.Text, nil
	}
	var sb strings.Builder
	for msg := range nested.SubmitMessage(ctx, agentPrompt) {
		if msg.Type != types.MessageTypeAssistant {
			continue
		}
		for _, b := range msg.Content {
			if b.Type == types.ContentBlockText {
				sb.WriteString(b.Text)
			}
		}
	}
	return sb.String(), nil
}

// ============================================================================
// Code Intelligence MCP Server
// ============================================================================

// codeintelMCPServerCmd 构造 codeintel-mcp-server 子命令: 以 stdio/http/sse 三种传输暴露代码图谱查询工具。
//
// 配置优先级 CLI > --config 的 codeIntel 段 > 默认值; 运行期只热更新 gitnexus 调优段
// (堆上限/超时/并行度), 其余项 (repo/transport/addr/indexBaseDir) 都是启动期绑定的,
// 改了只能重启 —— 日志里明说, 不做"看起来热加载了其实没生效"的假象。
func codeintelMCPServerCmd() *cobra.Command {
	var (
		repoPath     string
		transport    string
		addr         string
		configPath   string
		indexBaseDir string
		gnCfg        *codeintel.GitNexusConfig
	)
	cmd := &cobra.Command{
		Use:   "codeintel-mcp-server",
		Short: "Code Intelligence MCP Server (GitNexus + Graphify)",
		Long: `启动 Code Intelligence MCP Server，对外暴露代码图谱查询工具。

支持三种传输方式:
  stdio  — JSON-RPC 2.0 over stdin/stdout（Claude Desktop / Cursor 默认）
  http   — RESTful JSON-RPC 端点，适合 service 守护
  sse    — Server-Sent Events 流式推送

配置优先级: CLI 参数 > --config JSON 中的 codeIntel > 默认值

示例:
  claude-go codeintel-mcp-server --repo /path/to/repo
  claude-go codeintel-mcp-server --config /path/to/config.json
  claude-go codeintel-mcp-server --repo /path/to/repo --transport http --addr 127.0.0.1:9234`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// 若指定了 --config，从 JSON 读取 codeIntel 配置
			if configPath != "" {
				jsonCfg, err := feishu.LoadJSONConfig(configPath)
				if err == nil && jsonCfg != nil && jsonCfg.CodeIntel != nil {
					if !cmd.Flags().Changed("repo") {
						repoPath = jsonCfg.CodeIntel.RepoPath
					}
					if !cmd.Flags().Changed("transport") {
						transport = jsonCfg.CodeIntel.Transport
					}
					if !cmd.Flags().Changed("addr") {
						addr = jsonCfg.CodeIntel.Addr
					}
					if !cmd.Flags().Changed("index-base-dir") {
						indexBaseDir = jsonCfg.CodeIntel.IndexBaseDir
					}
					// gitnexus 调优段此前从未接线, calcHeapMB 一直用内置默认值
					if g := jsonCfg.CodeIntel.GitNexus; g != nil {
						gnCfg = &codeintel.GitNexusConfig{
							DefaultHeapMB:        g.DefaultHeapMB,
							MaxHeapMB:            g.MaxHeapMB,
							PerThousandFilesMB:   g.PerThousandFilesMB,
							PerHundredMBSourceMB: g.PerHundredMBSourceMB,
							IndexTimeoutMin:      g.IndexTimeoutMin,
						}
					}
				}
			}
			if transport == "" {
				transport = "stdio"
			}
			if addr == "" {
				addr = "127.0.0.1:9234"
			}
			srv := codeintel.NewMCPServerV2(repoPath)
			srv.IndexBaseDir = indexBaseDir
			srv.GitNexusCfg = gnCfg

			// 配置热加载: 这个服务的可热更新面很窄 —— repo / transport / addr /
			// indexBaseDir 都是启动期绑定的 (监听地址、索引目录), 改它们只能重启;
			// 真正能在运行中换的是 codeIntel.gitnexus 那段调优 (堆上限、超时、并行度),
			// 它们在每次索引请求时现读 (pkg/codeintel/mcp_transport.go:689/720/828)。
			// 所以这里只热更新这一段, 并在日志里说明其余项要重启 —— 不做"看起来
			// 热加载了其实没生效"的假象。
			if configPath != "" {
				if cfgPath, e := feishu.ResolveJSONConfigPath(configPath); e == nil {
					hotreload.WatchConfig(cfgPath, 5*time.Second, "codeintel-mcp", func(path string) error {
						c, e := feishu.LoadJSONConfig(path)
						if e != nil || c == nil || c.CodeIntel == nil {
							return fmt.Errorf("重新加载失败: %v", e)
						}
						g := c.CodeIntel.GitNexus
						if g == nil {
							return nil
						}
						srv.GitNexusCfg = &codeintel.GitNexusConfig{
							DefaultHeapMB:        g.DefaultHeapMB,
							MaxHeapMB:            g.MaxHeapMB,
							PerThousandFilesMB:   g.PerThousandFilesMB,
							PerHundredMBSourceMB: g.PerHundredMBSourceMB,
							IndexTimeoutMin:      g.IndexTimeoutMin,
						}
						return nil
					})
				}
			}
			var t codeintel.MCPTransport
			switch transport {
			case "http":
				t = codeintel.NewHTTPTransport(addr)
			case "sse":
				t = codeintel.NewSSETransport(addr)
			default:
				t = codeintel.NewStdioTransport()
			}
			defer func() { _ = srv.Close() }()
			return t.Run(srv)
		},
	}
	cmd.Flags().StringVar(&repoPath, "repo", "", "默认仓库路径 (可选; 工具通过参数传入 repo_path)")
	cmd.Flags().StringVar(&transport, "transport", "stdio", "传输方式: stdio | http | sse")
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:9234", "HTTP/SSE 监听地址 (仅 transport=http/sse 时生效)")
	cmd.Flags().StringVar(&configPath, "config", "", "JSON 配置文件路径 (读取其中的 codeIntel 段)")
	cmd.Flags().StringVar(&indexBaseDir, "index-base-dir", "", "集中索引根目录 (如 /mnt/data/codeintel)")
	return cmd
}

// cliComplexityClassifier 构造 CLI 的 LLM 复杂度分类器 (llm/hybrid 模式用)。
// 用主 apiClient.SimpleComplete + pkg/complexity 的分类器 system prompt,
// 失败时回落启发式判定 (由 complexity.Judge 内部处理)。
func cliComplexityClassifier(client *api.Client) func(ctx context.Context, text string) (bool, string, error) {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, text string) (bool, string, error) {
		out, err := client.SimpleComplete(ctx, complexity.ClassifierSystemPrompt, text)
		if err != nil {
			return false, "", err
		}
		return strings.Contains(out, "COMPLEX"), strings.TrimSpace(out), nil
	}
}

// noopSwarmLLM 离线占位 LLM, 仅供 swarm history 等只读子命令构造引擎用 (不会真正发起调用)。
type noopSwarmLLM struct{}

// SimpleComplete 恒返回错误 —— 占位实现, 只读子命令构造引擎时用, 一旦真被调用即暴露。
func (noopSwarmLLM) SimpleComplete(context.Context, string, string) (string, error) {
	return "", fmt.Errorf("offline: 只读模式不可调用 LLM")
}

// swarmCmd 群体智能 CLI: 直接驱动 swarm_intel 引擎执行预测/模拟, 供脚本与 Web 后端程序化调用。
// 与 chat/run 内的 /predict /simulate 同源, 但支持 --json: 结构化结果写 stdout, 过程通知写 stderr。
// 结果持久化在 ~/.claude-go/swarm_intel/, dashboard GET /api/hivemind 可统一查看。
func swarmCmd() *cobra.Command {
	var jsonOut bool
	var timeoutMin int

	cmd := &cobra.Command{
		Use:   "swarm",
		Short: "群体智能引擎 (预测/模拟/历史)",
		Long: `群体智能 (SwarmIntel) 引擎 CLI。

5+2 阶段流水线: 分解 → 侦察 → 预测 → 辩论 → 融合 → 校准 → 学习
多角色分析师独立预测后经多轮辩论, Boids 协调 + 贝叶斯/拜占庭融合 + Conformal 校准,
信素记忆跨会话强化。结果持久化在 <stateDir>/swarm_intel/, dashboard /api/hivemind 可读。`,
		Example: `  claude-go swarm predict "2027年AI Agent市场规模?"
  claude-go swarm simulate "如果量子计算突破会怎样?" --mode social
  claude-go swarm predict "BTC半年内趋势" --json
  claude-go swarm history --n 10 --json`,
	}
	cmd.PersistentFlags().BoolVar(&jsonOut, "json", false, "结构化 JSON 输出 (stdout 仅 JSON, 过程通知走 stderr)")
	cmd.PersistentFlags().IntVar(&timeoutMin, "timeout", 15, "执行超时 (分钟)")

	newSwarmEngine := func() (*swarmintel.Engine, error) {
		eng, err := buildEngine()
		if err != nil {
			return nil, err
		}
		eng.APIClient.Tag = "swarm"
		siCfg := swarmintel.DefaultConfig()
		// v3 Phase 0: SWARM_STORE=agentdb 时切 agentDB 后端 (env 注入由 deploy 清单负责);
		// 缺省/未知值回落 JSONL (DefaultConfig 默认), 与 newSwarmStore 的解析逻辑一致。
		if v := strings.TrimSpace(os.Getenv("SWARM_STORE")); v != "" {
			siCfg.StoreBackend = v
		}
		if v := strings.TrimSpace(os.Getenv("AGENTDB_URL")); v != "" {
			siCfg.AgentDBURL = v
		}
		siCfg.Notify = func(_, msg string) {
			if jsonOut {
				fmt.Fprintln(os.Stderr, msg)
			} else {
				fmt.Println(msg)
			}
		}
		return swarmintel.NewEngine(eng.APIClient, siCfg), nil
	}

	emitJSON := func(v any) error {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(v)
	}

	predictCmd := &cobra.Command{
		Use:   "predict <目标问题>",
		Short: "群体智能预测 (Boids协调+多轮辩论+贝叶斯融合)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			si, err := newSwarmEngine()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMin)*time.Minute)
			defer cancel()
			result, err := si.Predict(ctx, "cli", strings.Join(args, " "))
			if err != nil {
				return fmt.Errorf("预测失败: %w", err)
			}
			if jsonOut {
				return emitJSON(result)
			}
			fmt.Println()
			for _, o := range result.Outcomes {
				barLen := int(o.Probability * 30)
				if barLen > 30 {
					barLen = 30
				}
				bar := strings.Repeat("█", barLen) + strings.Repeat("░", 30-barLen)
				fmt.Printf("  %-16s %s %.1f%%  95%%CI [%.1f%%, %.1f%%]\n",
					o.Outcome, bar, o.Probability*100, o.Lower95*100, o.Upper95*100)
			}
			fmt.Printf("\n  共识度: %.0f%% | 辩论: %d轮 | 分析师: %d | 融合: %s\n",
				result.Consensus*100, result.Rounds, len(result.Agents), result.Method)
			if result.Summary != "" {
				fmt.Printf("\n%s\n", result.Summary)
			}
			return nil
		},
	}

	var simMode, simDetail, simTopology string
	var simAgents, simRounds, simMemoryRounds, simMinRounds int
	var simRewire bool
	var simEpsilon float64
	simulateCmd := &cobra.Command{
		Use:   "simulate <场景目标>",
		Short: "多Agent场景模拟与涌现行为检测",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			si, err := newSwarmEngine()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMin)*time.Minute)
			defer cancel()
			cfg := swarmintel.SimulationConfig{
				Mode: simMode, Agents: simAgents, Rounds: simRounds, Detail: simDetail,
				Topology: simTopology, Rewire: simRewire, MemoryRounds: simMemoryRounds,
				Epsilon: simEpsilon, MinRounds: simMinRounds,
			}
			result, err := si.Simulate(ctx, "cli", strings.Join(args, " "), cfg)
			if err != nil {
				return fmt.Errorf("模拟失败: %w", err)
			}
			if jsonOut {
				return emitJSON(result)
			}
			fmt.Println()
			for _, s := range result.Scenarios {
				fmt.Printf("  📌 %s (概率 %.0f%%)\n     %s\n", s.Name, s.Probability*100, s.Description)
			}
			if len(result.Emergent) > 0 {
				fmt.Println("\n涌现行为:")
				for _, e := range result.Emergent {
					fmt.Printf("  🌊 %s\n", e)
				}
			}
			if result.KernelDetail != nil {
				fmt.Printf("\n内核: %d/%d 轮 (%s) · 拓扑 %s\n",
					result.KernelDetail.RoundsRun, result.KernelDetail.Cfg.Rounds, result.KernelDetail.StopReason,
					result.KernelDetail.Cfg.Topology)
			}
			if result.Summary != "" {
				fmt.Printf("\n%s\n", result.Summary)
			}
			return nil
		},
	}
	simulateCmd.Flags().StringVar(&simMode, "mode", "social", "模拟模式: social|game|montecarlo|crisis|org|creative|market|policy|tech|rumor|health|consumer|team|education|climate")
	simulateCmd.Flags().StringVar(&simDetail, "detail", "kernel", "引擎档位: kernel=结构化轮次内核 (默认, 8种模式) | fast=单prompt叙事")
	simulateCmd.Flags().IntVar(&simAgents, "agents", 5, "模拟 Agent 数量")
	simulateCmd.Flags().IntVar(&simRounds, "rounds", 3, "模拟轮数预算帽 (自适应终止可能提前收敛)")
	simulateCmd.Flags().StringVar(&simTopology, "topology", "", "影响图拓扑: full=完全图(默认) | ring=环格 | smallworld=小世界")
	simulateCmd.Flags().BoolVar(&simRewire, "rewire", false, "每轮后按立场同质性重连 (echo chamber 动力学)")
	simulateCmd.Flags().IntVar(&simMemoryRounds, "memory-rounds", 0, "轮内 prompt 携带邻居最近 N 轮立场轨迹 (默认 3, 0=关闭)")
	simulateCmd.Flags().Float64Var(&simEpsilon, "epsilon", 0, "自适应收敛阈值 |Δstance|, 默认 0.03")
	simulateCmd.Flags().IntVar(&simMinRounds, "min-rounds", 0, "判收敛前至少跑几轮 (默认 2; 一键模式用 3, 防止两轮偶然波动被判成收敛)")

	var histN int
	// 离线引擎: 不 buildEngine (不调 LLM), 但存储后端遵循 SWARM_STORE/AGENTDB_URL env,
	// 与 predict 路径同一个库 —— history/resolve 看到的就是 predict 写的那一份。
	newSwarmOfflineEngine := func() *swarmintel.Engine {
		siCfg := swarmintel.DefaultConfig()
		if v := strings.TrimSpace(os.Getenv("SWARM_STORE")); v != "" {
			siCfg.StoreBackend = v
		}
		if v := strings.TrimSpace(os.Getenv("AGENTDB_URL")); v != "" {
			siCfg.AgentDBURL = v
		}
		return swarmintel.NewEngine(noopSwarmLLM{}, siCfg)
	}
	historyCmd := &cobra.Command{
		Use:   "history",
		Short: "查看最近的预测历史 (离线, 不调用 LLM)",
		RunE: func(cmd *cobra.Command, args []string) error {
			si := newSwarmOfflineEngine()
			records, err := si.GetHistory(histN)
			if err != nil {
				return fmt.Errorf("读取历史失败: %w", err)
			}
			if jsonOut {
				return emitJSON(records)
			}
			if len(records) == 0 {
				fmt.Println("暂无预测历史")
				return nil
			}
			for _, r := range records {
				fmt.Printf("[%s] %s (共识度 %.0f%%)\n", r.CreatedAt.Format("2006-01-02 15:04"), r.Question, r.Consensus*100)
			}
			return nil
		},
	}
	historyCmd.Flags().IntVar(&histN, "n", 20, "返回条数")

	// E1 学习闭环回填: webapp/aiops 拿到真实结局后按预测 ID 核销。
	// 例: claude-go swarm resolve pred-1730889600000 "会退化" --json
	resolveCmd := &cobra.Command{
		Use:   "resolve <predID> <实际结局>",
		Short: "登记预测的实际结局, 驱动跨会话学习 (离线, 不调用 LLM)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			si := newSwarmOfflineEngine()
			brier := si.RegisterResolution(args[0], args[1])
			if jsonOut {
				return emitJSON(map[string]any{"pred_id": args[0], "actual_outcome": args[1], "brier": brier})
			}
			if brier == 0 {
				fmt.Println("未核销: predID 未知、已核销或结局为空 (静默跳过, 可安全重试)")
				return nil
			}
			fmt.Printf("已核销 %s → %s (Brier %.3f)\n", args[0], args[1], brier)
			return nil
		},
	}

	// ② 回溯评测 harness: 批量事件 × 内核模拟, 用实际结局校验群体预测力。
	// 输入: --batch <file|-> (JSON 数组, - = stdin) 或 --demo (内置 4 事件样例)。
	// 例: claude-go swarm sim-eval --demo --json
	//     echo '[{"id":"e1","objective":"...","actual_stance":0.6}]' | claude-go swarm sim-eval --batch - --json
	var evalBatch, evalMode, evalTopology string
	var evalAgents, evalRounds int
	var evalDemo bool
	simEvalCmd := &cobra.Command{
		Use:   "sim-eval",
		Short: "回溯评测: 用真实事件结局校验模拟的预测命中率 (backtest harness)",
		Long: `对一批带实际结局的事件跑社会模拟, 把 plurality 立场簇当成群体预测:
hit = sign(plurality) == sign(actual) 且 |plurality| >= 0.1。
输出 Scorecard (命中率 + 平均距离), 是 M5 "比基线好" 的验收工具。`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var events []swarmintel.EvalEvent
			switch {
			case evalDemo:
				events = []swarmintel.EvalEvent{
					{ID: "demo-eviction", Objective: "某大城市推出严格租客保护法案, 一年后房东大规模退出租赁市场了吗?", ActualStance: 0.4},
					{ID: "demo-remote", Objective: "某科技公司强制全员回办公室, 六个月后核心工程师流失加剧了吗?", ActualStance: 0.5},
					{ID: "demo-rate", Objective: "央行连续加息后, 下一年房价显著下跌了吗?", ActualStance: -0.5},
					{ID: "demo-union", Objective: "某游戏公司成立工会后, 一年内项目交付效率明显下降了吗?", ActualStance: 0.1},
				}
			case evalBatch != "":
				var raw []byte
				var err error
				if evalBatch == "-" {
					raw, err = io.ReadAll(os.Stdin)
				} else {
					raw, err = os.ReadFile(evalBatch)
				}
				if err != nil {
					return fmt.Errorf("读取评测集失败: %w", err)
				}
				if err := json.Unmarshal(raw, &events); err != nil {
					return fmt.Errorf("评测集解析失败 (期望 JSON 数组 [{id,objective,actual_stance}]): %w", err)
				}
			default:
				return fmt.Errorf("请指定 --batch <file|-> 或 --demo")
			}
			if len(events) == 0 {
				return fmt.Errorf("评测集为空")
			}
			si, err := newSwarmEngine()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMin)*time.Minute)
			defer cancel()
			cfg := swarmintel.SimulationConfig{
				Mode: evalMode, Agents: evalAgents, Rounds: evalRounds,
				Topology: evalTopology, Detail: "kernel",
			}
			sc := si.EvalBatch(ctx, events, cfg)
			if jsonOut {
				return emitJSON(sc)
			}
			fmt.Println(sc.Describe())
			for _, r := range sc.Results {
				mark := "✗"
				if r.Hit {
					mark = "✓"
				}
				line := fmt.Sprintf("  %s %-16s 群体 %.2f vs 实际 %.2f (距离 %.2f)", mark, r.ID, r.PluralityMean, r.ActualStance, r.Margin)
				if r.StopReason != "" {
					line += fmt.Sprintf(" · %d轮 %s", r.RoundsRun, r.StopReason)
				}
				if r.Error != "" {
					line += " · 错误: " + r.Error
				}
				fmt.Println(line)
			}
			return nil
		},
	}
	simEvalCmd.Flags().StringVar(&evalBatch, "batch", "", "评测集 JSON 文件路径, - = stdin: [{\"id\",\"objective\",\"actual_stance\"}]")
	simEvalCmd.Flags().BoolVar(&evalDemo, "demo", false, "跑内置 4 事件演示评测集")
	simEvalCmd.Flags().StringVar(&evalMode, "mode", "social", "模拟模式 (同 simulate --mode)")
	simEvalCmd.Flags().IntVar(&evalAgents, "agents", 5, "每事件模拟 Agent 数量")
	simEvalCmd.Flags().IntVar(&evalRounds, "rounds", 3, "每事件轮数预算帽")
	simEvalCmd.Flags().StringVar(&evalTopology, "topology", "", "影响图拓扑 (同 simulate --topology)")

	// 场景识别 (一键模式路由器): 一次 LLM 调用判定 predict/simulate + 1~3 个模拟模式。
	// webapp 一键页与 AskForge SwarmSimulate 工具都经它路由; LLM 失败时关键词兜底, 不硬失败。
	// 例: claude-go swarm classify "某市地铁涨价后通勤客流会怎么变化" --json
	classifyCmd := &cobra.Command{
		Use:   "classify <问题或场景>",
		Short: "场景识别: 自动选择 预测/模拟 + 模拟模式",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			si, err := newSwarmEngine()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMin)*time.Minute)
			defer cancel()
			cls := si.ClassifyObjective(ctx, args[0])
			if jsonOut {
				return emitJSON(cls)
			}
			kindLabel := "🌐 模拟"
			if cls.Kind == "predict" {
				kindLabel = "🔮 预测"
			}
			modes := make([]string, 0, len(cls.Modes))
			for i, m := range cls.Modes {
				arrow := " → "
				if i == 0 {
					arrow = ""
				}
				modes = append(modes, fmt.Sprintf("%s%s%s (%.2f)", arrow, m.Emoji, m.Name, m.Score))
			}
			fb := ""
			if cls.Fallback {
				fb = "  [识别降级: 关键词兜底]"
			}
			fmt.Printf("%s · %s%s\n  理由: %s\n", kindLabel, strings.Join(modes, ""), fb, cls.Reason)
			if p := cls.Plan; p != nil {
				if cls.Kind == "predict" {
					fmt.Printf("  运行参数: 走辩论-融合链路 (拓扑不适用)\n")
				} else {
					rewire := ""
					if p.Rewire {
						rewire = " + 同质性重连"
					}
					fmt.Printf("  运行参数: %d agent · 轮次帽 %d (≥%d 轮后按收敛提前停) · 拓扑 %s%s · 记忆 %d 轮\n",
						p.Agents, p.Rounds, p.MinRounds, p.Topology, rewire, p.MemoryRounds)
				}
				fmt.Printf("  参数依据: %s\n", p.Why)
			}
			return nil
		},
	}

	cmd.AddCommand(predictCmd)
	cmd.AddCommand(simulateCmd)
	cmd.AddCommand(simEvalCmd)
	cmd.AddCommand(classifyCmd)
	cmd.AddCommand(historyCmd)
	cmd.AddCommand(resolveCmd)
	return cmd
}

// goalRuntimeConfig reads the Goal v1 tunables from environment variables with
// the locked defaults (CLAUDE_GOAL_CONTROLLER=all etc.).
func goalRuntimeConfig() goal.Config {
	cfg := goal.DefaultConfig()
	if v := strings.TrimSpace(os.Getenv("CLAUDE_GOAL_CONTROLLER")); v != "" {
		cfg.Controller = v
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_MODEL_PROPOSED_GOALS")); v != "" {
		cfg.ModelProposedGoals = v
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_STRICT_CAP8")); v == "1" || strings.EqualFold(v, "true") {
		cfg.StrictCap8 = true
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_KEEP_ON_FATAL_ERROR")); v == "0" || strings.EqualFold(v, "false") {
		cfg.KeepOnFatalError = false
		cfg.FatalDeleteGoal = true
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_RESUME_ON_USER_MSG_AFTER_ABORT")); v == "1" || strings.EqualFold(v, "true") {
		cfg.ResumeOnUserMsgAfterAbort = true
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_HOOKS_RESTRICTED")); v == "1" || strings.EqualFold(v, "true") {
		cfg.HooksRestricted = true
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_EVAL_TIMEOUT_RETRIES")); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n >= 0 {
			cfg.EvalTimeoutRetries = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_EVAL_EFFORT")); v != "" {
		cfg.EvalEffort = v
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_EVAL_CONTEXT_WINDOW")); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			cfg.EvalContextWindow = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_EVAL_TIMEOUT_SEC")); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			cfg.EvalTimeoutSec = n
		}
	}
	return cfg
}

// goalTranscriptMessages converts stored session transcript messages into the
// evaluator's role/content form.
func goalTranscriptMessages(ss statestore.StateStore, sid string, opts goal.TranscriptOpts) ([]goal.Message, error) {
	if ss == nil || sid == "" {
		return nil, nil
	}
	msgs, err := session.NewStateStoreTranscript(ss, sid).Load()
	if err != nil {
		return nil, err
	}
	out := make([]goal.Message, 0, len(msgs))
	for _, m := range msgs {
		role := string(m.Type)
		if role != "user" && role != "assistant" {
			continue
		}
		var sb strings.Builder
		for _, b := range m.Content {
			switch b.Type {
			case types.ContentBlockText:
				sb.WriteString(b.Text)
			case types.ContentBlockToolUse:
				sb.WriteString("[tool_use ")
				sb.WriteString(b.Name)
				sb.WriteString(" ")
				if len(b.Input) > 0 {
					sb.Write(b.Input)
				}
				sb.WriteString("]")
			case types.ContentBlockToolResult:
				sb.WriteString("[tool_result] ")
				sb.WriteString(b.Content)
			}
		}
		text := strings.TrimSpace(sb.String())
		if text == "" {
			continue
		}
		out = append(out, goal.Message{Role: role, Content: text})
	}
	return out, nil
}

func goalDefaultWorkspace() string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_GO_WORKSPACE")); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, "rc-serve", "workspace")
	}
	return "/tmp"
}

type goalTrustCacheEntry struct {
	modTime int64
	size    int64
	trusted map[string]bool
}

var (
	goalTrustCacheMu sync.Mutex
	goalTrustCache   goalTrustCacheEntry
)

func goalLoadTrustedMap() map[string]bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	p := filepath.Join(home, ".claude.json")
	fi, err := os.Stat(p)
	if err != nil {
		return nil
	}
	goalTrustCacheMu.Lock()
	defer goalTrustCacheMu.Unlock()
	if goalTrustCache.trusted != nil && goalTrustCache.modTime == fi.ModTime().UnixNano() && goalTrustCache.size == fi.Size() {
		return goalTrustCache.trusted
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var doc struct {
		Projects map[string]struct {
			HasTrustDialogAccepted *bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	m := make(map[string]bool, len(doc.Projects))
	for k, v := range doc.Projects {
		if v.HasTrustDialogAccepted != nil {
			m[filepath.Clean(k)] = *v.HasTrustDialogAccepted
		}
	}
	goalTrustCache = goalTrustCacheEntry{modTime: fi.ModTime().UnixNano(), size: fi.Size(), trusted: m}
	return m
}

// goalWorkspaceTrusted is fail-closed for explicit workspaces: missing ~/.claude.json,
// missing project entry or missing trust flag means untrusted. The service-owned
// default workspace (sessions with empty spec cwd) is trusted.
func goalWorkspaceTrusted(cwd string) bool {
	if v := strings.TrimSpace(os.Getenv("GOAL_WORKSPACE_TRUSTED")); v == "1" || strings.EqualFold(v, "true") {
		return true
	}
	if v := strings.TrimSpace(os.Getenv("GOAL_WORKSPACE_TRUSTED")); v == "0" || strings.EqualFold(v, "false") {
		return false
	}
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return false
	}
	if filepath.Clean(cwd) == filepath.Clean(goalDefaultWorkspace()) {
		return true
	}
	m := goalLoadTrustedMap()
	if m == nil {
		return false
	}
	ok, exists := m[filepath.Clean(cwd)]
	return exists && ok
}

// goalHooksRestrictedForCwd checks real settings for disableAllHooks only
// (allowManagedHooksOnly is about enterprise hooks, not the Go goal controller).
// Corrupt settings JSON fails closed.
func goalHooksRestrictedForCwd(cwd string) bool {
	if goalRuntimeConfig().HooksRestricted {
		return true
	}
	var paths []string
	if strings.TrimSpace(cwd) != "" {
		paths = append(paths, filepath.Join(cwd, ".claude", "settings.json"), filepath.Join(cwd, ".claude", "settings.local.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".claude", "settings.json"), filepath.Join(home, ".claude", "settings.local.json"))
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var doc struct {
			DisableAllHooks bool `json:"disableAllHooks"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			return true
		}
		if doc.DisableAllHooks {
			return true
		}
	}
	return false
}

// goalTranscriptStatusSink appends goal_status attachment records to the
// session transcript snapshot (a map Entry is written as an attachment message).
func goalTranscriptStatusSink(ss statestore.StateStore) goal.StatusSink {
	if ss == nil {
		return nil
	}
	return func(ctx context.Context, sid string, rec goal.StatusRecord) error {
		tr := session.NewStateStoreTranscript(ss, sid)
		if tr == nil {
			return nil
		}
		msgs, err := tr.Load()
		if err != nil {
			return err
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		msg := types.Message{
			Type: types.MessageTypeAttachment,
			UUID: fmt.Sprintf("goal-status-%d-%d", rec.Epoch, rec.Version),
			Content: []types.ContentBlock{{
				Type: types.ContentBlockType("goal_status"),
				Text: string(b),
			}},
			CreatedAt: time.Now(),
		}
		msgs = append(msgs, msg)
		return tr.Snapshot(msgs)
	}
}

// parseGoalTurnKey parses goal:<gid>:<seq>:e<epoch> into (epoch, seq).
func parseGoalTurnKey(tk string) (int64, uint64) {
	if !strings.HasPrefix(tk, "goal:") {
		return 0, 0
	}
	parts := strings.Split(tk, ":")
	if len(parts) < 4 {
		return 0, 0
	}
	var seq uint64
	var epoch int64
	_, _ = fmt.Sscanf(parts[len(parts)-2], "%d", &seq)
	_, _ = fmt.Sscanf(strings.TrimPrefix(parts[len(parts)-1], "e"), "%d", &epoch)
	return epoch, seq
}
