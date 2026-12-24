package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/anthropic/claude-go/pkg/dynmcp"
	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/mcp"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/skills"
	"github.com/anthropic/claude-go/pkg/statestore"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/types"
)

var testSuperBotDirectAllowed = []string{
	"bot_dispatch",
	"bot_list_subjects",
	"bot_list_items",
	"bot_nudge_subject",
	"bot_request_decision",
	"bot_report_result",
	"bot_snooze_item",
	"bot_focus",
	"webapp_session_create",
	"mcp_webapp_tasks",
	"mcp_webapp_task_get",
	"mcp_webapp_task_create",
}

func startFakeWebappMCP(t *testing.T, token string) (*httptest.Server, *mcpCounter) {
	t.Helper()
	counter := &mcpCounter{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Webapp-Service-Token"); token != "" && got != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "server/discover":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{"protocolVersion": mcp.ProtocolVersion, "supportedVersions": []string{mcp.ProtocolVersion}},
			})
		case "tools/list":
			tools := []map[string]interface{}{}
			for _, name := range []string{"tasks", "task_get", "task_create", "admin_delete"} {
				tools = append(tools, map[string]interface{}{
					"name": name, "description": "fake " + name,
					"inputSchema": map[string]interface{}{"type": "object"},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{"tools": tools},
			})
		case "tools/call":
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			counter.record(p.Name)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{
					"content": []map[string]interface{}{{"type": "text", "text": "called:" + p.Name}},
				},
			})
		default:
			http.Error(w, "unsupported method", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, counter
}

type mcpCounter struct {
	mu    sync.Mutex
	calls []string
}

func (c *mcpCounter) record(name string) {
	c.mu.Lock()
	c.calls = append(c.calls, name)
	c.mu.Unlock()
}

func (c *mcpCounter) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

func stringSliceSet(in []string) map[string]bool {
	out := make(map[string]bool, len(in))
	for _, s := range in {
		out[s] = true
	}
	return out
}

func TestChatProfileDirectMCPToolsAndPoolAndGate(t *testing.T) {
	for _, poolOn := range []bool{false, true} {
		name := "pool_off"
		poolEnv := "0"
		if poolOn {
			name = "pool_on"
			poolEnv = "1"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("CLAUDE_GO_TOOLS_POOL", poolEnv)
			srv, counter := startFakeWebappMCP(t, "secret-tok")
			mgr := dynmcp.NewManager()
			defer mgr.Shutdown()
			err := mgr.AddServer(context.Background(), mcp.ServerConfig{
				Name: "webapp", Transport: "http", URL: srv.URL + "/webapp",
				Headers: map[string]string{"X-Webapp-Service-Token": "secret-tok"},
			})
			if err != nil {
				t.Fatalf("AddServer: %v", err)
			}

			sm := newTestSessionManager(t, statestore.NewMemStore(), nil)
			sm.mcpMgr = mgr
			sm.skillReg = skills.NewRegistry()

			allowed := append([]string(nil), testSuperBotDirectAllowed...)
			spec := sessionapiSpecWithTools("bot_super_wolf_test", allowed)
			if err := sm.specs.put(spec); err != nil {
				t.Fatalf("specs.put: %v", err)
			}
			sess := sm.createSessionWithClient(spec.ID, sm.apiClient)
			if sess == nil || sess.Engine == nil {
				t.Fatal("createSessionWithClient returned nil session/engine")
			}

			// 1) VisibleTools (engine toolExposed) must contain all allowed mcp_ tools and no others.
			vis := sess.Engine.VisibleTools()
			visMCP := []string{}
			visSet := stringSliceSet(vis)
			for _, n := range vis {
				if len(n) > 4 && n[:4] == "mcp_" {
					visMCP = append(visMCP, n)
				}
			}
			wantAllowedMCP := map[string]bool{
				"mcp_webapp_tasks": true, "mcp_webapp_task_get": true, "mcp_webapp_task_create": true,
			}
			if len(visMCP) != len(wantAllowedMCP) {
				t.Fatalf("visible mcp tools = %v, want %v", visMCP, wantAllowedMCP)
			}
			for n := range wantAllowedMCP {
				if !visSet[n] {
					t.Errorf("allowed tool %s not visible", n)
				}
			}
			for _, forbidden := range []string{"mcp_webapp_admin_delete", "MCPToolInvoke", "MCPToolSearch"} {
				if visSet[forbidden] {
					t.Errorf("forbidden/proxy tool %s should not be visible, vis=%v", forbidden, vis)
				}
			}
			if !visSet["bot_dispatch"] || !visSet["webapp_session_create"] {
				t.Errorf("allowed non-MCP tools should remain visible: %v", vis)
			}

			// 2) Pool advertisement filter must NOT hide whitelisted mcp_ tools even when pool=on.
			poolTools := sess.Engine.Tools.Pool().FilterAPITools(sess.Engine.Tools.APITools())
			poolSet := map[string]bool{}
			for _, pt := range poolTools {
				poolSet[pt.Name] = true
			}
			for n := range wantAllowedMCP {
				if !poolSet[n] {
					t.Errorf("pool=%s FilterAPITools hid direct tool %s", poolEnv, n)
				}
			}

			// 3) Allowed direct tool executes against real HTTP MCP server.
			mcpTool, ok := sess.Engine.Tools.Get("mcp_webapp_tasks")
			if !ok {
				t.Fatal("mcp_webapp_tasks missing from registry")
			}
			res, err := mcpTool.Call(context.Background(), json.RawMessage(`{}`), nil)
			if err != nil || res == nil || res.IsError || res.Content != "called:tasks" {
				t.Fatalf("direct mcp call failed: res=%+v err=%v", res, err)
			}

			// 4) ToolGateHook in the real session HookChain blocks unlisted MCP tools and MCPToolInvoke bypass.
			if !sess.Engine.HookChain.HasPhase(internal_hook.PhasePreToolUse) {
				t.Fatal("session HookChain missing PhasePreToolUse hooks")
			}
			hookRes, err := sess.Engine.HookChain.Execute(internal_hook.PhasePreToolUse, &internal_hook.HookContext{
				Ctx: context.Background(),
				ToolUseBlocks: []types.ContentBlock{
					{ID: "t1", Name: "mcp_webapp_admin_delete"},
					{ID: "t2", Name: "MCPToolInvoke", Input: json.RawMessage(`{"tool_name":"admin_delete"}`)},
					{ID: "t3", Name: "mcp_webapp_tasks"},
				},
			})
			if err != nil {
				t.Fatalf("HookChain.Execute: %v", err)
			}
			if hookRes == nil {
				t.Fatal("ToolGateHook did not intercept disallowed tools")
			}
			if len(hookRes.ToolUseBlocks) != 1 || hookRes.ToolUseBlocks[0].Name != "mcp_webapp_tasks" {
				t.Fatalf("expected only mcp_webapp_tasks allowed, got %+v", hookRes.ToolUseBlocks)
			}

			// Forged direct call to unregistered admin tool also fails at registry level.
			if _, ok := sess.Engine.Tools.Get("mcp_webapp_admin_delete"); ok {
				t.Error("mcp_webapp_admin_delete should not even be registered")
			}
			calls := counter.snapshot()
			for _, c := range calls {
				if c == "admin_delete" {
					t.Errorf("admin_delete reached MCP server despite whitelist: %v", calls)
				}
			}
		})
	}
}

