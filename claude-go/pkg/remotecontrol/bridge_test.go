package remotecontrol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// wp4PipeClient 是测试侧简易 MCP stdio 对端（net.Pipe 按行 JSON-RPC）。
type wp4PipeClient struct {
	connIn  net.Conn // 写请求给 server stdin
	connOut net.Conn // 从 server stdout 读响应
	br      *bufio.Reader
}

func wp4StartMCPPipe(t *testing.T, opts MCPServerOptions) (*wp4PipeClient, chan error) {
	t.Helper()
	inServer, inClient := net.Pipe()
	outServer, outClient := net.Pipe()

	errCh := make(chan error, 1)
	go func() {
		err := RunMCPStdio(inServer, outServer, opts)
		errCh <- err
		_ = inServer.Close()
		_ = outServer.Close()
	}()

	pc := &wp4PipeClient{connIn: inClient, connOut: outClient, br: bufio.NewReader(outClient)}
	t.Cleanup(func() {
		_ = inClient.Close()
		_ = outClient.Close()
		select {
		case <-errCh:
		case <-time.After(3 * time.Second):
			t.Errorf("RunMCPStdio did not exit after pipe close")
		}
	})
	return pc, errCh
}

func (pc *wp4PipeClient) sendRaw(t *testing.T, s string) {
	t.Helper()
	_ = pc.connIn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(pc.connIn, s+"\n"); err != nil {
		t.Fatalf("write MCP line: %v", err)
	}
	_ = pc.connIn.SetWriteDeadline(time.Time{})
}

func (pc *wp4PipeClient) sendMsg(t *testing.T, v map[string]any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal MCP msg: %v", err)
	}
	pc.sendRaw(t, string(b))
}

func (pc *wp4PipeClient) readMsg(t *testing.T, timeout time.Duration) map[string]any {
	t.Helper()
	_ = pc.connOut.SetReadDeadline(time.Now().Add(timeout))
	line, err := pc.br.ReadBytes('\n')
	_ = pc.connOut.SetReadDeadline(time.Time{})
	if err != nil {
		t.Fatalf("read MCP line: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatalf("unmarshal MCP line %q: %v", string(line), err)
	}
	return m
}

func (pc *wp4PipeClient) tryCallTool(id any, name string, args map[string]any) (map[string]any, error) {
	b, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	})
	if err != nil {
		return nil, err
	}
	_ = pc.connIn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(pc.connIn, string(b)+"\n"); err != nil {
		return nil, err
	}
	_ = pc.connIn.SetWriteDeadline(time.Time{})
	for i := 0; i < 20; i++ {
		_ = pc.connOut.SetReadDeadline(time.Now().Add(5 * time.Second))
		line, err := pc.br.ReadBytes('\n')
		_ = pc.connOut.SetReadDeadline(time.Time{})
		if err != nil {
			return nil, err
		}
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			return nil, err
		}
		if fmt.Sprint(m["id"]) == fmt.Sprint(id) {
			return m, nil
		}
	}
	return nil, fmt.Errorf("no matching response for id %v", id)
}

func (pc *wp4PipeClient) callTool(t *testing.T, id any, name string, args map[string]any) map[string]any {
	t.Helper()
	m, err := pc.tryCallTool(id, name, args)
	if err != nil {
		t.Fatalf("callTool %v: %v", id, err)
	}
	return m
}

func wp4ExtractSingleText(t *testing.T, resp map[string]any, wantNoErr bool) (map[string]any, map[string]any) {
	t.Helper()
	if errObj, ok := resp["error"]; ok && errObj != nil {
		t.Fatalf("unexpected JSON-RPC error: %v", errObj)
	}
	result, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result object: %+v", resp)
	}
	if _, hasSC := result["structuredContent"]; hasSC {
		t.Fatalf("MCP result must NOT contain structuredContent: %+v", result)
	}
	isErr, _ := result["isError"].(bool)
	if wantNoErr && isErr {
		t.Fatalf("expected isError:false, got true: %+v", result)
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("expected exactly 1 content block, got %+v", result["content"])
	}
	block, ok := content[0].(map[string]any)
	if !ok || block["type"] != "text" {
		t.Fatalf("content[0] must be type=text: %+v", content[0])
	}
	textStr, ok := block["text"].(string)
	if !ok {
		t.Fatalf("content[0].text must be string: %+v", block["text"])
	}
	var inner map[string]any
	if err := json.Unmarshal([]byte(textStr), &inner); err != nil {
		t.Fatalf("text is not JSON string: %q (%v)", textStr, err)
	}
	return result, inner
}

