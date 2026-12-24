package feishu

import "context"

// TriggerSyncNow 触发一次内置数据源同步（source = "ima" 或 "weread"），供统一调度内核
// pkg/schedule 的 BuiltinSyncRunner 调用。复用 botCronExecutor.TriggerSync 的完整路径
// （优先走 syncSubmitter 任务队列并等待完成，回退本地 RunSync），不依赖飞书 ChatID。
func (b *Bot) TriggerSyncNow(ctx context.Context, source string) (string, error) {
	return (&botCronExecutor{bot: b}).TriggerSync(ctx, source)
}
