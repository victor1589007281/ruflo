package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/anthropic/claude-go/pkg/types"
)

// fakeConsole 模拟 opencode Go Console 的 Responses WebSocket 语义:
//   - 上下文按**连接**保存 (history 只在同一连接内累积);
//   - previous_response_id 只认本连接最后一条 response, 否则回
//     previous_response_not_found;
//   - 收到 function_call_output 时把 output 回显进正文。
type fakeConsole struct {
	t      *testing.T
	server *httptest.Server

	// rejectDeltas: 前 N 个增量帧直接报 previous_response_not_found (测试回退全量)。
	rejectDeltas int32
	// frames 记录所有收到的帧 (跨连接)。
	mu     sync.Mutex
	frames []fakeFrame
	// delay 让服务端在收到帧后延迟回应; frameHook 在回应之前回调。
	// 两者都受 mu 保护 (测试 goroutine 写, 服务端 goroutine 读)。
	delay     time.Duration
	frameHook func()
	// connections 建连次数。
	connections int32
	// headers 每次建连记录的握手请求头。
	headers []http.Header
	// failCode/failMessage 非空时每个收到的帧都回该协议错误 (受 mu 保护)。
	failCode    string
	failMessage string
	// httpRequests 记录到达 /responses 的全部 HTTP 请求 (含 WS 握手与 HTTP 回退),
	// 用来断言 prompt_too_long 不触发 HTTP 回退。
	httpRequests int32
}

// setTurnDelay 设置在收到帧后延迟多久才回应, 并在回应前回调 hook。
// 用于构造"一轮正在进行中"的窗口 (此时会话的 sess.mu 被该轮持有)。
func (f *fakeConsole) setTurnDelay(d time.Duration, hook func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay, f.frameHook = d, hook
}

func (f *fakeConsole) setFail(code, msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failCode, f.failMessage = code, msg
}

type fakeFrame struct {
	Model              string            `json:"model"`
	Instructions       string            `json:"instructions"`
	Input              []json.RawMessage `json:"input"`
	PreviousResponseID string            `json:"previous_response_id"`
	ToolChoice         any               `json:"tool_choice"`
	PromptCacheKey     string            `json:"prompt_cache_key"`
	Store              *bool             `json:"store"`
	Include            []string          `json:"include"`
}

func newFakeConsole(t *testing.T) *fakeConsole {
	f := &fakeConsole{t: t}
	mux := http.NewServeMux()
	mux.HandleFunc("/responses", f.handle)
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeConsole) cfg() ResponsesWSConfig {
	return ResponsesWSConfig{BaseURL: f.server.URL, APIKey: "test-key", SessionID: "sess-test"}
}

func (f *fakeConsole) snapshot() []fakeFrame {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeFrame(nil), f.frames...)
}

func (f *fakeConsole) snapshotHeaders() []http.Header {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]http.Header(nil), f.headers...)
}

func (f *fakeConsole) handle(w http.ResponseWriter, r *http.Request) {
	atomic.AddInt32(&f.httpRequests, 1)
	f.mu.Lock()
	f.headers = append(f.headers, r.Header.Clone())
	f.mu.Unlock()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		f.t.Logf("upgrade: %v", err)
		return
	}
	defer conn.Close()
	atomic.AddInt32(&f.connections, 1)

	var history []json.RawMessage
	lastID := ""
	seq := 0

	writeEvent := func(v any) error {
		b, _ := json.Marshal(v)
		return conn.WriteMessage(websocket.TextMessage, b)
	}
	fail := func(code, msg string) error {
		return writeEvent(map[string]any{"type": "error", "code": code, "message": msg})
	}

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var fr fakeFrame
		if err := json.Unmarshal(data, &fr); err != nil {
			f.t.Errorf("bad frame: %v (%s)", err, data)
			return
		}
		f.mu.Lock()
		f.frames = append(f.frames, fr)
		delay, hook := f.delay, f.frameHook
		failCode, failMsg := f.failCode, f.failMessage
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		if failCode != "" {
			_ = fail(failCode, failMsg)
			continue
		}

		if fr.PreviousResponseID != "" {
			if atomic.LoadInt32(&f.rejectDeltas) > 0 {
				atomic.AddInt32(&f.rejectDeltas, -1)
				_ = fail("previous_response_not_found", "This connection has no completed response with that ID.")
				continue
			}
			if fr.PreviousResponseID != lastID {
				_ = fail("previous_response_not_found", "This connection has no completed response with that ID.")
				continue
			}
		} else {
			// 无 previous_response_id = 在 Console 上开一段新上下文
			// (探针实测同连接上不带 prev id 就记不住上一轮)。
			history = nil
		}
		history = append(history, fr.Input...)

		seq++
		respID := fmt.Sprintf("resp_%d_%d", atomic.LoadInt32(&f.connections), seq)

		// 工具调用: 最后一条用户文本包含 CALL_TOOL 时回一个 function_call。
		if lastUserText(fr.Input) != "" && strings.Contains(lastUserText(fr.Input), "CALL_TOOL") {
			callID := fmt.Sprintf("call_%d", seq)
			itemID := fmt.Sprintf("fc_%d", seq)
			args := `{"word":"BANANA"}`
			_ = writeEvent(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
			_ = writeEvent(map[string]any{"type": "response.output_item.added", "item": map[string]any{
				"id": itemID, "type": "function_call", "call_id": callID, "name": "lookup",
			}})
			_ = writeEvent(map[string]any{"type": "response.function_call_arguments.delta", "item_id": itemID, "delta": args})
			_ = writeEvent(map[string]any{"type": "response.output_item.done", "item": map[string]any{
				"id": itemID, "type": "function_call", "call_id": callID, "name": "lookup", "arguments": args,
			}})
			history = append(history, responsesFunctionCall(callID, "lookup", args).Raw)
			_ = writeEvent(map[string]any{"type": "response.completed", "response": map[string]any{
				"id": respID, "status": "completed",
				"usage": map[string]any{"input_tokens": 10, "output_tokens": 3},
				"output": []map[string]any{{
					"type": "function_call", "id": itemID, "call_id": callID, "name": "lookup", "arguments": args,
				}},
			}})
			lastID = respID
			continue
		}

		createdSent := false
		reasoning := ""
		// REASON 触发: 先回一个 reasoning item (只带 summary, 没有加密载荷),
		// 模拟 Anthropic 侧拿不到签名、下一轮不会回显 thinking 块的上游。
		if strings.Contains(lastUserText(fr.Input), "REASON") {
			reasoning = "先分析问题"
			rItemID := fmt.Sprintf("rs_%d", seq)
			_ = writeEvent(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
			createdSent = true
			_ = writeEvent(map[string]any{"type": "response.output_item.added", "item": map[string]any{
				"id": rItemID, "type": "reasoning",
			}})
			_ = writeEvent(map[string]any{"type": "response.reasoning_summary_text.delta", "item_id": rItemID, "delta": reasoning})
			_ = writeEvent(map[string]any{"type": "response.output_item.done", "item": map[string]any{
				"id": rItemID, "type": "reasoning",
				"summary": []map[string]any{{"type": "summary_text", "text": reasoning}},
			}})
			history = append(history, responsesReasoningItem(reasoning, "").Raw)
		}

		text := fmt.Sprintf("items=%d", len(history))
		if out := lastToolOutput(fr.Input); out != "" {
			text = "tool=" + out
		}
		itemID := fmt.Sprintf("msg_%d", seq)
		if !createdSent {
			_ = writeEvent(map[string]any{"type": "response.created", "response": map[string]any{"id": respID}})
		}
		_ = writeEvent(map[string]any{"type": "response.output_item.added", "item": map[string]any{
			"id": itemID, "type": "message",
		}})
		_ = writeEvent(map[string]any{"type": "response.output_text.delta", "item_id": itemID, "delta": text})
		_ = writeEvent(map[string]any{"type": "response.output_item.done", "item": map[string]any{
			"id": itemID, "type": "message",
			"content": []map[string]any{{"type": "output_text", "text": text}},
		}})
		history = append(history, responsesAssistantText(text).Raw)
		output := []map[string]any{{
			"type": "message", "id": itemID,
			"content": []map[string]any{{"type": "output_text", "text": text}},
		}}
		if reasoning != "" {
			output = append([]map[string]any{{
				"type": "reasoning", "id": fmt.Sprintf("rs_%d", seq),
				"summary": []map[string]any{{"type": "summary_text", "text": reasoning}},
			}}, output...)
		}
		_ = writeEvent(map[string]any{"type": "response.completed", "response": map[string]any{
			"id": respID, "status": "completed",
			"usage":  map[string]any{"input_tokens": 10, "output_tokens": 2},
			"output": output,
		}})
		lastID = respID
	}
}

func lastUserText(items []json.RawMessage) string {
	for i := len(items) - 1; i >= 0; i-- {
		var it struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(items[i], &it) != nil || it.Role != "user" {
			continue
		}
		for _, c := range it.Content {
			if c.Type == "input_text" {
				return c.Text
			}
		}
	}
	return ""
}

func lastToolOutput(items []json.RawMessage) string {
	for i := len(items) - 1; i >= 0; i-- {
		var it struct {
			Type   string `json:"type"`
			Output string `json:"output"`
		}
		if json.Unmarshal(items[i], &it) == nil && it.Type == "function_call_output" {
			return it.Output
		}
	}
	return ""
}

// userReq 构造一条单用户文本消息的 Anthropic 请求。
func userReq(messages ...types.APIMessage) types.APIRequest {
	return types.APIRequest{Model: "deepseek-v4.1-flash", Messages: messages, MaxTokens: 128, Stream: true}
}

