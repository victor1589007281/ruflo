package api

// 实测 opencode Go Console 的 Responses WebSocket 增量会话:
// 同连接续上下文 (含工具结果), 以及增量行省下的上传量。
//
// 运行:
//   WS_TEST_BASE_URL=https://opencode.ai/inference/go/openai/v1 \
//   WS_TEST_API_KEY=sk-... WS_TEST_MODEL=deepseek-v4.1-flash \
//   go test ./pkg/api/ -run TestLiveResponsesWS -v
//
// 未设置环境变量时自动跳过 (不读配置文件, 避免把凭据带进测试进程的日志)。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestLiveResponsesWS(t *testing.T) {
	base := os.Getenv("WS_TEST_BASE_URL")
	key := os.Getenv("WS_TEST_API_KEY")
	model := os.Getenv("WS_TEST_MODEL")
	if base == "" || key == "" || model == "" {
		t.Skip("set WS_TEST_BASE_URL / WS_TEST_API_KEY / WS_TEST_MODEL")
	}

	pool := NewResponsesWSPool()
	cfg := ResponsesWSConfig{
		BaseURL:   base,
		APIKey:    key,
		SessionID: fmt.Sprintf("ws-live-%d", time.Now().UnixNano()),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	run := func(req types.APIRequest) (ResponsesWSTurnResult, string) {
		t.Helper()
		var b strings.Builder
		res, err := StreamResponsesWS(ctx, pool, cfg, req, func(d types.StreamDelta) error {
			if d.Delta != nil {
				b.WriteString(d.Delta.Text)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("StreamResponsesWS: %v", err)
		}
		return res, b.String()
	}

	const instructions = "You are a probe. Follow the user's instruction exactly and keep the answer short."
	req := func(msgs ...types.APIMessage) types.APIRequest {
		return types.APIRequest{Model: model, Messages: msgs, System: instructions, MaxTokens: 256, Stream: true}
	}

	q1 := "Remember the word BANANA. Reply with exactly: OK"
	q2 := "What word did I ask you to remember? Reply with just the word."

	r1, text1 := run(req(textMsg("user", q1)))
	t.Logf("turn1 delta=%v text=%q", r1.Delta, text1)
	if r1.Delta {
		t.Fatalf("首轮不应是增量")
	}

	r2, text2 := run(req(
		textMsg("user", q1),
		textMsg("assistant", text1),
		textMsg("user", q2),
	))
	t.Logf("turn2 delta=%v sent=%d/%d text=%q", r2.Delta, r2.SentItems, r2.TotalItems, text2)
	if !r2.Delta || r2.SentItems != 1 {
		t.Fatalf("第二轮应只发 1 条增量, res=%+v", r2)
	}
	if !strings.Contains(strings.ToLower(text2), "banana") {
		t.Fatalf("第二轮没记住上一轮: %q", text2)
	}

	// ── 工具链: 同连接上只发 function_call_output ──
	tools := []types.APITool{{
		Name:        "lookup",
		Description: "Look up the value of a word.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"word":{"type":"string"}},"required":["word"]}`),
	}}
	toolCfg := cfg
	toolCfg.SessionID = cfg.SessionID + "-tool"

	toolRun := func(r types.APIRequest) (ResponsesWSTurnResult, string) {
		t.Helper()
		var b strings.Builder
		res, err := StreamResponsesWS(ctx, pool, toolCfg, r, func(d types.StreamDelta) error {
			if d.Delta != nil {
				b.WriteString(d.Delta.Text)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("tool StreamResponsesWS: %v", err)
		}
		return res, b.String()
	}

	t1 := types.APIRequest{Model: model, System: instructions, MaxTokens: 1024, Stream: true, Tools: tools,
		Messages: []types.APIMessage{textMsg("user", "Call the lookup tool with word BANANA. Do not answer in text.")}}
	rt1, _ := toolRun(t1)
	if len(rt1.Assistant) == 0 {
		t.Fatalf("工具轮没有助手 item")
	}
	var callID, callName string
	for _, it := range rt1.Assistant {
		var fc struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
			Name   string `json:"name"`
		}
		if json.Unmarshal(it.Raw, &fc) == nil && fc.Type == "function_call" {
			callID, callName = fc.CallID, fc.Name
		}
	}
	if callID == "" {
		t.Fatalf("工具轮没有 function_call: %v", rt1.Assistant)
	}
	t.Logf("tool call id=%s name=%s", callID, callName)

	t2 := types.APIRequest{Model: model, System: instructions, MaxTokens: 1024, Stream: true, Tools: tools,
		Messages: []types.APIMessage{
			textMsg("user", "Call the lookup tool with word BANANA. Do not answer in text."),
			{Role: "assistant", Content: json.RawMessage(fmt.Sprintf(
				`[{"type":"tool_use","id":%q,"name":%q,"input":{"word":"BANANA"}}]`, callID, callName))},
			{Role: "user", Content: json.RawMessage(fmt.Sprintf(
				`[{"type":"tool_result","tool_use_id":%q,"content":"BANANA"}]`, callID))},
		}}
	// 只发工具结果的增量轮: 实测 (探针 tool1.log) 模型常会再调用一次工具,
	// 所以这里不断言正文 —— 真正证明上下文存在的是下一轮只带一条用户消息时
	// 还能说出工具返回的值。
	rt2, text3 := toolRun(t2)
	t.Logf("tool turn2 delta=%v sent=%d/%d status=%s text=%q",
		rt2.Delta, rt2.SentItems, rt2.TotalItems, rt2.Status, text3)
	if !rt2.Delta || rt2.SentItems != 1 {
		t.Fatalf("工具结果轮应只发 1 条增量, res=%+v", rt2)
	}

	// 把 turn2 自己产出的工具调用也回填, 再问工具返回了什么。
	msgs := []types.APIMessage{
		textMsg("user", "Call the lookup tool with word BANANA. Do not answer in text."),
		{Role: "assistant", Content: json.RawMessage(fmt.Sprintf(
			`[{"type":"tool_use","id":%q,"name":%q,"input":{"word":"BANANA"}}]`, callID, callName))},
		{Role: "user", Content: json.RawMessage(fmt.Sprintf(
			`[{"type":"tool_result","tool_use_id":%q,"content":"BANANA"}]`, callID))},
	}
	for _, it := range rt2.Assistant {
		var fc struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if json.Unmarshal(it.Raw, &fc) != nil || fc.Type != "function_call" {
			continue
		}
		args := fc.Arguments
		if args == "" {
			args = "{}"
		}
		msgs = append(msgs,
			types.APIMessage{Role: "assistant", Content: json.RawMessage(fmt.Sprintf(
				`[{"type":"tool_use","id":%q,"name":%q,"input":%s}]`, fc.CallID, fc.Name, args))},
			types.APIMessage{Role: "user", Content: json.RawMessage(fmt.Sprintf(
				`[{"type":"tool_result","tool_use_id":%q,"content":"BANANA"}]`, fc.CallID))},
		)
	}
	msgs = append(msgs, textMsg("user", "What word did the tool return? Reply with just the word."))

	t3 := types.APIRequest{Model: model, System: instructions, MaxTokens: 512, Stream: true, Tools: tools, Messages: msgs}
	rt3, text4 := toolRun(t3)
	t.Logf("tool turn3 delta=%v sent=%d/%d text=%q", rt3.Delta, rt3.SentItems, rt3.TotalItems, text4)
	if !rt3.Delta {
		t.Fatalf("工具链第三轮应走增量, res=%+v", rt3)
	}
	if !strings.Contains(strings.ToLower(text4), "banana") {
		t.Fatalf("工具链没记住工具返回值: %q", text4)
	}

}
