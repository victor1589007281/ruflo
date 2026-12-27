package builtin_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
)

var allBotToolNames = []string{
	builtin.BotToolRequestDecision,
	builtin.BotToolReportResult,
	builtin.BotToolDispatch,
	builtin.BotToolListSubjects,
	builtin.BotToolListItems,
	builtin.BotToolNudgeSubject,
	builtin.BotToolSnoozeItem,
	builtin.BotToolFocus,
}

type mockBridgeHandler struct {
	calls []mockBridgeCall
	out   string
	err   error
}

type mockBridgeCall struct {
	sessionID string
	toolName  string
	args      json.RawMessage
}

func (m *mockBridgeHandler) HandleBotTool(ctx context.Context, sessionID, toolName string, args json.RawMessage) (string, error) {
	m.calls = append(m.calls, mockBridgeCall{sessionID: sessionID, toolName: toolName, args: append(json.RawMessage(nil), args...)})
	if m.err != nil {
		return "", m.err
	}
	return m.out, nil
}

func findBotTool(t *testing.T, reg *tool.Registry, name string) tool.Tool {
	t.Helper()
	tl, ok := reg.Get(name)
	if !ok {
		t.Fatalf("工具 %q 未注册", name)
	}
	return tl
}

func TestBotBridgeRegisteredInAllProfilesAndBase(t *testing.T) {
	profiles := []builtin.ToolProfile{
		builtin.ToolProfileChat, builtin.ToolProfileResearch, builtin.ToolProfileCoding,
		builtin.ToolProfileTeam, builtin.ToolProfileAnalysis, builtin.ToolProfileWorkflow, builtin.ToolProfileAdmin,
	}
	for _, p := range profiles {
		reg := tool.NewRegistry()
		builtin.RegisterProfileToolsWithStore(reg, nil, nil, p)
		for _, name := range allBotToolNames {
			findBotTool(t, reg, name)
		}
		// 同一 registry 二次注册（如 admin 档内部转调 Base）必须幂等，不重复也不 panic。
		before := len(reg.Names())
		builtin.RegisterProfileToolsWithStore(reg, nil, nil, p)
		if len(reg.Names()) != before {
			t.Fatalf("档位 %s 重复调用后工具数变化: %d -> %d", p, before, len(reg.Names()))
		}
	}

	base := tool.NewRegistry()
	builtin.RegisterBaseToolsWithStore(base, nil, nil)
	for _, name := range allBotToolNames {
		findBotTool(t, base, name)
	}
	// 既有工具仍在。
	for _, name := range []string{"Read", "Glob", "Grep", "Bash", "Write", "TodoWrite"} {
		findBotTool(t, base, name)
	}
}

func TestBotBridgeSchemasAndFlags(t *testing.T) {
	t.Setenv("X_BOT_BRIDGE_TEST", "1")
	reg := tool.NewRegistry()
	builtin.RegisterProfileToolsWithStore(reg, nil, nil, builtin.ToolProfileCoding)

	requiredByName := map[string][]string{
		builtin.BotToolRequestDecision: {"question"},
		builtin.BotToolReportResult:    {"title", "summary"},
		builtin.BotToolDispatch:        {"title", "prompt"},
		builtin.BotToolNudgeSubject:    {"subjectKey", "text"},
		builtin.BotToolSnoozeItem:      {"itemId"},
	}
	readOnlyNames := map[string]bool{
		builtin.BotToolListSubjects: true,
		builtin.BotToolListItems:    true,
	}

	for _, name := range allBotToolNames {
		tl := findBotTool(t, reg, name)
		var schema map[string]any
		if err := json.Unmarshal(tl.InputSchema(), &schema); err != nil {
			t.Fatalf("%s InputSchema 不是合法 JSON: %v", name, err)
		}
		if schema["type"] != "object" {
			t.Errorf("%s schema type = %v, 期望 object", name, schema["type"])
		}
		props, _ := schema["properties"].(map[string]any)
		if props == nil {
			t.Errorf("%s schema 缺少 properties", name)
		}
		for _, reqField := range requiredByName[name] {
			found := false
			if arr, ok := schema["required"].([]any); ok {
				for _, v := range arr {
					if v == reqField {
						found = true
					}
				}
			}
			if !found {
				t.Errorf("%s required 缺少 %q", name, reqField)
			}
		}
		if tl.IsReadOnly(nil) != readOnlyNames[name] {
			t.Errorf("%s IsReadOnly = %v, 期望 %v", name, tl.IsReadOnly(nil), readOnlyNames[name])
		}
		if tl.IsConcurrencySafe(nil) {
			t.Errorf("%s IsConcurrencySafe 应为 false", name)
		}
		if tl.CheckPermissions(nil, nil) != nil {
			t.Errorf("%s CheckPermissions 应返回 nil (allow)", name)
		}
		if strings.TrimSpace(tl.Description()) == "" {
			t.Errorf("%s Description 为空", name)
		}
	}
}