func textMsg(role, text string) types.APIMessage {
	content, _ := json.Marshal([]map[string]any{{"type": "text", "text": text}})
	return types.APIMessage{Role: role, Content: content}
}

// runTurn 走一次 StreamResponsesWS 并把正文拼起来。
func runTurn(t *testing.T, pool *ResponsesWSPool, f *fakeConsole, req types.APIRequest) (ResponsesWSTurnResult, string, error) {
	t.Helper()
	var b strings.Builder
	res, err := StreamResponsesWS(context.Background(), pool, f.cfg(), req, func(d types.StreamDelta) error {
		if d.Delta != nil {
			b.WriteString(d.Delta.Text)
		}
		return nil
	})
	return res, b.String(), err
}

func TestResponsesWS_DeltaSecondTurn(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	// turn1: 一条用户消息。
	r1, text1, err := runTurn(t, pool, f, userReq(textMsg("user", "hello")))
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	if text1 != "items=1" {
		t.Fatalf("turn1 text=%q", text1)
	}
	if r1.Delta {
		t.Fatalf("turn1 不应走增量")
	}

	// turn2: 客户端回显 [user, assistant(items=1), user] —— 助手消息与本地记录一致,
	// 只有最后一条是新的。
	req2 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "again"),
	)
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if !r2.Delta {
		t.Fatalf("turn2 应走增量, res=%+v", r2)
	}
	if r2.SentItems != 1 || r2.TotalItems != 3 {
		t.Fatalf("turn2 发送 %d/%d item, want 1/3", r2.SentItems, r2.TotalItems)
	}
	if text2 != "items=3" {
		t.Fatalf("turn2 text=%q (Console 侧应看到完整历史)", text2)
	}
}

func TestResponsesWS_PrefixMismatchFallsBackToFull(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	// 同一对话链内改写助手历史 → 前缀失配, 必须发全量。
	req2 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "changed"),
		textMsg("user", "again"),
	)
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if r2.Delta {
		t.Fatalf("前缀失配时不应走增量")
	}
	if r2.FullReason != "mismatch" || !strings.HasPrefix(r2.DeltaFirstDiff, "idx=1") {
		t.Fatalf("失配诊断不完整: reason=%q first_diff=%q block=%q", r2.FullReason, r2.DeltaFirstDiff, r2.DeltaBlock)
	}
	if r2.SentItems != 3 {
		t.Fatalf("全量应发 3 条, got %d", r2.SentItems)
	}
	if text2 != "items=3" {
		t.Fatalf("turn2 text=%q", text2)
	}
}

// TestResponsesWS_CompactionSummaryClassified 确认 Claude Code 自动压缩
// 摘要请求触发的前缀失配标记为 compaction, 不混入真实代理失配; 普通历史改写
// 仍标记为 mismatch。
func TestResponsesWS_CompactionSummaryClassified(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	summaryPrompt := "CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.\n" +
		"Your task is to create a detailed summary of the conversation so far."
	req2 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "changed"),
		textMsg("user", summaryPrompt),
	)
	r2, _, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if r2.Delta || r2.FullReason != "compaction" {
		t.Fatalf("压缩摘要失配应标记 compaction: delta=%v reason=%q", r2.Delta, r2.FullReason)
	}
	if !strings.Contains(r2.DeltaFirstDiff, "idx=1") {
		t.Fatalf("仍应保留结构诊断: %q", r2.DeltaFirstDiff)
	}
	// 普通消息即使含相似字眼, 也不能误归类为 Claude Code 摘要指令。
	f2 := newFakeConsole(t)
	pool2 := NewResponsesWSPool()
	if _, _, err := runTurn(t, pool2, f2, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn3: %v", err)
	}
	req3 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "changed"),
		textMsg("user", "please write a summary of the conversation so far"),
	)
	r3, _, err := runTurn(t, pool2, f2, req3)
	if err != nil {
		t.Fatalf("turn4: %v", err)
	}
	if r3.Delta || r3.FullReason != "mismatch" {
		t.Fatalf("普通历史改写应标记 mismatch: delta=%v reason=%q", r3.Delta, r3.FullReason)
	}
}

func TestResponsesWS_RejectedDeltaRetriesFull(t *testing.T) {
	f := newFakeConsole(t)
	atomic.StoreInt32(&f.rejectDeltas, 1)
	pool := NewResponsesWSPool()

	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	req2 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "again"),
	)
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if r2.Attempts != 2 {
		t.Fatalf("应发生一次全量回退, attempts=%d", r2.Attempts)
	}
	if text2 != "items=3" {
		t.Fatalf("回退全量后 text=%q", text2)
	}
	if len(f.snapshot()) != 3 {
		t.Fatalf("帧数=%d, want 3 (turn1 + 被拒增量 + 全量)", len(f.snapshot()))
	}
	if r2.FailureClass != "previous_response_not_found" {
		t.Fatalf("重试原因分类=%q, want previous_response_not_found", r2.FailureClass)
	}
}

func TestResponsesWS_ToolCallDelta(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	r1, _, err := runTurn(t, pool, f, userReq(textMsg("user", "CALL_TOOL please")))
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	if len(r1.Assistant) != 1 {
		t.Fatalf("turn1 助手 item 数=%d, want 1", len(r1.Assistant))
	}
	var fc struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
		Name   string `json:"name"`
	}
	if err := json.Unmarshal(r1.Assistant[0].Raw, &fc); err != nil || fc.Type != "function_call" {
		t.Fatalf("turn1 助手 item=%s", r1.Assistant[0].Raw)
	}
	if fc.CallID == "" {
		t.Fatalf("function_call 缺 call_id")
	}

	// turn2: 只新增一条 function_call_output。
	toolMsg := types.APIMessage{
		Role: "user",
		Content: json.RawMessage(fmt.Sprintf(
			`[{"type":"tool_result","tool_use_id":%q,"content":"BANANA"}]`, fc.CallID)),
	}
	req2 := userReq(
		textMsg("user", "CALL_TOOL please"),
		types.APIMessage{Role: "assistant", Content: json.RawMessage(fmt.Sprintf(
			`[{"type":"tool_use","id":%q,"name":"lookup","input":{"word":"BANANA"}}]`, fc.CallID))},
		toolMsg,
	)
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if !r2.Delta || r2.SentItems != 1 {
		t.Fatalf("turn2 应只发 1 条增量, res=%+v", r2)
	}
	if text2 != "tool=BANANA" {
		t.Fatalf("turn2 text=%q", text2)
	}
}

func TestResponsesWS_CollectNonStream(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	resp, turn, err := CollectResponsesWS(context.Background(), pool, f.cfg(), userReq(textMsg("user", "hello")))
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(resp.Content) != 1 || resp.Content[0].Text != "items=1" {
		t.Fatalf("content=%+v", resp.Content)
	}
	if resp.StopReason != "end_turn" {
		t.Fatalf("stop_reason=%q", resp.StopReason)
	}
	if resp.Usage == nil || resp.Usage.OutputTokens != 2 {
		t.Fatalf("usage=%+v", resp.Usage)
	}
	// 非流式同样要带观测字段 (P1): 否则 /messages 非流式调用在 access.jsonl
	// 里看不出走没走增量。
	if turn.SessionID != "sess-test" || turn.Attempts != 1 {
		t.Fatalf("turn=%+v", turn)
	}
	if !turn.Committed {
		t.Fatalf("成功轮 Committed 应为 true")
	}
}

// TestResponsesWS_EvictedWhileBusyConnClosed 锁定"回合进行中被摘表"的收尾:
// sweep 对正在使用的会话 TryLock 失败、不能关连接, 因此成功的一轮结束后
// streamTurn 必须发现会话已不在池中并补关 —— 否则连接失去引用, 只能等 GC。
func TestResponsesWS_EvictedWhileBusyConnClosed(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	req1 := userReq(textMsg("user", "hello"))
	if _, _, err := runTurn(t, pool, f, req1); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	cfg := f.cfg()
	cfg.ChainKey = ConversationChainKey(req1)
	key := poolKey(cfg, "deepseek-v4.1-flash")
	sess := pool.lookup(key)
	if sess == nil {
		t.Fatalf("turn1 后会话未入池")
	}

	// 第二轮: 服务端收到帧后停住 200ms (此时 sess.mu 被该轮持有)。
	got := make(chan struct{}, 1)
	f.setTurnDelay(200*time.Millisecond, func() {
		select {
		case got <- struct{}{}:
		default:
		}
	})

	errCh := make(chan error, 1)
	go func() {
		_, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello")))
		errCh <- err
	}()

	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatalf("第二轮未开始")
	}

	// 容量淘汰把仍在使用的会话摘表 (TryLock 失败 → sweep 不能关闭)。
	pool.maxSess = 0
	pool.sweep()
	if pool.lookup(key) != nil {
		t.Fatalf("会话应已被摘表")
	}

	if err := <-errCh; err != nil {
		t.Fatalf("turn2: %v", err)
	}
	sess.mu.Lock()
	connClosed := sess.conn == nil
	sess.mu.Unlock()
	if !connClosed {
		t.Fatalf("被摘表的会话成功收尾后应关闭连接")
	}
}

// TestResponsesWS_TurnHonorsContext 锁定"一轮进行中取消": runTurn 的读循环会阻塞在
// ReadMessage 上 (最长 responsesWSTurnTimeout=150s), watchConnOnCancel 必须在 ctx
// 取消时立刻关连接, 让这一轮毫秒级返回 —— 否则该 goroutine 一直持有 sess.mu,
// 同会话后续请求只能退化临时连接, 上游也继续生成烧 token。
func TestResponsesWS_TurnHonorsContext(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	started := make(chan struct{}, 1)
	f.setTurnDelay(700*time.Millisecond, func() {
		select {
		case started <- struct{}{}:
		default:
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-started:
			cancel()
		case <-time.After(3 * time.Second):
		}
	}()

	begin := time.Now()
	_, err := StreamResponsesWS(ctx, pool, f.cfg(), userReq(textMsg("user", "hi")), nil)
	elapsed := time.Since(begin)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("取消未中断读循环, 耗时 %v", elapsed)
	}
}

