package engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/types"
)

// TestEDGPlanRejectsBadGraph 确认被拒的图不会留下半个状态 (st == nil)。
func TestEDGPlanRejectsBadGraph(t *testing.T) {
	cwd := t.TempDir()
	e := edgTestEngine(t, cwd)
	blk := types.ContentBlock{
		Type:  types.ContentBlockToolUse,
		ID:    "plan-bad",
		Name:  builtin.PlanNextToolName,
		Input: json.RawMessage(`{"nodes":[{"id":"a","action":"Nope","literal_args":{}}]}`),
	}
	st, msg := e.edgPlanResult(context.Background(), blk, cwd, nil)
	if st != nil {
		t.Fatal("非法图不应留下状态")
	}
	if !msg.Content[0].IsError {
		t.Fatal("拒绝必须回 is_error 的 tool_result")
	}
}