func TestBotBridgeCallGuardsAndDispatch(t *testing.T) {
	t.Cleanup(func() { builtin.SetBotBridgeHandler(nil) })
	reg := tool.NewRegistry()
	builtin.RegisterProfileToolsWithStore(reg, nil, nil, builtin.ToolProfileChat)

	// 1) 无 ToolContext / 无 SessionID
	builtin.SetBotBridgeHandler(nil)
	tl := findBotTool(t, reg, builtin.BotToolRequestDecision)
	for _, tc := range []*tool.ToolContext{nil, {SessionID: ""}, {SessionID: "   "}} {
		res, err := tl.Call(context.Background(), json.RawMessage(`{"question":"x"}`), tc)
		if err != nil || res == nil || !res.IsError || !strings.Contains(res.Content, "缺少会话身份") {
			t.Fatalf("缺少 SessionID 时应返回 IsError, 得到 res=%+v err=%v", res, err)
		}
	}

	// 2) 有 SessionID 但 handler 未装配
	tctx := &tool.ToolContext{SessionID: "sess_real_1"}
	res, err := tl.Call(context.Background(), json.RawMessage(`{"question":"x"}`), tctx)
	if err != nil || res == nil || !res.IsError || !strings.Contains(res.Content, "bot 桥接未装配") {
		t.Fatalf("未装配 handler 应返回 IsError, 得到 res=%+v err=%v", res, err)
	}

	// 3) 装配 mock 后正确路由 toolName / args / sessionID
	mh := &mockBridgeHandler{out: `{"ok":true}`}
	builtin.SetBotBridgeHandler(mh)
	for _, name := range allBotToolNames {
		mh.calls = nil
		toolObj := findBotTool(t, reg, name)
		args := json.RawMessage(`{"probe":"` + name + `"}`)
		res, err := toolObj.Call(context.Background(), args, tctx)
		if err != nil || res == nil || res.IsError || res.Content != `{"ok":true}` {
			t.Fatalf("%s 正常调用失败: res=%+v err=%v", name, res, err)
		}
		if len(mh.calls) != 1 {
			t.Fatalf("%s handler 调用次数 = %d", name, len(mh.calls))
		}
		got := mh.calls[0]
		if got.sessionID != "sess_real_1" || got.toolName != name || string(got.args) != string(args) {
			t.Fatalf("%s handler 入参不符: %+v", name, got)
		}
	}

	// 4) handler 返回 error → IsError，绝不假成功
	mh.err = errors.New("下游桥接失败")
	res, err = tl.Call(context.Background(), json.RawMessage(`{"question":"x"}`), tctx)
	if err != nil || res == nil || !res.IsError || !strings.Contains(res.Content, "下游桥接失败") {
		t.Fatalf("handler error 应转为 IsError tool_result: res=%+v err=%v", res, err)
	}

	// 清理后恢复未装配错误
	builtin.SetBotBridgeHandler(nil)
	res, _ = tl.Call(context.Background(), json.RawMessage(`{}`), tctx)
	if res == nil || !res.IsError {
		t.Fatal("SetBotBridgeHandler(nil) 后应 fail-closed")
	}
}