// TestResponsesWS_DialHonorsContext 锁定建连阶段传播调用方 ctx:
// 上游接受 TCP 但迟迟不完成 WS 握手时, 取消应在毫秒级返回, 而不是等满
// responsesWSHandshakeTimeout。
func TestResponsesWS_DialHonorsContext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var held []net.Conn
	defer func() {
		mu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		mu.Unlock()
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
			// 保持连接但不回应握手。
		}
	}()

	pool := NewResponsesWSPool()
	cfg := ResponsesWSConfig{BaseURL: "http://" + ln.Addr().String(), APIKey: "k", SessionID: "s"}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err = StreamResponsesWS(ctx, pool, cfg, userReq(textMsg("user", "hi")), nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("取消后建连应失败")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("建连未传播 ctx, 耗时 %v", elapsed)
	}
}

// TestConversationFingerprint 锁定缺省会话键的输入: 同一段对话 (首条消息相同)
// 指纹稳定, 不同开口的对话指纹不同, 空对话返回空串。
// 回归背景: 缺省键只按 BaseURL+Model 派生时, 所有没有会话头的对话共用一条
// Console 会话, 不同用户只要历史共享前缀就会被当成同一段对话续写。
func TestConversationFingerprint(t *testing.T) {
	same := userReq(textMsg("user", "shared kickoff"), textMsg("assistant", "ok"))
	later := userReq(textMsg("user", "shared kickoff"), textMsg("assistant", "ok"), textMsg("user", "different"))
	other := userReq(textMsg("user", "other opener"))

	if got := ConversationFingerprint(same); got == "" {
		t.Fatalf("非空对话的指纹不应为空")
	}
	if ConversationFingerprint(same) != ConversationFingerprint(later) {
		t.Fatalf("首条相同的历史应得到相同指纹")
	}
	if ConversationFingerprint(same) == ConversationFingerprint(other) {
		t.Fatalf("不同开口的对话不应共用指纹")
	}
	if got := ConversationFingerprint(types.APIRequest{}); got != "" {
		t.Fatalf("空对话应返回空串, got %q", got)
	}
}

// TestConversationChainKey 锁定 WS 连接池的链隔离键: 同一会话头下主链/子代理
// 共享 SessionID 但系统提示或首条消息不同 → ChainKey 分开; 同一链追加后续回合
// 保持稳定。链键只影响本地池键, 不影响上游 prompt_cache_key。
func TestConversationChainKey(t *testing.T) {
	a := userReq(textMsg("user", "kickoff A"))
	aNext := userReq(textMsg("user", "kickoff A"), textMsg("assistant", "ok"), textMsg("user", "next"))
	b := userReq(textMsg("user", "kickoff B"))
	withSys := userReq(textMsg("user", "kickoff A"))
	withSys.System = "你是子代理"

	if got := ConversationChainKey(a); got == "" || len(got) != 16 {
		t.Fatalf("ChainKey 应为 16 位十六进制, got %q", got)
	}
	if ConversationChainKey(a) != ConversationChainKey(aNext) {
		t.Fatalf("同一链后续回合 ChainKey 应稳定")
	}
	if ConversationChainKey(a) == ConversationChainKey(b) {
		t.Fatalf("首条消息不同的链应分开")
	}
	if ConversationChainKey(a) == ConversationChainKey(withSys) {
		t.Fatalf("系统提示不同的链应分开")
	}
}

// TestResponsesWS_ChainsShareSessionStayDelta 锁定 H2 的池键隔离: 两个对话链
// 共用同一个 X-Claude-Code-Session-Id 时, 各自持有独立 WS 连接与上下文,
// 交替调用仍都走增量而不是互相覆盖上下文退化成全量。
func TestResponsesWS_ChainsShareSessionStayDelta(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	a1 := userReq(textMsg("user", "chain A opener"))
	b1 := userReq(textMsg("user", "chain B opener"))
	ra1, textA1, err := runTurn(t, pool, f, a1)
	if err != nil {
		t.Fatalf("A1: %v", err)
	}
	rb1, textB1, err := runTurn(t, pool, f, b1)
	if err != nil {
		t.Fatalf("B1: %v", err)
	}
	if ra1.Delta || rb1.Delta {
		t.Fatalf("首轮都应为全量: A=%+v B=%+v", ra1, rb1)
	}
	if got := atomic.LoadInt32(&f.connections); got != 2 {
		t.Fatalf("两条链应各建一条连接, connections=%d", got)
	}

	a2 := userReq(
		textMsg("user", "chain A opener"),
		textMsg("assistant", textA1),
		textMsg("user", "A follow-up"),
	)
	b2 := userReq(
		textMsg("user", "chain B opener"),
		textMsg("assistant", textB1),
		textMsg("user", "B follow-up"),
	)
	ra2, textA2, err := runTurn(t, pool, f, a2)
	if err != nil {
		t.Fatalf("A2: %v", err)
	}
	rb2, textB2, err := runTurn(t, pool, f, b2)
	if err != nil {
		t.Fatalf("B2: %v", err)
	}
	if !ra2.Delta || ra2.SentItems != 1 || textA2 != "items=3" {
		t.Fatalf("A 链第二轮应增量 1/3: res=%+v text=%q", ra2, textA2)
	}
	if !rb2.Delta || rb2.SentItems != 1 || textB2 != "items=3" {
		t.Fatalf("B 链第二轮应增量 1/3: res=%+v text=%q", rb2, textB2)
	}
	if got := atomic.LoadInt32(&f.connections); got != 2 {
		t.Fatalf("同链后续轮应复用各自连接, connections=%d", got)
	}
}

// TestMergeCanonicalFull 锁定全量重放时的规范前缀回填:
//   - 客户端不回显上一轮 reasoning 时, 从规范历史补回原位置;
//   - 客户端回显 reasoning 时去重, 不重复保留;
//   - 历史开头改写 (system 变化/裁剪) 时从首个失配处截断, 不做跨项拼接;
//   - 完全无共同开头时 ok=false, 退回原样全量。
func TestMergeCanonicalFull(t *testing.T) {
	msg := func(role, text string) responsesInputItem {
		if role == "assistant" {
			return responsesAssistantText(text)
		}
		return responsesItem(map[string]interface{}{
			"role": role, "content": []map[string]interface{}{{"type": "input_text", "text": text}},
		})
	}
	prev := []responsesInputItem{
		msg("developer", "sys"),
		msg("user", "hello"),
		responsesReasoningItem("先分析", "ENC"),
		msg("assistant", "answer"),
	}
	newUser := msg("user", "next")
	// 客户端不回显 reasoning: 规范前缀整体复用, 只在尾部接新 user。
	merged, reused, reusedReasoning, ok := mergeCanonicalFull(prev, []responsesInputItem{
		msg("developer", "sys"),
		msg("user", "hello"),
		msg("assistant", "answer"),
		newUser,
	})
	if !ok || reused != 4 || reusedReasoning != 1 || len(merged) != 5 {
		t.Fatalf("missing reasoning merge: ok=%v reused=%d reusedRev=%d len=%d", ok, reused, reusedReasoning, len(merged))
	}
	if !isReasoningInputItem(merged[2]) || !responsesItemsComparable(merged[3], prev[3]) || !responsesItemsComparable(merged[4], newUser) {
		t.Fatalf("merge 顺序错误: %s", rawInputItems(merged))
	}
	// 客户端回显 reasoning: 以规范历史为准, 结果与上同且不重复。
	mergedEcho, reusedEcho, _, okEcho := mergeCanonicalFull(prev, []responsesInputItem{
		msg("developer", "sys"),
		msg("user", "hello"),
		responsesReasoningItem("客户端版本", ""),
		msg("assistant", "answer"),
		newUser,
	})
	if !okEcho || reusedEcho != 4 || len(mergedEcho) != 5 || !isReasoningInputItem(mergedEcho[2]) {
		t.Fatalf("echo reasoning merge: ok=%v reused=%d len=%d", okEcho, reusedEcho, len(mergedEcho))
	}
	// system 变化导致首项失配: 不回填任何前缀, 退回原样全量。
	if m, _, _, ok := mergeCanonicalFull(prev, []responsesInputItem{
		msg("developer", "sys2"),
		msg("user", "hello"),
		msg("assistant", "answer"),
		newUser,
	}); ok || m != nil {
		t.Fatalf("首项失配不应回填: ok=%v merged=%s", ok, rawInputItems(m))
	}
	// 前缀匹配到中途后 client 历史被改写: 只复用已一致的规范前缀, 其余用客户端 item。
	changedAssistant := responsesAssistantText("changed")
	mergedDiv, reusedDiv, _, okDiv := mergeCanonicalFull(prev, []responsesInputItem{
		msg("developer", "sys"),
		msg("user", "hello"),
		changedAssistant,
		newUser,
	})
	if !okDiv || reusedDiv != 2 || len(mergedDiv) != 4 {
		t.Fatalf("中途失配 merge: ok=%v reused=%d len=%d", okDiv, reusedDiv, len(mergedDiv))
	}
	if !responsesItemsComparable(mergedDiv[1], prev[1]) || !responsesItemsComparable(mergedDiv[2], changedAssistant) {
		t.Fatalf("中途失配应保留规范前缀+客户端尾部: %s", rawInputItems(mergedDiv))
	}
}

