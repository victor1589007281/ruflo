package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/tool"
)

func tsCall(t *testing.T, ts *ToolSearchTool, query string, max int) *tool.ToolResult {
	t.Helper()
	in := map[string]any{"query": query}
	if max > 0 {
		in["max_results"] = max
	}
	raw, _ := json.Marshal(in)
	res, err := ts.Call(context.Background(), raw, nil)
	if err != nil {
		t.Fatalf("Call(%q): %v", query, err)
	}
	return res
}

func TestToolSearchSyntaxAndRanking(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(&fakeTool{name: "Read"})
	reg.Register(&fakeTool{name: "Bash"})
	reg.Register(&fakeTool{name: "Write"})
	reg.Register(&fakeTool{name: "mcp__webapp__webapp_list"})
	reg.Register(&fakeTool{name: "mcp__webapp__webapp_create"})
	reg.Register(&fakeTool{name: "mcp__browser__browser_open"})
	ts := NewToolSearchTool(reg)

	// 普通关键词命中名称。
	if out := tsCall(t, ts, "read", 10).Content; !strings.Contains(out, "- Read:") {
		t.Fatalf("plain query: %s", out)
	}
	// select 精确选择 + 缺失提示。
	if out := tsCall(t, ts, "select:Read,Bash,Nope", 10).Content; !strings.Contains(out, "- Read:") || !strings.Contains(out, "- Bash:") || !strings.Contains(out, "未找到: Nope") {
		t.Fatalf("select: %s", out)
	}
	// namespace 过滤: mcp server 名与全名都可。
	out := tsCall(t, ts, "ns:webapp list", 10).Content
	if !strings.Contains(out, "webapp_list") || strings.Contains(out, "browser_open") || strings.Contains(out, "Bash") {
		t.Fatalf("ns filter: %s", out)
	}
	out = tsCall(t, ts, "ns:mcp__browser__", 10).Content
	if !strings.Contains(out, "browser_open") || strings.Contains(out, "webapp_list") {
		t.Fatalf("ns full filter: %s", out)
	}
	// regex。
	out = tsCall(t, ts, "/webapp_(list|create)/", 10).Content
	if !strings.Contains(out, "webapp_list") || !strings.Contains(out, "webapp_create") || strings.Contains(out, "browser_open") {
		t.Fatalf("regex: %s", out)
	}
	if res := tsCall(t, ts, "/[/", 10); !res.IsError {
		t.Fatalf("bad regex should error")
	}
}

func TestToolSearchOutputBudget(t *testing.T) {
	reg := tool.NewRegistry()
	for i := 0; i < 60; i++ {
		reg.Register(&fakeTool{name: "LongToolName_" + strings.Repeat("x", i)})
	}
	ts := NewToolSearchTool(reg)
	res := tsCall(t, ts, "fake", 50)
	if len(res.Content) > toolSearchMaxOutputChars+64 {
		t.Fatalf("output exceeds budget: %d", len(res.Content))
	}
	if !strings.Contains(res.Content, "未显示") && len(res.Content) > toolSearchMaxOutputChars {
		t.Fatalf("expected truncation note")
	}
}
