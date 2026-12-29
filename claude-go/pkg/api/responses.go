// OpenAI Responses API (POST /v1/responses) 协议翻译层。
//
// 为什么需要它: opencode 官方对 muse-spark-1.2-contributor (Meta 模型, 大陆不可达)
// 推荐的接入方式是 OpenAI Responses API —— 模型清单表里该行 SDK 列是 @ai-sdk/openai、
// 端点是 https://opencode.ai/zen/go/v1/responses, 与 chat/completions 不同协议。
// 引擎 (pkg/engine) 只认 Anthropic Messages 事件序列, 因此这里做双向翻译:
//
//   - 出站: Anthropic APIRequest → Responses API body (input items 数组)。
//     input 是异构 item 列表: 用户文本 = {role:"user",content:[{type:"input_text",text}]},
//     助手文本 = {type:"message",role:"assistant",content:[{type:"output_text",text}]},
//     助手工具调用 = {type:"function_call",call_id,name,arguments},
//     工具结果 = {type:"function_call_output",call_id,output}。
//   - 入站非流式: response.output items (reasoning/message/function_call) → APIResponse。
//   - 入站流式: Responses SSE 事件 → StreamDelta (串行块约束同 openai.go 头注)。
//
// 实测 (2026-08-21, 经东京 tailnet 代理) 确认的 SSE 事件序列:
//
//	response.created → ... → response.output_item.added (reasoning|message|function_call)
//	→ response.content_part.added → response.output_text.delta/done
//	→ response.function_call_arguments.delta/done → response.output_item.done
//	→ response.completed (带 usage)。期间混有 ping keepalive 帧。
package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/thinkingpolicy"
	"github.com/anthropic/claude-go/pkg/types"
)

// ProtocolOpenAIResponses 客户端出站协议 (OpenAI Responses API)。
const ProtocolOpenAIResponses = "openai-responses"

// ProtocolOpenAIResponsesWS 是 Responses API 的 WebSocket 传输变体。
//
// 与 ProtocolOpenAIResponses 的区别不在 wire 格式 (都是 response.create 帧和
// Responses 事件流), 而在**会话状态的位置**: opencode Go Console 把
// previous_response_id 对应的上下文存在**同一条 WebSocket 连接**上。
// 同一连接上第二轮只发增量 item + previous_response_id 即可续上下文;
// 换一条连接再带同一个 ID 会报 previous_response_not_found。
//
// 实测 (2026-12-11): store 字段无关紧要; conversation 参数被 Console 拒绝
// ("portable routing requires the full conversation in input"); 只有
// previous_response_id + 同连接 + 增量的组合能记住上一轮 (含工具结果)。
// 详见 responses_ws.go 头注。
const ProtocolOpenAIResponsesWS = "openai-responses-ws"

// ── 出站请求 wire 类型 ──────────────────────────────────────────────────────

// responsesInputItem 是所有 input item 的公共形态 (用 RawMessage 保持异构)。
type responsesInputItem struct {
	Raw json.RawMessage
}

// MarshalJSON 直接吐出构造时存下的原始 JSON —— input 数组里是异构 item, 不经过统一结构体。
//
// 注意：Raw 为空时返回空字节切片而非 "null", 序列化出来的数组元素会变成非法 JSON;
// 所有 item 都必须经 responsesItem 构造, 不要手工拼 responsesInputItem。
func (i responsesInputItem) MarshalJSON() ([]byte, error) { return i.Raw, nil }

// responsesTool Responses API 的工具定义 (平铺字段, 不同于 chat/completions 的
// {type:"function",function:{...}} 嵌套)。
type responsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      bool            `json:"strict,omitempty"`
}

type responsesRequest struct {
	Model string `json:"model"`
	// Instructions 保留字段但不再由 anthropicToResponses 填充: 系统提示词
	// 改放进 input 首条 developer 消息 (见 anthropicToResponses)。顶层
	// instructions 在 GPT-6.2 一类模型上不参与提示缓存 (opencode 实测),
	// 放进 input 才能让系统提示作为可缓存前缀的一部分。
	Instructions    string               `json:"instructions,omitempty"`
	Input           []responsesInputItem `json:"input"`
	Tools           []responsesTool      `json:"tools,omitempty"`
	ToolChoice      interface{}          `json:"tool_choice,omitempty"`
	MaxOutputTokens int                  `json:"max_output_tokens,omitempty"`
	Stream          bool                 `json:"stream,omitempty"`
	Temperature     *float64             `json:"temperature,omitempty"`
	// Store=false + Include=reasoning.encrypted_content 对齐 opencode 的
	// stateless Responses 请求形态: 不依赖服务端持久化 response, 同时要求
	// 上游回传加密 reasoning, 便于跨连接/全量重放时保留推理上下文。
	Store   *bool    `json:"store,omitempty"`
	Include []string `json:"include,omitempty"`
	// PromptCacheKey 是上游的提示缓存分片键 (OpenAI 限制 ≤64 字符)。
	// 与 x-opencode-session 同源, 保证同一会话的连续请求落在同一缓存分片;
	// 缺省不传, 由上游自行分片。
	PromptCacheKey string `json:"prompt_cache_key,omitempty"`
	// PreviousResponseID 仅 WebSocket 会话增量模式使用: 指向同一连接上
	// 上一轮 response.completed 的 id, 让 Console 从它的会话上下文续读。
	PreviousResponseID string `json:"previous_response_id,omitempty"`
	// Reasoning 由 Anthropic thinking + output_config.effort 翻译而来。
	// 之前这两项在 api 层被静默丢弃, 上游只能按模型默认档位推理。
	Reasoning *responsesReasoning `json:"reasoning,omitempty"`
	// ContextManagement 仅在调用方给的是 Responses 数组形态时透传
	// (opencode 的 context_management 是 [{type:"compaction",...}] 数组)。
	// Anthropic 的对象形态 ({edits:[...]}) 没有 Responses wire 对应物,
	// 不能把对象直接发过去 (上游按数组校验会 400)。
	ContextManagement json.RawMessage `json:"context_management,omitempty"`
	// Metadata / ServiceTier 是 Responses 原生支持的请求级字段。
	Metadata    map[string]string `json:"metadata,omitempty"`
	ServiceTier string            `json:"service_tier,omitempty"`
	// PromptCacheRetention / PromptCacheOptions 对齐 opencode 的 cache TTL
	// 映射: 24h → prompt_cache_retention, 其余 → prompt_cache_options.ttl。
	PromptCacheRetention string          `json:"prompt_cache_retention,omitempty"`
	PromptCacheOptions   json.RawMessage `json:"prompt_cache_options,omitempty"`
}