func rawInputItems(items []responsesInputItem) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, string(it.Raw))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func TestResponsesWS_PoolEvictsIdle(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	pool.maxIdle = 10 * time.Millisecond

	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello2"))); err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if got := atomic.LoadInt32(&f.connections); got != 2 {
		t.Fatalf("过期会话应被淘汰并重建连接, connections=%d", got)
	}
}

// imageMsg 构造一条带 base64 图片的用户消息 (Anthropic 形状)。
func imageMsg(role, text, mediaType, data string) types.APIMessage {
	content, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": text},
		{"type": "image", "source": map[string]any{
			"type": "base64", "media_type": mediaType, "data": data,
		}},
	})
	return types.APIMessage{Role: role, Content: content}
}

// TestResponsesWS_ImageDelta 锁定"历史里有图片时增量仍然成立":
// 前缀比较是按规范化 JSON 字节做的, 图片 item 一旦在两次翻译间出现任何
// 不稳定 (键序、data URL 拼接方式), itemsPrefix 就会失配, 每一轮都退化成
// 全量 —— 功能正确但优化完全失效, 而且日志里只看到 "full", 不会报错。
// 图片的 base64 也明显大于文本, 是全量上传里最贵的一块, 更值得锁定。
func TestResponsesWS_ImageDelta(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	const data = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

	r1, text1, err := runTurn(t, pool, f, userReq(imageMsg("user", "看这张图", "image/png", data)))
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	// 文本与图片被拆成两个 item: 先文后图的块序必须保持。
	if r1.TotalItems != 2 {
		t.Fatalf("turn1 应翻译出 2 个 item (text+image), got %d", r1.TotalItems)
	}
	if text1 != "items=2" {
		t.Fatalf("turn1 text=%q", text1)
	}
	frames1 := f.snapshot()
	if len(frames1) != 1 || len(frames1[0].Input) != 2 {
		t.Fatalf("turn1 帧=%+v", frames1)
	}
	imageItem := frames1[0].Input[1]

	// turn2: 回显 [text, image, assistant, 新文本] → 只发最后一条。
	req2 := userReq(
		imageMsg("user", "看这张图", "image/png", data),
		textMsg("assistant", "items=2"),
		textMsg("user", "再说一句"),
	)
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if !r2.Delta || r2.SentItems != 1 || r2.TotalItems != 4 {
		t.Fatalf("turn2 应只发 1/4 条增量, res=%+v", r2)
	}
	if text2 != "items=4" {
		t.Fatalf("turn2 text=%q", text2)
	}

	frames := f.snapshot()
	if len(frames) != 2 {
		t.Fatalf("帧数=%d, want 2", len(frames))
	}
	if frames[1].PreviousResponseID == "" {
		t.Fatalf("turn2 应带 previous_response_id")
	}
	if len(frames[1].Input) != 1 {
		t.Fatalf("turn2 增量 item 数=%d, want 1", len(frames[1].Input))
	}
	// 增量帧里只带新文本, 不带历史图片 (它已在连接上下文里)。
	var inc struct {
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(frames[1].Input[0], &inc); err != nil || inc.Role != "user" ||
		len(inc.Content) != 1 || inc.Content[0].Type != "input_text" || inc.Content[0].Text != "再说一句" {
		t.Fatalf("turn2 增量 item=%s", frames[1].Input[0])
	}
	// 图片 item 的翻译结果必须逐字节稳定: 同一份 base64 两次翻译若字节不同,
	// itemsPrefix 就会失配, 后续每一轮都会退化成全量。
	again, err := anthropicMessageToResponses(imageMsg("user", "看这张图", "image/png", data))
	if err != nil || len(again) != 2 {
		t.Fatalf("重译图片消息: %v, items=%d", err, len(again))
	}
	if !bytes.Equal(again[1].Raw, imageItem) {
		t.Fatalf("图片 item 不稳定:\n第一次=%s\n第二次=%s", imageItem, again[1].Raw)
	}
}

// TestResponsesWS_PromptCacheKeyBetaHeaderAndSystem 锁定 WS 帧与握手的优化项:
// prompt_cache_key 来自会话 ID、openai-beta 版本头、系统提示走 developer 消息。
func TestResponsesWS_PromptCacheKeyBetaHeaderAndSystem(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	req := userReq(textMsg("user", "hello"))
	req.System = "你是助手"
	if _, _, err := runTurn(t, pool, f, req); err != nil {
		t.Fatalf("turn: %v", err)
	}
	frames := f.snapshot()
	if len(frames) != 1 {
		t.Fatalf("frames=%d", len(frames))
	}
	if frames[0].PromptCacheKey != "sess-test" {
		t.Fatalf("prompt_cache_key=%q, want sess-test", frames[0].PromptCacheKey)
	}
	if frames[0].Instructions != "" {
		t.Fatalf("顶层 instructions 应为空, got %q", frames[0].Instructions)
	}
	if frames[0].Store == nil || *frames[0].Store {
		t.Fatalf("请求应带 store=false, got %v", frames[0].Store)
	}
	if len(frames[0].Include) != 1 || frames[0].Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("请求应带 include=[reasoning.encrypted_content], got %v", frames[0].Include)
	}
	if len(frames[0].Input) != 2 {
		t.Fatalf("input 应为 developer+user 两条, got %d", len(frames[0].Input))
	}
	var dev struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(frames[0].Input[0], &dev); err != nil || dev.Type != "message" || dev.Role != "developer" || dev.Content != "你是助手" {
		t.Fatalf("首条 input 应为 developer 消息: %s (err=%v)", frames[0].Input[0], err)
	}
	hs := f.snapshotHeaders()
	if len(hs) != 1 || hs[0].Get("openai-beta") != "responses_websockets=2026-02-06" {
		t.Fatalf("握手缺 openai-beta 头: %+v", hs)
	}
}

// TestResponsesWS_ConnectionRotation 连接超过最长复用时间后应换新连接并发全量。
func TestResponsesWS_ConnectionRotation(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	pool.rotateAfter = time.Millisecond
	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	req2 := userReq(textMsg("user", "hello"), textMsg("assistant", "items=1"), textMsg("user", "again"))
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if r2.Delta {
		t.Fatalf("连接轮换后应发全量, res=%+v", r2)
	}
	if text2 != "items=3" {
		t.Fatalf("turn2 text=%q", text2)
	}
	if got := atomic.LoadInt32(&f.connections); got != 2 {
		t.Fatalf("连接数=%d, want 2", got)
	}
}

// TestResponsesWS_FullReplayReusesCanonicalHistory 锁定 H1 的核心修复:
// 连接轮换/淘汰后只能发全量, 但上一链的 reasoning item 在客户端不回显时
// 仍应从规范历史回填到原位置, 让上游 prompt cache 接得上整段历史前缀,
// 而不是只命中系统提示基座。
func TestResponsesWS_FullReplayReusesCanonicalHistory(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	pool.rotateAfter = time.Millisecond

	if _, text1, err := runTurn(t, pool, f, userReq(textMsg("user", "REASON hello"))); err != nil || text1 != "items=2" {
		t.Fatalf("turn1: text=%q err=%v", text1, err)
	}
	time.Sleep(5 * time.Millisecond)

	// 客户端只回显 assistant 文本 (不带 reasoning item), 触发全量重放。
	req2 := userReq(
		textMsg("user", "REASON hello"),
		textMsg("assistant", "items=2"),
		textMsg("user", "next"),
	)
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if r2.Delta {
		t.Fatalf("连接轮换后应发全量, res=%+v", r2)
	}
	if text2 != "items=4" {
		t.Fatalf("Console 历史应保留 reasoning+assistant+user 共 4 条, text=%q", text2)
	}
	frames := f.snapshot()
	if len(frames) != 2 {
		t.Fatalf("frames=%d, want 2", len(frames))
	}
	in := frames[1].Input
	foundReasoning, reasoningIdx, assistantIdx, newUserIdx := false, -1, -1, -1
	for i, raw := range in {
		var v struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &v) != nil {
			continue
		}
		if v.Type == "reasoning" {
			foundReasoning, reasoningIdx = true, i
		}
		if v.Type == "message" && v.Role == "assistant" && len(v.Content) > 0 && v.Content[0].Text == "items=2" {
			assistantIdx = i
		}
		if v.Role == "user" && len(v.Content) > 0 && v.Content[0].Text == "next" {
			newUserIdx = i
		}
	}
	if !foundReasoning || reasoningIdx >= assistantIdx || assistantIdx >= newUserIdx {
		t.Fatalf("全量 input 应回填 reasoning 且顺序为 reasoning→assistant→new user: %s", in)
	}
}