func TestWP4MCPToolsListAndPermissionGoldenShape(t *testing.T) {
	const token = "mcp-loopback-token-001"
	b, _, _ := wp4NewBroker(t, "sess-mcp-golden", nil)

	srv := NewInternalServer(InternalServerDeps{
		TokenFunc: func(string) (string, error) { return token, nil },
		BrokerFunc: func(sid string) Broker {
			if sid == "sess-mcp-golden" {
				return b
			}
			return nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx, 0); err != nil {
		t.Fatalf("Start internal server: %v", err)
	}
	defer srv.Close()

	logPath := filepath.Join(t.TempDir(), "mcp.log")
	pc, _ := wp4StartMCPPipe(t, MCPServerOptions{
		SessionID:   "sess-mcp-golden",
		BridgeURL:   srv.URL() + "/", // 带尾部斜杠也要归一化
		BridgeToken: token,
		LogFile:     logPath,
		Slice:       50 * time.Millisecond,
		PermTimeout: 5 * time.Second,
	})

	// initialize
	pc.sendMsg(t, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}},
	})
	initResp := pc.readMsg(t, 2*time.Second)
	if initResp["id"] != float64(1) {
		t.Fatalf("initialize id must echo raw number: %+v", initResp)
	}
	res := initResp["result"].(map[string]any)
	if res["protocolVersion"] != "2024-11-05" || res["serverInfo"].(map[string]any)["name"] != "rc" {
		t.Fatalf("initialize shape wrong: %+v", res)
	}
	caps, ok := res["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("missing capabilities: %+v", res)
	}
	if _, hasTools := caps["tools"]; !hasTools {
		t.Fatalf("capabilities.tools missing: %+v", caps)
	}

	// notifications/initialized：绝不回包。紧接着发 ping，下一行必须是 ping 的响应。
	pc.sendMsg(t, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	pc.sendMsg(t, map[string]any{"jsonrpc": "2.0", "id": "ping-id-str", "method": "ping"})
	pingResp := pc.readMsg(t, 2*time.Second)
	if pingResp["id"] != "ping-id-str" {
		t.Fatalf("notification produced a response or ping mismatch: %+v", pingResp)
	}
	if pm, ok := pingResp["result"].(map[string]any); !ok || len(pm) != 0 {
		t.Fatalf("ping result must be {}: %+v", pingResp)
	}

	// 未知 method 带 id → -32601。
	pc.sendMsg(t, map[string]any{"jsonrpc": "2.0", "id": 7, "method": "foo/bar"})
	unknownResp := pc.readMsg(t, 2*time.Second)
	errObj, ok := unknownResp["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32601) {
		t.Fatalf("expected -32601 for unknown method: %+v", unknownResp)
	}

	// shutdown 带 id → 回复 {result:{}}（不退出测试进程）。
	pc.sendMsg(t, map[string]any{"jsonrpc": "2.0", "id": "sd", "method": "shutdown"})
	sdResp := pc.readMsg(t, 2*time.Second)
	if sdResp["id"] != "sd" {
		t.Fatalf("shutdown response wrong: %+v", sdResp)
	}

	// 解析失败的行 → -32700 Parse error，且继续服务后续请求。
	pc.sendRaw(t, `{not-valid-json`)
	parseResp := pc.readMsg(t, 2*time.Second)
	if parseResp["error"].(map[string]any)["code"] != float64(-32700) {
		t.Fatalf("expected -32700 Parse error: %+v", parseResp)
	}

	// tools/list 两个工具 schema。
	toolsResp := pc.callTool(t, 99, "__unused__", map[string]any{}) // 先验证未知工具 isError:true
	if toolsResp["result"].(map[string]any)["isError"] != true {
		t.Fatalf("unknown tool must return isError:true: %+v", toolsResp)
	}

	pc.sendMsg(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"})
	listMsg := pc.readMsg(t, 2*time.Second)
	tools := listMsg["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools/list should have 2 tools, got %d", len(tools))
	}
	t0 := tools[0].(map[string]any)
	t1 := tools[1].(map[string]any)
	if t0["name"] != "permission_prompt" || t1["name"] != "ask_user_question" {
		t.Fatalf("unexpected tool names: %v, %v", t0["name"], t1["name"])
	}
	t0Schema := t0["inputSchema"].(map[string]any)
	if req, ok := t0Schema["required"].([]any); !ok || len(req) != 1 || req[0] != "tool_name" {
		t.Fatalf("permission_prompt required wrong: %+v", t0Schema)
	}
	t1Schema := t1["inputSchema"].(map[string]any)
	if req, ok := t1Schema["required"].([]any); !ok || len(req) != 1 || req[0] != "questions" {
		t.Fatalf("ask_user_question required wrong: %+v", t1Schema)
	}
	if !strings.Contains(t1["description"].(string), "In this headless session the built-in AskUserQuestion tool is unavailable, so use THIS tool instead whenever you would have used it.") {
		t.Fatalf("ask_user_question description missing headless hint: %v", t1["description"])
	}

	// 1) permission_prompt allow 带 updatedInput（前缀名 rc__permission_prompt 也兼容）。
	pc.sendMsg(t, map[string]any{
		"jsonrpc": "2.0", "id": "call-allow", "method": "tools/call",
		"params": map[string]any{
			"name": "rc__permission_prompt",
			"arguments": map[string]any{
				"tool_name": "Bash", "input": map[string]any{"command": "echo hi"}, "tool_use_id": "tu_1",
			},
		},
	})
	wp4WaitFor(t, 3*time.Second, func() bool {
		p, _ := b.Pending()
		return len(p) == 1 && p[0].ToolUseID == "tu_1"
	})
	p, _ := b.Pending()
	if err := b.ResolvePermission(p[0].ID, true, "", json.RawMessage(`{"command":"echo safe"}`), false); err != nil {
		t.Fatalf("resolve allow: %v", err)
	}
	allowMsg := pc.readMsg(t, 3*time.Second)
	if allowMsg["id"] != "call-allow" {
		t.Fatalf("allow response id mismatch: %+v", allowMsg)
	}
	_, allowBody := wp4ExtractSingleText(t, allowMsg, true)
	if allowBody["behavior"] != "allow" {
		t.Fatalf("allow text behavior wrong: %+v", allowBody)
	}
	uiMap, ok := allowBody["updatedInput"].(map[string]any)
	if !ok || uiMap["command"] != "echo safe" {
		t.Fatalf("allow updatedInput missing/wrong: %+v", allowBody)
	}

	// 2) permission_prompt deny 超长 message (>2000 中文字符) → 截断到 ≤2000 runes，isError=false。
	pc.sendMsg(t, map[string]any{
		"jsonrpc": "2.0", "id": "call-deny", "method": "tools/call",
		"params": map[string]any{
			"name": "permission_prompt",
			"arguments": map[string]any{
				"tool_name": "Bash", "input": map[string]any{"command": "rm -rf /"}, "tool_use_id": "tu_2",
			},
		},
	})
	wp4WaitFor(t, 3*time.Second, func() bool {
		p, _ := b.Pending()
		return len(p) == 1 && p[0].ToolUseID == "tu_2"
	})
	p, _ = b.Pending()
	longMsg := strings.Repeat("重", 2500)
	if err := b.ResolvePermission(p[0].ID, false, longMsg, nil, false); err != nil {
		t.Fatalf("resolve deny: %v", err)
	}
	denyMsg := pc.readMsg(t, 3*time.Second)
	_, denyBody := wp4ExtractSingleText(t, denyMsg, true)
	if denyBody["behavior"] != "deny" {
		t.Fatalf("deny text behavior wrong: %+v", denyBody)
	}
	msgStr, _ := denyBody["message"].(string)
	if utf8.RuneCountInString(msgStr) != MaxDenyMessageLen {
		t.Fatalf("deny message rune count = %d, want %d", utf8.RuneCountInString(msgStr), MaxDenyMessageLen)
	}

	// 3) permission_prompt always=true → allow text 携带 addRules 格式的 updatedPermissions 数组。
	pc.sendMsg(t, map[string]any{
		"jsonrpc": "2.0", "id": "call-always", "method": "tools/call",
		"params": map[string]any{
			"name":      "mcp__rc__permission_prompt",
			"arguments": map[string]any{"tool_name": "Bash", "input": map[string]any{"command": "ls"}},
		},
	})
	wp4WaitFor(t, 3*time.Second, func() bool { p, _ := b.Pending(); return len(p) == 1 })
	p, _ = b.Pending()
	if err := b.ResolvePermission(p[0].ID, true, "", nil, true); err != nil {
		t.Fatalf("resolve always: %v", err)
	}
	alwaysMsg := pc.readMsg(t, 3*time.Second)
	_, alwaysBody := wp4ExtractSingleText(t, alwaysMsg, true)
	up, ok := alwaysBody["updatedPermissions"].([]any)
	if !ok || len(up) != 1 || up[0].(map[string]any)["type"] != "addRules" {
		t.Fatalf("always allow must include addRules updatedPermissions array: %+v", alwaysBody)
	}

	// 4) ask_user_question 成功 → {"answers":[...]} 单 text 块。
	pc.sendMsg(t, map[string]any{
		"jsonrpc": "2.0", "id": "call-ask-ok", "method": "tools/call",
		"params": map[string]any{
			"name": "ask_user_question",
			"arguments": map[string]any{
				"questions": []any{map[string]any{"question": "选哪个环境？", "header": "环境", "options": []any{map[string]any{"label": "dev"}}}},
			},
		},
	})
	wp4WaitFor(t, 3*time.Second, func() bool { _, q := b.Pending(); return len(q) == 1 })
	_, qs := b.Pending()
	answersJSON := json.RawMessage(`[{"question":"选哪个环境？","answers":["dev"]}]`)
	if err := b.ResolveQuestion(qs[0].ID, answersJSON, false, ""); err != nil {
		t.Fatalf("resolve question: %v", err)
	}
	askOkMsg := pc.readMsg(t, 3*time.Second)
	_, askOkBody := wp4ExtractSingleText(t, askOkMsg, true)
	ansArr, ok := askOkBody["answers"].([]any)
	if !ok || len(ansArr) != 1 || askOkBody["cancelled"] == true {
		t.Fatalf("ask success body wrong: %+v", askOkBody)
	}

	// 5) ask_user_question 取消 → {"cancelled":true,"message":...}。
	pc.sendMsg(t, map[string]any{
		"jsonrpc": "2.0", "id": "call-ask-cancel", "method": "tools/call",
		"params": map[string]any{
			"name":      "mcp__rc__ask_user_question",
			"arguments": map[string]any{"questions": []any{map[string]any{"question": "继续？"}}},
		},
	})
	wp4WaitFor(t, 3*time.Second, func() bool { _, q := b.Pending(); return len(q) == 1 })
	_, qs = b.Pending()
	if err := b.ResolveQuestion(qs[0].ID, nil, true, ""); err != nil {
		t.Fatalf("cancel question: %v", err)
	}
	askCancelMsg := pc.readMsg(t, 3*time.Second)
	_, askCancelBody := wp4ExtractSingleText(t, askCancelMsg, true)
	if askCancelBody["cancelled"] != true || askCancelBody["message"] == "" || askCancelBody["message"] == nil {
		t.Fatalf("ask cancel body wrong: %+v", askCancelBody)
	}

	// 日志文件存在且不含 token。
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mcp log: %v", err)
	}
	if strings.Contains(string(logBytes), token) {
		t.Fatal("MCP log file leaked bridge token!")
	}
}