// responsesReasoning 是 Responses API 的 reasoning 配置。
type responsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// input item 构造辅助 (直接产出 RawMessage)。
func responsesItem(v interface{}) responsesInputItem {
	b, _ := json.Marshal(v)
	return responsesInputItem{Raw: b}
}

// responsesDeveloperMessage 系统提示词 item。
//
// 形态对齐 opencode lowerConversation: role=developer, content 是**字符串**
// (不是 content 数组)。放在 input 首位, 让系统提示进入可缓存前缀;
// 顶层 instructions 在部分模型上不计入提示缓存。
func responsesDeveloperMessage(text string) responsesInputItem {
	return responsesItem(map[string]interface{}{
		"type": "message", "role": "developer", "content": text,
	})
}

// responsesPromptCacheKey 派生稳定的 prompt_cache_key (≤64 字符)。
//
// 优先用会话 ID (与 x-opencode-session 同源); 没有会话 ID 时退化为对话首条
// 消息指纹。超长时哈希成 35 字符, 避免上游按 64 字符截断后发生不同会话撞键。
// 两者都没有时返回空 (不下发该字段)。
func responsesPromptCacheKey(sessionID string, req types.APIRequest) string {
	seed := strings.TrimSpace(sessionID)
	if seed == "" {
		fp := ConversationFingerprint(req)
		if fp == "" {
			return ""
		}
		seed = "fp:" + fp
	}
	if utf8.RuneCountInString(seed) <= 64 {
		return seed
	}
	sum := sha256.Sum256([]byte(seed))
	return "cg-" + hex.EncodeToString(sum[:16])
}

// responsesUserText 用户文本消息 item。
func responsesUserText(text string) responsesInputItem {
	return responsesItem(map[string]interface{}{
		"role":    "user",
		"content": []map[string]interface{}{{"type": "input_text", "text": text}},
	})
}

// responsesUserImage 用户图片消息 item (input_image, data URL 或 http URL)。
//
// input_image 只出现在 role:"user" 的 content 数组里 —— 助理历史没有图片块,
// 构造时不需要角色分支。
func responsesUserImage(url string) responsesInputItem {
	return responsesItem(map[string]interface{}{
		"role":    "user",
		"content": []map[string]interface{}{{"type": "input_image", "image_url": url}},
	})
}

// responsesAssistantText 助手文本消息 item (多轮回填)。
func responsesAssistantText(text string) responsesInputItem {
	return responsesItem(map[string]interface{}{
		"type": "message", "role": "assistant", "status": "completed",
		"content": []map[string]interface{}{{"type": "output_text", "text": text}},
	})
}

// responsesFunctionCall 助手工具调用 item (多轮回填)。
func responsesFunctionCall(id, name, arguments string) responsesInputItem {
	return responsesItem(map[string]interface{}{
		"type": "function_call", "call_id": id, "name": name, "arguments": arguments,
		"status": "completed",
	})
}

// responsesFunctionCallOutput 工具结果 item (纯文本/旧路径)。
func responsesFunctionCallOutput(callID, output string) responsesInputItem {
	return responsesItem(map[string]interface{}{
		"type": "function_call_output", "call_id": callID, "output": output,
	})
}

// responsesFunctionCallOutputMultimodal 多模态工具结果 item。
//
// 上游 Responses API 接受 function_call_output.output 为内容块数组
// (input_text / input_image)。图片必须以 input_image 传递, 不能把 base64
// 当纯文本塞进 output 字符串 —— 那会被按字符 tokenize, 一张图就能吃掉数十万
// token 并触发 context_length_exceeded。
func responsesFunctionCallOutputMultimodal(callID, text string, images []string) responsesInputItem {
	content := make([]map[string]interface{}, 0, len(images)+1)
	if strings.TrimSpace(text) == "" {
		text = "(tool result image attached)"
	}
	content = append(content, map[string]interface{}{"type": "input_text", "text": text})
	for _, url := range images {
		if url != "" {
			content = append(content, map[string]interface{}{"type": "input_image", "image_url": url})
		}
	}
	return responsesItem(map[string]interface{}{
		"type": "function_call_output", "call_id": callID, "output": content,
	})
}

// responsesReasoningItem 把 Anthropic thinking / redacted_thinking 块回填成
// Responses input reasoning item。
//
// 形态对齐 opencode lowerReasoning: summary 是 [{type:"summary_text",text}] 数组,
// 加密载荷放 encrypted_content。Anthropic thinking 的 signature (或
// redacted_thinking 的 data) 就是上游给出的不透明推理载荷, 原样带回才能让
// 模型在多轮工具循环里看到自己上一轮的推理轨迹。
//
// summary 为空时也发空数组 (schema 要求 summary 是数组); encrypted 为空则省略
// encrypted_content (undefined 语义, 不写 null 以免部分网关拒收)。
func responsesReasoningItem(text, encrypted string) responsesInputItem {
	summary := []map[string]string{}
	if text != "" {
		summary = append(summary, map[string]string{"type": "summary_text", "text": text})
	}
	item := map[string]interface{}{"type": "reasoning", "summary": summary}
	if encrypted != "" {
		item["encrypted_content"] = encrypted
	}
	return responsesItem(item)
}

// buildOpenAIResponsesRequest 把 Anthropic 请求翻译为 Responses API body。
func (c *Client) buildOpenAIResponsesRequest(req types.APIRequest, stream bool) (*responsesRequest, []byte, error) {
	rreq, err := anthropicToResponses(req, stream, c.ThinkingPolicy)
	if err != nil {
		return nil, nil, err
	}
	rreq.PromptCacheKey = responsesPromptCacheKey(c.responsesSessionID(), req)
	body, err := json.Marshal(rreq)
	if err != nil {
		return nil, nil, fmt.Errorf("序列化 Responses 请求失败: %w", err)
	}
	return rreq, body, nil
}

