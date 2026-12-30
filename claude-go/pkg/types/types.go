// Package types 定义了 Claude Code 客户端的核心数据类型。
// 对应 TS 源码: review/claude/src/types/ 和 review/claude/src/Tool.ts
//
// 这些类型忠实复刻了 Claude Code (Tengu) 的类型系统，
// 包括消息体系、工具定义、权限控制、Hook 事件等核心结构。
package types

import (
	"encoding/json"
	"strings"
	"time"
)

// ============================================================================
// 消息类型 (对应 TS: types/message.ts)
// ============================================================================

// MessageType 标识消息的发送方/类型
type MessageType string

const (
	MessageTypeUser       MessageType = "user"
	MessageTypeAssistant  MessageType = "assistant"
	MessageTypeSystem     MessageType = "system"
	MessageTypeAttachment MessageType = "attachment"
	MessageTypeProgress   MessageType = "progress"
	MessageTypeTombstone  MessageType = "tombstone"
)

// ContentBlockType 标识内容块的类型
type ContentBlockType string

const (
	ContentBlockText       ContentBlockType = "text"
	ContentBlockToolUse    ContentBlockType = "tool_use"
	ContentBlockToolResult ContentBlockType = "tool_result"
	ContentBlockThinking   ContentBlockType = "thinking"
	// ContentBlockRedactedThinking 是安全过滤后的加密思考块 (data 字段, 无明文)。
	ContentBlockRedactedThinking ContentBlockType = "redacted_thinking"
	ContentBlockImage            ContentBlockType = "image"
	ContentBlockDocument         ContentBlockType = "document"
	ContentBlockVideo            ContentBlockType = "video"
)

