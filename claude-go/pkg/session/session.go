package session

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

// transcriptSchema 是当前 transcript 的记录格式版本。
//
// 2 起: 除 user/assistant 消息外, 还落 hook 执行事件 (type="hook") 与工具结果
// 元数据 (type="tool_result")。诊断侧据此区分「本次确实没有 hook/工具结果」与
// 「这份 transcript 由旧版写入, 根本没采」—— 两者在页面上必须能分开。
const transcriptSchema = 2

// TranscriptEntry JSONL 会话记录条目 (兼容 Claude Client 格式)。
type TranscriptEntry struct {
	Type       string         `json:"type"`
	UUID       string         `json:"uuid"`
	ParentUUID string         `json:"parentUuid,omitempty"`
	Message    *types.Message `json:"message,omitempty"`
	SessionID  string         `json:"sessionId"`
	Timestamp  string         `json:"timestamp"`
	Cwd        string         `json:"cwd,omitempty"`
	Model      string         `json:"model,omitempty"`
	Version    string         `json:"version"`
	Summary    string         `json:"summary,omitempty"`
	// Schema 是写入时的记录格式版本 (见 transcriptSchema)。旧记录没有该字段。
	Schema int `json:"schema,omitempty"`
	// Hook 仅 type="hook" 时存在: 内置 hook 的执行摘要 (不含用户正文)。
	Hook *HookTraceEntry `json:"hook,omitempty"`
	// Tool 仅 type="tool_result" 时存在: 工具结果的元数据 (不含结果正文)。
	Tool *ToolResultEntry `json:"tool,omitempty"`
}

// HookTraceEntry 是一次内置 hook 执行的持久化摘要。
//
// 与 ndjson 的 progress(phase:"hook") 同一口径: 只有「做了事」的 hook 才落盘
// (Result != "no_op" 或出错/panic/超时), 被跳过的 hook 不记 —— 否则 PreRequest
// 段每轮都跑的 MessageFilter/PromptCache/Metrics 会把 transcript 淹掉。
//
// 刻意不含任何用户正文: Result 是 HookResult 的归纳标签, Err/Panic 是运维错误
// 信息且由写入方截断。HookTrace 的泄漏面注释见 internal_hook/hookpolicy.go。
type HookTraceEntry struct {
	Name       string `json:"name"`
	Phase      string `json:"phase"`
	Result     string `json:"result,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
	Panic      string `json:"panic,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
}

// ToolResultEntry 是一条 tool_result 的元数据, 用于回答「结果有多大/有没有被
// 截断」—— 正文本身已经在 assistant/tool_result 消息里, 这里只存度量。
//
// Truncated/OriginalBytes/Limit 由引擎从结果内容里的截断标记反解:
//   - "...[tool_result 已截断: X/Y 字节, 上限 Z]" (工具声明的字节上限)
//   - "[tool_result compacted]" + "original_chars: N" (引擎 24000 字符兜底压缩)
//
// 没有标记时 Truncated=false, OriginalBytes=0。OriginalBytes 为 0 表示「未截断」
// 而不是「原始大小为 0」—— 零字节结果没有记录价值, 不写条目。
type ToolResultEntry struct {
	ToolUseID     string `json:"tool_use_id,omitempty"`
	ToolName      string `json:"tool_name,omitempty"`
	Bytes         int    `json:"bytes"`
	IsError       bool   `json:"is_error,omitempty"`
	Truncated     bool   `json:"truncated,omitempty"`
	OriginalBytes int    `json:"original_bytes,omitempty"`
	Limit         int    `json:"limit,omitempty"`
}

// SessionMeta 会话元数据 (用于列表展示)。
type SessionMeta struct {
	SessionID    string    `json:"sessionId"`
	CreatedAt    time.Time `json:"createdAt"`
	LastActive   time.Time `json:"lastActive"`
	MessageCount int       `json:"messageCount"`
	FirstPrompt  string    `json:"firstPrompt"`
	Model        string    `json:"model"`
}

// generateSessionID 生成 16 字节随机数的十六进制字符串作为会话 ID。
//
// 注意：rand.Read 的错误被显式忽略——熵源不可用时 b 保持全零, 会退化成固定 ID, 调用方不应把它当作唯一性保证。
func generateSessionID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