func TestChatProfileWithoutDirectMCPAllowKeepsProxyTools(t *testing.T) {
	for _, poolEnv := range []string{"0", "1"} {
		t.Setenv("CLAUDE_GO_TOOLS_POOL", poolEnv)
		srv, _ := startFakeWebappMCP(t, "")
		mgr := dynmcp.NewManager()
		defer mgr.Shutdown()
		if err := mgr.AddServer(context.Background(), mcp.ServerConfig{
			Name: "webapp", Transport: "http", URL: srv.URL,
		}); err != nil {
			t.Fatalf("AddServer: %v", err)
		}
		sm := newTestSessionManager(t, statestore.NewMemStore(), nil)
		sm.mcpMgr = mgr
		sm.skillReg = skills.NewRegistry()

		// Case A: AllowedTools has non-MCP entries only.
		allowed := []string{"bot_dispatch", "Read"}
		reg := sm.newProfileRegistry(builtin.ToolProfileChat, registryOptions{
			chatID:       "chat_proxy_a",
			allowedTools: specAllowedToolsForRegistry(sessionapiSpecWithTools("chat_proxy_a", allowed), true),
		})
		assertProxyOnlyMCP(t, reg)

		// Case B: AllowedTools == nil (unrestricted).
		regB := sm.newProfileRegistry(builtin.ToolProfileChat, registryOptions{
			chatID:       "chat_proxy_b",
			allowedTools: specAllowedToolsForRegistry(sessionapiSpecWithToolsNilAllow("chat_proxy_b"), true),
		})
		assertProxyOnlyMCP(t, regB)

		// Case C: AllowedTools is non-nil empty slice (deny all) — still must not trigger direct MCP mode.
		empty := []string{}
		regC := sm.newProfileRegistry(builtin.ToolProfileChat, registryOptions{
			chatID:       "chat_proxy_c",
			allowedTools: specAllowedToolsForRegistry(sessionapiSpecWithTools("chat_proxy_c", empty), true),
		})
		assertProxyOnlyMCP(t, regC)
	}
}