// ContentBlock 表示消息中的一个内容块。
// 对应 TS: @anthropic-ai/sdk 中的 ContentBlockParam / ToolUseBlock 等。
// 使用统一结构体+类型标签的方式，而非 TS 中的联合类型。
type ContentBlock struct {
	Type ContentBlockType `json:"type"`

	// text 类型的内容
	Text string `json:"text,omitempty"`

	// tool_use 类型的字段
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	// tool_result 类型的字段
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`

	// thinking / redacted_thinking 类型的字段
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	// Data 是 redacted_thinking 的不透明加密载荷。
	Data string `json:"data,omitempty"`

	// image / document 类型的媒体源 (Anthropic Messages API 格式)
	Source *MediaSource `json:"source,omitempty"`

	// Trust / SourceURI 是**仅进程内**的可信度/来源侧信道 (H-F2 不可信内容标记)。
	//
	// 它们刻意标记为 json:"-": 不是 Anthropic Messages API 的字段, 绝不能进入
	// 请求体。工具结果块在进程内被 harness/审核层读取, 用来判断"这段内容来自
	// 不可信网页, 不得当作指令"; 一旦序列化到上游, 既不符合协议, 也可能把
	// 内部策略泄露给 provider。
	//
	// 空值 = 未标记 (与改造前逐字节相同)。跨 turn 从历史反序列化后这两个值会
	// 丢失 —— 这是有意的: 它们描述的是"本次抓取", 不是要持久化的内容。
	Trust     string `json:"-"`
	SourceURI string `json:"-"`

	// Receipt 是工具执行的公开回执 (EDG/CCS)。与 Trust/SourceURI 同样是进程内
	// 旁路字段: 守卫读它做资格判定, 审计读它做证书, 但它不进入请求体、不跨 turn
	// 持久化 —— 跨 turn 后历史里的回执按设计失效, 图本来就只活在一次 run 内。
	Receipt *ToolReceipt `json:"-"`

	// 以下为往返保真载体 (R-H3): 未知 content block / 未知 metadata 必须原样保留,
	// 不能因为 harness 不认识就丢弃。它们是私有的, 不改变已知块的导出 JSON 形状,
	// 也不会被 encoding/json 序列化。
	//
	//   raw     — 反序列化时的原始 JSON 字节 (仅对象形态才有);
	//   unknown — 不认识的字段组成的 JSON 对象 (紧凑序列化), 空表示没有;
	//   snap    — 反序列化后**已知字段**的 canonical 序列化快照。
	//
	// MarshalJSON 用 snap 与当前已知字段的 canonical 序列化比较来检测"是否被改过":
	// 未改过直接返回 raw (逐字节不变); 改过则输出已知字段的新值, 再把 unknown
	// 合并回去 (已知字段优先)。全部用 string 承载, 保持 ContentBlock 的可比较性。
	raw     string
	unknown string
	snap    string

	// toolResultRaw 保存 tool_result.content 为数组形态时的原始 JSON (仅 string
	// 承载, 保持 ContentBlock 的可比较性)。翻译层重建多模态工具结果 (文本+图片)
	// 时需要结构化 parts; 用 string 保存并按需解析, 不改变 Content 的旧扁平化行为
	// 与出站 roundtrip 字节。
	toolResultRaw string
}

// contentBlockKnownKeys 列出 ContentBlock 认识的 JSON 字段名。
// 其余字段一律视为"未知 metadata"并在往返中原样保留。
func isKnownContentBlockKey(k string) bool {
	switch k {
	case "type", "text", "id", "name", "input", "tool_use_id",
		"content", "is_error", "thinking", "signature", "data", "source":
		return true
	}
	return false
}

// marshalKnownJSON 只序列化已知字段, 不含 raw/unknown 的保真逻辑。
// MarshalJSON 与 UnmarshalJSON (存快照) 共用它, 保证快照口径与出站口径一致。
//
// thinking 块的出站形状与历史行为完全一致: 只输出 type + thinking (强制出现,
// 即使为空串), 见下方 MarshalJSON 的背景说明。
func (c ContentBlock) marshalKnownJSON() ([]byte, error) {
	if c.Type == ContentBlockThinking {
		return json.Marshal(struct {
			Type      ContentBlockType `json:"type"`
			Thinking  string           `json:"thinking"`
			Signature string           `json:"signature,omitempty"`
		}{Type: c.Type, Thinking: c.Thinking, Signature: c.Signature})
	}
	if c.Input != nil && !json.Valid(c.Input) {
		// 防御：流式累加或外部构造若写入畸形 Input，也不能让整条消息 Marshal 失败
		// （调用方若忽略 err 会把 content 变成 null，触发上游 expected an array 400）。
		c.Input = json.RawMessage(`{}`)
	}
	type contentBlockAlias ContentBlock
	return json.Marshal(contentBlockAlias(c))
}

// MarshalJSON 定制 thinking 块的出站序列化, 并保证未知字段的往返保真。
//
// 背景 (thinking): 团队 agent 多轮对话会把上一轮 assistant 消息原样重发。当模型
// 产出的 thinking 块文本为空时, `Thinking` 字段因 `omitempty` 被省略, 序列化成
// `{"type":"thinking"}` —— deepseek/kimi 的网关对请求体做 serde 严格反序列化,
// 缺 `thinking` 字段即报 400 `missing field 'thinking'`。实测空串 `"thinking":""`
// 两个网关均接受。这里只对 thinking 块强制输出该字段, 其它块类型序列化不变。
//
// 背景 (往返保真, R-H3): Anthropic 会不断新增块类型 / 字段 (cache_control、
// signature、server_tool_use 的自定义字段……)。旧实现把这些字段在反序列化时
// 直接丢掉, 于是"读进来再发回去"就变成静默的数据丢失。现在:
//   - 未修改的块: 若已知字段的 canonical 序列化仍等于反序列化时的快照, 直接返回
//     原始字节, 未知块/未知字段逐字节不变;
//   - 修改过的块: 已知字段以新值为准, 再把未知字段合并回去 (已知字段优先)。
func (c ContentBlock) MarshalJSON() ([]byte, error) {
	known, err := c.marshalKnownJSON()
	if err != nil {
		return nil, err
	}
	if c.raw != "" && c.snap == string(known) {
		return []byte(c.raw), nil
	}
	if c.unknown == "" {
		return known, nil
	}
	// 已知字段 + 未知字段合并。ContentBlock 的已知字段全是文档化字段, 扫描时
	// 已从 unknown 中剔除, 因此两边键不重叠; 仍显式让已知字段优先。
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(known, &merged); err != nil {
		return nil, err
	}
	var extra map[string]json.RawMessage
	if err := json.Unmarshal([]byte(c.unknown), &extra); err != nil {
		return nil, err
	}
	for k, v := range extra {
		if _, exists := merged[k]; !exists {
			merged[k] = v
		}
	}
	return json.Marshal(merged)
}

// UnmarshalJSON 容错解析 tool_result.content 的两种形态, 并捕获往返保真所需的
// 原始字节 / 未知字段 / 已知字段快照。
//
// 背景 (tool_result.content): Anthropic 规范允许 tool_result.content 为 string 或
// content block 数组 (如 [{"type":"text","text":"..."}])。Claude Code 在长上下文 /
// 工具返回大段文本时会发数组形态，而本结构之前将 Content 定义为 string，严格反序列化
// 会在此触发 `json: cannot unmarshal array into Go struct field ContentBlock`，进而
// 在 openai.go / responses.go 翻译层以 502 抛出并触发 10 次重试风暴。
// 这里对 content 字段做 string | array 兼容：数组时抽取各块的 text 字段并以
// 换行拼接，无法识别的块则回退为 JSON 文本，保证翻译层不因形态差异而失败。
func (c *ContentBlock) UnmarshalJSON(data []byte) error {
	c.raw, c.unknown, c.snap, c.toolResultRaw = "", "", "", ""
	type rawBlock struct {
		Type      ContentBlockType `json:"type"`
		Text      string           `json:"text"`
		ID        string           `json:"id"`
		Name      string           `json:"name"`
		Input     json.RawMessage  `json:"input"`
		ToolUseID string           `json:"tool_use_id"`
		Content   json.RawMessage  `json:"content"`
		IsError   bool             `json:"is_error"`
		Thinking  string           `json:"thinking"`
		Signature string           `json:"signature"`
		Data      string           `json:"data"`
		Source    *MediaSource     `json:"source"`
	}
	var r rawBlock
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	c.Type = r.Type
	c.Text = r.Text
	c.ID = r.ID
	c.Name = r.Name
	c.Input = r.Input
	c.ToolUseID = r.ToolUseID
	c.IsError = r.IsError
	c.Thinking = r.Thinking
	c.Signature = r.Signature
	c.Data = r.Data
	c.Source = r.Source
	c.Content = decodeToolResultContent(r.Content)
	if trimmedContent := strings.TrimSpace(string(r.Content)); strings.HasPrefix(trimmedContent, "[") {
		c.toolResultRaw = trimmedContent
	}

	// 原始字节快照: 只有对象形态的块才需要往返保真 (null 等退化输入保持历史行为)。
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "{") {
		c.raw = trimmed
		var all map[string]json.RawMessage
		if err := json.Unmarshal(data, &all); err == nil {
			unk := make(map[string]json.RawMessage)
			for k, v := range all {
				if !isKnownContentBlockKey(k) {
					unk[k] = v
				}
			}
			if len(unk) > 0 {
				if b, err := json.Marshal(unk); err == nil {
					c.unknown = string(b)
				}
			}
		}
	}
	// 已知字段的 canonical 快照: 与 marshalKnownJSON 同一口径, 用于检测"是否被改过"。
	if known, err := c.marshalKnownJSON(); err == nil {
		c.snap = string(known)
	}
	return nil
}

// ToolResultContentParts 返回数组形态 tool_result.content 的结构化内容块。
// 仅用于翻译层区分文本与图片 (例如 Responses 的 function_call_output 多模态
// output); 历史调用方继续读扁平化后的 Content 字段, 行为不变。
func (c ContentBlock) ToolResultContentParts() []ContentBlock {
	if c.toolResultRaw == "" {
		return nil
	}
	return decodeToolResultParts(json.RawMessage(c.toolResultRaw))
}

// decodeToolResultParts 解析数组形态 tool_result.content 为结构化内容块。
// 字符串项按 text 块处理; 对象项按 ContentBlock 解析 (保留 source 等媒体字段);
// 无 type 但带 text 的对象按 text 处理; 其它非法项跳过。解析不出任何块返回 nil,
// 让调用方回退旧的 Content 字符串路径。
func decodeToolResultParts(raw json.RawMessage) []ContentBlock {
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil
	}
	var parts []ContentBlock
	for _, item := range arr {
		var es string
		if err := json.Unmarshal(item, &es); err == nil {
			parts = append(parts, ContentBlock{Type: ContentBlockText, Text: es})
			continue
		}
		var cb ContentBlock
		if err := json.Unmarshal(item, &cb); err == nil {
			if cb.Type == "" && cb.Text != "" {
				cb.Type = ContentBlockText
			}
			if cb.Type == "" {
				continue
			}
			parts = append(parts, cb)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return parts
}

// decodeToolResultContent 把 tool_result.content 的 string | array | object 形态
// 归一为 string。行为与旧版 UnmarshalJSON 内联逻辑逐条一致。
func decodeToolResultContent(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		var sb strings.Builder
		for _, item := range arr {
			var es string
			if err := json.Unmarshal(item, &es); err == nil {
				if sb.Len() > 0 {
					sb.WriteString("\n")
				}
				sb.WriteString(es)
				continue
			}
			var obj map[string]interface{}
			if err := json.Unmarshal(item, &obj); err == nil {
				if txt, ok := obj["text"].(string); ok && txt != "" {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(txt)
					continue
				}
				// 非文本块回退为紧凑 JSON，避免丢信息
				b, _ := json.Marshal(obj)
				if sb.Len() > 0 {
					sb.WriteString("\n")
				}
				sb.WriteString(string(b))
				continue
			}
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(string(item))
		}
		return sb.String()
	}
	// 其它形态（如 object）回退为 JSON 字符串
	var anyVal interface{}
	if err := json.Unmarshal(raw, &anyVal); err == nil {
		b, _ := json.Marshal(anyVal)
		return string(b)
	}
	return string(raw)
}

// MediaSource 图片/文档内容块的数据源。
// 对应 Anthropic API: {"type":"base64","media_type":"image/png","data":"..."}
// 或 {"type":"url","url":"https://..."}
type MediaSource struct {
	Type      string `json:"type"`                 // "base64" | "url"
	MediaType string `json:"media_type,omitempty"` // 如 "image/png"
	Data      string `json:"data,omitempty"`       // base64 编码数据
	URL       string `json:"url,omitempty"`        // type=url 时的地址
}

// Message 表示对话中的一条消息。
// 对应 TS: types/message.ts 中的 Message 联合类型。
// TS 中是一组 discriminated union (UserMessage | AssistantMessage | ...),
// Go 中用单一结构体 + Type 字段区分。
type Message struct {
	Type    MessageType    `json:"type"`
	UUID    string         `json:"uuid"`
	Content []ContentBlock `json:"content,omitempty"`

	// 仅 assistant 类型
	Model      string `json:"model,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	Usage      *Usage `json:"usage,omitempty"`

	// API 错误信息
	IsApiErrorMessage bool   `json:"isApiErrorMessage,omitempty"`
	ApiError          string `json:"apiError,omitempty"`

	// 元数据标记 (isMeta: 由系统注入的恢复消息)
	IsMeta bool `json:"isMeta,omitempty"`

	// Synthetic 标记这条消息由引擎构造 (EDG 合成轮: 被跳过的 tool_use 与它的
	// tool_result)。IsMeta 必须保持 false —— 它会让消息在下一轮被过滤; 这两件事
	// 是不同语义, 所以单独一个字段。
	Synthetic bool `json:"synthetic,omitempty"`

	// tool_result 关联
	ToolUseResult           string `json:"toolUseResult,omitempty"`
	SourceToolAssistantUUID string `json:"sourceToolAssistantUUID,omitempty"`

	// compact boundary 标记
	IsCompactBoundary bool `json:"isCompactBoundary,omitempty"`

	CreatedAt time.Time `json:"createdAt"`
}

