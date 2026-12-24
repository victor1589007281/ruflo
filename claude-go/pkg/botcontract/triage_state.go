package botcontract

// ItemStateTriaging 表示卡片正由 Super Bot 前置分诊（分析 / 自动处理 / 派单修复验收中）。
// 该状态不进 Bootstrap openItems、不计入 needs_you 角标、不投影成 subject needs_you，
// 只有分诊判定确需人工拍板后才转为 needs_you，或自动收口为 resolved / superseded。
const ItemStateTriaging = "triaging"

// ActionKindTriageItem 是 /api/bot/actions 上由 BFF 分诊引擎调用的内部动作。
const ActionKindTriageItem = "triage_item"