// applyResponsesRequestOptions 把 Anthropic 顶层可选字段映射到 Responses 请求。
//
// 这些字段曾经全部在翻译层丢失 (types.APIRequest 甚至没有对应字段):
//   - output_config.effort / thinking → reasoning.effort (preserve reasoning 档位)
//   - metadata / service_tier → 同名透传
//   - context_management → 仅 Responses 数组形态透传 (Anthropic 对象形态无对应)
//   - cache_control.ttl → prompt_cache_retention / prompt_cache_options
func applyResponsesRequestOptions(rreq *responsesRequest, req types.APIRequest) {
	if r := buildResponsesReasoning(req); r != nil {
		rreq.Reasoning = r
	}
	if m := responsesMetadata(req.Metadata); len(m) > 0 {
		rreq.Metadata = m
	}
	if st := strings.TrimSpace(req.ServiceTier); st != "" {
		rreq.ServiceTier = st
	}
	if len(req.ContextManagement) > 0 {
		var arr []json.RawMessage
		if json.Unmarshal(req.ContextManagement, &arr) == nil {
			rreq.ContextManagement = append(json.RawMessage(nil), req.ContextManagement...)
		}
	}
	if req.CacheControl != nil {
		switch ttl := strings.TrimSpace(req.CacheControl.TTL); ttl {
		case "":
		case "24h":
			rreq.PromptCacheRetention = "24h"
		default:
			b, err := json.Marshal(map[string]string{"ttl": ttl})
			if err == nil {
				rreq.PromptCacheOptions = b
			}
		}
	}
}

// buildResponsesReasoning 从 Anthropic thinking 与 output_config 构造 Responses
// reasoning 配置。没有可映射信息时返回 nil (不下发字段, 让上游用默认)。
func buildResponsesReasoning(req types.APIRequest) *responsesReasoning {
	var think struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens"`
	}
	if len(req.Thinking) > 0 {
		_ = json.Unmarshal(req.Thinking, &think)
	}
	effort := ""
	if len(req.OutputConfig) > 0 {
		var oc struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(req.OutputConfig, &oc) == nil {
			effort = strings.TrimSpace(oc.Effort)
		}
	}
	if effort == "" && think.Type == "enabled" && think.BudgetTokens > 0 {
		switch {
		case think.BudgetTokens <= 2048:
			effort = "low"
		case think.BudgetTokens <= 8192:
			effort = "medium"
		case think.BudgetTokens <= 24576:
			effort = "high"
		default:
			effort = "max"
		}
	}
	if effort == "" {
		if think.Type == "disabled" && !isDeepSeekModel(req.Model) {
			effort = "none"
		} else {
			return nil
		}
	}
	effort = normalizeResponsesEffort(effort, req.Model)
	if effort == "" {
		return nil
	}
	return &responsesReasoning{Effort: effort, Summary: "auto"}
}

func isDeepSeekModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "deepseek")
}

// normalizeResponsesEffort 把 Anthropic 的 effort 档位对齐到上游模型接受的枚举。
//
// deepseek-v4.1-flash 目录只声明 low/high/max 三档 (见 opencode catalog);
// Claude Code 常发 medium/xhigh, 原样透传会被上游 400。只在 deepseek 上做
// 收敛, 其他模型保留原值 (OpenAI 系列接受 minimal/low/medium/high/xhigh)。
func normalizeResponsesEffort(effort, model string) string {
	e := strings.ToLower(strings.TrimSpace(effort))
	if e == "" {
		return ""
	}
	if isDeepSeekModel(model) {
		switch e {
		case "minimal", "low":
			return "low"
		case "medium", "high":
			return "high"
		case "xhigh", "max":
			return "max"
		case "none":
			// deepseek 目录没有 none 档; 省略字段退回模型默认, 优于发非法值。
			return ""
		}
	}
	return e
}