// Usage 记录 API token 使用量
// 对应 TS: usage 字段 (Anthropic SDK 的 Usage 类型)
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	// ThinkingTokens 是上游报告的思考 token 精确值（非估算）。
	// 兼容三种上游字段：output_tokens_details.thinking_tokens（Anthropic 标准）、
	// output_tokens_details.reasoning_tokens（Responses 协议）、
	// opencode.tokens.reasoning（opencode 原生 Anthropic 扩展）。0 表示上游未提供。
	ThinkingTokens int `json:"thinking_tokens,omitempty"`
}

// UnmarshalJSON 在标准 Anthropic usage 字段之外提取上游思考 token 明细。
func (u *Usage) UnmarshalJSON(data []byte) error {
	type alias Usage
	if err := json.Unmarshal(data, (*alias)(u)); err != nil {
		return err
	}
	var extra struct {
		OutputTokensDetails *struct {
			ThinkingTokens  int `json:"thinking_tokens"`
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
		Opencode *struct {
			Tokens *struct {
				Reasoning int `json:"reasoning"`
			} `json:"tokens"`
		} `json:"opencode"`
	}
	if err := json.Unmarshal(data, &extra); err == nil {
		if extra.OutputTokensDetails != nil {
			if v := extra.OutputTokensDetails.ThinkingTokens; v > 0 {
				u.ThinkingTokens = v
			} else if v := extra.OutputTokensDetails.ReasoningTokens; v > 0 {
				u.ThinkingTokens = v
			}
		}
		if u.ThinkingTokens == 0 && extra.Opencode != nil && extra.Opencode.Tokens != nil {
			u.ThinkingTokens = extra.Opencode.Tokens.Reasoning
		}
	}
	return nil
}

// StreamEventKind 流式事件类型 (用于实时 token-by-token 输出)。
type StreamEventKind int

const (
	StreamEventDelta            StreamEventKind = iota // 文本增量 (逐 token)
	StreamEventBlockDone                               // 一个 content block 完成
	StreamEventMessageDone                             // 整条 assistant 消息完成
	StreamEventToolStart                               // 工具调用开始
	StreamEventToolDone                                // 工具调用完成
	StreamEventError                                   // 错误
	StreamEventTaskStarted                             // 后台任务开始 (Dynamic Workflow)
	StreamEventTaskProgress                            // 后台任务进度 (Dynamic Workflow)
	StreamEventTaskNotification                        // 后台任务终态通知 (Dynamic Workflow)
)

// StreamEvent 统一流式事件 (支持 token-by-token 输出)。
type StreamEvent struct {
	Kind       StreamEventKind
	DeltaText  string   // Kind=Delta 时的文本片段
	BlockIndex int      // 当前 content block 索引
	Message    *Message // Kind=MessageDone 时的完整消息
	ToolName   string   // Kind=ToolStart/ToolDone
	// ToolUseID 是这次调用的协议 ID (tool_use.id / tool_result.tool_use_id)。
	//
	// 存在的理由: 同一轮里模型可以并发调两个同名工具 (两个 Read、两个 Bash),
	// 只按 ToolName 配对时"开始"与"完成"会错配 —— 表现是耗时记到另一个调用上、
	// 结果预览张冠李戴。ToolUseID 是协议给的唯一身份, 配对与 provenance 都用它。
	// 老消费方不看这个字段; 为空时下游须退回按名字配对 (XML 回退路径可能没有 ID)。
	ToolUseID  string // Kind=ToolStart/ToolDone
	ToolInput  string // Kind=ToolStart 时的工具输入摘要
	ToolResult string // Kind=ToolDone 时的工具结果摘要
	// ToolArgsHash 是工具入参的归一化短哈希 (canonical JSON 的 sha256 前 8 hex,
	// 见 pkg/engine/args_hash.go)。Kind=ToolStart 时携带。
	//
	// 存在的理由: ndjson progress 事件只带 ≤200 字符摘要 (参数里可能有密钥,
	// 绝不带原文), 消费方于是分不清"同一个调用反复发"与"不同调用恰好摘要前缀
	// 相同"。哈希是**等值判据**而不是内容: 两次调用 args_hash 相同 ⟺ 归一化后
	// 入参逐字节相同, 循环检测据此把"卡死"与"合法轮询"分开, 全程不接触原文。
	ToolArgsHash string
	// ToolResultBytes 是工具结果的**完整**字节数 (int, 无内容)。Kind=ToolDone 时携带。
	//
	// 与 ToolArgsHash 配对使用: 同 args_hash + result_bytes 不变 = 卡死,
	// 同 args_hash + result_bytes 变化 = 轮询 (结果在变, 调用是合法的)。
	// 整数字节数没有泄漏面 —— 它回答"结果多大", 不回答"结果是什么"。
	ToolResultBytes int
	// ToolResultFull 是工具结果的**完整**内容 (H-F1 证据闭环)。
	//
	// 只给**进程内**消费者 (pkg/harness 的 drain → ToolResultSink) 使用, **不得**
	// 进入 SSE/HTTP 出口: 现有出口只读 ToolResult 摘要, ToolResultFull 不是协议
	// 字段。留空 = 生产者没有提供全文, 消费方必须退回 ToolResult (旧行为)。
	//
	// 摘要字段保留 200B 是为了不改变既有消费方的事件形状与内存口径; 全文单独
	// 承载, 而不是把 ToolResult 变大 —— 后者会让每个 SSE 事件都带上整页网页。
	ToolResultFull string
	// ToolTrust 是结果的信任标签 (如 "untrusted")。空 = 未标记。
	ToolTrust string
	// ToolSource 是结果的来源 URI (如抓取 URL)。空 = 未标记。
	ToolSource string
	IsThinking bool  // thinking delta (区别于普通文本)
	Error      error // Kind=Error 时的错误
	// Task 载带 Kind=TaskStarted/TaskProgress/TaskNotification 时的任务字段，
	// 由 pkg/agent 的 Workflow 工具填充，经 RC 翻译为 task_* 规范帧。
	Task *TaskStreamEvent
}

// ============================================================================
// 工具类型 (对应 TS: Tool.ts)
// ============================================================================

// ToolInputSchema JSON Schema 的简化表示
type ToolInputSchema struct {
	Type       string                 `json:"type"`
	Properties map[string]interface{} `json:"properties,omitempty"`
	Required   []string               `json:"required,omitempty"`
}

// ToolPermissionBehavior 定义工具的权限行为
// 对应 TS: Tool.ts 中的 checkPermissions 返回的行为控制
type ToolPermissionBehavior string

const (
	PermissionAllow ToolPermissionBehavior = "allow"
	PermissionDeny  ToolPermissionBehavior = "deny"
	PermissionAsk   ToolPermissionBehavior = "ask"
)

// ============================================================================
// QueryEngine 类型 (对应 TS: QueryEngine.ts, query.ts)
// ============================================================================

// QueryParams 查询循环参数
// 对应 TS: query.ts 中的 QueryParams 类型
type QueryParams struct {
	Messages      []Message         `json:"messages"`
	SystemPrompt  []string          `json:"systemPrompt"`
	UserContext   map[string]string `json:"userContext"`
	SystemContext map[string]string `json:"systemContext"`
	FallbackModel string            `json:"fallbackModel,omitempty"`
	QuerySource   string            `json:"querySource"`
	MaxTurns      int               `json:"maxTurns,omitempty"`
	TaskBudget    *TaskBudget       `json:"taskBudget,omitempty"`
}

// TaskBudget 任务预算限制
type TaskBudget struct {
	Total     int `json:"total"`
	Remaining int `json:"remaining,omitempty"`
}

// Terminal 表示 queryLoop 正常结束的原因
// 对应 TS: query/transitions.ts 中的 Terminal
type Terminal struct {
	Reason string `json:"reason"`
	Error  error  `json:"-"`
	// CancelReason 结构化终止/取消原因码（§3.3.3，10 码之一）；正常 completed 为空。
	CancelReason string `json:"cancelReason,omitempty"`
	// MaxTurnsLimit Reason == "max_turns" 时本次循环实际生效的轮数上限（§3.3.3），避免上层误读 Config.MaxTurns。
	MaxTurnsLimit int `json:"maxTurnsLimit,omitempty"`
}

// Continue 表示 queryLoop 继续迭代的原因
// 对应 TS: query/transitions.ts 中的 Continue
type Continue struct {
	Reason string `json:"reason"`
}

// ============================================================================
// ToolUseContext (对应 TS: Tool.ts 中的 ToolUseContext)
// ============================================================================

// ToolUseContextOptions queryLoop 中工具执行的上下文选项
// 对应 TS: ToolUseContext.options 字段
type ToolUseContextOptions struct {
	Debug              bool            `json:"debug"`
	MainLoopModel      string          `json:"mainLoopModel"`
	Verbose            bool            `json:"verbose"`
	IsNonInteractive   bool            `json:"isNonInteractiveSession"`
	MCPClients         []MCPConnection `json:"mcpClients,omitempty"`
	CustomSystemPrompt string          `json:"customSystemPrompt,omitempty"`
	AppendSystemPrompt string          `json:"appendSystemPrompt,omitempty"`
}

// MCPConnection MCP 服务器连接信息 (客户端视角)
// 对应 TS: services/mcp/types.ts 中的 MCPServerConnection
type MCPConnection struct {
	Name      string   `json:"name"`
	Status    string   `json:"status"`    // connected, pending, error
	Transport string   `json:"transport"` // stdio, http, sse, ws
	Command   string   `json:"command,omitempty"`
	Args      []string `json:"args,omitempty"`
	URL       string   `json:"url,omitempty"`
}

// ============================================================================
// 权限类型 (对应 TS: types/permissions.ts, utils/permissions/)
// ============================================================================

// PermissionMode 权限模式
// 对应 TS: types/permissions.ts 中的 PermissionMode
type PermissionMode string

const (
	PermissionModeDefault     PermissionMode = "default"     // 默认: 每次询问
	PermissionModeAuto        PermissionMode = "auto"        // 自动: 只读放行，写入需确认
	PermissionModePlan        PermissionMode = "plan"        // 计划: 只读
	PermissionModeBypass      PermissionMode = "bypass"      // 旁路: 全部允许
	PermissionModeDontAsk     PermissionMode = "dontAsk"     // 不再询问: 本会询问的调用自动拒绝
	PermissionModeAcceptEdits PermissionMode = "acceptEdits" // 自动接受文件类编辑工具
)

// ValidPermissionMode 报告取值是否是上面定义的某一档。
//
// 与 permissions.modeDecision 的 default 分支配对使用: 未知模式会落到与 default
// **完全相同**的分支 (写入类工具走 Ask), 而在一个非交互的子代理里 Ask 等于挂起或
// 被自动拒绝 —— 也就是说, 一个拼错的权限档 (`plan ` 带空格 / `Plan` 大小写 /
// `readonly`) 的后果是"这个子代理什么也写不了", 且没有任何报错。
//
// 大小写敏感: 六个常量用的就是这种大小写混排 (`acceptEdits`), 做大小写不敏感匹配
// 会把这个枚举变成第二个真相源 —— 从此 "Plan" 与 "plan" 都合法, 而 JSON 里记的是
// 哪个就看写的人。
func ValidPermissionMode(m PermissionMode) bool {
	switch m {
	case PermissionModeDefault, PermissionModeAuto, PermissionModePlan,
		PermissionModeBypass, PermissionModeDontAsk, PermissionModeAcceptEdits:
		return true
	default:
		return false
	}
}

// PermissionResult 权限检查结果
// 对应 TS: utils/permissions/PermissionResult.ts
type PermissionResult struct {
	Behavior ToolPermissionBehavior `json:"behavior"`
	Reason   string                 `json:"reason,omitempty"`
	Source   string                 `json:"source,omitempty"`
}

// PermissionRule 单条权限规则
// 对应 TS: utils/permissions/PermissionRule.ts
type PermissionRule struct {
	ToolName string                 `json:"tool_name"`
	Behavior ToolPermissionBehavior `json:"behavior"`
	Pattern  string                 `json:"pattern,omitempty"`
	Source   string                 `json:"source,omitempty"`
}

// ContentRule 基于工具输入内容的规则（在工具名匹配后按 Pattern 匹配 JSON/路径文本）
type ContentRule struct {
	ToolName string                 `json:"tool_name"`
	Pattern  string                 `json:"pattern"`
	Behavior ToolPermissionBehavior `json:"behavior"`
	Source   string                 `json:"source,omitempty"`
}

// ============================================================================
// Hook 类型 (对应 TS: types/hooks.ts, utils/hooks.ts)
// ============================================================================

// HookEvent hook 事件类型
// 对应 TS: types/hooks.ts 中的 HookEvent
type HookEvent string

const (
	HookEventPreToolUse         HookEvent = "PreToolUse"
	HookEventPostToolUse        HookEvent = "PostToolUse"
	HookEventPostToolUseFailure HookEvent = "PostToolUseFailure"
	HookEventStop               HookEvent = "Stop"
	HookEventStopFailure        HookEvent = "StopFailure"
	HookEventPreCompact         HookEvent = "PreCompact"
	HookEventPostCompact        HookEvent = "PostCompact"
	HookEventSessionStart       HookEvent = "SessionStart"
	HookEventSessionEnd         HookEvent = "SessionEnd"
	HookEventSubagentStart      HookEvent = "SubagentStart"
	HookEventSubagentStop       HookEvent = "SubagentStop"
	HookEventTeammateIdle       HookEvent = "TeammateIdle"
	HookEventTaskCompleted      HookEvent = "TaskCompleted"
	HookEventNotification       HookEvent = "Notification"

	// 以下为新补充的 HookEvent（覆盖业界生命周期管理缺失点）
	HookEventPreTurn           HookEvent = "PreTurn"
	HookEventPostTurn          HookEvent = "PostTurn"
	HookEventPreRequest        HookEvent = "PreRequest"
	HookEventPostRequest       HookEvent = "PostRequest"
	HookEventOnContextOverflow HookEvent = "OnContextOverflow"
	HookEventOnMaxTurnsReached HookEvent = "OnMaxTurnsReached"
	HookEventOnError           HookEvent = "OnError"
	HookEventOnRecovery        HookEvent = "OnRecovery"
	HookEventOnRateLimit       HookEvent = "OnRateLimit"
	HookEventOnRetry           HookEvent = "OnRetry"
	HookEventOnMessageFilter   HookEvent = "OnMessageFilter"
	HookEventOnChunk           HookEvent = "OnChunk"
	HookEventOnTokenStream     HookEvent = "OnTokenStream"
)

// HookType 定义 hook 的执行方式。
// 空值按 command 处理，保持向后兼容。
type HookType string

const (
	HookTypeCommand  HookType = "command"
	HookTypePrompt   HookType = "prompt"
	HookTypeHTTP     HookType = "http"
	HookTypeMCP      HookType = "mcp"
	HookTypePlugin   HookType = "plugin"
	HookTypeOPA      HookType = "opa"
	HookTypeFunction HookType = "function"
	HookTypeGRPC     HookType = "grpc"
)

// hookEventNames 全部合法事件名。新增事件时**只改这一处** —— 与下面那个 switch
// 不同, 它是可以被遍历的, 于是测试与错误信息能列出可选值, 而不是让人去翻源码。
var hookEventNames = []HookEvent{
	HookEventPreToolUse, HookEventPostToolUse, HookEventPostToolUseFailure,
	HookEventStop, HookEventStopFailure, HookEventPreCompact, HookEventPostCompact,
	HookEventSessionStart, HookEventSessionEnd, HookEventSubagentStart, HookEventSubagentStop,
	HookEventTeammateIdle, HookEventTaskCompleted, HookEventNotification,
	HookEventPreTurn, HookEventPostTurn, HookEventPreRequest, HookEventPostRequest,
	HookEventOnContextOverflow, HookEventOnMaxTurnsReached, HookEventOnError, HookEventOnRecovery,
	HookEventOnRateLimit, HookEventOnRetry, HookEventOnMessageFilter, HookEventOnChunk,
	HookEventOnTokenStream,
}

// HookEventNames 返回全部合法事件名 (副本)。
func HookEventNames() []HookEvent { return append([]HookEvent(nil), hookEventNames...) }

// ValidHookEvent 报告事件名是否合法。
//
// 与 hooks.Runner.findHooks 配对: 那里按事件名做一次相等比较, 拼错的事件名会让这条
// hook **永远不触发**, 而装载、注册、日志一路都是成功的 —— 这是外部 hook 最常见的
// 静默失效形态 (`PostToolUse` 写成 `PostTooluse`)。
func ValidHookEvent(e HookEvent) bool {
	for _, n := range hookEventNames {
		if n == e {
			return true
		}
	}
	return false
}

var hookTypeNames = []HookType{
	HookTypeCommand, HookTypePrompt, HookTypeHTTP, HookTypeMCP,
	HookTypePlugin, HookTypeOPA, HookTypeFunction, HookTypeGRPC,
}

// HookTypeNames 返回全部合法执行方式 (副本)。
func HookTypeNames() []HookType { return append([]HookType(nil), hookTypeNames...) }

// ValidHookType 报告执行方式是否合法。空串**合法** —— 见 HookType 的注释:
// 空值按 command 处理是既有约定, 把它判非法会让所有没写 type 的在野 hook 一起失效。
func ValidHookType(t HookType) bool {
	if t == "" {
		return true
	}
	for _, n := range hookTypeNames {
		if n == t {
			return true
		}
	}
	return false
}

// HookConfig 用户自定义 hook 配置
// 对应 TS: utils/hooks/hooksConfigManager.ts 中的 hook 定义
type HookConfig struct {
	Event    HookEvent `json:"event"`
	HookType HookType  `json:"hook_type,omitempty"`
	// If 非空时仅当 tool_name 匹配该 glob 模式（如 "Read*"）时才运行；会话类事件无 tool 名时不匹配。
	If      string `json:"if,omitempty"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"` // 毫秒
	URL     string `json:"url,omitempty"`     // http 类型时可显式指定 URL；否则使用 Command 作为 URL

	// MCP 类型专用：通过 MCP 协议调用外部工具
	MCPServer string `json:"mcp_server,omitempty"` // MCP 服务器名称或 URL
	MCPTool   string `json:"mcp_tool,omitempty"`   // 要调用的 MCP 工具名

	// Plugin 类型专用：通过 Go plugin 加载 .so
	PluginPath   string `json:"plugin_path,omitempty"`   // .so 文件路径
	PluginSymbol string `json:"plugin_symbol,omitempty"` // 导出符号名（默认 "Hook"）

	// OPA 类型专用：通过 OPA eval 执行 Rego 策略
	OPAPolicy string `json:"opa_policy,omitempty"` // Rego 策略文件路径
	OPAQuery  string `json:"opa_query,omitempty"`  // Rego 查询表达式（默认 "data.hook.allow"）

	// Function 类型专用：通过 HTTP 调用函数端点
	FunctionName string `json:"function_name,omitempty"` // 函数名

	// gRPC 类型专用
	GRPCService string `json:"grpc_service,omitempty"` // gRPC 服务完整名（如 my.hook.PolicyService）
	GRPCMethod  string `json:"grpc_method,omitempty"`  // gRPC 方法名（如 Evaluate）
}

// HookInput hook 执行时的输入数据
// 对应 TS: types/hooks.ts 中的各种 HookInput 变体
type HookInput struct {
	Event      HookEvent       `json:"event"`
	SessionID  string          `json:"session_id"`
	ToolName   string          `json:"tool_name,omitempty"`
	ToolInput  json.RawMessage `json:"tool_input,omitempty"`
	ToolResult string          `json:"tool_result,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	Messages   []Message       `json:"messages,omitempty"`
	Transcript string          `json:"transcript_path,omitempty"`

	// 以下为扩展字段，供新 HookEvent 使用
	TurnCount    int    `json:"turn_count,omitempty"`
	Model        string `json:"model,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	BackoffMs    int    `json:"backoff_ms,omitempty"`
	BudgetLevel  int    `json:"budget_level,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Role         string `json:"role,omitempty"`
	TaskID       string `json:"task_id,omitempty"`
	Success      bool   `json:"success,omitempty"`

	// 流式输出相关字段 (OnChunk / OnTokenStream)
	ChunkText  string `json:"chunk_text,omitempty"`
	BlockIndex int    `json:"block_index,omitempty"`
	IsThinking bool   `json:"is_thinking,omitempty"`
}

// HookOutput hook 执行后的输出
// 对应 TS: types/hooks.ts 中的 HookJSONOutput
type HookOutput struct {
	// 同步 hook 输出
	Decision string `json:"decision,omitempty"` // "block", "approve", "deny"
	Reason   string `json:"reason,omitempty"`

	// 异步 hook 输出
	ContinueDecision string `json:"continueDecision,omitempty"` // "block"

	// AdditionalContext prompt 类型 hook 或扩展输出：附加给调用方的说明性上下文（不执行 shell）
	AdditionalContext string `json:"additional_context,omitempty"`
}

// ============================================================================
// Compact 类型 (对应 TS: services/compact/)
// ============================================================================

// CompactionResult 压缩结果
// 对应 TS: services/compact/compact.ts 中的返回结构
type CompactionResult struct {
	SummaryMessages           []Message `json:"summaryMessages"`
	Attachments               []Message `json:"attachments"`
	HookResults               []Message `json:"hookResults"`
	PreCompactTokenCount      int       `json:"preCompactTokenCount"`
	PostCompactTokenCount     int       `json:"postCompactTokenCount"`
	TruePostCompactTokenCount int       `json:"truePostCompactTokenCount,omitempty"`
}

// ============================================================================
// Agent 类型 (对应 TS: tools/AgentTool/)
// ============================================================================

// AgentDefinition 已删除 (2026-09-25, 21.8.12 P1)。
//
// 它从落地起就是**完全死的**: 全仓零 reader、零 writer (grep AgentDefinition 只剩
// 本注释)。它对应 TS 的 loadAgentsDir.ts, 而那件事在 Go 侧由另外两处承担:
//
//   - pkg/agent.RoleDef + RoleRegistry —— 运行期真在用的角色定义 (JSON 形态);
//   - pkg/asset.Asset (kind=agent) —— 带 frontmatter 的 .md 资产声明 (P1 新增)。
//
// 留着它的代价不是编译时间, 是**误导**: 一个叫 AgentDefinition、字段齐全
// (AllowedTools/Model/MCPServers/Memory) 的结构体躺在公共包里, 下一个人会以为
// "agent 定义已经实现了", 于是照着它去写解析器 —— 那正是本轮要消除的形态。

// AgentID 代理唯一标识
type AgentID string

// ============================================================================
// Task/Todo 类型 (对应 TS: utils/tasks.ts, utils/todo/types.ts)
// ============================================================================

// TodoItem TodoWrite 工具使用的待办项
// 对应 TS: utils/todo/types.ts 中的 TodoItem
type TodoItem struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Status  string `json:"status"` // pending, in_progress, completed, cancelled
}

// Task Agent Teams 的任务
// 对应 TS: utils/tasks.ts 中的 Task
type Task struct {
	ID          string `json:"id"`
	Subject     string `json:"subject"`
	Description string `json:"description"`
	Status      string `json:"status"` // pending, in_progress, completed
	AssignedTo  string `json:"assignedTo,omitempty"`
	CreatedAt   string `json:"createdAt"`
	UpdatedAt   string `json:"updatedAt"`
}

// ============================================================================
// Memory 类型 (对应 TS: utils/claudemd.ts, memdir/)
// ============================================================================

// MemoryFile CLAUDE.md 文件条目
// 对应 TS: utils/claudemd.ts 中的加载结果
type MemoryFile struct {
	Path     string     `json:"path"`
	Content  string     `json:"content"`
	Type     MemoryType `json:"type"`
	Priority int        `json:"priority"`
}

// MemoryType 记忆文件类型
// 对应 TS: utils/memory/types.ts 中的 MemoryType
type MemoryType string

const (
	MemoryTypeManaged MemoryType = "managed" // /etc/claude-code/CLAUDE.md
	MemoryTypeUser    MemoryType = "user"    // ~/.claude/CLAUDE.md
	MemoryTypeProject MemoryType = "project" // CLAUDE.md, .claude/CLAUDE.md, .claude/rules/*.md
	MemoryTypeLocal   MemoryType = "local"   // CLAUDE.local.md
)

// ============================================================================
// API 类型 (对应 TS: services/api/claude.ts)
// ============================================================================

// CacheControl Anthropic prompt caching 控制 (顶层自动缓存)。
type CacheControl struct {
	Type string `json:"type"`          // "ephemeral"
	TTL  string `json:"ttl,omitempty"` // "5m" | "1h"
}

// APIRequest Anthropic Messages API 请求
type APIRequest struct {
	Model         string         `json:"model"`
	Messages      []APIMessage   `json:"messages"`
	System        interface{}    `json:"system,omitempty"`
	Tools         []APITool      `json:"tools,omitempty"`
	MaxTokens     int            `json:"max_tokens"`
	Stream        bool           `json:"stream,omitempty"`
	Temperature   *float64       `json:"temperature,omitempty"`
	StopSequences []string       `json:"stop_sequences,omitempty"`
	CacheControl  *CacheControl  `json:"cache_control,omitempty"`
	ToolChoice    *APIToolChoice `json:"tool_choice,omitempty"`

	// 以下字段在 Anthropic Messages 协议里合法, 但旧版 APIRequest 未建模,
	// 导致经网关翻译为 OpenAI/Responses 请求时被 json.Unmarshal 直接丢弃。
	// 保留原始 JSON 以便翻译层按目标协议映射 (thinking/output_config →
	// reasoning, metadata/service_tier 透传, context_management 按协议处理)。
	Thinking          json.RawMessage `json:"thinking,omitempty"`
	OutputConfig      json.RawMessage `json:"output_config,omitempty"`
	ContextManagement json.RawMessage `json:"context_management,omitempty"`
	Metadata          json.RawMessage `json:"metadata,omitempty"`
	ServiceTier       string          `json:"service_tier,omitempty"`
}

// RequestOptions 是 StreamMessage / SendMessage 的可选请求级字段。
//
// 这些字段不在位置参数签名里 (避免破坏大量既有调用方), 但经网关翻译的路径
// 必须能把它们带到协议翻译层; 否则客户端发了 thinking/output_config 等字段,
// 网关解析后静默丢失, 上游看到的是另一份请求。
type RequestOptions struct {
	Thinking          json.RawMessage
	OutputConfig      json.RawMessage
	ContextManagement json.RawMessage
	Metadata          json.RawMessage
	ServiceTier       string
}

// OptionsFromRequest 从已解析的 Anthropic 请求提取可选字段。
func OptionsFromRequest(req APIRequest) RequestOptions {
	return RequestOptions{
		Thinking:          req.Thinking,
		OutputConfig:      req.OutputConfig,
		ContextManagement: req.ContextManagement,
		Metadata:          req.Metadata,
		ServiceTier:       req.ServiceTier,
	}
}

// ApplyTo 把可选字段合并到目标 APIRequest (非空值优先)。
func (o RequestOptions) ApplyTo(req *APIRequest) {
	if len(o.Thinking) > 0 {
		req.Thinking = o.Thinking
	}
	if len(o.OutputConfig) > 0 {
		req.OutputConfig = o.OutputConfig
	}
	if len(o.ContextManagement) > 0 {
		req.ContextManagement = o.ContextManagement
	}
	if len(o.Metadata) > 0 {
		req.Metadata = o.Metadata
	}
	if o.ServiceTier != "" {
		req.ServiceTier = o.ServiceTier
	}
}

// APIMessage API 格式的消息
type APIMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// APIToolChoice 工具选择控制 (方案三 L1 裁定项: tool_choice=any 场景化启用)。
// 仅 "any" 被使用: 强制本轮必须调用工具。风险见手册 13.3.9——全局强制会破坏
// 自然收尾, 故只在执行回合 + 显式 opt-in 时由引擎设置。
type APIToolChoice struct {
	Type string `json:"type"` // "auto"(默认) | "any" | "tool" | "none"
}

// APITool API 格式的工具定义
type APITool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// APIResponse API 响应 (非流式)
type APIResponse struct {
	ID         string         `json:"id"`
	Type       string         `json:"type"`
	Role       string         `json:"role"`
	Content    []ContentBlock `json:"content"`
	Model      string         `json:"model"`
	StopReason string         `json:"stop_reason"`
	Usage      *Usage         `json:"usage"`
}

// StreamDelta SSE 流式增量事件
type StreamDelta struct {
	Type  string `json:"type"`
	Index int    `json:"index,omitempty"`

	// content_block_start
	ContentBlock *ContentBlock `json:"content_block,omitempty"`

	// content_block_delta
	Delta *DeltaContent `json:"delta,omitempty"`

	// message_start
	Message *APIResponse `json:"message,omitempty"`

	// message_delta
	Usage *Usage `json:"usage,omitempty"`
}

// DeltaContent SSE delta 的内容
type DeltaContent struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	StopReason  string `json:"stop_reason,omitempty"`
	// signature_delta: 代码签名增量 (用于验证工具调用来源)
	Signature string `json:"signature,omitempty"`
}

// ServerToolUseBlock 服务端工具调用 (如 web_search_tool)
// 对应 TS: content_block 中 type="server_tool_use" 的块
type ServerToolUseBlock struct {
	Type     ContentBlockType `json:"type"`
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	Input    json.RawMessage  `json:"input,omitempty"`
	ServerID string           `json:"server_id,omitempty"`
}

// APIError API 错误结构
// 对应 TS: services/api/errors.ts
type APIError struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// StopReason 模型停止原因
type StopReason string

const (
	StopReasonEndTurn      StopReason = "end_turn"
	StopReasonMaxTokens    StopReason = "max_tokens"
	StopReasonToolUse      StopReason = "tool_use"
	StopReasonStopSequence StopReason = "stop_sequence"
	StopReasonRefusal      StopReason = "refusal"
)

// MemoryTypeEntrypoint MEMORY.md 入口文件类型
const MemoryTypeEntrypoint MemoryType = "entrypoint"

// ContentBlockServerToolUse 服务端工具调用块类型
const ContentBlockServerToolUse ContentBlockType = "server_tool_use"

// ContentBlockServerToolResult 服务端工具结果块类型
const ContentBlockServerToolResult ContentBlockType = "server_tool_result"
