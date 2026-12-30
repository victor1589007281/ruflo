package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestMessagesToAPINeverEmitsNullContentOnMalformedToolInput(t *testing.T) {
	messages := []types.Message{
		{Type: types.MessageTypeUser, Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: "go"}}},
		{Type: types.MessageTypeAssistant, Content: []types.ContentBlock{{
			Type: types.ContentBlockToolUse, ID: "call_355", Name: "plan_next", Input: json.RawMessage(`{{"graph":`),
		}}},
		{Type: types.MessageTypeUser, Content: []types.ContentBlock{{
			Type: types.ContentBlockToolResult, ToolUseID: "call_355", Content: "plan_next 被拒绝", IsError: true,
		}}},
		{Type: types.MessageTypeAssistant, Content: nil},
	}
	apiMsgs := messagesToAPI(messages, nil)
	raw, err := json.Marshal(apiMsgs)
	if err != nil {
		t.Fatalf("marshal APIMessage list: %v", err)
	}
	if strings.Contains(string(raw), `"content":null`) {
		t.Fatalf("API payload must never contain null content: %s", string(raw))
	}
	sawToolUse, sawToolResult := false, false
	for i, m := range apiMsgs {
		var blocks []types.ContentBlock
		if err := json.Unmarshal(m.Content, &blocks); err != nil || len(blocks) == 0 {
			t.Fatalf("apiMessages[%d] content must be non-empty block array, got %s (err=%v)", i, string(m.Content), err)
		}
		for _, b := range blocks {
			if b.Type == types.ContentBlockToolUse {
				if !json.Valid(b.Input) {
					t.Fatalf("tool_use input not valid JSON: %q", string(b.Input))
				}
				if b.ID == "call_355" {
					sawToolUse = true
				}
			}
			if b.Type == types.ContentBlockToolResult && b.ToolUseID == "call_355" {
				sawToolResult = true
			}
		}
	}
	if !sawToolUse || !sawToolResult {
		t.Fatalf("plan_next tool_use and its tool_result must stay paired: use=%v result=%v", sawToolUse, sawToolResult)
	}
}
