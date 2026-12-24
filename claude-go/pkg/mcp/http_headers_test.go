package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestHTTPServerConfigHeadersEnvExpansionAndSentOnRequests(t *testing.T) {
	t.Setenv("TEST_MCP_TOKEN", "tok-superbot-secret")
	t.Setenv("TEST_MCP_UNSET", "")

	var mu sync.Mutex
	seenMethods := make([]string, 0, 4)
	tokenByMethod := map[string]string{}
	emptyPresentByMethod := map[string]bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp-svc/webapp/mcp" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		var body struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		seenMethods = append(seenMethods, body.Method)
		tokenByMethod[body.Method] = r.Header.Get("X-Webapp-Service-Token")
		_, emptyPresent := r.Header["X-Empty-Header"]
		emptyPresentByMethod[body.Method] = emptyPresent
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch body.Method {
		case "server/discover":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": body.ID,
				"result": map[string]interface{}{
					"protocolVersion":   ProtocolVersion,
					"supportedVersions": []string{ProtocolVersion},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": body.ID,
				"result": map[string]interface{}{
					"tools": []map[string]interface{}{
						{"name": "tasks", "description": "list tasks", "inputSchema": map[string]interface{}{"type": "object"}},
					},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": body.ID,
				"result": map[string]interface{}{
					"content": []map[string]interface{}{{"type": "text", "text": "tasks-ok"}},
				},
			})
		default:
			t.Errorf("unexpected method %s", body.Method)
		}
	}))
	defer srv.Close()
	t.Setenv("TEST_MCP_BASE_URL", srv.URL+"/mcp-svc/webapp/")

	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	cfgJSON := fmt.Sprintf(`{
  "mcpServers": {
    "webapp": {
      "transport": "http",
      "url": "${TEST_MCP_BASE_URL}",
      "command": "true",
      "headers": {
        "X-Webapp-Service-Token": "${TEST_MCP_TOKEN}",
        "X-Empty-Header": "${TEST_MCP_UNSET}"
      }
    }
  }
}`)
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgs, err := LoadServerConfigsFromFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadServerConfigsFromFile: %v", err)
	}
	if len(cfgs) != 1 {
		t.Fatalf("expected 1 config, got %d", len(cfgs))
	}
	sc := cfgs[0]
	wantURL := srv.URL + "/mcp-svc/webapp/"
	if sc.URL != wantURL {
		t.Fatalf("URL not expanded: got %q want %q", sc.URL, wantURL)
	}
	if sc.Headers["X-Webapp-Service-Token"] != "tok-superbot-secret" {
		t.Fatalf("header token not expanded: %v", sc.Headers)
	}

	client := NewClient()
	conn, err := client.Connect(context.Background(), sc)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer conn.Close()
	if conn.Status != "connected" || len(conn.Tools) != 1 || conn.Tools[0].Name != "tasks" {
		t.Fatalf("unexpected connection state: status=%s tools=%+v", conn.Status, conn.Tools)
	}
	out, err := conn.CallTool(context.Background(), "tasks", json.RawMessage(`{"limit":5}`))
	if err != nil || out != "tasks-ok" {
		t.Fatalf("CallTool got (%q, %v)", out, err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, method := range []string{"server/discover", "tools/list", "tools/call"} {
		if tokenByMethod[method] != "tok-superbot-secret" {
			t.Errorf("method %s token header = %q", method, tokenByMethod[method])
		}
		if emptyPresentByMethod[method] {
			t.Errorf("method %s should not send empty-valued X-Empty-Header", method)
		}
	}
	found := map[string]bool{}
	for _, m := range seenMethods {
		found[m] = true
	}
	if !found["server/discover"] || !found["tools/list"] || !found["tools/call"] {
		t.Errorf("missing expected RPC methods in %v", seenMethods)
	}
}

func TestMCPToolLocalNameFormat(t *testing.T) {
	tool := &MCPTool{serverName: "webapp", info: ToolInfo{Name: "tasks"}}
	if got := tool.Name(); got != "mcp_webapp_tasks" {
		t.Fatalf("local MCP tool name = %q, want mcp_webapp_tasks", got)
	}
}
