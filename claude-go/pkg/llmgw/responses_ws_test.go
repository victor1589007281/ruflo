package llmgw

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/anthropic/claude-go/pkg/api"
)

// wsConsole 是 llmgw 集成测试用的最小 Console: 记录每帧, 回一段固定文本,
// 并按连接维护 previous_response_id 语义 (只认本连接最后一条 response)。
type wsConsole struct {
	t      *testing.T
	server *httptest.Server
	mu     sync.Mutex
	frames []wsTestFrame
}

type wsTestFrame struct {
	Model              string            `json:"model"`
	Input              []json.RawMessage `json:"input"`
	PreviousResponseID string            `json:"previous_response_id"`
}

func newWSConsole(t *testing.T) *wsConsole {
	c := &wsConsole{t: t}
	c.server = httptest.NewServer(http.HandlerFunc(c.handle))
	t.Cleanup(c.server.Close)
	return c
}

func (c *wsConsole) snapshot() []wsTestFrame {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]wsTestFrame(nil), c.frames...)
}

func (c *wsConsole) handle(w http.ResponseWriter, r *http.Request) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	lastID := ""
	seq := 0
	send := func(v any) error {
		b, _ := json.Marshal(v)
		return conn.WriteMessage(websocket.TextMessage, b)
	}
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var fr wsTestFrame
		if err := json.Unmarshal(data, &fr); err != nil {
			c.t.Errorf("bad frame: %v", err)
			return
		}
		c.mu.Lock()
		c.frames = append(c.frames, fr)
		c.mu.Unlock()
		if fr.PreviousResponseID != "" && fr.PreviousResponseID != lastID {
			_ = send(map[string]any{"type": "error", "code": "previous_response_not_found", "message": "nope"})
			continue
		}
		seq++
		id := fmt.Sprintf("resp_%d", seq)
		itemID := fmt.Sprintf("msg_%d", seq)
		_ = send(map[string]any{"type": "response.created", "response": map[string]any{"id": id}})
		_ = send(map[string]any{"type": "response.output_item.added", "item": map[string]any{"id": itemID, "type": "message"}})
		_ = send(map[string]any{"type": "response.output_text.delta", "item_id": itemID, "delta": "hi"})
		_ = send(map[string]any{"type": "response.output_item.done", "item": map[string]any{
			"id": itemID, "type": "message",
			"content": []map[string]any{{"type": "output_text", "text": "hi"}},
		}})
		_ = send(map[string]any{"type": "response.completed", "response": map[string]any{
			"id": id, "status": "completed",
			"usage": map[string]any{"input_tokens": 7, "output_tokens": 2},
		}})
		lastID = id
	}
}