func TestWP4MCPStdinEOFUnblocksLongPoll(t *testing.T) {
	b, _, _ := wp4NewBroker(t, "sess-eof", nil)
	srv := NewInternalServer(InternalServerDeps{
		TokenFunc:  func(string) (string, error) { return "tok-eof", nil },
		BrokerFunc: func(string) Broker { return b },
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx, 0); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	inServer, inClient := net.Pipe()
	outServer, outClient := net.Pipe()
	defer func() {
		_ = outServer.Close()
		_ = outClient.Close()
	}()
	go func() {
		_, _ = io.Copy(io.Discard, outClient)
	}()
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunMCPStdio(inServer, outServer, MCPServerOptions{
			SessionID: "sess-eof", BridgeURL: srv.URL(), BridgeToken: "tok-eof",
			Slice: 25 * time.Second, PermTimeout: 15 * time.Minute,
		})
	}()

	_, _ = io.WriteString(inClient, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"permission_prompt","arguments":{"tool_name":"Bash"}}}`+"\n")
	wp4WaitFor(t, 3*time.Second, func() bool { p, _ := b.Pending(); return len(p) == 1 })

	t0 := time.Now()
	_ = inClient.Close() // stdin EOF
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("RunMCPStdio returned err on EOF: %v", err)
		}
		if d := time.Since(t0); d > 1*time.Second {
			t.Fatalf("RunMCPStdio EOF took too long to exit: %s", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunMCPStdio did not exit on stdin EOF during in-flight permission_prompt")
	}
}

func TestWP4MCPBridgeSliceRetrySameRequestIDAndDowntime(t *testing.T) {
	const token = "slice-token"
	t.Run("slice-retry-same-requestId", func(t *testing.T) {
		var mu sync.Mutex
		var reqIDs []string
		var sids []string
		count := 0

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/internal/rc/permission" || r.Header.Get("x-rc-token") != token {
				http.Error(w, "bad auth/path", http.StatusUnauthorized)
				return
			}
			b, _ := io.ReadAll(r.Body)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			mu.Lock()
			count++
			n := count
			reqIDs = append(reqIDs, fmt.Sprint(m["requestId"]))
			sids = append(sids, fmt.Sprint(m["sessionId"]))
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			if n <= 2 {
				_, _ = w.Write([]byte(`{"behavior":"retry","retry":true}`))
				return
			}
			_, _ = w.Write([]byte(`{"behavior":"allow","updatedInput":{"command":"ok"}}`))
		}))
		defer ts.Close()

		pc, _ := wp4StartMCPPipe(t, MCPServerOptions{
			SessionID: "sess-slice-retry", BridgeURL: ts.URL, BridgeToken: token,
			Slice: 30 * time.Millisecond, PermTimeout: 5 * time.Second,
		})
		resp := pc.callTool(t, "sr-1", "permission_prompt", map[string]any{
			"tool_name": "Bash", "input": map[string]any{"command": "echo"},
		})
		_, body := wp4ExtractSingleText(t, resp, true)
		if body["behavior"] != "allow" {
			t.Fatalf("expected allow after slice retries, got %+v", body)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(reqIDs) < 3 {
			t.Fatalf("expected >=3 HTTP requests across slice retries, got %d", len(reqIDs))
		}
		for i := range reqIDs {
			if reqIDs[i] == "" || reqIDs[i] != reqIDs[0] {
				t.Fatalf("requestId changed across slice retries: %v", reqIDs)
			}
			if sids[i] != "sess-slice-retry" {
				t.Fatalf("sessionId mismatch on slice retry: %v", sids)
			}
		}
	})

	t.Run("downtime-recovers-within-budget", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close() // 先拿到一个未监听端口（真实 connection refused）

		pc, _ := wp4StartMCPPipe(t, MCPServerOptions{
			SessionID: "sess-down-recover", BridgeURL: "http://" + addr, BridgeToken: token,
			Slice: 50 * time.Millisecond, PermTimeout: 10 * time.Second, DowntimeBudget: 3 * time.Second,
		})

		resCh := make(chan map[string]any, 1)
		errChCall := make(chan error, 1)
		go func() {
			m, err := pc.tryCallTool("down-rec-1", "permission_prompt", map[string]any{"tool_name": "Bash"})
			if err != nil {
				errChCall <- err
				return
			}
			resCh <- m
		}()

		// 确认在断线窗口内尚未返回，然后稍后恢复 listener。
		time.Sleep(250 * time.Millisecond)
		ln2, err := net.Listen("tcp4", addr)
		if err != nil {
			t.Fatalf("re-listen %s failed: %v", addr, err)
		}
		srv2 := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"behavior":"allow"}`))
		})}
		defer func() {
			_ = srv2.Close()
			_ = ln2.Close()
		}()
		go func() { _ = srv2.Serve(ln2) }()

		select {
		case resp := <-resCh:
			_, body := wp4ExtractSingleText(t, resp, true)
			if body["behavior"] != "allow" {
				t.Fatalf("expected allow after bridge recovered, got %+v", body)
			}
		case <-time.After(3 * time.Second):
			select {
			case e := <-errChCall:
				t.Fatalf("call failed: %v", e)
			default:
			}
			t.Fatal("did not recover within downtime budget")
		}
	})

	t.Run("downtime-exhausted-fails-closed-deny", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close() // 永不重启监听 → 一直 connection refused

		pc, _ := wp4StartMCPPipe(t, MCPServerOptions{
			SessionID: "sess-down-fail", BridgeURL: "http://" + addr, BridgeToken: token,
			Slice: 50 * time.Millisecond, PermTimeout: 10 * time.Second, DowntimeBudget: 150 * time.Millisecond,
		})
		t0 := time.Now()
		resp := pc.callTool(t, "down-fail-1", "permission_prompt", map[string]any{"tool_name": "Bash"})
		elapsed := time.Since(t0)
		_, body := wp4ExtractSingleText(t, resp, true)
		if body["behavior"] != "deny" {
			t.Fatalf("bridge down beyond budget MUST fail-closed deny, got %+v", body)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("downtime budget 150ms took too long to give up: %s", elapsed)
		}
	})
}