// responsesMetadata 只保留字符串值 (Responses metadata 要求 Record<string,string>)。
func responsesMetadata(raw json.RawMessage) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]interface{}
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	out := make(map[string]string, len(obj))
	for k, v := range obj {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// anthropicToResponses 把 engine 装配好的 Anthropic 请求翻译为 Responses API input。
func anthropicToResponses(req types.APIRequest, stream bool, policies ...*thinkingpolicy.Config) (*responsesRequest, error) {
	storeFalse := false
	rreq := &responsesRequest{
		Model:           req.Model,
		Input:           []responsesInputItem{},
		MaxOutputTokens: req.MaxTokens,
		Stream:          stream,
		Temperature:     req.Temperature,
		Store:           &storeFalse,
		Include:         []string{"reasoning.encrypted_content"},
	}
	applyResponsesRequestOptions(rreq, req)
	applyResponsesPolicyReasoning(rreq, req, policies)
	// 系统提示词作为 input 首条 developer 消息 (与 opencode 一致), 不再放
	// 顶层 instructions —— 后者在 GPT-6.2 等模型上不参与提示缓存。
	if system := systemToOpenAIString(req.System); system != "" {
		rreq.Input = append(rreq.Input, responsesDeveloperMessage(system))
	}
	for _, m := range req.Messages {
		items, err := anthropicMessageToResponses(m)
		if err != nil {
			return nil, err
		}
		rreq.Input = append(rreq.Input, items...)
	}
	if len(req.Tools) > 0 {
		rreq.Tools = make([]responsesTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := json.RawMessage(`{}`)
			if len(t.InputSchema) > 0 {
				params = t.InputSchema
			}
			rreq.Tools = append(rreq.Tools, responsesTool{
				Type: "function", Name: t.Name, Description: t.Description, Parameters: params,
			})
		}
	}
	if req.ToolChoice != nil {
		switch req.ToolChoice.Type {
		case "none":
			// opencode 上游 (Console Go) 只支持 tool_choice:"auto":
			// "none" 用不传 tools 实现"禁用工具"语义 (直接发 none 会 400)。
			rreq.Tools = nil
		default: // "any" / "tool" / "auto" / 空
			// 上游不支持 required/命名函数 (仅 auto), 无法强制工具调用;
			// any/tool 落到 auto, 引擎仍会按输出中的 function_call 执行工具。
			rreq.ToolChoice = "auto"
		}
	}
	return rreq, nil
}

// responsesTextItem 把已攒的文本 parts 按角色落成一条 message item。
// role != "assistant" 的一律按 user 文本 (与旧 switch 的 default 行为一致)。
func responsesTextItem(role string, parts []string) responsesInputItem {
	if role == "assistant" {
		return responsesAssistantText(strings.Join(parts, "\n"))
	}
	return responsesUserText(strings.Join(parts, "\n"))
}

// anthropicMessageToResponses 翻译单条 Anthropic 消息为 0..N 个 input items。
func anthropicMessageToResponses(msg types.APIMessage) ([]responsesInputItem, error) {
	var blocks []types.ContentBlock
	if err := json.Unmarshal(msg.Content, &blocks); err != nil {
		// 纯字符串 content (部分调用方直接传字符串)
		var s string
		if err2 := json.Unmarshal(msg.Content, &s); err2 == nil {
			return []responsesInputItem{responsesUserText(s)}, nil
		}
		return nil, fmt.Errorf("responses: 无法解析 content: %w", err)
	}
	var out []responsesInputItem
	var parts []string
	var toolCalls []responsesInputItem
	for _, b := range blocks {
		switch b.Type {
		case types.ContentBlockToolResult:
			// 工具结果 → function_call_output item (立即 append, 它在对话中排助手工具调用之后)。
			// 含图片时走多模态 output 数组; 纯文本保持旧的字符串 output 形状不变。
			if text, images := splitToolResultForTranslation(b); len(images) > 0 {
				out = append(out, responsesFunctionCallOutputMultimodal(b.ToolUseID, text, images))
			} else {
				out = append(out, responsesFunctionCallOutput(b.ToolUseID, b.Content))
			}
		case types.ContentBlockText:
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		case types.ContentBlockToolUse:
			// 助手工具调用 → function_call item (多轮回填); 先攒着, 排在文本之后
			toolCalls = append(toolCalls, responsesFunctionCall(b.ID, b.Name, normalizeJSONArgs(string(b.Input))))
		case types.ContentBlockThinking:
			// thinking 块必须回填为 reasoning input item: 否则多轮工具循环里
			// 模型看不到上一轮推理 (且签名/加密载荷被丢弃, 上游无法校验续接)。
			if len(parts) > 0 {
				out = append(out, responsesTextItem(msg.Role, parts))
				parts = nil
			}
			out = append(out, responsesReasoningItem(b.Thinking, b.Signature))
		case types.ContentBlockRedactedThinking:
			if len(parts) > 0 {
				out = append(out, responsesTextItem(msg.Role, parts))
				parts = nil
			}
			out = append(out, responsesReasoningItem("", b.Data))
		case types.ContentBlockImage:
			// 视觉输入: base64 → data URL, 与 openai.go 的 image_url 翻译同形。
			// input 数组按时间序解释, 已攒的文本必须先落成独立 item 再排图片,
			// 否则先文后图的块序会被折成"图+文同一条消息", 与 Anthropic 侧不一致。
			if b.Source != nil {
				url := b.Source.URL
				if b.Source.Type == "base64" && b.Source.Data != "" {
					url = "data:" + b.Source.MediaType + ";base64," + b.Source.Data
				}
				if url != "" {
					if len(parts) > 0 {
						out = append(out, responsesTextItem(msg.Role, parts))
						parts = nil
					}
					out = append(out, responsesUserImage(url))
				}
			}
		default:
			// user 消息带翻译器承载不了的块 (典型: PDF document 块) —— 必须响错误
			// 而不是静默丢弃: 用户以为模型看到了文件, 实际没有, 那是数据质量事故。
			// assistant 历史里的未知块 (redacted_thinking 等, 经 R-H3 保真进入这里)
			// 保持旧行为丢弃 —— 那里没有待保护的用户意图, 报错只会让本来能续跑的
			// 会话 400。
			if msg.Role == "user" {
				return nil, fmt.Errorf("responses: user 消息含协议不支持的块类型 %q (PDF/文件请用 anthropic 协议模型)", b.Type)
			}
		}
	}
	// 同一条 assistant 消息内保持对话时序: 文本先于工具调用。
	// (Responses API 的 input 按时间序解释, 倒序会破坏多轮工具循环的因果链。)
	if len(parts) > 0 {
		out = append(out, responsesTextItem(msg.Role, parts))
	}
	out = append(out, toolCalls...)
	return out, nil
}

// ── 入站非流式 wire 类型 ─────────────────────────────────────────────────────

type responsesOutputSummaryPart struct {
	Type string `json:"type"` // summary_text
	Text string `json:"text"`
}

type responsesOutputItem struct {
	Type             string                       `json:"type"` // reasoning | message | function_call
	ID               string                       `json:"id"`
	CallID           string                       `json:"call_id"`
	Name             string                       `json:"name"`
	Arguments        string                       `json:"arguments"` // function_call 的参数 JSON 字符串
	Summary          []responsesOutputSummaryPart `json:"summary"`
	EncryptedContent string                       `json:"encrypted_content"`
	Content          []struct {
		Type string `json:"type"` // output_text
		Text string `json:"text"`
	} `json:"content"`
}

// reasoningText 拼接 reasoning item 的 summary 文本 (多段用换行连接)。
func (it responsesOutputItem) reasoningText() string {
	var sb strings.Builder
	for _, p := range it.Summary {
		if p.Text == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(p.Text)
	}
	return sb.String()
}

// reasoningBlocks 把 reasoning item 折成 Anthropic thinking / redacted_thinking 块。
func (it responsesOutputItem) reasoningBlocks() []types.ContentBlock {
	text := it.reasoningText()
	if text != "" {
		return []types.ContentBlock{{
			Type:      types.ContentBlockThinking,
			Thinking:  text,
			Signature: it.EncryptedContent,
		}}
	}
	if it.EncryptedContent != "" {
		return []types.ContentBlock{{
			Type: types.ContentBlockRedactedThinking,
			Data: it.EncryptedContent,
		}}
	}
	return nil
}

type openAIResponsesResponse struct {
	ID     string                `json:"id"`
	Object string                `json:"object"`
	Model  string                `json:"model"`
	Status string                `json:"status"` // completed | incomplete | failed | ...
	Output []responsesOutputItem `json:"output"`
	Usage  struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		InputTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		OutputTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// parseOpenAIResponsesResponse 解析 Responses API 非流式响应 → types.APIResponse。
func parseOpenAIResponsesResponse(model string, raw []byte) (types.APIResponse, error) {
	var r openAIResponsesResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return types.APIResponse{}, fmt.Errorf("responses 响应解析失败: %w", err)
	}
	if r.Error != nil {
		if contextLengthExceeded(r.Error.Code, r.Error.Message) {
			return types.APIResponse{}, NewPromptTooLongError(fmt.Sprintf("%s (%s)", r.Error.Message, r.Error.Code))
		}
		return types.APIResponse{}, fmt.Errorf("responses 错误(%s): %s", r.Error.Code, r.Error.Message)
	}
	var resp types.APIResponse
	resp.ID = r.ID
	if resp.ID == "" {
		resp.ID = newStreamMessageID()
	}
	resp.Type = "message"
	resp.Role = "assistant"
	resp.Model = model
	if r.Model != "" {
		resp.Model = r.Model
	}
	// Responses API 的 status="completed" 不区分"文本收尾"和"工具调用收尾"——
	// 工具调用由 output 里的 function_call item 体现。Anthropic 引擎靠 stop_reason
	// 决定是否执行工具, 若 output 含 function_call 必须报 tool_use, 否则引擎会当
	// 最终回复处理、工具永不执行。
	hasToolUse := false
	for _, it := range r.Output {
		switch it.Type {
		case "reasoning":
			// reasoning 的 summary 折成 thinking 块, 加密载荷折成 signature;
			// 没有可见文本时按 redacted_thinking 保留密文, 供下一轮回填。
			resp.Content = append(resp.Content, it.reasoningBlocks()...)
		case "message":
			var sb strings.Builder
			for _, p := range it.Content {
				if p.Type == "output_text" && p.Text != "" {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(p.Text)
				}
			}
			if sb.Len() > 0 {
				resp.Content = append(resp.Content, types.ContentBlock{Type: types.ContentBlockText, Text: sb.String()})
			}
		case "function_call":
			hasToolUse = true
			id := it.CallID
			if id == "" {
				id = it.ID
			}
			resp.Content = append(resp.Content, types.ContentBlock{
				Type:  types.ContentBlockToolUse,
				ID:    id,
				Name:  it.Name,
				Input: json.RawMessage(normalizeJSONArgs(it.Arguments)),
			})
		}
	}
	resp.StopReason = responsesStatusToStop(r.Status)
	if hasToolUse {
		resp.StopReason = string(types.StopReasonToolUse)
	}
	resp.Usage = anthropicUsageFromOpenAI(
		r.Usage.InputTokens,
		r.Usage.OutputTokens,
		r.Usage.InputTokensDetails.CachedTokens,
		r.Usage.OutputTokensDetails.ReasoningTokens,
	)
	if resp.Content == nil {
		resp.Content = []types.ContentBlock{}
	}
	return resp, nil
}

// responsesStatusToStop 把 Responses API status 映射为 Anthropic stop_reason。
func responsesStatusToStop(status string) string {
	switch status {
	case "completed":
		return string(types.StopReasonEndTurn)
	case "incomplete":
		return string(types.StopReasonMaxTokens)
	// Anthropic stop_reason 无 "error" 枚举: failed/cancelled 也归 end_turn,
	// 真实失败经由 response.error 字段在 parse 层已显式报错, 到不了这里。
	case "failed", "cancelled":
		return string(types.StopReasonEndTurn)
	default:
		return string(types.StopReasonEndTurn)
	}
}

// ResponsesStreamError 是 Responses 事件流里的**协议级终止错误**
// (response.failed / error 事件)。与 JSON 解析失败区分开: 后者可以跳过
// 单帧继续读, 前者意味着整轮已经失败, 必须把错误交给调用方。
type ResponsesStreamError struct {
	Type    string
	Code    string
	Message string
}

func (e *ResponsesStreamError) Error() string {
	code := e.Code
	if code == "" {
		code = e.Type
	}
	if code == "" {
		code = "responses_stream_error"
	}
	if contextLengthExceeded(code, e.Message) {
		// Claude Code 的 prompt_too_long 判定只认 "prompt is too long" /
		// "prompt_too_long" 等文本; 原样透出 context_length_exceeded 会让 CLI
		// 把它当成普通上游故障原样重试 (带着同一份超限上下文打到 HTTP 回退)。
		return fmt.Sprintf("prompt is too long: %s (%s)", e.Message, code)
	}
	return fmt.Sprintf("responses 流错误(%s): %s", code, e.Message)
}

// contextLengthExceeded 判断上游错误码/文本是否属于上下文长度超限。
func contextLengthExceeded(code, message string) bool {
	low := strings.ToLower(code + " " + message)
	return strings.Contains(low, "context_length_exceeded") ||
		strings.Contains(low, "maximum context length") ||
		strings.Contains(low, "context length exceeded")
}

// ── 入站流式翻译器 ────────────────────────────────────────────────────────────

// openAIResponsesStreamTranslator 把 Responses API SSE 事件翻译为 Anthropic StreamDelta。
// 持有所需的跨事件状态: 当前文本块、正在流的 function_call (按 item_id 索引)、
// 已发出的块序号。串行块约束: 文本块在其 message item 结束 (output_item.done) 时关闭,
// function_call item 出现时若文本块还开着先强制关闭; 工具块在其 item.done 时关闭。
type openAIResponsesStreamTranslator struct {
	model     string
	started   bool
	finished  bool
	id        string // 上游 response id (response.created/completed 里带的)
	messageID string // message_start 已发出的 id; 发出后不随后续事件变化
	status    string

	nextBlockIndex int

	// 当前文本块 (每个 message item 一个)
	textOpen       bool
	textBlockIndex int
	textItemID     string
	textBuf        strings.Builder

	// 进行中的 function_call 工具块, 按 item_id 索引
	toolItems map[string]*responsesToolState
	toolOrder []string // 关闭顺序
	curToolID string   // 最近一个收到 arguments.delta 的 item

	// 进行中的 reasoning 块, 按 item_id 索引
	reasoningItems map[string]*responsesReasoningState
	reasoningOrder []string

	// assistantItems 按流内顺序记录本轮真正产生的助手 item (message /
	// function_call) 的规范形态。WebSocket 增量模式靠它判断"下一轮客户端
	// 回显的历史里, 哪些 item 是 Console 已经存过的", 从而只发真正的新增部分。
	assistantItems []responsesInputItem

	usage *types.Usage
}

type responsesToolState struct {
	blockIndex int
	id         string
	name       string
	args       strings.Builder
	started    bool
	stopped    bool // 该工具块是否已在其 output_item.done 处关闭 (防 completed 重复 stop)
	// rawItem 是 completed output 兜底收尾时保留的原始 function_call item。
	rawItem responsesInputItem
}

type responsesReasoningState struct {
	blockIndex    int
	started       bool
	stopped       bool
	redacted      bool
	summary       strings.Builder
	encrypted     string
	encryptedSent bool
}

// newOpenAIResponsesStreamTranslator 构造 Responses SSE → Anthropic 事件流的翻译器。
//
// toolItems 必须在这里初始化 —— 工具块的增删都直接写这张表, 零值 map 会 panic。
func newOpenAIResponsesStreamTranslator(model string) *openAIResponsesStreamTranslator {
	return &openAIResponsesStreamTranslator{
		model:          model,
		toolItems:      map[string]*responsesToolState{},
		reasoningItems: map[string]*responsesReasoningState{},
	}
}

// decodeResponsesOutputItem 把原始 output item JSON 解成输出结构。
// 返回 nil 表示不是合法对象 (调用方按"没有 item"处理)。
func decodeResponsesOutputItem(raw json.RawMessage) *responsesOutputItem {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var it responsesOutputItem
	if json.Unmarshal(raw, &it) != nil {
		return nil
	}
	return &it
}

// preserveAssistantRawItem 优先保留上游 output item 的原始 JSON 作为规范上下文
// (AssistantItems / WS 增量会话的 ctxItems), 让全量重放能逐项还原上一链已缓存
// 的前缀 (含 reasoning 的 summary/content/encrypted_content 与 item id/status)。
//
// 兼容约束: 个别上游 (以及测试里的 fake console) 的 message output_item.done 会
// 省略 role 字段, 原样回填会让规范化比较把它当成非 assistant 消息而失配。这里只在
// 缺失时补 role: assistant, 其余字节保持不动。raw 不可用时退回翻译器重建的形态。
func preserveAssistantRawItem(raw json.RawMessage, fallback responsesInputItem) responsesInputItem {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fallback
	}
	var probe struct {
		Type string `json:"type"`
		Role string `json:"role"`
	}
	if json.Unmarshal(trimmed, &probe) != nil {
		return fallback
	}
	if probe.Type == "message" && probe.Role == "" {
		var m map[string]json.RawMessage
		if json.Unmarshal(trimmed, &m) != nil {
			return fallback
		}
		m["role"] = json.RawMessage(`"assistant"`)
		b, err := json.Marshal(m)
		if err != nil {
			return fallback
		}
		return responsesInputItem{Raw: b}
	}
	return responsesInputItem{Raw: append(json.RawMessage(nil), trimmed...)}
}