// TestItemsPrefixCanonical 增量前缀比较应对语义相同但 JSON 形态不同的 item
// 归一 (工具参数键序/空白、assistant 文本注解、reasoning 的 id/status 等),
// 否则客户端回显的历史永远匹配不上, ws_delta 恒为 false。
func TestItemsPrefixCanonical(t *testing.T) {
	prefix := []responsesInputItem{
		responsesItem(map[string]interface{}{"type": "message", "role": "assistant", "content": []map[string]interface{}{{"type": "output_text", "text": "hi"}}}),
		responsesInputItem{Raw: json.RawMessage(`{"arguments":"{\"b\":2,\"a\":1}","call_id":"call_1","name":"calc","type":"function_call"}`)},
		responsesInputItem{Raw: json.RawMessage(`{"id":"rs_1","status":"completed","type":"reasoning","summary":[{"type":"summary_text","text":"think"}],"encrypted_content":"ENC"}`)},
	}
	full := []responsesInputItem{
		responsesInputItem{Raw: json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi","annotations":[],"logprobs":null}],"id":"msg_1","status":"completed"}`)},
		responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"calc","arguments":"{\n  \"a\": 1,\n  \"b\": 2\n}","id":"fc_1","status":"completed"}`)},
		responsesInputItem{Raw: json.RawMessage(`{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}],"encrypted_content":"ENC"}`)},
		responsesInputItem{Raw: json.RawMessage(`{"role":"user","content":[{"type":"input_text","text":"next"}]}`)},
	}
	if !itemsPrefix(prefix, full) {
		t.Fatalf("语义相同的 prefix 应匹配:\nprefix=%v\nfull=%v", prefix, full)
	}
	// 前缀条数 >= 全量 (没有新增) 不能增量
	if itemsPrefix(prefix, prefix) {
		t.Fatalf("无新增 item 不应走增量")
	}
	// 参数值真的不同 → 失配回退全量
	diff := append([]responsesInputItem(nil), full...)
	diff[1] = responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"calc","arguments":"{\"a\":9,\"b\":2}"}`)}
	if itemsPrefix(prefix, diff) {
		t.Fatalf("参数不同不应匹配")
	}
}

// TestResponsesWS_ToolSchemaDefaultsStayDelta 客户端 (Claude Code) 会按工具
// JSON Schema 给省略的可选字段补默认值 (Edit.replace_all=false、
// ToolSearch.max_results=5) 再回显到下一轮 input；上游原始 function_call
// arguments 没有这些字段。比较时必须按 schema 补默认后归一，否则每遇到一次
// 省略默认值的工具调用就误判失配并退化为全量。
func TestResponsesWS_ToolSchemaDefaultsStayDelta(t *testing.T) {
	spec := &responsesWSTurnSpec{tools: []responsesTool{
		{
			Type: "function", Name: "Edit",
			Parameters: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"},"replace_all":{"type":"boolean","default":false}},"required":["file_path","old_string","new_string"]}`),
		},
		{
			Type: "function", Name: "ToolSearch",
			Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"max_results":{"type":"integer","default":5}},"required":["query"]}`),
		},
	}}
	schemas := spec.toolSchemas()
	prefix := []responsesInputItem{
		responsesUserText("fix"),
		responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"Edit","arguments":"{\"file_path\":\"/tmp/a.ts\",\"old_string\":\"旧\",\"new_string\":\"新\"}"}`)},
		responsesInputItem{Raw: json.RawMessage(`{"type":"function_call_output","call_id":"call_1","output":"ok"}`)},
	}
	full := []responsesInputItem{
		responsesUserText("fix"),
		responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"Edit","arguments":"{\"file_path\":\"/tmp/a.ts\",\"old_string\":\"旧\",\"new_string\":\"新\",\"replace_all\":false}"}`)},
		responsesInputItem{Raw: json.RawMessage(`{"type":"function_call_output","call_id":"call_1","output":"ok"}`)},
		responsesUserText("next"),
	}
	if _, ok := responsesDeltaItems(prefix, full); ok {
		t.Fatalf("无 schema 归一前应判失配 (复现客户端补默认值)")
	}
	delta, ok := responsesDeltaItemsWithSchemas(prefix, full, schemas)
	if !ok || len(delta) != 1 || responsesItemKind(delta[0]) != "message.user" {
		t.Fatalf("按 schema 补默认后应仅增量发送新 user 文本: ok=%v delta=%d", ok, len(delta))
	}
	merged, reused, _, okMerge := mergeCanonicalFullWithSchemas(prefix, full, schemas)
	if !okMerge || reused != 3 || len(merged) != 4 {
		t.Fatalf("全量回填应复用 3 个规范前缀 item: ok=%v reused=%d merged=%d", okMerge, reused, len(merged))
	}
	if !bytes.Contains(merged[1].Raw, []byte(`old_string`)) || bytes.Contains(merged[1].Raw, []byte(`replace_all`)) {
		t.Fatalf("回填应保留上游规范 item (不含客户端补的 replace_all): %s", merged[1].Raw)
	}
	// 客户端显式非默认值仍是真实差异，不能被默认值吞掉。
	trueFull := append([]responsesInputItem(nil), full...)
	trueFull[1] = responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"Edit","arguments":"{\"file_path\":\"/tmp/a.ts\",\"old_string\":\"旧\",\"new_string\":\"新\",\"replace_all\":true}"}`)}
	if _, ok := responsesDeltaItemsWithSchemas(prefix, trueFull, schemas); ok {
		t.Fatalf("replace_all=true 与省略默认 false 语义不同，应判失配")
	}
	// ToolSearch 的默认 max_results=5 同理。
	tsPrefix := []responsesInputItem{
		responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_ts","name":"ToolSearch","arguments":"{\"query\":\"github\"}"}`)},
	}
	tsFull := []responsesInputItem{
		responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_ts","name":"ToolSearch","arguments":"{\"query\":\"github\",\"max_results\":5}"}`)},
		responsesUserText("next"),
	}
	if d, ok := responsesDeltaItemsWithSchemas(tsPrefix, tsFull, schemas); !ok || len(d) != 1 {
		t.Fatalf("ToolSearch.max_results 默认值应按 schema 归一: ok=%v delta=%d", ok, len(d))
	}
}

// TestResponsesWS_ToolSchemaDefaultsUnavailableStillStrict 没有工具 schema 时
// 保持严格比较，避免把未声明默认值的字段差异误当成等价。
func TestResponsesWS_ToolSchemaDefaultsUnavailableStillStrict(t *testing.T) {
	prefix := []responsesInputItem{
		responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"Edit","arguments":"{\"file_path\":\"/tmp/a.ts\"}"}`)},
	}
	full := []responsesInputItem{
		responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"Edit","arguments":"{\"file_path\":\"/tmp/a.ts\",\"replace_all\":false}"}`)},
		responsesUserText("next"),
	}
	if _, ok := responsesDeltaItemsWithSchemas(prefix, full, nil); ok {
		t.Fatalf("没有 schema 时不应猜测字段默认值")
	}
	// schema 没有声明 default 的可选字段也不能被忽略。
	schemas := map[string]interface{}{
		"Edit": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"file_path":   map[string]interface{}{"type": "string"},
				"replace_all": map[string]interface{}{"type": "boolean"},
			},
		},
	}
	if _, ok := responsesDeltaItemsWithSchemas(prefix, full, schemas); ok {
		t.Fatalf("schema 未声明 default 时不应吞掉额外字段")
	}
}

// TestResponsesWS_EffortChangeStaysDelta 只切换思考强度 (reasoning) 不应全量:
// 顶层 reasoning 字段随增量帧原样下发, 已存上下文继续复用。
func TestResponsesWS_EffortChangeStaysDelta(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	req1 := userReq(textMsg("user", "hello"))
	req1.OutputConfig = json.RawMessage(`{"effort":"high"}`)
	r1, _, err := runTurn(t, pool, f, req1)
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	if r1.Delta || r1.TotalItems != 1 {
		t.Fatalf("turn1 应全量 res=%+v", r1)
	}

	req2 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "next"),
	)
	req2.OutputConfig = json.RawMessage(`{"effort":"xhigh"}`)
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if !r2.Delta || r2.SentItems != 1 || r2.TotalItems != 3 || text2 != "items=3" {
		t.Fatalf("切换思考强度应保持增量, res=%+v text=%q", r2, text2)
	}
}

// TestResponsesWS_ModelSwitchForcesFull 切换模型走新池键/新会话, 首轮全量;
// 同模型后续追加恢复增量。
func TestResponsesWS_ModelSwitchForcesFull(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	req1 := userReq(textMsg("user", "hello"))
	r1, _, err := runTurn(t, pool, f, req1)
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	if r1.Delta || r1.TotalItems != 1 {
		t.Fatalf("turn1 应全量 res=%+v", r1)
	}

	req2 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "next"),
	)
	req2.Model = "other-model"
	r2, _, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if r2.Delta || r2.SentItems != 3 || r2.TotalItems != 3 {
		t.Fatalf("切换模型首轮应全量 res=%+v", r2)
	}

	req3 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "next"),
		textMsg("assistant", "items=3"),
		textMsg("user", "again"),
	)
	req3.Model = "other-model"
	r3, text3, err := runTurn(t, pool, f, req3)
	if err != nil {
		t.Fatalf("turn3: %v", err)
	}
	if !r3.Delta || r3.SentItems != 1 || r3.TotalItems != 5 || text3 != "items=5" {
		t.Fatalf("切换模型后次轮应恢复增量, res=%+v text=%q", r3, text3)
	}
}

// TestResponsesWS_MergedToolLoopStaysDelta 线上工具循环里客户端会把新的
// assistant tool_use / user tool_result 合并进已有的 assistant/user 消息,
// 使已发送过的旧 item 相对位置发生变化 (但内容未变), 同时把新 tool_result
// 插到旧 user 文本之前。增量必须只上传真正的新 item (function_call_output),
// 不能因位置挪动而每轮退化成全量。
func TestResponsesWS_MergedToolLoopStaysDelta(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	// turn1: 普通文本回复, 建立 [user hello, assistant items=1] 的旧上下文。
	r1, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello")))
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	if r1.Delta || r1.TotalItems != 1 {
		t.Fatalf("turn1 应全量 res=%+v", r1)
	}

	// turn2: 客户端回显历史并追加触发工具调用的用户文本; 上游回 function_call。
	req2 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "CALL_TOOL"),
	)
	r2, _, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if !r2.Delta || r2.SentItems != 1 || r2.TotalItems != 3 {
		t.Fatalf("turn2 应增量发送 1 item, res=%+v", r2)
	}

	// turn3: 客户端把 call_2 合入 assistant 消息, 把 tool_result 合入 user 消息
	// (排在旧文本 CALL_TOOL 之前) —— 旧 item 顺序变化但都还在。
	callID := "call_2"
	assistantContent, _ := json.Marshal([]map[string]any{
		{"type": "text", "text": "items=1"},
		{"type": "tool_use", "id": callID, "name": "lookup", "input": map[string]any{"word": "BANANA"}},
	})
	userContent, _ := json.Marshal([]map[string]any{
		{"type": "tool_result", "tool_use_id": callID, "content": "ok"},
		{"type": "text", "text": "CALL_TOOL"},
	})
	req3 := userReq(
		textMsg("user", "hello"),
		types.APIMessage{Role: "assistant", Content: assistantContent},
		types.APIMessage{Role: "user", Content: userContent},
	)
	r3, text3, err := runTurn(t, pool, f, req3)
	if err != nil {
		t.Fatalf("turn3: %v", err)
	}
	if !r3.Delta || r3.SentItems != 1 || r3.TotalItems != 5 || text3 != "tool=ok" {
		t.Fatalf("合并工具循环应只增量发送 tool_result, res=%+v text=%q", r3, text3)
	}
}

