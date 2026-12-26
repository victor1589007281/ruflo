package botcontract

// SuperBotConfig 是 Super Bot·头狼 自身模型配置的可读快照。
// ModelAlias 是持久化的显式覆盖值，空串表示继承运行时默认模型（BOT_DEFAULT_MODEL / 代码默认值）。
// EffectiveModelAlias 是当前实际生效值；Source 为 "override" 或 "default"。
type SuperBotConfig struct {
	ModelAlias          string `json:"modelAlias"`
	EffectiveModelAlias string `json:"effectiveModelAlias"`
	DefaultModelAlias   string `json:"defaultModelAlias"`
	Source              string `json:"source"`
	UpdatedAt           string `json:"updatedAt"`
}

// SuperBotConfigPatch 是 PUT /api/bot/superbot/config 的请求体。
// ModelAlias 用指针区分「字段缺失」（400）与「显式传空串清空覆盖、恢复继承默认」。
type SuperBotConfigPatch struct {
	ModelAlias *string `json:"modelAlias"`
}