// translate 处理一个 Responses SSE data 行, 返回 0..N 个 Anthropic 事件。
func (t *openAIResponsesStreamTranslator) translate(data []byte) ([]types.StreamDelta, error) {
	var ev struct {
		Type string `json:"type"`
		// output_item.added / done 时携带 item (保留原始字节, 用于规范上下文回放)
		Item json.RawMessage `json:"item"`
		// output_text.delta / function_call_arguments.delta
		Delta  string `json:"delta"`
		ItemID string `json:"item_id"`
		// response.completed / response.incomplete 时携带完整 response
		Response *struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Usage  *struct {
				InputTokens        int `json:"input_tokens"`
				OutputTokens       int `json:"output_tokens"`
				InputTokensDetails struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"input_tokens_details"`
				OutputTokensDetails struct {
					ReasoningTokens int `json:"reasoning_tokens"`
				} `json:"output_tokens_details"`
			} `json:"usage"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			Output []json.RawMessage `json:"output"`
		} `json:"response"`
		// error 事件 (非 response.failed) 直接在顶层带 code/message。
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, err
	}
	if t.finished {
		return nil, nil
	}
	var out []types.StreamDelta

	if !t.started {
		// response.created 通常先到并携带上游 response id; 先取它再发
		// message_start, 避免 message_start 里写空 id (Claude Code 按
		// assistant message.id 分组做压缩, 空 id 会把所有消息并成一组)。
		if t.id == "" && ev.Type == "response.created" && ev.Response != nil && ev.Response.ID != "" {
			t.id = ev.Response.ID
		}
		if t.messageID == "" {
			t.messageID = t.id
			if t.messageID == "" {
				t.messageID = newStreamMessageID()
			}
		}
		t.started = true
		out = append(out, types.StreamDelta{
			Type: "message_start",
			Message: &types.APIResponse{
				ID: t.messageID, Type: "message", Role: "assistant",
				Model: t.model, Usage: &types.Usage{},
			},
		})
	}

	switch ev.Type {
	case "response.created":
		if ev.Response != nil && ev.Response.ID != "" {
			t.id = ev.Response.ID
		}
		return out, nil
	case "response.output_item.added":
		item := decodeResponsesOutputItem(ev.Item)
		if item == nil {
			return out, nil
		}
		switch item.Type {
		case "reasoning":
			st := t.ensureReasoning(item.ID)
			if item.EncryptedContent != "" {
				st.encrypted = item.EncryptedContent
			}
		case "function_call":
			// 引擎只跟踪一个当前块: 若文本块还开着先关闭
			out = t.closeText(out)
			st := t.toolItems[item.ID]
			if st == nil {
				st = &responsesToolState{id: item.CallID, name: item.Name}
				t.toolItems[item.ID] = st
				t.toolOrder = append(t.toolOrder, item.ID)
			}
			if item.CallID != "" {
				st.id = item.CallID
			}
			if item.Name != "" {
				st.name = item.Name
			}
		}
		return out, nil
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if ev.ItemID == "" && ev.Delta == "" {
			return out, nil
		}
		st := t.ensureReasoning(ev.ItemID)
		if st.stopped {
			return out, nil
		}
		if !st.started {
			out = t.closeText(out)
			st.started = true
			st.blockIndex = t.nextBlockIndex
			t.nextBlockIndex++
			out = append(out, types.StreamDelta{
				Type: "content_block_start", Index: st.blockIndex,
				ContentBlock: &types.ContentBlock{Type: types.ContentBlockThinking},
			})
		}
		if ev.Delta != "" {
			st.summary.WriteString(ev.Delta)
			out = append(out, types.StreamDelta{
				Type: "content_block_delta", Index: st.blockIndex,
				Delta: &types.DeltaContent{Type: "thinking_delta", Thinking: ev.Delta},
			})
		}
		return out, nil
	case "response.content_part.added", "response.output_text.done":
		return out, nil
	case "response.output_text.delta":
		if !t.textOpen {
			t.textOpen = true
			t.textBlockIndex = t.nextBlockIndex
			t.nextBlockIndex++
			t.textBuf.Reset()
			out = append(out, types.StreamDelta{
				Type: "content_block_start", Index: t.textBlockIndex,
				ContentBlock: &types.ContentBlock{Type: types.ContentBlockText},
			})
		}
		if ev.Delta != "" {
			t.textBuf.WriteString(ev.Delta)
			out = append(out, types.StreamDelta{
				Type: "content_block_delta", Index: t.textBlockIndex,
				Delta: &types.DeltaContent{Type: "text_delta", Text: ev.Delta},
			})
		}
		return out, nil
	case "response.function_call_arguments.delta":
		st := t.toolItems[ev.ItemID]
		if st == nil {
			// 防御: 没收到 item.added 就先有 arguments (罕见) —— 现造一个;
			// id/name 用块上实际生效的值回填, 保证后续 assistantItems 与块一致。
			st = &responsesToolState{id: ev.ItemID, name: "tool"}
			t.toolItems[ev.ItemID] = st
			t.toolOrder = append(t.toolOrder, ev.ItemID)
		}
		t.curToolID = ev.ItemID
		if !st.started {
			st.started = true
			st.blockIndex = t.nextBlockIndex
			t.nextBlockIndex++
			id := st.id
			if id == "" {
				id = ev.ItemID
			}
			name := st.name
			if name == "" {
				name = "tool" // 防御: name 未随 item.added 到达
			}
			out = append(out, types.StreamDelta{
				Type: "content_block_start", Index: st.blockIndex,
				ContentBlock: &types.ContentBlock{
					Type: types.ContentBlockToolUse, ID: id, Name: name,
					Input: json.RawMessage("{}"),
				},
			})
		}
		if ev.Delta != "" {
			st.args.WriteString(ev.Delta)
			out = append(out, types.StreamDelta{
				Type: "content_block_delta", Index: st.blockIndex,
				Delta: &types.DeltaContent{Type: "input_json_delta", PartialJSON: ev.Delta},
			})
		}
		return out, nil
	case "response.function_call_arguments.done":
		return out, nil
	case "response.output_item.done":
		item := decodeResponsesOutputItem(ev.Item)
		if item == nil {
			return out, nil
		}
		switch item.Type {
		case "reasoning":
			out = append(out, t.finishReasoning(item.ID, item, ev.Item)...)
		case "message":
			if t.textOpen {
				t.textOpen = false
				out = append(out, types.StreamDelta{Type: "content_block_stop", Index: t.textBlockIndex})
				t.assistantItems = append(t.assistantItems,
					preserveAssistantRawItem(ev.Item, responsesAssistantText(t.textBuf.String())))
			}
		case "function_call":
			if st := t.toolItems[item.ID]; st != nil {
				if !st.started {
					// 无任何 arguments delta 就到 done: 补一个空工具块
					st.started = true
					st.blockIndex = t.nextBlockIndex
					t.nextBlockIndex++
					id := st.id
					if id == "" {
						id = item.ID
					}
					name := st.name
					if name == "" {
						name = item.Name
					}
					if name == "" {
						name = "tool"
					}
					out = append(out, types.StreamDelta{
						Type: "content_block_start", Index: st.blockIndex,
						ContentBlock: &types.ContentBlock{
							Type: types.ContentBlockToolUse, ID: id, Name: name,
							Input: json.RawMessage("{}"),
						},
					})
				}
				out = append(out, types.StreamDelta{Type: "content_block_stop", Index: st.blockIndex})
				st.stopped = true
				args := st.args.String()
				if args == "" {
					args = item.Arguments
				}
				id := st.id
				if id == "" {
					id = item.ID
				}
				name := st.name
				if name == "" {
					name = item.Name
				}
				fallback := responsesFunctionCall(id, name, normalizeJSONArgs(args))
				t.assistantItems = append(t.assistantItems, preserveAssistantRawItem(ev.Item, fallback))
			}
		}
		return out, nil
	case "response.completed", "response.incomplete":
		if ev.Response != nil {
			t.status = ev.Response.Status
			if t.status == "" && ev.Type == "response.incomplete" {
				t.status = "incomplete"
			}
			if ev.Response.ID != "" {
				t.id = ev.Response.ID
			}
			if ev.Response.Usage != nil {
				t.usage = anthropicUsageFromOpenAI(
					ev.Response.Usage.InputTokens,
					ev.Response.Usage.OutputTokens,
					ev.Response.Usage.InputTokensDetails.CachedTokens,
					ev.Response.Usage.OutputTokensDetails.ReasoningTokens,
				)
			}
			// 有些上游只在 response.completed 的 output 里给出完整 reasoning
			// (item.done 省略或只给加密载荷), 这里兜底收尾。
			type completedRef struct {
				item *responsesOutputItem
				raw  json.RawMessage
			}
			byID := make(map[string]completedRef, len(ev.Response.Output))
			var completedRefs []completedRef
			for _, raw := range ev.Response.Output {
				it := decodeResponsesOutputItem(raw)
				if it == nil {
					continue
				}
				completedRefs = append(completedRefs, completedRef{it, raw})
				if it.Type == "reasoning" && it.ID != "" {
					byID[it.ID] = completedRef{it, raw}
				}
			}
			for _, id := range append([]string(nil), t.reasoningOrder...) {
				st := t.reasoningItems[id]
				if st == nil || st.stopped {
					continue
				}
				ref := byID[id]
				out = append(out, t.finishReasoning(id, ref.item, ref.raw)...)
			}
			for _, ref := range completedRefs {
				if ref.item.Type != "reasoning" || ref.item.ID == "" {
					continue
				}
				if st := t.reasoningItems[ref.item.ID]; st == nil {
					out = append(out, t.finishReasoning(ref.item.ID, ref.item, ref.raw)...)
				}
			}
			// 工具块收尾时若能从 completed output 找到同一 item 的原始形态,
			// 优先保留原始 JSON (见 preserveAssistantRawItem)。
			for _, id := range t.toolOrder {
				st := t.toolItems[id]
				if st == nil || st.stopped {
					continue
				}
				for _, ref := range completedRefs {
					if ref.item.Type == "function_call" && ref.item.ID == id {
						st.rawItem = preserveAssistantRawItem(ref.raw, responsesInputItem{})
						break
					}
				}
			}
		}
		// 收尾: 若有未关闭块先关闭 (防御), 再发 message_delta
		out = t.closeText(out)
		for _, id := range t.toolOrder {
			st := t.toolItems[id]
			if st == nil || st.stopped {
				continue
			}
			// 已在其 item.done 处关闭的块不重复 stop; 连 arguments
			// 都没收到就 completed 的已登记工具也要补开空块再关闭。
			if !st.started {
				st.started = true
				st.blockIndex = t.nextBlockIndex
				t.nextBlockIndex++
				idVal := st.id
				if idVal == "" {
					idVal = id
				}
				name := st.name
				if name == "" {
					name = "tool"
				}
				out = append(out, types.StreamDelta{
					Type: "content_block_start", Index: st.blockIndex,
					ContentBlock: &types.ContentBlock{
						Type: types.ContentBlockToolUse, ID: idVal, Name: name,
						Input: json.RawMessage("{}"),
					},
				})
			}
			out = append(out, types.StreamDelta{Type: "content_block_stop", Index: st.blockIndex})
			st.stopped = true
			idVal := st.id
			if idVal == "" {
				idVal = id
			}
			name := st.name
			if name == "" {
				name = "tool"
			}
			fallback := responsesFunctionCall(idVal, name, normalizeJSONArgs(st.args.String()))
			if len(st.rawItem.Raw) > 0 {
				fallback = st.rawItem
			}
			t.assistantItems = append(t.assistantItems, fallback)
		}
		// 与 parseOpenAIResponsesResponse 同理: 出现过工具块就报 tool_use,
		// 否则引擎会把工具调用当最终回复。
		stopReason := responsesStatusToStop(t.status)
		for _, id := range t.toolOrder {
			if st := t.toolItems[id]; st != nil && st.started {
				stopReason = string(types.StopReasonToolUse)
				break
			}
		}
		out = append(out, types.StreamDelta{
			Type:  "message_delta",
			Delta: &types.DeltaContent{StopReason: stopReason},
			Usage: t.usage,
		})
		t.finished = true
		return out, nil
	case "response.failed":
		rse := &ResponsesStreamError{Type: "response.failed", Message: "upstream response failed"}
		if ev.Response != nil {
			if ev.Response.Status != "" {
				rse.Type = ev.Response.Status
			}
			if ev.Response.Error != nil {
				rse.Code = ev.Response.Error.Code
				if ev.Response.Error.Message != "" {
					rse.Message = ev.Response.Error.Message
				}
			}
		}
		return out, rse
	case "error":
		rse := &ResponsesStreamError{Type: "error", Code: ev.Code, Message: ev.Message}
		if rse.Message == "" {
			rse.Message = "upstream error event"
		}
		return out, rse
	}
	// ping / response.in_progress / 其它 → 忽略
	return out, nil
}