// TestResponsesWS_ModeSwitchFullOnceThenDelta 模式切换会让请求的系统提示
// (首条 developer input) 变化, 前缀失配 → 切换后的首轮全量重建上下文;
// 后续追加轮次自动恢复增量。
func TestResponsesWS_ModeSwitchFullOnceThenDelta(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	// System 会被翻译为首条 developer input item, 所以每轮 item 数 = system + 历史。
	req1 := userReq(textMsg("user", "hello"))
	req1.System = "mode=default"
	r1, text1, err := runTurn(t, pool, f, req1)
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	if r1.Delta || r1.TotalItems != 2 || text1 != "items=2" {
		t.Fatalf("turn1 res=%+v text=%q", r1, text1)
	}

	// 切换模式: 系统提示变化导致输入前缀失配 → 本轮全量重建上下文。
	req2 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=2"),
		textMsg("user", "after switch"),
	)
	req2.System = "mode=bypass"
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if r2.Delta || r2.SentItems != 4 || r2.TotalItems != 4 || text2 != "items=4" {
		t.Fatalf("模式切换首轮应全量, res=%+v text=%q", r2, text2)
	}

	// 模式不变、只是追加 → 增量恢复。
	req3 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=2"),
		textMsg("user", "after switch"),
		textMsg("assistant", "items=4"),
		textMsg("user", "next"),
	)
	req3.System = "mode=bypass"
	r3, text3, err := runTurn(t, pool, f, req3)
	if err != nil {
		t.Fatalf("turn3: %v", err)
	}
	if !r3.Delta || r3.SentItems != 1 || r3.TotalItems != 6 || text3 != "items=6" {
		t.Fatalf("模式切换后次轮应恢复增量, res=%+v text=%q", r3, text3)
	}
}

// thinkingAssistantMsg 构造带 thinking 块的助手历史消息 (Anthropic 形态)。
func thinkingAssistantMsg(thinking, text string) types.APIMessage {
	content, _ := json.Marshal([]map[string]any{
		{"type": "thinking", "thinking": thinking},
		{"type": "text", "text": text},
	})
	return types.APIMessage{Role: "assistant", Content: content}
}

// TestResponsesWS_ClientOmitsReasoningStillDelta 锁定线上真实回显形态:
// 上游输出 reasoning+message, Anthropic 客户端下一轮只回显 assistant 文本,
// 不带上一轮 thinking 块 (无签名可回填 / clear_thinking)。服务端上下文里
// reasoning 输出已由 previous_response_id 保留, 前缀对齐必须忽略它, 否则从
// 第二轮起 ws_delta 恒 false、items_saved 恒 0。
func TestResponsesWS_ClientOmitsReasoningStillDelta(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	r1, text1, err := runTurn(t, pool, f, userReq(textMsg("user", "REASON hello")))
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	// 输入 user 1 条 + 输出 reasoning 1 条 = 2, 文本 items=2。
	if r1.Delta || r1.TotalItems != 1 || text1 != "items=2" {
		t.Fatalf("turn1 res=%+v text=%q", r1, text1)
	}

	// turn2 客户端只回显 assistant 文本, 没有 thinking。
	req2 := userReq(
		textMsg("user", "REASON hello"),
		textMsg("assistant", "items=2"),
		textMsg("user", "继续"),
	)
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if !r2.Delta || r2.SentItems != 1 || r2.TotalItems != 3 {
		t.Fatalf("turn2 应只发新 user 的 1 条增量 (跳过去重 reasoning), res=%+v", r2)
	}
	if text2 != "items=4" {
		t.Fatalf("turn2 text=%q (Console 历史应为 user+reasoning+assistant+user=4)", text2)
	}

	// turn3 客户端回显了 thinking 块 (有签名场景): thinking 转成 reasoning item,
	// 也不能破坏对齐 —— 仍然只发最新 user 1 条。
	req3 := userReq(
		textMsg("user", "REASON hello"),
		thinkingAssistantMsg("先分析问题", "items=2"),
		textMsg("user", "继续"),
		textMsg("assistant", "items=4"),
		textMsg("user", "再来"),
	)
	r3, text3, err := runTurn(t, pool, f, req3)
	if err != nil {
		t.Fatalf("turn3: %v", err)
	}
	if !r3.Delta || r3.SentItems != 1 || r3.TotalItems != 6 {
		t.Fatalf("turn3 回显 thinking 时也应增量发送 1/6, res=%+v", r3)
	}
	if text3 != "items=6" {
		t.Fatalf("turn3 text=%q", text3)
	}
}

// TestResponsesWS_EffortChangeStillDeltaButServiceTierForcesFull 锁定不变式的边界:
// reasoning 可按轮变化保持增量; 链级服务档位变化则退化为全量并给出原因。
func TestResponsesWS_ServiceTierChangeForcesFull(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	req1 := userReq(textMsg("user", "hello"))
	req1.ServiceTier = "flex"
	if _, _, err := runTurn(t, pool, f, req1); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	req2 := userReq(textMsg("user", "hello"), textMsg("assistant", "items=1"), textMsg("user", "next"))
	req2.ServiceTier = "priority"
	r2, text2, err := runTurn(t, pool, f, req2)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if r2.Delta || r2.FullReason != "invariant" || r2.DeltaBlock != "request_invariant_changed" {
		t.Fatalf("服务档位变化应触发不变式全量, res=%+v", r2)
	}
	if text2 != "items=3" {
		t.Fatalf("turn2 text=%q", text2)
	}
	// 新基线建立后下一轮恢复增量。
	req3 := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "next"),
		textMsg("assistant", "items=3"),
		textMsg("user", "after"),
	)
	req3.ServiceTier = "priority"
	r3, _, err := runTurn(t, pool, f, req3)
	if err != nil {
		t.Fatalf("turn3: %v", err)
	}
	if !r3.Delta {
		t.Fatalf("建立新基线后应恢复增量, res=%+v", r3)
	}
}

// TestResponsesWS_BusyWaitReusesSession 锁定短暂排队: 同链并发回合在等待窗口内
// 拿到锁后复用原连接继续增量, 而不是立刻新建临时连接全量。
func TestResponsesWS_BusyWaitReusesSession(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn1: %v", err)
	}

	started := make(chan struct{}, 1)
	f.setTurnDelay(180*time.Millisecond, func() {
		f.setTurnDelay(0, nil)
		select {
		case started <- struct{}{}:
		default:
		}
	})

	slowReq := userReq(textMsg("user", "hello"), textMsg("assistant", "items=1"), textMsg("user", "slow"))
	nextReq := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "slow"),
		textMsg("assistant", "items=3"),
		textMsg("user", "next"),
	)

	type result struct {
		res  ResponsesWSTurnResult
		text string
		err  error
	}
	slowCh := make(chan result, 1)
	go func() {
		r, text, err := runTurn(t, pool, f, slowReq)
		slowCh <- result{r, text, err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("slow 回合未开始")
	}
	nextCh := make(chan result, 1)
	go func() {
		r, text, err := runTurn(t, pool, f, nextReq)
		nextCh <- result{r, text, err}
	}()
	slow := <-slowCh
	next := <-nextCh
	if slow.err != nil || slow.text != "items=3" {
		t.Fatalf("slow 回合失败: text=%q err=%v", slow.text, slow.err)
	}
	if next.err != nil {
		t.Fatalf("next 回合失败: %v", next.err)
	}
	if !next.res.Delta || next.res.BusyWaitMs <= 0 || next.res.BusyFallback || next.res.Ephemeral {
		t.Fatalf("等待后应复用会话增量: res=%+v", next.res)
	}
	if next.text != "items=5" {
		t.Fatalf("next text=%q", next.text)
	}
	if got := atomic.LoadInt32(&f.connections); got != 1 {
		t.Fatalf("连接数=%d, want 1", got)
	}
}