func TestWP4MCPBridgeTokenFile401Reload(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "bridge.token")
	if err := os.WriteFile(tokenPath, []byte("old-token\n"), 0600); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("x-rc-token")
		if got == "old-token" {
			// 模拟运维轮换：改 token 文件并回 401 促使客户端重读文件。
			_ = os.WriteFile(tokenPath, []byte("new-rotated-token\n"), 0600)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if got != "new-rotated-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"behavior":"allow"}`))
	}))
	defer ts.Close()

	pc, _ := wp4StartMCPPipe(t, MCPServerOptions{
		SessionID: "sess-rotate", BridgeURL: ts.URL, TokenFile: tokenPath,
		Slice: 30 * time.Millisecond, PermTimeout: 5 * time.Second,
	})
	resp := pc.callTool(t, "rot-1", "permission_prompt", map[string]any{"tool_name": "Bash"})
	_, body := wp4ExtractSingleText(t, resp, true)
	if body["behavior"] != "allow" {
		t.Fatalf("expected token reload on 401 to succeed: %+v", body)
	}
}

func TestWP4HTTPInteractorApproveAndAsk(t *testing.T) {
	const token = "http-interactor-token"
	b, _, _ := wp4NewBroker(t, "sess-hi", nil)

	srv := NewInternalServer(InternalServerDeps{
		TokenFunc:  func(string) (string, error) { return token, nil },
		BrokerFunc: func(sid string) Broker { return b },
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer srv.Close()

	inter := NewHTTPInteractor(srv.URL(), "sess-hi", token)

	// Approve allow。
	type decRes struct {
		d   ApprovalDecision
		err error
	}
	permCh := make(chan decRes, 1)
	go func() {
		d, err := inter.Approve(context.Background(), ApprovalRequest{
			RequestID: "hi-allow-1", ToolName: "Bash", Input: json.RawMessage(`{"command":"echo hi"}`),
		})
		permCh <- decRes{d: d, err: err}
	}()
	wp4WaitFor(t, 3*time.Second, func() bool { p, _ := b.Pending(); return len(p) == 1 })
	if err := b.ResolvePermission("hi-allow-1", true, "", json.RawMessage(`{"command":"echo hi2"}`), false); err != nil {
		t.Fatalf("resolve allow: %v", err)
	}
	r := <-permCh
	if r.err != nil || !r.d.Allow || !bytes.Contains(r.d.UpdatedInput, []byte("echo hi2")) {
		t.Fatalf("HTTPInteractor Approve allow failed: %+v err=%v", r.d, r.err)
	}

	// Approve deny。
	denyCh := make(chan decRes, 1)
	go func() {
		d, err := inter.Approve(context.Background(), ApprovalRequest{
			RequestID: "hi-deny-1", ToolName: "Bash", Input: json.RawMessage(`{"command":"rm"}`),
		})
		denyCh <- decRes{d: d, err: err}
	}()
	wp4WaitFor(t, 3*time.Second, func() bool { p, _ := b.Pending(); return len(p) == 1 })
	if err := b.ResolvePermission("hi-deny-1", false, "用户禁止执行该命令", nil, false); err != nil {
		t.Fatalf("resolve deny: %v", err)
	}
	r = <-denyCh
	if r.err != nil || r.d.Allow || r.d.Message != "用户禁止执行该命令" {
		t.Fatalf("HTTPInteractor Approve deny failed: %+v err=%v", r.d, r.err)
	}

	// Ask answers 与 cancel。
	type askRes struct {
		d   AskDecision
		err error
	}
	askOkCh := make(chan askRes, 1)
	go func() {
		d, err := inter.Ask(context.Background(), AskRequest{
			RequestID: "hi-ask-1", Questions: json.RawMessage(`[{"question":"选？","options":[{"label":"A"}]}]`),
		})
		askOkCh <- askRes{d: d, err: err}
	}()
	wp4WaitFor(t, 3*time.Second, func() bool { _, q := b.Pending(); return len(q) == 1 })
	ansRaw := json.RawMessage(`[{"question":"选？","answers":["A"]}]`)
	if err := b.ResolveQuestion("hi-ask-1", ansRaw, false, ""); err != nil {
		t.Fatalf("resolve ask: %v", err)
	}
	ra := <-askOkCh
	if ra.err != nil || ra.d.Cancelled || !bytes.Equal(bytes.TrimSpace(ra.d.Answers), ansRaw) {
		t.Fatalf("HTTPInteractor Ask answers failed: %+v err=%v", ra.d, ra.err)
	}

	askCancelCh := make(chan askRes, 1)
	go func() {
		d, err := inter.Ask(context.Background(), AskRequest{
			RequestID: "hi-ask-cancel", Questions: json.RawMessage(`[{"question":"继续？","options":[{"label":"Y"}]}]`),
		})
		askCancelCh <- askRes{d: d, err: err}
	}()
	wp4WaitFor(t, 3*time.Second, func() bool { _, q := b.Pending(); return len(q) == 1 })
	if err := b.ResolveQuestion("hi-ask-cancel", nil, true, "用户跳过"); err != nil {
		t.Fatalf("resolve ask cancel: %v", err)
	}
	ra = <-askCancelCh
	if ra.err != nil || !ra.d.Cancelled || ra.d.Message != "用户跳过" {
		t.Fatalf("HTTPInteractor Ask cancel failed: %+v err=%v", ra.d, ra.err)
	}

	// ctx 取消 <100ms 返回。
	cctx, ccancel := context.WithCancel(context.Background())
	ctxDoneCh := make(chan error, 1)
	go func() {
		_, err := inter.Approve(cctx, ApprovalRequest{
			RequestID: "hi-ctx-cancel", ToolName: "Bash", Input: json.RawMessage(`{"command":"sleep"}`),
		})
		ctxDoneCh <- err
	}()
	wp4WaitFor(t, 3*time.Second, func() bool { p, _ := b.Pending(); return len(p) == 1 && p[0].ID == "hi-ctx-cancel" })
	tCancel := time.Now()
	ccancel()
	select {
	case err := <-ctxDoneCh:
		if err == nil || !bytes.Contains([]byte(err.Error()), []byte("context canceled")) {
			t.Fatalf("expected context canceled error, got %v", err)
		}
		if d := time.Since(tCancel); d > 100*time.Millisecond {
			t.Fatalf("HTTPInteractor Approve ctx cancel took %s (>100ms)", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HTTPInteractor Approve did not exit on ctx cancel")
	}
}

func TestWP4RunMCPServerCLIValidation(t *testing.T) {
	// 缺参数返回 2（flag 解析失败/必填缺失都不触碰 stdout 协议字节）。
	if code := RunMCPServerCLI([]string{"--session", "s1"}); code != 2 {
		t.Fatalf("missing bridge-url/token should return 2, got %d", code)
	}
	if code := RunMCPServerCLI([]string{"--session", "s1", "--bridge-url", "http://127.0.0.1:1"}); code != 2 {
		t.Fatalf("missing token and token-file should return 2, got %d", code)
	}
}
