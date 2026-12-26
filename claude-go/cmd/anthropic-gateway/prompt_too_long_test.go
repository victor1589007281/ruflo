package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
)

func runTranslatedMessages(t *testing.T, g *gateway, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	g.handleMessages(rec, req)
	return rec
}

// TestGatewayTranslatedPromptTooLongNonStream: 非流式翻译路径遇到上游
// context_length_exceeded 必须返回 400 invalid_request_error + "prompt is too long",
// 且只打上游一次 (不重试)。
func TestGatewayTranslatedPromptTooLongNonStream(t *testing.T) {
	var calls int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"context_length_exceeded","message":"prompt is too long: 1200000 tokens > 1000000"}}`)
	}))
	defer up.Close()

	g := retryTestGateway(t, up.URL, modelconfig.ModelConfig{Protocol: "openai-responses"})
	rec := runTranslatedMessages(t, g, passthroughBody())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("response not JSON: %v body=%s", err, rec.Body.String())
	}
	if env.Error.Type != "invalid_request_error" || !strings.Contains(strings.ToLower(env.Error.Message), "prompt is too long") {
		t.Fatalf("want 400 invalid_request_error with prompt is too long, got %+v body=%s", env, rec.Body.String())
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("upstream calls=%d, want 1", n)
	}
}

// TestGatewayTranslatedPromptTooLongStream: 流式请求在首个事件前失败时不能先写
// 200 SSE 响应头, 必须以 HTTP 400 JSON 错误返回 (CLI 靠它触发紧急压缩)。
func TestGatewayTranslatedPromptTooLongStream(t *testing.T) {
	var calls int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"context_length_exceeded","message":"prompt is too long: too many tokens"}}`)
	}))
	defer up.Close()

	g := retryTestGateway(t, up.URL, modelconfig.ModelConfig{Protocol: "openai-responses"})
	body := []byte(`{"model":"p:m","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	rec := runTranslatedMessages(t, g, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d content-type=%q body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("early stream error should be JSON, got content-type=%q", ct)
	}
	if !strings.Contains(rec.Body.String(), `"invalid_request_error"`) || !strings.Contains(strings.ToLower(rec.Body.String()), "prompt is too long") {
		t.Fatalf("body missing normalized PTL: %s", rec.Body.String())
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("upstream calls=%d, want 1", n)
	}
}

// TestGatewayStreamMidstreamPromptTooLongErrorEvent: 已写出事件后再失败时, 通过
// SSE error 事件通知客户端 (type invalid_request_error + normalized message),
// 随后正常 message_stop/[DONE] 收尾。
func TestGatewayStreamMidstreamPromptTooLongErrorEvent(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"context_length_exceeded","message":"prompt is too long: too many tokens"}}}`+"\n\n")
	}))
	defer up.Close()

	g := retryTestGateway(t, up.URL, modelconfig.ModelConfig{Protocol: "openai-responses"})
	body := []byte(`{"model":"p:m","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	rec := runTranslatedMessages(t, g, body)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d content-type=%q body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	out := rec.Body.String()
	for _, want := range []string{"event: error", `"invalid_request_error"`, "prompt is too long", "event: message_stop", "data: [DONE]"} {
		if !strings.Contains(strings.ToLower(out), strings.ToLower(want)) {
			t.Fatalf("SSE output missing %q:\n%s", want, out)
		}
	}
}

// TestGatewayTranslatedToolResultImageMultimodal: Anthropic tool_result 图片经网关
// 翻译为 Responses 多模态 function_call_output.output 数组, 不再把 base64 当文本。
func TestGatewayTranslatedToolResultImageMultimodal(t *testing.T) {
	captured := make(chan []byte, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		captured <- raw
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer up.Close()

	g := retryTestGateway(t, up.URL, modelconfig.ModelConfig{Protocol: "openai-responses"})
	body := []byte(`{
		"model":"p:m","max_tokens":16,
		"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"shot","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[
				{"type":"text","text":"截图如下"},
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}
			]}]}
		]
	}`)
	rec := runTranslatedMessages(t, g, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var upstreamBody struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(<-captured, &upstreamBody); err != nil {
		t.Fatalf("upstream body not JSON: %v", err)
	}
	found := false
	for _, it := range upstreamBody.Input {
		var item struct {
			Type   string          `json:"type"`
			CallID string          `json:"call_id"`
			Output json.RawMessage `json:"output"`
		}
		if json.Unmarshal(it, &item) != nil || item.Type != "function_call_output" {
			continue
		}
		found = true
		if item.CallID != "toolu_1" {
			t.Fatalf("call_id wrong: %s", it)
		}
		var blocks []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL string `json:"image_url"`
		}
		if err := json.Unmarshal(item.Output, &blocks); err != nil {
			t.Fatalf("output should be multimodal array, got %s: %v", item.Output, err)
		}
		if len(blocks) != 2 || blocks[0].Type != "input_text" || blocks[0].Text != "截图如下" ||
			blocks[1].Type != "input_image" || blocks[1].ImageURL != "data:image/png;base64,QUJD" {
			t.Fatalf("unexpected multimodal output: %+v", blocks)
		}
		if strings.Contains(string(item.Output), `\"source\"`) {
			t.Fatalf("image block leaked as JSON text: %s", item.Output)
		}
	}
	if !found {
		t.Fatalf("upstream request missing function_call_output: %s", upstreamBody.Input)
	}
}