// TestResponsesWS_BusyWaitTimeoutFallsBackEphemeral 锁定排队超时后改走临时连接并
// 上报 BusyFallback/BusyWaitMs。
func TestResponsesWS_BusyWaitTimeoutFallsBackEphemeral(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	pool.busyWait = 20 * time.Millisecond
	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	started := make(chan struct{}, 1)
	f.setTurnDelay(180*time.Millisecond, func() {
		f.setTurnDelay(0, nil)
		select {
		case started <- struct{}{}:
		default:
		}
	})
	type result struct {
		res  ResponsesWSTurnResult
		text string
		err  error
	}
	slowCh := make(chan result, 1)
	go func() {
		r, text, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"), textMsg("assistant", "items=1"), textMsg("user", "slow")))
		slowCh <- result{r, text, err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("slow 回合未开始")
	}
	r2, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"), textMsg("assistant", "items=1"), textMsg("user", "next")))
	slow := <-slowCh
	if slow.err != nil {
		t.Fatalf("slow 回合失败: %v", slow.err)
	}
	if err != nil {
		t.Fatalf("旁路回合失败: %v", err)
	}
	if !r2.BusyFallback || !r2.Ephemeral || r2.BusyWaitMs <= 0 {
		t.Fatalf("等待超时应走临时连接: res=%+v", r2)
	}
	if got := atomic.LoadInt32(&f.connections); got != 2 {
		t.Fatalf("连接数=%d, want 2", got)
	}
}

// TestResponsesWS_CompactionTriggerResetsBaseline 锁定 compaction_trigger 后保留
// 连接但清空增量基线/规范历史, 下一轮以全量重建。
func TestResponsesWS_CompactionTriggerResetsBaseline(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	cfg := f.cfg()
	emit := func(types.StreamDelta) error { return nil }
	spec := func(items ...responsesInputItem) *responsesWSTurnSpec {
		return &responsesWSTurnSpec{
			model:          "deepseek-v4.1-flash",
			promptCacheKey: "sess-test",
			maxOutput:      128,
			fullInput:      items,
		}
	}
	user := func(t string) responsesInputItem { return responsesUserText(t) }
	assistant := func(t string) responsesInputItem { return responsesAssistantText(t) }
	trigger := responsesItem(map[string]any{"type": "compaction_trigger"})

	if r1, err := pool.streamTurn(context.Background(), cfg, spec(user("hello")), emit); err != nil || r1.Delta {
		t.Fatalf("turn1: res=%+v err=%v", r1, err)
	}
	r2, err := pool.streamTurn(context.Background(), cfg, spec(
		user("hello"), assistant("items=1"), user("next"), trigger,
	), emit)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	if !r2.CompactionReset {
		t.Fatalf("应标记 CompactionReset: %+v", r2)
	}
	key := poolKey(cfg, "deepseek-v4.1-flash")
	if h := pool.cachedHistory(key); len(h) != 0 {
		t.Fatalf("compaction 后规范历史应清空, got %d items", len(h))
	}
	sess := pool.lookup(key)
	if sess == nil {
		t.Fatalf("compaction 后应保留连接会话")
	}
	sess.mu.Lock()
	ctxLen, respID := len(sess.ctxItems), sess.respID
	sess.mu.Unlock()
	if ctxLen != 0 || respID != "" {
		t.Fatalf("compaction 后基线应清空: ctx=%d respID=%q", ctxLen, respID)
	}
	r3, err := pool.streamTurn(context.Background(), cfg, spec(
		user("hello"), assistant("items=1"), user("next"), assistant("items=4"), user("after"),
	), emit)
	if err != nil {
		t.Fatalf("turn3: %v", err)
	}
	if r3.Delta || r3.FullReason != "new_context" {
		t.Fatalf("compaction 后下一轮应全量重建: %+v", r3)
	}
	if got := atomic.LoadInt32(&f.connections); got != 1 {
		t.Fatalf("compaction 应保留同一连接, connections=%d", got)
	}
}

// newWSFailureServer 模拟连接成功后立刻关闭/1009 关闭的服务端。
func newWSFailureServer(t *testing.T, mode string, count *int32) *httptest.Server {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		atomic.AddInt32(count, 1)
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		if mode == "toolarge" {
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "too large"),
				time.Now().Add(time.Second))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestResponsesWS_StickyFallbackAfterConnectFailure 锁定建连失败后的粘性 HTTP 回退:
// 同一对话链后续请求直接跳过 WS, 不再反复撞失败端点。
func TestResponsesWS_StickyFallbackAfterConnectFailure(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	pool := NewResponsesWSPool()
	cfg := ResponsesWSConfig{BaseURL: srv.URL, APIKey: "k", SessionID: "sess-sticky"}
	req := userReq(textMsg("user", "hello"))

	res1, err := StreamResponsesWS(context.Background(), pool, cfg, req, nil)
	if err == nil || res1.FailureClass != "connect_failed" {
		t.Fatalf("首次建连应失败并分类 connect_failed: res=%+v err=%v", res1, err)
	}
	res2, err2 := StreamResponsesWS(context.Background(), pool, cfg, req, nil)
	if err2 == nil {
		t.Fatalf("粘性回退应返回跳过错误")
	}
	if !res2.StickyHTTP || res2.FailureClass != "connect_failed" || !strings.Contains(err2.Error(), "sticky_http_fallback") {
		t.Fatalf("第二次应命中粘性回退: res=%+v err=%v", res2, err2)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("粘性回退不应再次建连, hits=%d", got)
	}
}

// TestResponsesWS_StickyAfterStreamFailures 锁定连续流失败达到阈值后启用粘性回退。
func TestResponsesWS_StickyAfterStreamFailures(t *testing.T) {
	var hits int32
	srv := newWSFailureServer(t, "close", &hits)
	pool := NewResponsesWSPool()
	cfg := ResponsesWSConfig{BaseURL: srv.URL, APIKey: "k", SessionID: "sess-fail"}
	req := userReq(textMsg("user", "hello"))
	for i := 0; i < responsesWSMaxStreamFailures; i++ {
		if _, err := StreamResponsesWS(context.Background(), pool, cfg, req, nil); err == nil {
			t.Fatalf("第 %d 次应失败", i+1)
		}
	}
	res, err := StreamResponsesWS(context.Background(), pool, cfg, req, nil)
	if err == nil || !res.StickyHTTP || !strings.Contains(err.Error(), "stream_failures") {
		t.Fatalf("连续失败后应命中粘性回退: res=%+v err=%v", res, err)
	}
	if got := atomic.LoadInt32(&hits); got != responsesWSMaxStreamFailures {
		t.Fatalf("粘性回退不应再次建连, hits=%d", got)
	}
}

// TestResponsesWS_MessageTooLargeSticky 锁定 1009 关闭归类为 message_too_large 并启用粘性回退。
func TestResponsesWS_MessageTooLargeSticky(t *testing.T) {
	var hits int32
	srv := newWSFailureServer(t, "toolarge", &hits)
	pool := NewResponsesWSPool()
	cfg := ResponsesWSConfig{BaseURL: srv.URL, APIKey: "k", SessionID: "sess-large"}
	req := userReq(textMsg("user", "hello"))
	res1, err := StreamResponsesWS(context.Background(), pool, cfg, req, nil)
	if err == nil || res1.FailureClass != "message_too_large" {
		t.Fatalf("1009 应归类 message_too_large: res=%+v err=%v", res1, err)
	}
	res2, err2 := StreamResponsesWS(context.Background(), pool, cfg, req, nil)
	if err2 == nil || !res2.StickyHTTP || !strings.Contains(err2.Error(), "message_too_large") {
		t.Fatalf("1009 后应启用粘性回退: res=%+v err=%v", res2, err2)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("粘性回退不应再次建连, hits=%d", got)
	}
}

// TestResponsesWS_ClassifyFailure 覆盖失败分类的稳定短标签。
func TestResponsesWS_ClassifyFailure(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&ResponsesStreamError{Type: "error", Code: "previous_response_not_found"}, "previous_response_not_found"},
		{&ResponsesStreamError{Type: "error", Code: "websocket_connection_limit_reached"}, "connection_limit"},
		{&ResponsesStreamError{Type: "invalid_request_error", Code: "invalid_request"}, "invalid_request"},
		{&ResponsesStreamError{Type: "invalid_request_error", Code: "context_length_exceeded", Message: "prompt is too long"}, "context_length_exceeded"},
		{&ResponsesStreamError{Type: "error", Code: "prompt_too_long", Message: "prompt too long"}, "context_length_exceeded"},
		{&wsConnError{websocket.ErrReadLimit}, "message_too_large"},
		{context.DeadlineExceeded, "timeout"},
	}
	for _, c := range cases {
		if got := classifyWSFailure(c.err); got != c.want {
			t.Fatalf("classify(%v)=%q, want %q", c.err, got, c.want)
		}
	}
}

// TestResponsesWS_DeltaFirstDiff 验证失配定位只给下标和类型标签。
func TestResponsesWS_DeltaFirstDiff(t *testing.T) {
	prefix := []responsesInputItem{responsesUserText("a"), responsesAssistantText("b")}
	full := []responsesInputItem{responsesUserText("a"), responsesUserText("changed")}
	got := responsesDeltaFirstDiff(prefix, full)
	if !strings.Contains(got, "idx=1") || !strings.Contains(got, "prev=message.assistant") || !strings.Contains(got, "full=message.user") {
		t.Fatalf("first diff=%q", got)
	}
	// function_call 失配给出安全的字段级诊断: 只含字段/键名/长度，不含参数值。
	fcPrefix := []responsesInputItem{responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"Edit","arguments":"{\"secret_text\":\"TOP_SECRET\"}"}`)}}
	fcFull := []responsesInputItem{responsesInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"Edit","arguments":"{\"secret_text\":\"TOP_SECRET\",\"replace_all\":false}"}`)}}
	gotFC := responsesDeltaFirstDiff(fcPrefix, fcFull)
	if !strings.Contains(gotFC, "arguments=neq") || !strings.Contains(gotFC, "keys_b=replace_all") || !strings.Contains(gotFC, "call_id=eq") || !strings.Contains(gotFC, "name=eq") {
		t.Fatalf("function_call diff=%q", gotFC)
	}
	if strings.Contains(gotFC, "TOP_SECRET") {
		t.Fatalf("诊断不应泄漏参数内容: %q", gotFC)
	}
}