// closeText 关闭当前打开的文本块并把已累计文本记入 assistantItems
// (被 function_call / reasoning 打断或 completed 兜底收尾时使用)。
func (t *openAIResponsesStreamTranslator) closeText(out []types.StreamDelta) []types.StreamDelta {
	if !t.textOpen {
		return out
	}
	t.textOpen = false
	out = append(out, types.StreamDelta{Type: "content_block_stop", Index: t.textBlockIndex})
	t.assistantItems = append(t.assistantItems, responsesAssistantText(t.textBuf.String()))
	return out
}

func (t *openAIResponsesStreamTranslator) ensureReasoning(id string) *responsesReasoningState {
	id = strings.TrimSpace(id)
	if id == "" {
		id = fmt.Sprintf("__reasoning_%d", len(t.reasoningOrder))
	}
	if st := t.reasoningItems[id]; st != nil {
		return st
	}
	st := &responsesReasoningState{}
	t.reasoningItems[id] = st
	t.reasoningOrder = append(t.reasoningOrder, id)
	return st
}

func (t *openAIResponsesStreamTranslator) startReasoning(st *responsesReasoningState, out []types.StreamDelta) []types.StreamDelta {
	if st.started {
		return out
	}
	out = t.closeText(out)
	st.started = true
	st.blockIndex = t.nextBlockIndex
	t.nextBlockIndex++
	return append(out, types.StreamDelta{
		Type: "content_block_start", Index: st.blockIndex,
		ContentBlock: &types.ContentBlock{Type: types.ContentBlockThinking},
	})
}

