package agent

import (
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestConsumeNestedStreamUsageBreakdownAndDedupe(t *testing.T) {
	stream := make(chan types.StreamEvent, 8)
	stream <- types.StreamEvent{Kind: types.StreamEventMessageDone, Message: &types.Message{
		UUID:  "msg-1",
		Usage: &types.Usage{InputTokens: 100, CacheReadInputTokens: 900, CacheCreationInputTokens: 50, OutputTokens: 20},
	}}
	// Replayed frame with the same message id must not be billed twice.
	stream <- types.StreamEvent{Kind: types.StreamEventMessageDone, Message: &types.Message{
		UUID:  "msg-1",
		Usage: &types.Usage{InputTokens: 100, CacheReadInputTokens: 900, CacheCreationInputTokens: 50, OutputTokens: 20},
	}}
	stream <- types.StreamEvent{Kind: types.StreamEventMessageDone, Message: &types.Message{
		UUID:  "msg-2",
		Usage: &types.Usage{InputTokens: 10, CacheReadInputTokens: 1000, OutputTokens: 5},
	}}
	stream <- types.StreamEvent{Kind: types.StreamEventToolDone, ToolName: "Bash", ToolResultBytes: 1234}
	close(stream)

	res := ConsumeNestedStream(stream, RunOptions{ReturnFinalText: true})
	if res.Tokens != 2085 || res.Usage.TotalTokens != 2085 {
		t.Fatalf("total tokens = %d / usage %d, want 2085", res.Tokens, res.Usage.TotalTokens)
	}
	if res.Usage.CacheMissTokens != 110 || res.Usage.CacheHitTokens != 1900 ||
		res.Usage.CacheCreationTokens != 50 || res.Usage.OutputTokens != 25 {
		t.Errorf("billing breakdown = %+v", res.Usage)
	}
	if res.Usage.APICalls != 2 {
		t.Errorf("api calls = %d, want 2", res.Usage.APICalls)
	}
	if res.Usage.ContextSnapshotTokens != 1010 || res.Usage.ContextSnapshotPeakTokens != 1050 ||
		res.Usage.ContextSnapshotAvgTokens != 1030 {
		t.Errorf("context snapshot = last %d peak %d avg %d", res.Usage.ContextSnapshotTokens, res.Usage.ContextSnapshotPeakTokens, res.Usage.ContextSnapshotAvgTokens)
	}
	if res.ToolResultBytes != 1234 {
		t.Errorf("tool result bytes = %d, want 1234", res.ToolResultBytes)
	}
	if got, want := res.Usage.CacheHitRate(), 1900.0/2060.0; got < want-1e-9 || got > want+1e-9 {
		t.Errorf("cache hit rate = %v, want %v", got, want)
	}
}