func TestGatewayMessagesToResponsesWS(t *testing.T) {
	console := newWSConsole(t)
	srv, err := NewServer([]Route{{
		Provider: "opencode",
		BaseURL:  console.server.URL,
		APIKey:   "test-key",
		Models:   []string{"deepseek-v4.1-flash"},
		Protocol: api.ProtocolOpenAIResponsesWS,
	}}, "opencode", "")
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(srv.Handler())
	defer gw.Close()

	post := func(body string) (*http.Response, string) {
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Claude-Code-Session-Id", "sess-integration")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	// turn1: 流式。
	resp, body := post(`{"model":"opencode:deepseek-v4.1-flash","max_tokens":64,"stream":true,
		"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	for _, want := range []string{"event: message_start", "event: content_block_delta", `"text":"hi"`, "event: message_stop", "[DONE]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("SSE 缺少 %q:\n%s", want, body)
		}
	}

	// turn2: 回显 [user, assistant(hi), user] → 应只发 1 条增量且带 previous_response_id。
	_, body2 := post(`{"model":"opencode:deepseek-v4.1-flash","max_tokens":64,"stream":true,
		"messages":[
			{"role":"user","content":[{"type":"text","text":"hello"}]},
			{"role":"assistant","content":[{"type":"text","text":"hi"}]},
			{"role":"user","content":[{"type":"text","text":"again"}]}
		]}`)
	if !strings.Contains(body2, `"text":"hi"`) {
		t.Fatalf("turn2 SSE 异常:\n%s", body2)
	}
	frames := console.snapshot()
	if len(frames) != 2 {
		t.Fatalf("帧数=%d, want 2", len(frames))
	}
	// 上游只认裸模型名: WS 分支在剥壳逻辑之前 return, 必须自己剥一次。
	// 回归背景: 漏剥时假 Console 不校验模型名、测试全绿, 真实 Console 却稳定 400。
	for i, fr := range frames {
		if fr.Model != "deepseek-v4.1-flash" {
			t.Fatalf("frame[%d].model=%q, want 裸名 deepseek-v4.1-flash", i, fr.Model)
		}
	}
	if frames[1].PreviousResponseID != "resp_1" {
		t.Fatalf("turn2 previous_response_id=%q", frames[1].PreviousResponseID)
	}
	if len(frames[1].Input) != 1 {
		t.Fatalf("turn2 增量 item 数=%d, want 1", len(frames[1].Input))
	}

	// turn3: 非流式 (应装配成完整 Anthropic 响应)。
	resp3, body3 := post(`{"model":"opencode:deepseek-v4.1-flash","max_tokens":64,
		"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
	if resp3.StatusCode != 200 {
		t.Fatalf("非流式 status=%d body=%s", resp3.StatusCode, body3)
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens int `json:"input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(body3), &out); err != nil {
		t.Fatalf("非流式 JSON: %v (%s)", err, body3)
	}
	if len(out.Content) != 1 || out.Content[0].Text != "hi" {
		t.Fatalf("非流式 content=%+v", out.Content)
	}
}

// fallbackConsole 模拟"WS 通道不可用、HTTP /responses 可用"的 Console:
// 带 Upgrade: websocket 的请求直接 400, 其余按 Responses 协议回 SSE/JSON。
// 这是真实故障形状之一 —— 网关升级后 Console 侧 WS 被关掉/被代理拦截,
// 但同一个 baseURL 的 HTTP 端点仍然工作。
func fallbackConsole(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "ws disabled", http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var probe struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &probe)
		if !probe.Stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_http","object":"response","model":"m","status":"completed",
				"output":[{"type":"message","id":"msg_http","content":[{"type":"output_text","text":"hi"}]}],
				"usage":{"input_tokens":7,"output_tokens":2}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", "response.event", b)
		}
		send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_http"}})
		send(map[string]any{"type": "response.output_item.added", "item": map[string]any{"id": "msg_http", "type": "message"}})
		send(map[string]any{"type": "response.output_text.delta", "item_id": "msg_http", "delta": "hi"})
		send(map[string]any{"type": "response.output_item.done", "item": map[string]any{
			"id": "msg_http", "type": "message",
			"content": []map[string]any{{"type": "output_text", "text": "hi"}},
		}})
		send(map[string]any{"type": "response.completed", "response": map[string]any{
			"id": "resp_http", "status": "completed",
			"usage": map[string]any{"input_tokens": 7, "output_tokens": 2},
		}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestGatewayMessagesToResponsesWSHTTPFallback 锁定 P1 的兜底边界:
// WS 在交付任何可见内容前失败 → 同一 baseURL 的 HTTP /responses 重发全量,
// 客户端视角仍是一次正常的 200 SSE / JSON, 访问日志标记 http_fallback。
func TestGatewayMessagesToResponsesWSHTTPFallback(t *testing.T) {
	console := fallbackConsole(t)
	dir := t.TempDir()
	srv, err := NewServer([]Route{{
		Provider: "opencode",
		BaseURL:  console.URL,
		APIKey:   "test-key",
		Models:   []string{"deepseek-v4.1-flash"},
		Protocol: api.ProtocolOpenAIResponsesWS,
	}}, "opencode", dir)
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(srv.Handler())
	defer gw.Close()

	post := func(body string) (*http.Response, string) {
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Claude-Code-Session-Id", "sess-fallback")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	resp, body := post(`{"model":"opencode:deepseek-v4.1-flash","max_tokens":64,"stream":true,
		"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("流式回退 status=%d body=%s", resp.StatusCode, body)
	}
	for _, want := range []string{"event: message_start", "event: content_block_delta", `"text":"hi"`, "event: message_stop", "[DONE]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("回退 SSE 缺少 %q:\n%s", want, body)
		}
	}
	rec := readFirstRecord(t, filepath.Join(dir, "access.jsonl"))
	// 本例里 WS 连握手都没完成 (Attempts=0), 所以实际发往上游的只有那次 HTTP
	// 回退, ws_attempts=1; 区分"漏发"靠 ws_mode=http_fallback, 不靠 attempts。
	if rec.WSMode != "http_fallback" || rec.WSAttempts != 1 || rec.Status != 200 {
		t.Fatalf("流式回退记录=%+v", rec)
	}
	if rec.WSItemsTotal != 1 {
		t.Fatalf("回退轮仍应记录完整 item 数, rec=%+v", rec)
	}
	if rec.WSSession != "sess-fal" {
		t.Fatalf("ws_session=%q, want 前 8 位 sess-fal", rec.WSSession)
	}

	// 非流式同样回退, 且响应形状与 WS 成功路径一致。
	resp2, body2 := post(`{"model":"opencode:deepseek-v4.1-flash","max_tokens":64,
		"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`)
	if resp2.StatusCode != 200 {
		t.Fatalf("非流式回退 status=%d body=%s", resp2.StatusCode, body2)
	}
	if !strings.Contains(body2, `"text":"hi"`) || !strings.Contains(body2, `"input_tokens":7`) {
		t.Fatalf("非流式回退 body=%s", body2)
	}
}
