package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestSendMessageStreamAggregatesTextToolUsageAndStopReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req types.APIRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if !req.Stream {
			t.Error("SendMessageStream must send stream=true")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		// Deliberately fill message_start content and omit content_block_start for
		// index 0: compatible gateways use this shape, and the prefix must survive.
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m1\",\"content\":[{\"type\":\"text\",\"text\":\"prefix \"}],\"usage\":{\"input_tokens\":11}}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"suffix\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call1\",\"name\":\"lookup\",\"input\":{}}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"q\\\":\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"x\\\"}\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":7}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k", "m1")
	c.Client = srv.Client()
	c.RetryCount = -1
	resp, err := c.SendMessageStream(context.Background(), textMessages(), nil, nil, 32)
	if err != nil {
		t.Fatalf("SendMessageStream: %v", err)
	}
	if resp.ID != "m1" || resp.Model != "m1" || resp.StopReason != "tool_use" {
		t.Fatalf("response metadata lost: %+v", resp)
	}
	if len(resp.Content) != 2 || resp.Content[0].Text != "prefix suffix" {
		t.Fatalf("message_start prefix was lost or duplicated: %+v", resp.Content)
	}
	tool := resp.Content[1]
	if tool.Type != types.ContentBlockToolUse || tool.Name != "lookup" || string(tool.Input) != `{"q":"x"}` {
		t.Fatalf("tool input aggregation mismatch: %+v", tool)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 11 || resp.Usage.OutputTokens != 7 {
		t.Fatalf("usage mismatch: %+v", resp.Usage)
	}
}

func TestStreamResponseAccumulatorOrdersBlocksAndDoesNotDuplicateStartText(t *testing.T) {
	acc := newStreamResponseAccumulator()
	acc.add(types.StreamDelta{Type: "message_start", Message: &types.APIResponse{
		Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: "same "}},
	}})
	// Index 1 arrives first; response order is defined by the content indices.
	acc.add(types.StreamDelta{Type: "content_block_start", Index: 1, ContentBlock: &types.ContentBlock{Type: types.ContentBlockText, Text: "second"}})
	acc.add(types.StreamDelta{Type: "content_block_start", Index: 0, ContentBlock: &types.ContentBlock{Type: types.ContentBlockText, Text: "same "}})
	acc.add(types.StreamDelta{Type: "content_block_delta", Index: 0, Delta: &types.DeltaContent{Type: "text_delta", Text: "first"}})
	resp := acc.response()
	if len(resp.Content) != 2 || resp.Content[0].Text != "same first" || resp.Content[1].Text != "second" {
		t.Fatalf("unexpected content order/text: %+v", resp.Content)
	}
}

func TestSendMessageStreamPropagatesTruncatedStreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\n")
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "k", "m")
	c.Client = srv.Client()
	c.RetryCount = -1
	resp, err := c.SendMessageStream(context.Background(), textMessages(), nil, nil, 16)
	if err == nil || resp != nil {
		t.Fatalf("truncated stream must not become a successful partial response: resp=%+v err=%v", resp, err)
	}
}