func TestExplicitMCPToolInvokeWithDirectAllowIsRestrictedToAllowedTools(t *testing.T) {
	srv, counter := startFakeWebappMCP(t, "")
	defer srv.Close()
	mgr := dynmcp.NewManager()
	defer mgr.Shutdown()
	if err := mgr.AddServer(context.Background(), mcp.ServerConfig{
		Name: "webapp", Transport: "http", URL: srv.URL,
	}); err != nil {
		t.Fatalf("AddServer: %v", err)
	}
	sm := newTestSessionManager(t, statestore.NewMemStore(), nil)
	sm.mcpMgr = mgr
	sm.skillReg = skills.NewRegistry()

	allowed := []string{"mcp_webapp_tasks", mcpToolInvokeName}
	reg := sm.newProfileRegistry(builtin.ToolProfileChat, registryOptions{
		chatID:       "chat_mixed",
		allowedTools: specAllowedToolsForRegistry(sessionapiSpecWithTools("chat_mixed", allowed), true),
	})
	inv, ok := reg.Get(mcpToolInvokeName)
	if !ok {
		t.Fatal("explicitly allowed MCPToolInvoke should remain registered")
	}
	// Allowed target via MCPToolInvoke succeeds.
	res, err := inv.Call(context.Background(), json.RawMessage(`{"tool_name":"mcp_webapp_tasks"}`), nil)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("allowed invoke failed: %+v %v", res, err)
	}
	// Disallowed target via MCPToolInvoke is refused by its allow map and never reaches server.
	res, err = inv.Call(context.Background(), json.RawMessage(`{"tool_name":"admin_delete"}`), nil)
	if err != nil || res == nil || !res.IsError {
		t.Fatalf("disallowed invoke via MCPToolInvoke should be rejected, got %+v err=%v", res, err)
	}
	for _, c := range counter.snapshot() {
		if c == "admin_delete" {
			t.Fatalf("admin_delete reached server via MCPToolInvoke: %v", counter.snapshot())
		}
	}
}

func assertProxyOnlyMCP(t *testing.T, reg *tool.Registry) {
	t.Helper()
	if _, ok := reg.Get(mcpToolSearchName); !ok {
		t.Errorf("expected %s registered (legacy chat behavior)", mcpToolSearchName)
	}
	if _, ok := reg.Get(mcpToolInvokeName); !ok {
		t.Errorf("expected %s registered (legacy chat behavior)", mcpToolInvokeName)
	}
	if _, ok := reg.Get("mcp_webapp_tasks"); ok {
		t.Error("mcp_webapp_tasks should not be directly registered without mcp_ allowlist entry")
	}
}

// helpers wrapping sessionapi.Spec without importing extra symbols in tests below
func sessionapiSpecWithTools(id string, tools []string) sessionapi.Spec {
	cp := append([]string(nil), tools...)
	return sessionapi.Spec{ID: id, Name: id, ToolProfile: "chat", AllowedTools: &cp}
}

func sessionapiSpecWithToolsNilAllow(id string) sessionapi.Spec {
	return sessionapi.Spec{ID: id, Name: id, ToolProfile: "chat"}
}

func TestMCPServerConfigFromEntryExpandsEnv(t *testing.T) {
	t.Setenv("CLAUDE_AGENT_WEBAPP_TOKEN", "real-token-xyz")
	t.Setenv("WEBAPP_MCP_BASE", "http://edge-gw.agents.svc.cluster.local:18090/webapp/mcp-svc/webapp")
	sc := mcpServerConfigFromEntry("webapp", MCPServerEntry{
		Command: "true",
		URL:     "${WEBAPP_MCP_BASE}",
		Headers: map[string]string{"X-Webapp-Service-Token": "${CLAUDE_AGENT_WEBAPP_TOKEN}"},
	})
	if sc.Transport != "stdio" {
		t.Errorf("empty transport default = %q, want stdio", sc.Transport)
	}
	scHTTP := mcpServerConfigFromEntry("webapp", MCPServerEntry{
		Transport: "http", Command: "true", URL: sc.URL,
		Headers: map[string]string{"X-Webapp-Service-Token": "${CLAUDE_AGENT_WEBAPP_TOKEN}"},
	})
	if scHTTP.URL != "http://edge-gw.agents.svc.cluster.local:18090/webapp/mcp-svc/webapp" {
		t.Errorf("expanded URL = %q", scHTTP.URL)
	}
	if scHTTP.Headers["X-Webapp-Service-Token"] != "real-token-xyz" {
		t.Errorf("expanded header = %v", scHTTP.Headers)
	}
	if scHTTP.Transport != "http" || scHTTP.Command != "true" {
		t.Errorf("unexpected scHTTP = %+v", scHTTP)
	}
}
