package sdag

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func rpcPost(t *testing.T, h http.Handler, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/sdag/mcp", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var m map[string]any
	if len(rec.Body.Bytes()) > 0 {
		m = decodeBodyMap(t, rec.Body.Bytes())
	}
	return rec, m
}

func TestMCPInitializeAndNotifications(t *testing.T) {
	svc := &mockService{}

	for _, handler := range []http.Handler{NewMCPHandler(svc), NewHTTPHandler(svc)} {
		rec, m := rpcPost(t, handler, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("initialize expected 200 got %d", rec.Code)
		}
		if m["jsonrpc"] != "2.0" || m["id"] != float64(1) {
			t.Errorf("bad envelope: %v", m)
		}
		res := m["result"].(map[string]any)
		if res["protocolVersion"] != "2025-03-26" {
			t.Errorf("protocolVersion should echo request got %v", res["protocolVersion"])
		}
		si := res["serverInfo"].(map[string]any)
		if si["name"] != "sdag" || si["version"] != "1.0.0" {
			t.Errorf("unexpected serverInfo %v", si)
		}

		// Default protocolVersion when omitted
		rec, m = rpcPost(t, handler, `{"jsonrpc":"2.0","id":"abc","method":"initialize","params":{}}`)
		if rec.Code != http.StatusOK || m["result"].(map[string]any)["protocolVersion"] != "2024-11-05" {
			t.Errorf("expected default 2024-11-05 got %v", m)
		}

		// Notification -> 202 empty body
		rec, _ = rpcPost(t, handler, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
			t.Errorf("notification expected 202 empty got %d %q", rec.Code, rec.Body.String())
		}

		// ping
		rec, m = rpcPost(t, handler, `{"jsonrpc":"2.0","id":99,"method":"ping"}`)
		if rec.Code != http.StatusOK || m["result"] == nil {
			t.Errorf("ping failed: %d %v", rec.Code, m)
		}
	}
}

