package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

// TestAnthropicToResponses 出站翻译: tool_use → function_call, tool_result →
// function_call_output, tool_choice any → required, 文本按 role 归位。
func TestAnthropicToResponses(t *testing.T) {
	req := types.APIRequest{
		Model:     "muse-spark-1.2-contributor",
		MaxTokens: 1024,
		Stream:    true,
		System:    "你是助手",
		Messages: []types.APIMessage{
			// assistant: 文本 + tool_use
			{Role: "assistant", Content: json.RawMessage(`[{"type":"text","text":"hi"},{"type":"tool_use","id":"toolu_1","name":"calc","input":{"a":2,"b":2}}]`)},
			// user: tool_result + 追问
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"4"},{"type":"text","text":"and now?"}]`)},
		},
		Tools: []types.APITool{
			{Name: "calc", Description: "add two numbers", InputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"number"}}}`)},
		},
		ToolChoice: &types.APIToolChoice{Type: "any"},
	}
	rreq, err := anthropicToResponses(req, true)
	if err != nil {
		t.Fatalf("anthropicToResponses: %v", err)
	}
	if rreq.Model != "muse-spark-1.2-contributor" {
		t.Fatalf("model wrong: %s", rreq.Model)
	}
	if rreq.Instructions != "" {
		t.Fatalf("system 应作为 input 首条 developer 消息, 顶层 instructions 应为空, got %q", rreq.Instructions)
	}
	// 期望 input items: developer(system) → assistant-text(message) → assistant-function_call → user-function_call_output → user-text
	if len(rreq.Input) != 5 {
		t.Fatalf("want 5 input items, got %d: %s", len(rreq.Input), rawItems(t, rreq))
	}
	dev := string(rreq.Input[0].Raw)
	if !strings.Contains(dev, `"role":"developer"`) || !strings.Contains(dev, `"content":"你是助手"`) {
		t.Fatalf("item0 应是 developer 系统消息 (content 字符串): %s", dev)
	}
	if !strings.Contains(string(rreq.Input[2].Raw), `"function_call"`) || !strings.Contains(string(rreq.Input[2].Raw), `"toolu_1"`) || !strings.Contains(string(rreq.Input[2].Raw), `"calc"`) {
		t.Fatalf("assistant tool_use→function_call wrong: %s", rreq.Input[2].Raw)
	}
	if !strings.Contains(string(rreq.Input[3].Raw), `"function_call_output"`) || !strings.Contains(string(rreq.Input[3].Raw), `"toolu_1"`) || !strings.Contains(string(rreq.Input[3].Raw), `"4"`) {
		t.Fatalf("tool_result→function_call_output wrong: %s", rreq.Input[3].Raw)
	}
	if rreq.ToolChoice != "auto" {
		t.Fatalf("tool_choice any -> auto (上游仅支持 auto), got %v", rreq.ToolChoice)
	}
	if len(rreq.Tools) != 1 || rreq.Tools[0].Name != "calc" || rreq.Tools[0].Type != "function" {
		t.Fatalf("tools wrong: %+v", rreq.Tools)
	}
	if !rreq.Stream {
		t.Fatalf("stream not propagated")
	}
	// 序列化后确认 wire 形态无嵌套 function 对象
	b, _ := json.Marshal(rreq)
	if strings.Contains(string(b), `{"type":"function","function":`) {
		t.Fatalf("tool 用了 chat/completions 的嵌套形态: %s", b)
	}
}

