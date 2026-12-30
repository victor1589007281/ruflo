package prompt

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

type namingStubTool struct{ name string }

func (t namingStubTool) Name() string                 { return t.name }
func (t namingStubTool) Description() string          { return "stub" }
func (t namingStubTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t namingStubTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	return &tool.ToolResult{}, nil
}
func (t namingStubTool) IsConcurrencySafe(input json.RawMessage) bool { return false }
func (t namingStubTool) CheckPermissions(input json.RawMessage, tc *tool.ToolContext) *types.PermissionResult {
	return nil
}
func (t namingStubTool) IsReadOnly(input json.RawMessage) bool { return false }

func TestCustomPromptIncludesCanonicalToolNamingNote(t *testing.T) {
	reg := tool.NewRegistry()
	reg.Register(namingStubTool{"StrReplace"})
	reg.Register(namingStubTool{"Agent"})
	m := NewManager("/tmp/ws")
	m.CustomPrompt = "代码编辑用 Edit，子任务用 Task"
	j := strings.Join(m.BuildEffectiveSystemPrompt(reg), "\n")
	if !strings.Contains(j, "StrReplace") || !strings.Contains(j, "Working Directory: /tmp/ws") {
		t.Fatalf("custom prompt branch must carry canonical tool naming hint and cwd: %s", j)
	}
}