func TestMCPToolsList(t *testing.T) {
	svc := &mockService{}
	for _, handler := range []http.Handler{NewMCPHandler(svc), NewHTTPHandler(svc)} {
		rec, m := rpcPost(t, handler, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("tools/list expected 200 got %d", rec.Code)
		}
		tools := m["result"].(map[string]any)["tools"].([]any)
		if len(tools) != 7 {
			t.Fatalf("expected exactly 7 tools got %d", len(tools))
		}
		wantNames := map[string]bool{
			ToolReadState: true, ToolInspect: true, ToolDispatch: true, ToolProposePatch: true,
			ToolRunGate: true, ToolRequestDecision: true, ToolCheckpoint: true,
		}
		for _, raw := range tools {
			tool := raw.(map[string]any)
			name := tool["name"].(string)
			if !wantNames[name] {
				t.Errorf("unexpected tool name %s", name)
			}
			delete(wantNames, name)
			if tool["description"].(string) == "" {
				t.Errorf("tool %s missing description", name)
			}
			schema := tool["inputSchema"].(map[string]any)
			if schema["type"] != "object" {
				t.Errorf("tool %s inputSchema type must be object", name)
			}
			props := schema["properties"].(map[string]any)
			authProp, ok := props["_auth"].(map[string]any)
			if !ok {
				t.Errorf("tool %s missing _auth property", name)
				continue
			}
			authReq := authProp["required"].([]any)
			if len(authReq) != 2 {
				t.Errorf("tool %s _auth required should be [runId runToken]", name)
			}
			reqArr, ok := schema["required"].([]any)
			if !ok || len(reqArr) < 1 || reqArr[0] != "_auth" {
				t.Errorf("tool %s required must start with _auth: %v", name, schema["required"])
			}
		}
		if len(wantNames) != 0 {
			t.Errorf("missing tools: %v", wantNames)
		}

		// Verify specific required fields
		_, m2 := rpcPost(t, handler, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
		for _, raw := range m2["result"].(map[string]any)["tools"].([]any) {
			tool := raw.(map[string]any)
			reqFields := tool["inputSchema"].(map[string]any)["required"].([]any)
			switch tool["name"] {
			case ToolInspect, ToolRunGate:
				if len(reqFields) != 2 || reqFields[1] != "nodeId" {
					t.Errorf("%s required = %v", tool["name"], reqFields)
				}
			case ToolDispatch:
				if len(reqFields) != 2 || reqFields[1] != "nodeIds" {
					t.Errorf("dag_dispatch required = %v", reqFields)
				}
			case ToolRequestDecision:
				if len(reqFields) != 3 {
					t.Errorf("dag_request_decision required = %v", reqFields)
				}
			}
		}
	}
}

func TestMCPToolsCall(t *testing.T) {
	svc := &mockService{
		invokeFn: func(ctx context.Context, toolName string, args map[string]any) (any, error) {
			return map[string]any{"echoTool": toolName, "gotAuth": args["_auth"] != nil}, nil
		},
	}
	h := NewMCPHandler(svc)

	// Success
	rec, m := rpcPost(t, h, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"dag_read_state","arguments":{"_auth":{"runId":"r","runToken":"tok"}}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d", rec.Code)
	}
	res := m["result"].(map[string]any)
	if _, hasErr := res["isError"]; hasErr {
		t.Errorf("success result must not have isError:true: %v", res)
	}
	content := res["content"].([]any)
	first := content[0].(map[string]any)
	if first["type"] != "text" {
		t.Errorf("expected type text got %v", first["type"])
	}
	text := first["text"].(string)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("content text is not valid JSON %q: %v", text, err)
	}
	if parsed["echoTool"] != "dag_read_state" || parsed["gotAuth"] != true {
		t.Errorf("unexpected tool result %v", parsed)
	}
	if c, _ := svc.lastCall("InvokeTool"); c.args[0] != ToolReadState {
		t.Errorf("InvokeTool not called with dag_read_state: %v", c)
	}

	// Tool execution error -> HTTP 200, isError:true
	svc.toolErr = NewError(403, "run_token_invalid", "invalid token")
	_, m = rpcPost(t, h, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"dag_read_state","arguments":{"_auth":{"runId":"r","runToken":"bad"}}}}`)
	res = m["result"].(map[string]any)
	if res["isError"] != true {
		t.Errorf("expected isError:true got %v", res)
	}
	errText := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(errText, "run_token_invalid") {
		t.Errorf("expected error text to mention code, got %s", errText)
	}
	svc.toolErr = errors.New("plain failure")
	_, m = rpcPost(t, h, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"dag_read_state","arguments":{}}}`)
	if m["result"].(map[string]any)["isError"] != true {
		t.Errorf("expected isError:true for plain error")
	}

	// Unknown tool -> -32602
	rec, m = rpcPost(t, h, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"not_a_tool","arguments":{}}}`)
	if rec.Code != http.StatusOK {
		t.Errorf("unknown tool HTTP expected 200 got %d", rec.Code)
	}
	if m["error"].(map[string]any)["code"] != float64(-32602) {
		t.Errorf("expected -32602 got %v", m)
	}
}

func TestMCPErrorAndProtocolCases(t *testing.T) {
	svc := &mockService{}
	for _, h := range []http.Handler{NewMCPHandler(svc), NewHTTPHandler(svc)} {
		// Unknown method -> -32601 with HTTP 200
		rec, m := rpcPost(t, h, `{"jsonrpc":"2.0","id":10,"method":"bogus/method"}`)
		if rec.Code != http.StatusOK || m["error"].(map[string]any)["code"] != float64(-32601) {
			t.Errorf("unknown method expected 200/-32601 got %d %v", rec.Code, m)
		}

		// Malformed JSON -> -32700 with HTTP 400
		rec, m = rpcPost(t, h, `{not-json`)
		if rec.Code != http.StatusBadRequest || m["error"].(map[string]any)["code"] != float64(-32700) {
			t.Errorf("parse error expected 400/-32700 got %d %v", rec.Code, m)
		}

		// GET -> 405
		req := httptest.NewRequest(http.MethodGet, "/api/sdag/mcp", nil)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET expected 405 got %d", rec.Code)
		}
	}

	// Batch request with notifications mixed in
	req := httptest.NewRequest(http.MethodPost, "/api/sdag/mcp", strings.NewReader(
		`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`))
	rec := httptest.NewRecorder()
	NewMCPHandler(svc).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch expected 200 got %d", rec.Code)
	}
	var arr []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &arr); err != nil {
		t.Fatalf("batch response not array: %v", err)
	}
	if len(arr) != 2 {
		t.Errorf("expected 2 batch responses (notifications filtered) got %d", len(arr))
	}
}
