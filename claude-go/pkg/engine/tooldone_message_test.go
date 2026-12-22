package engine

import (
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestEmitToolDoneEventsCarriesToolResultMessage(t *testing.T) {
	ch := make(chan types.StreamEvent, 4)
	blocks := []types.ContentBlock{{Type: types.ContentBlockToolUse, ID: "tu_ok", Name: "Bash"}, {Type: types.ContentBlockToolUse, ID: "tu_err", Name: "Bash"}}
	results := []types.Message{
		{Type: types.MessageTypeUser, Content: []types.ContentBlock{{Type: types.ContentBlockToolResult, ToolUseID: "tu_ok", Content: "done", IsError: false}}},
		{Type: types.MessageTypeUser, Content: []types.ContentBlock{{Type: types.ContentBlockToolResult, ToolUseID: "tu_err", Content: "denied by policy", IsError: true}}},
	}
	emitToolDoneEvents(ch, blocks, results)
	close(ch)
	got := map[string]types.StreamEvent{}
	for ev := range ch {
		if ev.Kind != types.StreamEventToolDone {
			t.Fatalf("unexpected event kind %v", ev.Kind)
		}
		got[ev.ToolUseID] = ev
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 ToolDone events, got %d", len(got))
	}
	okEv, errEv := got["tu_ok"], got["tu_err"]
	if okEv.Message == nil || errEv.Message == nil {
		t.Fatal("ToolDone event missing Message payload")
	}
	foundOK, foundErr := false, false
	for _, b := range okEv.Message.Content {
		if b.Type == types.ContentBlockToolResult && b.ToolUseID == "tu_ok" && !b.IsError {
			foundOK = true
		}
	}
	for _, b := range errEv.Message.Content {
		if b.Type == types.ContentBlockToolResult && b.ToolUseID == "tu_err" && b.IsError {
			foundErr = true
		}
	}
	if !foundOK || !foundErr {
		t.Fatalf("tool_result blocks mismatch: ok=%v err=%v", foundOK, foundErr)
	}
}
