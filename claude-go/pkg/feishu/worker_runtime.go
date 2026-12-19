package feishu

// worker_runtime.go —— 把 Bot 装配好的 agent 执行体暴露给独立 worker 进程
// (design/02 §3.3 L3)。
//
// 单独一个文件而不是往 bot.go 里加: bot.go 是 2000+ 行的装配中心, 多个改动方向
// 同时在动它; 这里只有几个只读访问器, 放新文件零冲突。
//
// 为什么 worker 需要经 Bot 拿工厂: §3.3 列的 worker 职责 (pkg/engine 的
// QueryEngine loop + pkg/prompt 的系统提示词组装 + pkg/skills + pkg/tool 四档
// 工具画像 + pkg/permissions + pkg/sandbox + MCP) 全部装配在 SessionManager 里,
// 而 `SessionManager.CreateAgentRunner` 就是它们的唯一出口。worker 复用它 =
// "远程执行与本地执行是同一条执行路径"; 自己再拼一套只会得到第二种行为。

import (
	"sort"

	"github.com/anthropic/claude-go/pkg/agent"
	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
)

// AgentModelResolver 返回 Bot 持有的**实时**模型解析器。ReloadModelConfig 会
// 原地更新它, 因此 worker 持续用这一份就能继承热加载, 不会拿到启动时快照。
func (b *Bot) AgentModelResolver() *modelconfig.ConfigResolver {
	if b == nil {
		return nil
	}
	return b.modelResolver
}

// AvailableModelAliases 返回**当前**模型注册表里的全部 alias（字典序）。
// ReloadModelConfig 会原地热更新注册表，因此调用方每次调用拿到的都是热加载后的
// 清单；不要改用启动时的 config 快照枚举，否则热删模型后 /api/models 仍会返回旧项。
func (b *Bot) AvailableModelAliases() []string {
	if b == nil || b.modelRegistry == nil {
		return nil
	}
	aliases := b.modelRegistry.AllAliases()
	sort.Strings(aliases)
	return aliases
}

// AgentFactory 返回 agent 执行工厂 (即 SessionManager.CreateAgentRunner)。
// Bot 未装配会话管理器时返回 nil, 调用方据此拒绝启动 (不要静默降级)。
func (b *Bot) AgentFactory() agent.CreateAgentFunc {
	if b == nil || b.sessions == nil {
		return nil
	}
	return b.sessions.CreateAgentRunner
}

// AgentRuntime 把工厂收编成 AgentRuntime (agent.NewLocalRuntime 的便捷包装)。
// name 建议以 "local-" 打头, 让 Placement 的 Prefer:"local" 生效。
func (b *Bot) AgentRuntime(name string, caps agent.RuntimeCaps) agent.AgentRuntime {
	f := b.AgentFactory()
	if f == nil {
		return nil
	}
	return agent.NewLocalRuntime(name, caps, f)
}