// finishReasoning 在 output_item.done / completed 时收尾一个 reasoning item:
// 流式 summary 落成 thinking 块, 加密载荷落成 signature; 没有 summary 时按
// redacted_thinking 整块保留密文。同时记入 assistantItems 供增量前缀比对。
func (t *openAIResponsesStreamTranslator) finishReasoning(id string, item *responsesOutputItem, raw json.RawMessage) []types.StreamDelta {
	st := t.reasoningItems[id]
	if st == nil {
		st = t.ensureReasoning(id)
	}
	if st.stopped {
		return nil
	}
	var out []types.StreamDelta
	if item != nil {
		if item.EncryptedContent != "" {
			st.encrypted = item.EncryptedContent
		}
		if st.summary.Len() == 0 {
			if txt := item.reasoningText(); txt != "" {
				if !st.started {
					out = t.startReasoning(st, out)
				}
				st.summary.WriteString(txt)
				out = append(out, types.StreamDelta{
					Type: "content_block_delta", Index: st.blockIndex,
					Delta: &types.DeltaContent{Type: "thinking_delta", Thinking: txt},
				})
			}
		}
	}
	summary := st.summary.String()
	if !st.started {
		if summary == "" && st.encrypted == "" {
			st.stopped = true
			return out
		}
		if summary == "" {
			// 只有加密载荷: Anthropic 侧用 redacted_thinking 承载。
			st.started = true
			st.redacted = true
			st.blockIndex = t.nextBlockIndex
			t.nextBlockIndex++
			out = append(out,
				types.StreamDelta{
					Type: "content_block_start", Index: st.blockIndex,
					ContentBlock: &types.ContentBlock{Type: types.ContentBlockRedactedThinking, Data: st.encrypted},
				},
				types.StreamDelta{Type: "content_block_stop", Index: st.blockIndex},
			)
			st.stopped = true
			fallback := responsesReasoningItem("", st.encrypted)
			t.assistantItems = append(t.assistantItems, preserveAssistantRawItem(raw, fallback))
			return out
		}
		out = t.startReasoning(st, out)
		out = append(out, types.StreamDelta{
			Type: "content_block_delta", Index: st.blockIndex,
			Delta: &types.DeltaContent{Type: "thinking_delta", Thinking: summary},
		})
	}
	if !st.redacted && st.encrypted != "" && !st.encryptedSent {
		st.encryptedSent = true
		out = append(out, types.StreamDelta{
			Type: "content_block_delta", Index: st.blockIndex,
			Delta: &types.DeltaContent{Type: "signature_delta", Signature: st.encrypted},
		})
	}
	if st.started && !st.redacted {
		out = append(out, types.StreamDelta{Type: "content_block_stop", Index: st.blockIndex})
	}
	st.stopped = true
	fallback := responsesReasoningItem(summary, st.encrypted)
	t.assistantItems = append(t.assistantItems, preserveAssistantRawItem(raw, fallback))
	return out
}

// AssistantItems 返回本轮流里真正产生的助手 item 的规范形态 (message /
// function_call / reasoning, 按输出顺序)。增量会话据此判断下一轮客户端回显的历史里
// 哪些 item 已经存在于 Console 的会话上下文中。
//
// 只在正常收尾 (completed / incomplete) 后调用; 失败轮的半截 item 不可用于
// 会话状态, 调用方应丢弃整条连接。
func (t *openAIResponsesStreamTranslator) AssistantItems() []responsesInputItem {
	return t.assistantItems
}

// ResponseID 返回本轮 response id (response.created/completed 里带的 id)。
func (t *openAIResponsesStreamTranslator) ResponseID() string { return t.id }

// UpstreamStatus 返回本轮 response.completed/incomplete 的上游收尾状态。
func (t *openAIResponsesStreamTranslator) UpstreamStatus() string { return t.status }