// TestResponsesWS_EvictedWaiterNeverSendsDelta 锁定 sweep 摘表与等待锁之间的
// TOCTOU：上一轮持锁时 sweep 摘表但 TryLock 失败，上一轮收尾关闭连接后，等待中
// 的调用方拿到锁必须发现会话已失效并改走临时连接全量，不能用旧的 respID/ctxItems
// 先算增量再被 reconnect 清空，最终发出 previous_response_id="" 的纯增量帧。
func TestResponsesWS_EvictedWaiterNeverSendsDelta(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	pool.busyWait = 2 * time.Second
	waiterReady := make(chan struct{}, 1)
	pool.onBusyWait = func() {
		select {
		case waiterReady <- struct{}{}:
		default:
		}
	}
	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn1: %v", err)
	}

	started := make(chan struct{}, 1)
	f.setTurnDelay(250*time.Millisecond, func() {
		f.setTurnDelay(0, nil)
		select {
		case started <- struct{}{}:
		default:
		}
	})
	slowReq := userReq(textMsg("user", "hello"), textMsg("assistant", "items=1"), textMsg("user", "slow"))
	nextReq := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "slow"),
		textMsg("assistant", "items=3"),
		textMsg("user", "next"),
	)
	type result struct {
		res  ResponsesWSTurnResult
		text string
		err  error
	}
	slowCh := make(chan result, 1)
	go func() {
		r, text, err := runTurn(t, pool, f, slowReq)
		slowCh <- result{r, text, err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("slow 回合未开始")
	}

	nextCh := make(chan result, 1)
	go func() {
		r, text, err := runTurn(t, pool, f, nextReq)
		nextCh <- result{r, text, err}
	}()
	// 等 next 完成 lookup 并进入 acquireSessionLock 排队, 不用固定 sleep。
	select {
	case <-waiterReady:
	case <-time.After(3 * time.Second):
		t.Fatalf("next 未进入等待会话锁")
	}

	// 容量淘汰摘表：slow 仍持锁，sweep 的 TryLock 失败，不会立即关连接。
	pool.maxSess = 0
	pool.sweep()

	slow := <-slowCh
	if slow.err != nil || slow.text != "items=3" {
		t.Fatalf("slow 回合失败: text=%q err=%v", slow.text, slow.err)
	}
	next := <-nextCh
	if next.err != nil {
		t.Fatalf("next 回合失败: %v", next.err)
	}
	if next.res.Delta || next.res.FullReason != "evicted" || !next.res.Ephemeral {
		t.Fatalf("被淘汰会话的等待者应改走临时连接全量: res=%+v", next.res)
	}
	if next.text != "items=5" {
		t.Fatalf("next text=%q, want items=5（历史不能丢）", next.text)
	}
	frames := f.snapshot()
	if len(frames) < 3 {
		t.Fatalf("frames=%d, want >=3", len(frames))
	}
	last := frames[len(frames)-1]
	if last.PreviousResponseID != "" || len(last.Input) != 5 {
		t.Fatalf("最终帧应为全量 5 items 且无 previous_response_id: prev=%q input=%d",
			last.PreviousResponseID, len(last.Input))
	}
}

// TestResponsesWS_RunTurnReconnectForcesFull 锁定 runTurn 的纵深防御：即使调用方
// 误传 deltaMode 而 sess.conn 为 nil，reconnect 清空上下文后也必须降级全量，
// 不能发送无 previous_response_id 的增量帧。
func TestResponsesWS_RunTurnReconnectForcesFull(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()
	req := userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "next"),
	)
	rreq, err := anthropicToResponses(req, false)
	if err != nil {
		t.Fatalf("anthropicToResponses: %v", err)
	}
	spec := &responsesWSTurnSpec{
		model:          rreq.Model,
		instructions:   rreq.Instructions,
		tools:          rreq.Tools,
		maxOutput:      rreq.MaxOutputTokens,
		reasoning:      rreq.Reasoning,
		serviceTier:    rreq.ServiceTier,
		store:          rreq.Store,
		include:        rreq.Include,
		fullInput:      rreq.Input,
		inputReasoning: countReasoningItems(rreq.Input),
	}
	if len(spec.fullInput) != 3 {
		t.Fatalf("fullInput=%d, want 3", len(spec.fullInput))
	}
	sess := &responsesWSSession{
		respID:    "resp_stale",
		ctxItems:  append([]responsesInputItem(nil), spec.fullInput[:2]...),
		invariant: spec.requestInvariant(),
	}
	var text strings.Builder
	res, committed, err := pool.runTurn(context.Background(), sess, f.cfg(), spec,
		true, spec.fullInput[2:], spec.fullInput[:2],
		func(d types.StreamDelta) error {
			if d.Delta != nil {
				text.WriteString(d.Delta.Text)
			}
			return nil
		})
	if err != nil {
		t.Fatalf("runTurn: %v", err)
	}
	if !committed || res.Delta || res.FullReason != "reconnect" || res.DeltaBlock != "connection_lost" {
		t.Fatalf("reconnect 后应强制全量: res=%+v", res)
	}
	if text.String() != "items=3" {
		t.Fatalf("text=%q, want items=3（历史不能丢）", text.String())
	}
	frames := f.snapshot()
	if len(frames) != 1 {
		t.Fatalf("frames=%d, want 1", len(frames))
	}
	if frames[0].PreviousResponseID != "" || len(frames[0].Input) != 3 {
		t.Fatalf("帧应为全量 3 items 且无 previous_response_id: prev=%q input=%d",
			frames[0].PreviousResponseID, len(frames[0].Input))
	}
}

// TestResponsesWS_PromptTooLongNoRetry: 上下文超限时既不能重建连接全量重试,
// 也不能回退 HTTP (同一份超长上下文再打一遍只会放大故障), 且错误必须可被
// IsPromptTooLongError 识别供上层紧急压缩。
func TestResponsesWS_PromptTooLongNoRetry(t *testing.T) {
	f := newFakeConsole(t)
	pool := NewResponsesWSPool()

	// 首轮成功建立会话; 第二轮上游对增量帧返回 context_length_exceeded。
	if _, _, err := runTurn(t, pool, f, userReq(textMsg("user", "hello"))); err != nil {
		t.Fatalf("turn1: %v", err)
	}
	f.setFail("context_length_exceeded", "prompt is too long: maximum context length exceeded")
	res, _, err := runTurn(t, pool, f, userReq(
		textMsg("user", "hello"),
		textMsg("assistant", "items=1"),
		textMsg("user", "again"),
	))
	if err == nil || !IsPromptTooLongError(err) {
		t.Fatalf("want prompt-too-long error, got %v", err)
	}
	if res.FailureClass != "context_length_exceeded" {
		t.Fatalf("failure class=%q, want context_length_exceeded", res.FailureClass)
	}
	if got := len(f.snapshot()); got != 2 {
		t.Fatalf("PTL 不应全量重试: frames=%d, want 2 (turn1 + turn2)", got)
	}
	if got := atomic.LoadInt32(&f.connections); got != 1 {
		t.Fatalf("PTL 不应重建连接: connections=%d, want 1", got)
	}
}

// TestResponsesWSClient_PromptTooLongNoHTTPFallback: Client 流式/非流式 WS 分支
// 收到 PTL 时都不再回退 HTTP, 即使 RetryStatuses 显式包含 400。
func TestResponsesWSClient_PromptTooLongNoHTTPFallback(t *testing.T) {
	f := newFakeConsole(t)
	f.setFail("context_length_exceeded", "prompt is too long: too many tokens")
	c := NewClient(f.server.URL, "k", "m")
	c.Protocol = ProtocolOpenAIResponsesWS
	c.WSPool = NewResponsesWSPool()
	c.RetryStatuses = []int{400, 500, 502, 503, 529}
	eventCh, errCh := c.StreamMessage(context.Background(),
		[]types.APIMessage{textMsg("user", "hi")}, nil, nil, 64)
	var gotErr error
	evCh, erCh := eventCh, errCh
	for evCh != nil || erCh != nil {
		select {
		case _, ok := <-evCh:
			if !ok {
				evCh = nil
			}
		case err, ok := <-erCh:
			if !ok {
				erCh = nil
				continue
			}
			if err != nil {
				gotErr = err
			}
		}
	}
	if gotErr == nil || !IsPromptTooLongError(gotErr) {
		t.Fatalf("stream want prompt-too-long error, got %v", gotErr)
	}
	if got := len(f.snapshot()); got != 1 {
		t.Fatalf("stream PTL 不应重试: frames=%d, want 1", got)
	}
	if got := atomic.LoadInt32(&f.httpRequests); got != 1 {
		t.Fatalf("stream PTL 不应回退 HTTP: http requests=%d, want 1", got)
	}

	f2 := newFakeConsole(t)
	f2.setFail("context_length_exceeded", "prompt is too long: too many tokens")
	c2 := NewClient(f2.server.URL, "k", "m")
	c2.Protocol = ProtocolOpenAIResponsesWS
	c2.WSPool = NewResponsesWSPool()
	c2.RetryStatuses = []int{400, 500, 502, 503, 529}
	if _, err := c2.SendMessage(context.Background(),
		[]types.APIMessage{textMsg("user", "hi")}, nil, nil, 64); err == nil || !IsPromptTooLongError(err) {
		t.Fatalf("non-stream want prompt-too-long error, got %v", err)
	}
	if got := len(f2.snapshot()); got != 1 {
		t.Fatalf("non-stream PTL 不应重试: frames=%d, want 1", got)
	}
	if got := atomic.LoadInt32(&f2.httpRequests); got != 1 {
		t.Fatalf("non-stream PTL 不应回退 HTTP: http requests=%d, want 1", got)
	}
}