// TestAnthropicToResponsesToolChoiceNone none 语义: 上游不支持 "none", 用不传
// tools 实现禁用工具 (直接发 none 上游会 400)。
func TestAnthropicToResponsesToolChoiceNone(t *testing.T) {
	req := types.APIRequest{
		Model: "muse-spark-1.2-contributor",
		Messages: []types.APIMessage{
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
		},
		Tools: []types.APITool{
			{Name: "calc", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
		ToolChoice: &types.APIToolChoice{Type: "none"},
	}
	rreq, err := anthropicToResponses(req, false)
	if err != nil {
		t.Fatalf("anthropicToResponses: %v", err)
	}
	if len(rreq.Tools) != 0 {
		t.Fatalf("tool_choice none 应清空 tools, got %+v", rreq.Tools)
	}
	b, _ := json.Marshal(rreq)
	if strings.Contains(string(b), `"tools"`) {
		t.Fatalf("none 语义不应发送 tools 字段: %s", b)
	}
}

// TestResponsesPromptCacheKey 锁定缓存分片键的稳定性、64 字符上限与缺省行为。
func TestResponsesPromptCacheKey(t *testing.T) {
	req := types.APIRequest{Model: "m", Messages: []types.APIMessage{textMsg("user", "hello")}}
	if got := responsesPromptCacheKey("sess-123", req); got != "sess-123" {
		t.Fatalf("短会话 ID 应原样作为 prompt_cache_key, got %q", got)
	}
	long := strings.Repeat("会", 80)
	got := responsesPromptCacheKey(long, req)
	if n := len([]rune(got)); n > 64 {
		t.Fatalf("prompt_cache_key 超过 64 字符: %d", n)
	}
	if again := responsesPromptCacheKey(long, req); again != got {
		t.Fatalf("同一会话的 prompt_cache_key 应稳定: %q vs %q", got, again)
	}
	fp1 := responsesPromptCacheKey("", req)
	if fp1 == "" || fp1 != responsesPromptCacheKey("", req) {
		t.Fatalf("无会话 ID 时应按对话指纹派生稳定键, got %q", fp1)
	}
	other := types.APIRequest{Model: "m", Messages: []types.APIMessage{textMsg("user", "other")}}
	if responsesPromptCacheKey("", other) == fp1 {
		t.Fatalf("不同对话不应共享指纹键")
	}
}

func rawItems(t *testing.T, rreq *responsesRequest) string {
	t.Helper()
	var parts []string
	for _, it := range rreq.Input {
		parts = append(parts, string(it.Raw))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// TestParseOpenAIResponsesResponse 非流式解析: message + function_call + usage。
func TestParseOpenAIResponsesResponse(t *testing.T) {
	raw := `{
		"id":"resp_abc",
		"object":"response",
		"model":"muse-spark-1.2-contributor",
		"status":"completed",
		"output":[
			{"type":"reasoning","id":"rs_1"},
			{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"答案是 4。"}]},
			{"type":"function_call","id":"fc_1","call_id":"call_9","name":"search","arguments":"{\"q\":\"tokyo\"}"}
		],
		"usage":{"input_tokens":1200,"output_tokens":80,"input_tokens_details":{"cached_tokens":900}}
	}`
	resp, err := parseOpenAIResponsesResponse("muse-spark-1.2-contributor", []byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// output 含 function_call → 必须报 tool_use (引擎据此执行工具)
	if resp.StopReason != string(types.StopReasonToolUse) {
		t.Fatalf("stop_reason want tool_use, got %q", resp.StopReason)
	}
	// reasoning 块丢弃; 期望 文本 + tool_use
	if len(resp.Content) != 2 {
		t.Fatalf("want 2 blocks (text+tool_use), got %d: %+v", len(resp.Content), resp.Content)
	}
	if resp.Content[0].Type != types.ContentBlockText || resp.Content[0].Text != "答案是 4。" {
		t.Fatalf("text block wrong: %+v", resp.Content[0])
	}
	if resp.Content[1].Type != types.ContentBlockToolUse {
		t.Fatalf("block1 want tool_use, got %+v", resp.Content[1])
	}
	if resp.Content[1].ID != "call_9" || resp.Content[1].Name != "search" {
		t.Fatalf("tool_use id/name wrong: %+v", resp.Content[1])
	}
	if string(resp.Content[1].Input) != `{"q":"tokyo"}` {
		t.Fatalf("tool_use input wrong: %s", resp.Content[1].Input)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 300 || resp.Usage.OutputTokens != 80 || resp.Usage.CacheReadInputTokens != 900 {
		t.Fatalf("usage wrong: %+v", resp.Usage)
	}
}

// TestResponsesStreamTranslator 流式翻译: 完整事件序列 → Anthropic 事件序列
// (文本块打开/关闭, tool 块打开/关闭, message_delta 收尾)。
func TestResponsesStreamTranslator(t *testing.T) {
	tr := newOpenAIResponsesStreamTranslator("muse-spark-1.2-contributor")
	events := []string{
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.in_progress","response":{"id":"resp_1"}}`,
		`{"type":"response.output_item.added","item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`,
		`{"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content":[{"type":"output_text","text":""}]}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"你好"}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"世界"}`,
		`{"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"你好世界"}`,
		`{"type":"response.content_part.done","item_id":"msg_1","output_index":0,"content":[{"type":"output_text","text":"你好世界"}]}`,
		`{"type":"response.output_item.done","item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"你好世界"}]}}`,
		// 工具调用
		`{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","name":"search","call_id":"call_9"}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"q\":\"tok"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"yo\"}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":1,"arguments":"{\"q\":\"tokyo\"}"}`,
		`{"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","name":"search","call_id":"call_9","arguments":"{\"q\":\"tokyo\"}"}}`,
		// 完成
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":100,"output_tokens":10,"input_tokens_details":{"cached_tokens":50}}}}`,
		`{"type":"ping","timestamp":0}`,
	}
	var seq []string
	var startID string
	for _, ev := range events {
		deltas, err := tr.translate([]byte(ev))
		if err != nil {
			t.Fatalf("translate %q: %v", ev, err)
		}
		for _, d := range deltas {
			seq = append(seq, d.Type)
			if d.Type == "message_start" && d.Message != nil {
				startID = d.Message.ID
			}
		}
	}
	// 期望序列 (严格串行: 文本块在 tool 块之前关闭)
	want := []string{
		"message_start",
		"content_block_start", // 文本
		"content_block_delta",
		"content_block_delta",
		"content_block_stop",  // 文本关闭 (function_call item 出现前)
		"content_block_start", // 工具
		"content_block_delta",
		"content_block_delta",
		"content_block_stop", // 工具关闭
		"message_delta",
	}
	if len(seq) != len(want) {
		t.Fatalf("事件数 %d != %d\nseq=%v", len(seq), len(want), seq)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("seq[%d]=%q want %q (全序=%v)", i, seq[i], want[i], seq)
		}
	}
	// 校验 message_delta 携带 usage + stop_reason
	if startID != "resp_1" {
		t.Fatalf("message_start id should use response.created id before emitting, got %q", startID)
	}
	if tr.usage == nil || tr.usage.InputTokens != 50 || tr.usage.CacheReadInputTokens != 50 {
		t.Fatalf("usage not captured (input_tokens must exclude cached_tokens): %+v", tr.usage)
	}
	if tr.status != "completed" {
		t.Fatalf("status not captured: %q", tr.status)
	}
	// 翻译完成后 ping 被忽略
	deltas, err := tr.translate([]byte(`{"type":"ping"}`))
	if err != nil || len(deltas) != 0 {
		t.Fatalf("post-complete ping should be dropped, got %v err=%v", deltas, err)
	}
}

// TestAnthropicToResponsesCarriesImage 图片块必须落成 input_image item, 且
// "先文后图"的块序在 input 数组里保持 —— input 按时间序解释, 折成同一条消息
// 会让模型先看到图后看到字, 与 Anthropic 侧不一致。
func TestAnthropicToResponsesCarriesImage(t *testing.T) {
	req := types.APIRequest{
		Model: "grok-4.6",
		Messages: []types.APIMessage{
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"先看字"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aVBORw0KGgo="}},{"type":"text","text":"再看图后的话"}]`)},
		},
	}
	rreq, err := anthropicToResponses(req, false)
	if err != nil {
		t.Fatalf("anthropicToResponses: %v", err)
	}
	// 期望 3 个 item: user-text("先看字") → user-input_image → user-text("再看图后的话")
	if len(rreq.Input) != 3 {
		t.Fatalf("want 3 input items, got %d: %s", len(rreq.Input), rawItems(t, rreq))
	}
	if !strings.Contains(string(rreq.Input[0].Raw), `"input_text"`) || !strings.Contains(string(rreq.Input[0].Raw), "先看字") {
		t.Fatalf("item0 应是先文: %s", rreq.Input[0].Raw)
	}
	if !strings.Contains(string(rreq.Input[1].Raw), `"input_image"`) || !strings.Contains(string(rreq.Input[1].Raw), "data:image/png;base64,aVBORw0KGgo=") {
		t.Fatalf("item1 应是 data URL 图片: %s", rreq.Input[1].Raw)
	}
	if !strings.Contains(string(rreq.Input[2].Raw), "再看图后的话") {
		t.Fatalf("item2 应是图后的文: %s", rreq.Input[2].Raw)
	}
}

// TestAnthropicToResponsesRejectsDocument user 消息带 document (PDF) 块必须响错误,
// 不能静默丢弃 —— 静默丢 = 用户以为模型读了文件, 那是数据质量事故。
func TestAnthropicToResponsesRejectsDocument(t *testing.T) {
	req := types.APIRequest{
		Model: "grok-4.6",
		Messages: []types.APIMessage{
			{Role: "user", Content: json.RawMessage(`[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"QUJD"}},{"type":"text","text":"读这个 PDF"}]`)},
		},
	}
	_, err := anthropicToResponses(req, false)
	if err == nil {
		t.Fatal("document 块必须被拒, 不能静默丢弃")
	}
	if !strings.Contains(err.Error(), "document") {
		t.Fatalf("错误应点名块类型: %v", err)
	}
}

// TestAnthropicToResponsesPreservesReasoning 历史里的 thinking/redacted_thinking
// 必须作为 reasoning 输入项回传给上游: 丢弃它们会破坏推理模型的缓存前缀和
// 多轮 reasoning 连续性。
func TestAnthropicToResponsesPreservesReasoning(t *testing.T) {
	req := types.APIRequest{
		Model: "grok-4.6",
		Messages: []types.APIMessage{
			{Role: "assistant", Content: json.RawMessage(`[{"type":"redacted_thinking","data":"AAAA"},{"type":"thinking","thinking":"先算一下","signature":"SIG"},{"type":"text","text":"ok"}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"继续"}]`)},
		},
	}
	rreq, err := anthropicToResponses(req, false)
	if err != nil {
		t.Fatalf("reasoning 翻译不该报错: %v", err)
	}
	if len(rreq.Input) != 4 {
		t.Fatalf("want reasoning(redacted) + reasoning(thinking) + assistant-text + user-text 四个 item, got %d: %s", len(rreq.Input), rawItems(t, rreq))
	}
	first := string(rreq.Input[0].Raw)
	if !strings.Contains(first, `"type":"reasoning"`) || !strings.Contains(first, `"encrypted_content":"AAAA"`) {
		t.Fatalf("redacted_thinking 应变成带 encrypted_content 的 reasoning item: %s", first)
	}
	second := string(rreq.Input[1].Raw)
	if !strings.Contains(second, `"type":"reasoning"`) || !strings.Contains(second, `"text":"先算一下"`) || !strings.Contains(second, `"encrypted_content":"SIG"`) {
		t.Fatalf("thinking 应变成带 summary 与 signature 的 reasoning item: %s", second)
	}
	if !strings.Contains(string(rreq.Input[2].Raw), `"text":"ok"`) {
		t.Fatalf("assistant 文本应保留: %s", rreq.Input[2].Raw)
	}
}

// TestAnthropicToResponsesRequestOptions 请求级字段 (thinking/output_config/
// context_management/metadata/service_tier/cache_control ttl) 不应在翻译层丢失。
func TestAnthropicToResponsesRequestOptions(t *testing.T) {
	req := types.APIRequest{
		Model:             "opencode:deepseek-v4.1-flash-ws",
		Thinking:          json.RawMessage(`{"type":"enabled","budget_tokens":4096}`),
		ContextManagement: json.RawMessage(`[{"type":"compaction","compact_threshold":800000}]`),
		Metadata:          json.RawMessage(`{"user_id":"u-1","num":1}`),
		ServiceTier:       "auto",
		CacheControl:      &types.CacheControl{Type: "ephemeral", TTL: "24h"},
		Messages: []types.APIMessage{
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]`)},
		},
	}
	rreq, err := anthropicToResponses(req, false)
	if err != nil {
		t.Fatalf("anthropicToResponses: %v", err)
	}
	if rreq.Reasoning == nil || rreq.Reasoning.Effort != "high" || rreq.Reasoning.Summary != "auto" {
		t.Fatalf("budget_tokens=4096 应对 deepseek 归一化为 high+summary auto, got %+v", rreq.Reasoning)
	}
	if string(rreq.ContextManagement) != `[{"type":"compaction","compact_threshold":800000}]` {
		t.Fatalf("context_management 数组应透传, got %s", rreq.ContextManagement)
	}
	if rreq.Metadata["user_id"] != "u-1" || rreq.Metadata["num"] != "" {
		t.Fatalf("metadata 只保留字符串值, got %+v", rreq.Metadata)
	}
	if rreq.ServiceTier != "auto" {
		t.Fatalf("service_tier 应透传, got %q", rreq.ServiceTier)
	}
	if rreq.PromptCacheRetention != "24h" {
		t.Fatalf("cache ttl 24h 应映射 prompt_cache_retention, got %+v", rreq)
	}
}

// TestResponsesStreamMessageIDFallbackUnique 锁定空消息 id 修复: 没有 response.created
// 时 message_start 也必须带非空且彼此唯一的 id，否则 Claude Code 会把整段会话的
// assistant 消息归成同一组，reactive compact 报 too_few_groups。
func TestResponsesStreamMessageIDFallbackUnique(t *testing.T) {
	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		tr := newOpenAIResponsesStreamTranslator("m")
		ds, err := tr.translate([]byte(`{"type":"response.output_text.delta","item_id":"msg_1","delta":"hi"}`))
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		if len(ds) == 0 || ds[0].Type != "message_start" || ds[0].Message == nil {
			t.Fatalf("want message_start first, got %+v", ds)
		}
		id := ds[0].Message.ID
		if id == "" {
			t.Fatalf("message_start id must not be empty")
		}
		if ids[id] {
			t.Fatalf("message_start ids must be unique across responses, got duplicate %q", id)
		}
		ids[id] = true
	}
}

// TestResponsesContextLengthErrorIsPromptTooLong 上游 context_length_exceeded 需要
// 归一成 Claude Code 能识别的 "prompt is too long"，否则 CLI 只会原样重试。
func TestResponsesContextLengthErrorIsPromptTooLong(t *testing.T) {
	rse := &ResponsesStreamError{Code: "context_length_exceeded", Message: "Your request resulted in more tokens than this model's maximum context length allows."}
	if !strings.Contains(rse.Error(), "prompt is too long") {
		t.Fatalf("stream error should mention prompt is too long: %s", rse.Error())
	}
	raw := `{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`
	if _, err := parseOpenAIResponsesResponse("m", []byte(raw)); err == nil || !strings.Contains(err.Error(), "prompt is too long") {
		t.Fatalf("parse error should mention prompt is too long, got %v", err)
	}
}

// TestResponsesStreamTranslatorReasoning reasoning 事件应翻译为 Anthropic
// thinking/signature 块, 并记入 AssistantItems 供下一轮增量前缀比对。
func TestResponsesStreamTranslatorReasoning(t *testing.T) {
	tr := newOpenAIResponsesStreamTranslator("opencode:deepseek-v4.1-flash-ws")
	events := []string{
		`{"type":"response.created","response":{"id":"resp_r1","status":"in_progress"}}`,
		`{"type":"response.output_item.added","item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"delta":"先想"}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"delta":"一步"}`,
		`{"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"先想一步"}],"encrypted_content":"ENC"}}`,
		`{"type":"response.output_item.added","item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"delta":"答案"}`,
		`{"type":"response.output_item.done","item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"答案"}]}}`,
		`{"type":"response.completed","response":{"id":"resp_r1","status":"completed","usage":{"input_tokens":10,"output_tokens":5}}}`,
	}
	var typesSeq []string
	var thinkText, signature string
	for _, ev := range events {
		ds, err := tr.translate([]byte(ev))
		if err != nil {
			t.Fatalf("translate %s: %v", ev, err)
		}
		for _, d := range ds {
			typesSeq = append(typesSeq, d.Type)
			if d.Delta != nil {
				thinkText += d.Delta.Thinking
				signature += d.Delta.Signature
			}
		}
	}
	want := []string{
		"message_start",
		"content_block_start", // thinking
		"content_block_delta",
		"content_block_delta",
		"content_block_delta", // signature
		"content_block_stop",
		"content_block_start", // text
		"content_block_delta",
		"content_block_stop",
		"message_delta",
	}
	if strings.Join(typesSeq, ",") != strings.Join(want, ",") {
		t.Fatalf("seq=%v\nwant=%v", typesSeq, want)
	}
	if thinkText != "先想一步" || signature != "ENC" {
		t.Fatalf("thinking=%q signature=%q", thinkText, signature)
	}
	items := tr.AssistantItems()
	if len(items) != 2 {
		t.Fatalf("AssistantItems 应含 reasoning+message, got %d", len(items))
	}
	raw := string(items[0].Raw)
	if !strings.Contains(raw, `"type":"reasoning"`) || !strings.Contains(raw, `"text":"先想一步"`) || !strings.Contains(raw, `"encrypted_content":"ENC"`) {
		t.Fatalf("reasoning assistant item wrong: %s", raw)
	}
	if !strings.Contains(string(items[1].Raw), `"text":"答案"`) {
		t.Fatalf("message assistant item wrong: %s", items[1].Raw)
	}
}

// TestResponsesStreamTranslatorRedactedReasoning 只有密文的 reasoning 应输出
// redacted_thinking 块并保留为 reasoning input item。
func TestResponsesStreamTranslatorRedactedReasoning(t *testing.T) {
	tr := newOpenAIResponsesStreamTranslator("m")
	var seq []string
	var redacted string
	for _, ev := range []string{
		`{"type":"response.created","response":{"id":"resp_1"}}`,
		`{"type":"response.output_item.done","item":{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"SECRET"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`,
	} {
		ds, err := tr.translate([]byte(ev))
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		for _, d := range ds {
			seq = append(seq, d.Type)
			if d.Type == "content_block_start" && d.ContentBlock != nil && d.ContentBlock.Type == types.ContentBlockRedactedThinking {
				redacted = d.ContentBlock.Data
			}
		}
	}
	if redacted != "SECRET" {
		t.Fatalf("redacted data=%q seq=%v", redacted, seq)
	}
	if len(tr.AssistantItems()) != 1 || !strings.Contains(string(tr.AssistantItems()[0].Raw), `"encrypted_content":"SECRET"`) {
		t.Fatalf("assistant items=%v", tr.AssistantItems())
	}
}

// TestAnthropicToResponsesToolResultImagesMultimodal: tool_result 里的图片必须
// 翻译成 function_call_output.output 的多模态数组 (input_image), 绝不能把
// base64 当 JSON 文本塞进 output 字符串 (否则单条消息即可耗尽上下文)。
func TestAnthropicToResponsesToolResultImagesMultimodal(t *testing.T) {
	req := types.APIRequest{
		Model:     "m",
		MaxTokens: 128,
		Messages: []types.APIMessage{
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"toolu_1","name":"screenshot","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"截图如下"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]}]`)},
		},
	}
	rreq, err := anthropicToResponses(req, false)
	if err != nil {
		t.Fatalf("anthropicToResponses: %v", err)
	}
	var outItem string
	for _, it := range rreq.Input {
		if strings.Contains(string(it.Raw), `"function_call_output"`) {
			outItem = string(it.Raw)
		}
	}
	if outItem == "" {
		t.Fatalf("missing function_call_output: %s", rawItems(t, rreq))
	}
	var parsed struct {
		Type   string          `json:"type"`
		CallID string          `json:"call_id"`
		Output json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal([]byte(outItem), &parsed); err != nil {
		t.Fatalf("unmarshal output item: %v", err)
	}
	if parsed.CallID != "toolu_1" {
		t.Fatalf("call_id wrong: %s", outItem)
	}
	var blocks []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL string `json:"image_url"`
	}
	if err := json.Unmarshal(parsed.Output, &blocks); err != nil {
		t.Fatalf("output should be multimodal array, got %s: %v", parsed.Output, err)
	}
	if len(blocks) != 2 {
		t.Fatalf("want 2 output blocks, got %d: %s", len(blocks), parsed.Output)
	}
	if blocks[0].Type != "input_text" || blocks[0].Text != "截图如下" {
		t.Fatalf("block0 wrong: %+v", blocks[0])
	}
	if blocks[1].Type != "input_image" || blocks[1].ImageURL != "data:image/png;base64,QUJD" {
		t.Fatalf("block1 wrong: %+v", blocks[1])
	}
	if strings.Contains(outItem, `\"type\":\"image\"`) || strings.Contains(outItem, `\"source\"`) {
		t.Fatalf("image block should not be JSON-stringified into text: %s", outItem)
	}
}
